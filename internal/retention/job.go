package retention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// Keys in meta.
const (
	// metaLast is the job time of the last complete run, which the next
	// run's time and the clock check start from.
	metaLast = "last_retention"
	// metaRanAt is the clock's time when the last complete run happened;
	// a start runs the job only when a daily run was missed since then.
	metaRanAt = "retention_ran_at"
)

// blobBatch is how many blobs one delete transaction handles.
const blobBatch = 100

// Options configures a Job.
type Options struct {
	DB      *db.DB
	Store   *blobstore.Store
	Library *library.Service
	Logger  *slog.Logger     // nil discards
	Now     func() time.Time // nil is time.Now
}

// Job is the retention and cleanup job of one data folder.
type Job struct {
	db    *db.DB
	store *blobstore.Store
	lib   *library.Service
	log   *slog.Logger
	now   func() time.Time

	run sync.Mutex // one run at a time

	mu      sync.Mutex
	lastErr error // of the last run, for Check
}

// New returns the job.
func New(o Options) *Job {
	j := &Job{db: o.DB, store: o.Store, lib: o.Library, log: o.Logger, now: o.Now}
	if j.log == nil {
		j.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if j.now == nil {
		j.now = time.Now
	}
	return j
}

// Result says what a run did.
type Result struct {
	// At is the job's time: the clock's, but at most MaxStep after the
	// last run.
	At time.Time
	// ClockBehind is set when the clock was more than MaxBehind behind the
	// last run, and the run did nothing.
	ClockBehind bool

	HeadsDropped     int // heads of PCs removed or unseen for a year
	Expired          int // restore points moved to the trash's expired list
	Removed          int // expired restore points removed for good
	GamesRemoved     int // games removed after 30 days in the trash
	ManifestsRemoved int // manifest files without a row
	ManifestsLost    int // manifests without a row kept for rebuild-index
	BlobsRemoved     int
	UploadsRemoved   int // upload files without a row
}

// ErrClockBehind is the answer of Check, wrapped, while the clock is more
// than MaxBehind behind the last run.
var ErrClockBehind = errors.New("the clock is behind the last retention run")

// Check reports what keeps retention from working: the clock behind the
// last run, or a failed last run. /readyz shows it.
func (j *Job) Check(ctx context.Context) error {
	last, err := j.meta(ctx, metaLast)
	if err != nil {
		return err
	}
	if now := j.now(); behind(now, last) {
		return fmt.Errorf("%w by %s: retention is paused until the clock is right", ErrClockBehind, last.Sub(now).Round(time.Second))
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lastErr != nil {
		return fmt.Errorf("the last retention run failed: %w", j.lastErr)
	}
	return nil
}

func behind(now, last time.Time) bool {
	return !last.IsZero() && now.Before(last.Add(-MaxBehind))
}

// Run runs the job once: it drops stale heads, thins and expires restore
// points, removes expired points after ExpiredFor and trashed games after
// TrashFor, then manifest files, blobs and upload files nothing uses. It
// does nothing when the clock is more than MaxBehind behind the last run.
func (j *Job) Run(ctx context.Context) (res Result, err error) {
	j.run.Lock()
	defer j.run.Unlock()
	defer func() {
		j.mu.Lock()
		j.lastErr = err
		j.mu.Unlock()
	}()

	now := j.now().UTC().Truncate(time.Second)
	last, err := j.meta(ctx, metaLast)
	if err != nil {
		return res, err
	}
	if behind(now, last) {
		res.ClockBehind = true
		j.log.Error("retention skipped: the clock is behind the last run", "now", now, "last_run", last)
		return res, nil
	}
	res.At = now
	if !last.IsZero() && res.At.After(last.Add(MaxStep)) {
		res.At = last.Add(MaxStep)
	}

	lastCommit, lostFrom, err := j.lib.IndexedUntil(ctx)
	if err != nil {
		return res, err
	}
	users, err := j.users(ctx)
	if err != nil {
		return res, err
	}
	var errs []error
	for _, u := range users {
		if err := j.cleanLibrary(ctx, u, stamps{at: res.At, now: now, lostFrom: lostFrom}, &res); err != nil {
			errs = append(errs, fmt.Errorf("library %s: %w", u, err))
		}
	}
	n, err := j.lib.RemoveOrphanUploads(ctx, res.At.Add(-UnusedFor))
	res.UploadsRemoved = n
	errs = append(errs, err, j.lib.ExpireUploads(ctx, ""))
	if err := errors.Join(errs...); err != nil {
		j.log.Error("retention failed", "err", err)
		return res, err
	}
	next := res.At
	if last.After(next) {
		next = last // the clock went back less than MaxBehind: keep the later mark
	}
	indexed := lastCommit
	if res.ManifestsLost > 0 {
		indexed = lostFrom // stays until rebuild-index has added them
	}
	err = j.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := setMeta(ctx, tx, metaLast, next.Unix()); err != nil {
			return err
		}
		if err := setMeta(ctx, tx, library.MetaIndexedUntil, indexed); err != nil {
			return err
		}
		return setMeta(ctx, tx, metaRanAt, now.Unix())
	})
	if err != nil {
		return res, err
	}
	j.log.Info("retention", "at", res.At, "heads_dropped", res.HeadsDropped, "expired", res.Expired, "removed", res.Removed,
		"games_removed", res.GamesRemoved, "manifests_removed", res.ManifestsRemoved, "manifests_lost", res.ManifestsLost,
		"blobs_removed", res.BlobsRemoved, "uploads_removed", res.UploadsRemoved)
	return res, nil
}

// Loop runs the job at start when a daily run was missed since the last
// one, then every day at 03:00 UTC, until ctx ends. A restart does not run
// it again, so a server restarted over and over with a clock far ahead
// still moves on one step a day.
func (j *Job) Loop(ctx context.Context) {
	if due, err := j.missed(ctx); err != nil {
		j.log.Error("retention: reading the last run", "err", err)
	} else if due {
		_, _ = j.Run(ctx) // Run logs its errors
	}
	for {
		now := j.now()
		timer := time.NewTimer(NextRun(now).Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		_, _ = j.Run(ctx)
	}
}

// missed reports whether a daily run time passed since the last run.
func (j *Job) missed(ctx context.Context) (bool, error) {
	ranAt, err := j.meta(ctx, metaRanAt)
	if err != nil {
		return false, err
	}
	return ranAt.IsZero() || !j.now().Before(NextRun(ranAt)), nil
}

func (j *Job) users(ctx context.Context) ([]string, error) {
	rows, err := j.db.QueryContext(ctx, `SELECT id FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// stamps are the times one run works with.
type stamps struct {
	// at is the job's time: what is old enough to go is measured on it.
	at time.Time
	// now is the clock's time, which expiry and unused marks are stamped
	// with: the waits after them are for people (7 days to restore an
	// expired point, a day to commit a blob just sent), so a run catching
	// up a week cannot end them at its next run.
	now time.Time
	// lostFrom is the commit time from which on a manifest without a row
	// may be a restore point the index lacks (library.IndexedUntil).
	lostFrom int64
}

// cleanLibrary runs the job on one library.
func (j *Job) cleanLibrary(ctx context.Context, user string, st stamps, res *Result) error {
	at := st.at
	var manifests []removal
	err := func() error {
		unlock := j.lib.LockLibrary(user)
		defer unlock()
		return j.db.Tx(ctx, func(tx *sql.Tx) error {
			var err error
			var r Result
			if r.HeadsDropped, err = dropStaleHeads(ctx, tx, user, at); err != nil {
				return err
			}
			if r.Expired, err = thin(ctx, tx, user, at, st.now); err != nil {
				return err
			}
			if manifests, r.Removed, r.GamesRemoved, err = purge(ctx, tx, user, at); err != nil {
				return err
			}
			if err := markUnused(ctx, tx, user, st.now); err != nil {
				return err
			}
			if err := audit(ctx, tx, user, at, r); err != nil {
				return err
			}
			res.HeadsDropped += r.HeadsDropped
			res.Expired += r.Expired
			res.Removed += r.Removed
			res.GamesRemoved += r.GamesRemoved
			return nil
		})
	}()
	if err != nil {
		return err
	}
	// Rows first, then the files: a crash in between leaves manifest files
	// without a row, which the sweep below removes on a later run.
	for _, m := range manifests {
		if err := j.store.RemoveManifest(user, m.gameKey, m.id); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	kept, removed, lost, err := j.sweepManifests(ctx, user, at, st.lostFrom)
	if err != nil {
		return err
	}
	res.ManifestsRemoved += removed
	res.ManifestsLost += lost
	n, err := j.removeBlobs(ctx, user, at, kept)
	res.BlobsRemoved += n
	return err
}

// dropStaleHeads drops the heads of PCs that were removed or not seen for
// PCGone: their restore points are thinned like any other from then on.
func dropStaleHeads(ctx context.Context, tx *sql.Tx, user string, at time.Time) (int, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM heads WHERE user = ? AND NOT EXISTS (
		SELECT 1 FROM pcs p WHERE p.id = heads.pc AND p.user = heads.user AND p.removed = 0 AND max(p.seen, p.created) > ?)`,
		user, at.Add(-PCGone).Unix())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// thin expires the restore points Expire picks at at, stamped now. Games in
// the trash are left as they are, so restoring one from the trash brings
// back all it had.
func thin(ctx context.Context, tx *sql.Tx, user string, at, now time.Time) (int, error) {
	var keepDays int
	if err := tx.QueryRowContext(ctx, `SELECT keep_days FROM users WHERE id = ?`, user).Scan(&keepDays); err != nil {
		return 0, err
	}
	heads := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT snapshot FROM heads WHERE user = ?`, user)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		heads[id] = true
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT s.id, s.game, s.pc, s.kind, s.committed_at, s.pinned FROM snapshots s
		JOIN games g ON g.user = s.user AND g.id = s.game
		WHERE s.user = ? AND s.expired = 0 AND g.trashed = 0`, user)
	if err != nil {
		return 0, err
	}
	var points []Point
	for rows.Next() {
		var p Point
		var committed int64
		var pinned int
		if err := rows.Scan(&p.ID, &p.Game, &p.PC, &p.Kind, &committed, &pinned); err != nil {
			_ = rows.Close()
			return 0, err
		}
		p.CommittedAt, p.Pinned = time.Unix(committed, 0).UTC(), pinned != 0
		points = append(points, p)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	ids := Expire(points, heads, keepDays, at)
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET expired = ? WHERE id = ? AND expired = 0`, now.Unix(), id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

type removal struct{ gameKey, id string }

// purge removes the rows of restore points expired for ExpiredFor and of
// games in the trash for TrashFor, with all their restore points. A head is
// never removed with a point; it goes with its game only. The manifest
// files to remove after the commit are returned.
func purge(ctx context.Context, tx *sql.Tx, user string, at time.Time) (files []removal, points, games int, err error) {
	var trashed []string
	rows, err := tx.QueryContext(ctx, `SELECT id FROM games WHERE user = ? AND trashed <> 0 AND trashed <= ?`,
		user, at.Add(-TrashFor).Unix())
	if err != nil {
		return nil, 0, 0, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, 0, 0, err
		}
		trashed = append(trashed, id)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, 0, err
	}
	for _, g := range trashed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM heads WHERE user = ? AND game = ?`, user, g); err != nil {
			return nil, 0, 0, err
		}
	}

	rows, err = tx.QueryContext(ctx, `SELECT s.id, s.game FROM snapshots s
		LEFT JOIN games g ON g.user = s.user AND g.id = s.game
		WHERE s.user = ? AND NOT EXISTS (SELECT 1 FROM heads h WHERE h.snapshot = s.id) AND (
			(s.expired <> 0 AND s.expired <= ?) OR (g.trashed <> 0 AND g.trashed <= ?))`,
		user, at.Add(-ExpiredFor).Unix(), at.Add(-TrashFor).Unix())
	if err != nil {
		return nil, 0, 0, err
	}
	for rows.Next() {
		var id, game string
		if err := rows.Scan(&id, &game); err != nil {
			_ = rows.Close()
			return nil, 0, 0, err
		}
		files = append(files, removal{gameKey: blobstore.GameKey(game), id: id})
	}
	if err := rows.Close(); err != nil {
		return nil, 0, 0, err
	}
	for _, f := range files {
		if _, err := tx.ExecContext(ctx, `DELETE FROM snapshot_blobs WHERE snapshot = ?`, f.id); err != nil {
			return nil, 0, 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, f.id); err != nil {
			return nil, 0, 0, err
		}
	}
	for _, g := range trashed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM games WHERE user = ? AND id = ?`, user, g); err != nil {
			return nil, 0, 0, err
		}
	}
	return files, len(files), len(trashed), nil
}

// refExists is true for a blob row some restore point of its library
// references; expired points count, so their blobs stay until they are
// removed for good.
const refExists = `EXISTS (SELECT 1 FROM snapshot_blobs sb JOIN snapshots s ON s.id = sb.snapshot
	WHERE sb.sha256 = blobs.sha256 AND s.user = blobs.user)`

// markUnused starts the UnusedFor wait of every blob nothing references (a
// removed point's, or one uploaded and never committed) at now and ends it
// for one referenced again.
func markUnused(ctx context.Context, tx *sql.Tx, user string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE blobs SET unreferenced_since = ? WHERE user = ? AND unreferenced_since = 0 AND NOT `+refExists,
		now.Unix(), user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE blobs SET unreferenced_since = 0 WHERE user = ? AND unreferenced_since <> 0 AND `+refExists, user)
	return err
}

// sweepManifests removes the library's manifest files that have no row and
// were written more than UnusedFor ago. One that rebuild-index would add
// (library.Lost: a copy, or committed at or after lostFrom) is kept and
// counted in lost: the index is then an older copy that rebuild-index has
// not caught up yet, and the file may be the only record of a restore
// point. It returns the blobs that the manifests it kept name, which must
// stay too.
func (j *Job) sweepManifests(ctx context.Context, user string, at time.Time, lostFrom int64) (kept map[string]bool, removed, lost int, err error) {
	rowIDs := map[string]bool{}
	rows, err := j.db.QueryContext(ctx, `SELECT id FROM snapshots WHERE user = ?`, user)
	if err != nil {
		return nil, 0, 0, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, 0, 0, err
		}
		rowIDs[id] = true
	}
	if err := rows.Close(); err != nil {
		return nil, 0, 0, err
	}
	kept = map[string]bool{}
	err = j.store.ManifestFiles(user, func(f blobstore.ManifestFile) error {
		if rowIDs[f.SnapshotID] {
			return nil
		}
		data, err := j.store.ReadManifest(user, f.GameKey, f.SnapshotID)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		m, err := protocol.UnmarshalManifest(data)
		if err != nil {
			// Unreadable: verify reports it; nothing here decides about it.
			j.log.Warn("retention: a manifest without a row is unreadable; keeping it", "user", user, "snapshot", f.SnapshotID, "err", err)
			return nil
		}
		isLost, err := j.lib.Lost(ctx, m, lostFrom)
		if err != nil {
			return err
		}
		if isLost {
			lost++
		}
		if isLost || at.Sub(f.ModTime) < UnusedFor {
			for _, file := range m.Files {
				kept[file.Hash] = true
			}
			return nil
		}
		if err := j.store.RemoveManifest(user, f.GameKey, f.SnapshotID); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		removed++
		return nil
	})
	if lost > 0 {
		j.log.Error("retention: manifests the index lacks have no row; keeping them until rebuild-index adds them",
			"user", user, "manifests", lost)
	}
	return kept, removed, lost, err
}

// removeBlobs deletes the library's blobs that nothing has referenced for
// UnusedFor, except those in keep: the row first, then the file, each under
// the blob's lock, so an upload of the same content waits and then stores
// both again.
func (j *Job) removeBlobs(ctx context.Context, user string, at time.Time, keep map[string]bool) (int, error) {
	cutoff := at.Add(-UnusedFor).Unix()
	rows, err := j.db.QueryContext(ctx, `SELECT sha256 FROM blobs WHERE user = ? AND unreferenced_since <> 0 AND unreferenced_since <= ? ORDER BY sha256`,
		user, cutoff)
	if err != nil {
		return 0, err
	}
	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if !keep[h] {
			hashes = append(hashes, h)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	removed := 0
	for len(hashes) > 0 {
		batch := hashes[:min(blobBatch, len(hashes))]
		hashes = hashes[len(batch):]
		n, err := j.removeBatch(ctx, user, cutoff, batch)
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

func (j *Job) removeBatch(ctx context.Context, user string, cutoff int64, batch []string) (int, error) {
	for _, h := range batch {
		unlock := j.lib.LockBlob(user, h)
		defer unlock()
	}
	var gone []string
	err := j.db.Tx(ctx, func(tx *sql.Tx) error {
		for _, h := range batch {
			res, err := tx.ExecContext(ctx, `DELETE FROM blobs WHERE user = ? AND sha256 = ? AND unreferenced_since <> 0
				AND unreferenced_since <= ? AND NOT `+refExists, user, h, cutoff)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 1 {
				gone = append(gone, h)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for i, h := range gone {
		if err := j.store.RemoveBlob(user, h); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return i, err
		}
	}
	return len(gone), nil
}

// audit records what the run changed in a library, when it changed
// anything.
func audit(ctx context.Context, tx *sql.Tx, user string, at time.Time, r Result) error {
	var parts []string
	for _, c := range []struct {
		n    int
		what string
	}{
		{r.HeadsDropped, "heads dropped"}, {r.Expired, "restore points expired"},
		{r.Removed, "expired restore points removed"}, {r.GamesRemoved, "games removed from the trash"},
	} {
		if c.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c.n, c.what))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO audit (at, user, event, detail) VALUES (?, ?, 'retention', ?)`,
		at.Unix(), user, strings.Join(parts, ", "))
	return err
}

// meta reads a unix time from meta; a missing key is the zero time.
func (j *Job) meta(ctx context.Context, key string) (time.Time, error) {
	var v string
	err := j.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("meta %s: %q is not a time", key, v)
	}
	return time.Unix(n, 0).UTC(), nil
}

func setMeta(ctx context.Context, tx *sql.Tx, key string, v int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		key, strconv.FormatInt(v, 10))
	return err
}

// LastRun is the clock's time of the last complete run, zero when there
// was none. The Status page shows it.
func (j *Job) LastRun(ctx context.Context) (time.Time, error) { return j.meta(ctx, metaRanAt) }
