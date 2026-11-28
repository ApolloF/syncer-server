// Package scrub re-reads the data folder against the index: the weekly scrub
// while the server runs, and the offline verify and repair commands. It
// marks and reports; it never deletes a blob or a manifest.
//
// A blob whose content no longer hashes to its name, or whose file is gone,
// is marked corrupt in its row (blobs.corrupt, the flag the PC API already
// treats as missing): blobs/check then lists it, GET /blobs answers 404, and
// the next PC that still has the file uploads it again, which rewrites the
// same bytes and clears the mark.
package scrub

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/protocol"
)

// Every is how often the server scrubs.
const Every = 7 * 24 * time.Hour

// MetaLastScrub is the meta key of the last finished scrub (unix seconds).
const MetaLastScrub = "last_scrub"

const batch = 500

// Options configures a run.
type Options struct {
	// MBPS caps the read rate in megabytes (10^6 bytes) per second;
	// 0 reads as fast as the disk allows (the offline verify).
	MBPS   int
	Logger *slog.Logger // nil discards
	Now    func() time.Time
	// Sleep waits d or until ctx is done; nil sleeps for real. Tests pass
	// one that moves a fake clock.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Blob names one blob of one library.
type Blob struct {
	User, Hash string
}

// Result is what a run found.
type Result struct {
	Blobs     int    // blobs re-hashed
	Manifests int    // manifests read
	Bytes     int64  // bytes read
	Corrupt   []Blob // newly marked corrupt
	Cleared   []Blob // marked corrupt before, good now
	// ManifestProblems are snapshots whose manifest is missing, does not
	// parse or does not match its row. They are reported, not changed.
	ManifestProblems []db.Problem
}

// Run re-hashes every blob that has a row and reads every snapshot's
// manifest, one file at a time, at most MBPS. Marks change only for a file
// that is still the one that was read: a blob healed while it was being
// hashed keeps the mark its upload gave it. A finished run is recorded in
// meta as last_scrub.
func Run(ctx context.Context, d *db.DB, store *blobstore.Store, o Options) (Result, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = sleep
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &run{d: d, store: store, o: o, lim: limiter{rate: float64(o.MBPS) * 1e6, start: o.Now(), now: o.Now, sleep: o.Sleep}}
	if err := r.blobs(ctx); err != nil {
		return r.res, err
	}
	if err := r.manifests(ctx); err != nil {
		return r.res, err
	}
	_, err := d.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		MetaLastScrub, strconv.FormatInt(o.Now().Unix(), 10))
	if err != nil {
		return r.res, err
	}
	o.Logger.Info("scrub done", "blobs", r.res.Blobs, "manifests", r.res.Manifests, "bytes", r.res.Bytes,
		"corrupt", len(r.res.Corrupt), "cleared", len(r.res.Cleared), "manifest_problems", len(r.res.ManifestProblems))
	return r.res, nil
}

// LastRun is the time of the last finished scrub, zero when there was none.
func LastRun(ctx context.Context, d *db.DB) (time.Time, error) {
	var v string
	err := d.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, MetaLastScrub).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	sec, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("meta %s: %w", MetaLastScrub, err)
	}
	return time.Unix(sec, 0).UTC(), nil
}

// Due reports whether the last finished scrub is at least Every old.
func Due(ctx context.Context, d *db.DB, now time.Time) (bool, error) {
	last, err := LastRun(ctx, d)
	if err != nil {
		return false, err
	}
	return last.IsZero() || !now.Before(last.Add(Every)), nil
}

type run struct {
	d     *db.DB
	store *blobstore.Store
	o     Options
	lim   limiter
	res   Result
}

// blobs walks the blob rows in pages, so no read stays open for the hours a
// large library can take.
func (r *run) blobs(ctx context.Context) error {
	var afterUser, afterHash string
	for {
		rows, err := r.d.QueryContext(ctx, `SELECT user, sha256 FROM blobs WHERE (user, sha256) > (?, ?)
			ORDER BY user, sha256 LIMIT ?`, afterUser, afterHash, batch)
		if err != nil {
			return err
		}
		var page []Blob
		for rows.Next() {
			var b Blob
			if err := rows.Scan(&b.User, &b.Hash); err != nil {
				_ = rows.Close()
				return err
			}
			page = append(page, b)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, b := range page {
			if err := r.blob(ctx, b); err != nil {
				return err
			}
		}
		if len(page) < batch {
			return nil
		}
		afterUser, afterHash = page[len(page)-1].User, page[len(page)-1].Hash
	}
}

func (r *run) blob(ctx context.Context, b Blob) error {
	seen, got, err := r.hash(ctx, b)
	if err != nil {
		return err
	}
	r.res.Blobs++
	good := seen != nil && got == b.Hash
	changed, err := r.mark(ctx, b, seen, good)
	if err != nil || !changed {
		return err
	}
	if good {
		r.res.Cleared = append(r.res.Cleared, b)
		r.o.Logger.Info("scrub: blob is good again", "user", b.User, "sha256", b.Hash)
		return nil
	}
	r.res.Corrupt = append(r.res.Corrupt, b)
	if seen == nil {
		r.o.Logger.Error("scrub: blob file is missing, marked corrupt", "user", b.User, "sha256", b.Hash)
	} else {
		r.o.Logger.Error("scrub: blob content does not match its hash, marked corrupt", "user", b.User, "sha256", b.Hash, "got", got)
	}
	return nil
}

// hash reads the blob's file at the capped rate. A missing file returns a
// nil FileInfo.
func (r *run) hash(ctx context.Context, b Blob) (os.FileInfo, string, error) {
	f, err := r.store.Open(b.User, b.Hash)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	h := sha256.New()
	if err := r.read(ctx, f, h); err != nil {
		return nil, "", err
	}
	return fi, hex.EncodeToString(h.Sum(nil)), nil
}

func (r *run) read(ctx context.Context, src io.Reader, dst io.Writer) error {
	buf := make([]byte, 1<<20)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			_, _ = dst.Write(buf[:n])
			r.res.Bytes += int64(n)
			if werr := r.lim.wait(ctx, n); werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// mark sets the blob's corrupt flag to !good, in a write transaction that
// first checks the file is still the one that was read. An upload renames a
// new file into place before it clears the flag, and it cannot clear it
// while this transaction holds the write lock, so a heal is never undone.
func (r *run) mark(ctx context.Context, b Blob, seen os.FileInfo, good bool) (changed bool, err error) {
	err = r.d.Tx(ctx, func(tx *sql.Tx) error {
		now, err := r.stat(b)
		if err != nil {
			return err
		}
		if !sameFile(seen, now) {
			return nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE blobs SET corrupt = ? WHERE user = ? AND sha256 = ? AND corrupt != ?`,
			boolInt(!good), b.User, b.Hash, boolInt(!good))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		changed = n > 0
		return err
	})
	return changed, err
}

func (r *run) stat(b Blob) (os.FileInfo, error) {
	f, err := r.store.Open(b.User, b.Hash)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Stat()
}

func sameFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b)
}

// manifests reads each snapshot's manifest and checks it against its row.
func (r *run) manifests(ctx context.Context) error {
	after := ""
	for {
		rows, err := r.d.QueryContext(ctx, `SELECT id, user, game, tree FROM snapshots WHERE id > ? ORDER BY id LIMIT ?`, after, batch)
		if err != nil {
			return err
		}
		type snap struct{ id, user, game, tree string }
		var page []snap
		for rows.Next() {
			var s snap
			if err := rows.Scan(&s.id, &s.user, &s.game, &s.tree); err != nil {
				_ = rows.Close()
				return err
			}
			page = append(page, s)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, s := range page {
			detail, err := r.manifest(ctx, s.user, s.game, s.id, s.tree)
			if err != nil {
				return err
			}
			r.res.Manifests++
			if detail != "" {
				r.res.ManifestProblems = append(r.res.ManifestProblems, db.Problem{Snapshot: s.id, Detail: detail})
				r.o.Logger.Error("scrub: manifest problem", "user", s.user, "snapshot", s.id, "problem", detail)
			}
		}
		if len(page) < batch {
			return nil
		}
		after = page[len(page)-1].id
	}
}

func (r *run) manifest(ctx context.Context, user, game, id, tree string) (string, error) {
	data, err := r.store.ReadManifest(user, blobstore.GameKey(game), id)
	if errors.Is(err, fs.ErrNotExist) {
		return "manifest file is missing", nil
	}
	if err != nil {
		return "manifest: " + err.Error(), nil
	}
	r.res.Bytes += int64(len(data))
	if err := r.lim.wait(ctx, len(data)); err != nil {
		return "", err
	}
	m, err := protocol.UnmarshalManifest(data)
	switch {
	case err != nil:
		return err.Error(), nil
	case m.Game != game:
		return fmt.Sprintf("manifest is for game %q", m.Game), nil
	case m.Tree != tree:
		return fmt.Sprintf("manifest has tree %s, the row %s", m.Tree, tree), nil
	}
	return "", nil
}

// limiter keeps the average read rate at or under rate bytes per second
// since start; rate 0 does not wait.
type limiter struct {
	rate  float64
	start time.Time
	done  int64
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func (l *limiter) wait(ctx context.Context, n int) error {
	if l.rate <= 0 {
		return nil
	}
	l.done += int64(n)
	due := l.start.Add(time.Duration(float64(l.done) / l.rate * float64(time.Second)))
	if d := due.Sub(l.now()); d > 0 {
		return l.sleep(ctx, d)
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
