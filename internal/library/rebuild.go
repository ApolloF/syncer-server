package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// RemovedPCName is the name a PC gets when rebuild-index meets a manifest
// of a PC the database does not know: one paired after the copy was made.
// Its token is not in the copy, so it is shown as removed and must pair again.
const RemovedPCName = "Removed PC"

// RebuildReport is what Rebuild did.
type RebuildReport struct {
	Added   []string // snapshot ids, in the order they were added
	Skipped []string // one line per manifest left out, with the reason
	PCs     []string // PCs added as removed
}

type rebuildItem struct {
	user, key, id string
	m             *protocol.Manifest
	size          int
}

func (it rebuildItem) path() string {
	return "libraries/" + it.user + "/manifests/" + it.key + "/" + it.id + ".json"
}

// Rebuild adds to the index the restore points whose manifests are on disk
// but not in the database: after an older copy of the database was put back,
// the ones committed after that copy's last commit. It is for the offline
// rebuild-index command, with the server stopped.
//
// Each (pc, clientRef) is added once; of two manifests with the same pair
// (a commit retried after a crash) the newer is taken. A copy keeps the
// original commit time, so a copy is added whatever its time, marked
// copied, with the pin of the restore point it was copied from, and never
// becomes a head. An auto snapshot newer than its PC's head becomes the head,
// with the shrink guard applied as at commit. A manifest of a user the
// database does not know is skipped and reported; one of an unknown PC is
// added and its PC shown as removed. A blob the manifest needs and the index
// lacks gets a row, marked corrupt when its file is missing or has another
// size, so a PC that still has it uploads it again. Nothing is deleted.
func (s *Service) Rebuild(ctx context.Context) (RebuildReport, error) {
	var rep RebuildReport
	lastCommit, from, err := s.IndexedUntil(ctx)
	if err != nil {
		return rep, err
	}
	known := func(q string, args ...any) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, q, args...).Scan(&n)
		return n > 0, err
	}
	byRef := map[string]rebuildItem{} // pc + "\x00" + clientRef
	var noRef []rebuildItem
	err = s.store.Manifests(func(user, key, id string) error {
		it := rebuildItem{user: user, key: key, id: id}
		if ok, err := known(`SELECT count(*) FROM snapshots WHERE id = ?`, id); err != nil || ok {
			return err
		}
		data, err := s.store.ReadManifest(user, key, id)
		if err != nil {
			return err
		}
		it.size = len(data)
		if it.m, err = protocol.UnmarshalManifest(data); err != nil {
			rep.Skipped = append(rep.Skipped, it.path()+": "+err.Error())
			return nil
		}
		m := it.m
		switch {
		case blobstore.GameKey(m.Game) != key:
			rep.Skipped = append(rep.Skipped, it.path()+": the manifest is for another game")
			return nil
		case m.PC == "" || m.CommittedAt.IsZero():
			rep.Skipped = append(rep.Skipped, it.path()+": the manifest has no PC or commit time")
			return nil
		case !mayBeLost(m, from):
			// Older than the copy's last commit and not in it: removed
			// before the copy was made, or a commit that never finished.
			return nil
		}
		if ok, err := known(`SELECT count(*) FROM users WHERE id = ?`, user); err != nil || !ok {
			if err == nil {
				rep.Skipped = append(rep.Skipped, it.path()+": the database has no user "+user)
			}
			return err
		}
		if m.ClientRef == "" {
			noRef = append(noRef, it)
			return nil
		}
		if ok, err := known(`SELECT count(*) FROM snapshots WHERE pc = ? AND client_ref = ?`, m.PC, m.ClientRef); err != nil || ok {
			return err
		}
		k := m.PC + "\x00" + m.ClientRef
		if prev, ok := byRef[k]; !ok || prev.id < id {
			byRef[k] = it
		}
		return nil
	})
	if err != nil {
		return rep, err
	}
	var commits, copies []rebuildItem
	for _, it := range append(noRef, mapValues(byRef)...) {
		if isCopyRef(it.m.ClientRef) {
			copies = append(copies, it)
		} else {
			commits = append(commits, it)
		}
	}
	sort.Slice(commits, func(i, j int) bool { return commits[i].id < commits[j].id })
	sort.Slice(copies, func(i, j int) bool { return copies[i].id < copies[j].id })

	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		rep.Added, rep.PCs = nil, nil
		newest := lastCommit
		add := func(it rebuildItem, pinned bool, pinReason string) error {
			if err := s.rebuildPC(ctx, tx, it, &rep); err != nil {
				return err
			}
			if err := upsertGame(ctx, tx, it.user, it.m.Game, it.m.Label); err != nil {
				return err
			}
			if err := insertSnapshot(ctx, tx, it.user, it.id, it.m, it.size, pinned, pinReason); err != nil {
				return err
			}
			need, err := blobSizes(it.m.Files)
			if err != nil {
				return err
			}
			if err := s.rebuildBlobs(ctx, tx, it.user, need, it.m.CommittedAt.Unix()); err != nil {
				return err
			}
			if err := linkBlobs(ctx, tx, it.user, it.id, need); err != nil {
				return err
			}
			rep.Added = append(rep.Added, it.id)
			return nil
		}
		for _, it := range commits {
			if err := add(it, false, ""); err != nil {
				return err
			}
			if it.m.Kind == protocol.KindAuto {
				if err := s.rebuildHead(ctx, tx, it); err != nil {
					return err
				}
			}
			newest = max(newest, it.m.CommittedAt.Unix())
		}
		// A copy takes its source's pin; a copy of a copy waits for its source.
		for len(copies) > 0 {
			var later []rebuildItem
			for _, it := range copies {
				src := copySource(it.m.ClientRef)
				pinned, reason, found, err := pinOf(ctx, tx, it.user, src)
				if err != nil {
					return err
				}
				if !found && waitsFor(copies, src) {
					later = append(later, it)
					continue
				}
				if !found {
					rep.Skipped = append(rep.Skipped, it.path()+": added without a pin: the restore point it was copied from is gone")
				}
				if err := add(it, pinned, reason); err != nil {
					return err
				}
			}
			if len(later) == len(copies) { // a loop cannot happen; break it anyway
				for _, it := range later {
					if err := add(it, false, ""); err != nil {
						return err
					}
				}
				break
			}
			copies = later
		}
		if err := setMeta(ctx, tx, "last_commit", newest); err != nil {
			return err
		}
		// What was left out was decided about: cleanup may remove it.
		return setMeta(ctx, tx, MetaIndexedUntil, newest)
	})
	return rep, err
}

// MetaIndexedUntil is the meta key of a commit time before which every
// restore point is in the index or was removed on purpose. Every retention
// run sets it: to the last commit after a run that found no manifest the
// index may have lost, else to the time that run started from (see
// IndexedUntil). Rebuild-index moves it on after adding them. So commits
// made after an older copy of the database was put back cannot move it
// past the restore points that copy lacks.
const MetaIndexedUntil = "indexed_until"

// IndexedUntil returns the index's last commit and the commit time from
// which on a manifest without a row may be a restore point the index lacks:
// the earlier of the last commit and MetaIndexedUntil. A database that has
// no MetaIndexedUntil yet uses its last commit, as rebuild-index always did.
func (s *Service) IndexedUntil(ctx context.Context) (lastCommit, from int64, err error) {
	if lastCommit, err = metaInt(ctx, s.db, "last_commit"); err != nil {
		return 0, 0, err
	}
	var v string
	err = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, MetaIndexedUntil).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return lastCommit, lastCommit, nil
	}
	if err != nil {
		return 0, 0, err
	}
	until, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("meta %s: %w", MetaIndexedUntil, err)
	}
	return lastCommit, min(lastCommit, until), nil
}

// mayBeLost is rebuild-index's time rule for a manifest without a row: a
// copy (it keeps its source's commit time), or one committed at or after
// from (see IndexedUntil).
func mayBeLost(m *protocol.Manifest, from int64) bool {
	return isCopyRef(m.ClientRef) || m.CommittedAt.Unix() >= from
}

// Lost reports whether m, a manifest without a row, is a restore point the
// index lacks and rebuild-index would add: mayBeLost, unless its PC has a
// row with the same clientRef (a commit or copy retried after a crash).
func (s *Service) Lost(ctx context.Context, m *protocol.Manifest, from int64) (bool, error) {
	if !mayBeLost(m, from) {
		return false, nil
	}
	if m.ClientRef == "" {
		return true, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM snapshots WHERE pc = ? AND client_ref = ?`, m.PC, m.ClientRef).Scan(&n)
	return n == 0, err
}

func mapValues(m map[string]rebuildItem) []rebuildItem {
	out := make([]rebuildItem, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// copySource is the snapshot id a copy's clientRef names (see copyRef).
func copySource(ref string) string {
	parts := strings.SplitN(ref, ".", 3)
	if len(parts) != 3 {
		return ""
	}
	return parts[2]
}

func waitsFor(items []rebuildItem, id string) bool {
	for _, it := range items {
		if it.id == id {
			return true
		}
	}
	return false
}

func pinOf(ctx context.Context, q querier, user, id string) (pinned bool, reason string, found bool, err error) {
	var p int
	err = q.QueryRowContext(ctx, `SELECT pinned, pin_reason FROM snapshots WHERE user = ? AND id = ?`, user, id).Scan(&p, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", false, nil
	}
	return p != 0, reason, err == nil, err
}

// rebuildPC adds the manifest's PC as removed when the database lacks it.
func (s *Service) rebuildPC(ctx context.Context, tx querier, it rebuildItem, rep *RebuildReport) error {
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT user FROM pcs WHERE id = ?`, it.m.PC).Scan(&owner)
	switch {
	case err == nil && owner != it.user:
		return fmt.Errorf("%s: PC %s belongs to another user in the database", it.path(), it.m.PC)
	case err == nil:
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	at := it.m.CommittedAt.Unix()
	// The token hash is not hex, so no token can ever match it.
	if _, err := tx.ExecContext(ctx, `INSERT INTO pcs (id, user, name, token_hash, created, seen, removed) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		it.m.PC, it.user, RemovedPCName, "rebuilt-"+it.m.PC, at, at, s.now().Unix()); err != nil {
		return err
	}
	rep.PCs = append(rep.PCs, it.m.PC)
	return nil
}

// rebuildBlobs gives every blob of need that has no row one, marked
// corrupt unless its file is there with the size the manifest says.
func (s *Service) rebuildBlobs(ctx context.Context, tx querier, user string, need map[string]int64, created int64) error {
	for h, size := range need {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE user = ? AND sha256 = ?`, user, h).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		good, err := s.blobFileHasSize(user, h, size)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO blobs (user, sha256, size, created, corrupt) VALUES (?, ?, ?, ?, ?)`,
			user, h, size, created, boolInt(!good)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) blobFileHasSize(user, hash string, size int64) (bool, error) {
	f, err := s.store.Open(user, hash)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	return fi.Size() == size, nil
}

// rebuildHead makes an added auto snapshot its PC's head when it is newer
// than the head the database has.
func (s *Service) rebuildHead(ctx context.Context, tx querier, it rebuildItem) error {
	var headAt int64
	err := tx.QueryRowContext(ctx, `SELECT s.committed_at FROM heads h JOIN snapshots s ON s.id = h.snapshot
		WHERE h.user = ? AND h.game = ? AND h.pc = ?`, it.user, it.m.Game, it.m.PC).Scan(&headAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && headAt > it.m.CommittedAt.Unix() {
		return nil
	}
	return s.moveHead(ctx, tx, Caller{User: it.user, PC: it.m.PC}, it.m.Game, it.id, it.m, it.m.CommittedAt)
}

func metaInt(ctx context.Context, q querier, key string) (int64, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}
