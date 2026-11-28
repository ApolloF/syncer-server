package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// copyRef is the clientRef of the copy of snapshot src into the game whose
// key is toKey. It holds dots, which a client's clientRef cannot, and it is
// the same on every call, so a repeated copy adds nothing twice and
// rebuild-index sees one commit per copy.
func copyRef(toKey, src string) string { return "copy." + toKey + "." + src }

func isCopyRef(ref string) bool { return strings.HasPrefix(ref, "copy.") }

// copyItem is one restore point being copied: its source, and the copy's
// id and manifest size once its manifest is written.
type copyItem struct {
	src, id string
	size    int
}

// Copy adds every restore point of game from (expired ones left out) to
// game to, by reference: the blobs are shared, each copy keeps its PC,
// kind, times and pin and is marked copied, and none becomes a head. A to
// that does not exist is created with from's label; one in the trash
// leaves it. Points copied by an earlier call are skipped.
//
// The manifests are rewritten one at a time, so however many restore
// points the game has, a copy holds one manifest in memory.
func (s *Service) Copy(ctx context.Context, c Caller, from, to string) (protocol.CopyResult, error) {
	var res protocol.CopyResult
	if err := checkGameID(to); err != nil {
		return res, err
	}
	if from == to {
		return res, invalid("a game cannot be copied onto itself")
	}
	unlock := s.users.lock(c.User)
	defer unlock()
	label, _, err := gameExists(ctx, s.db, c.User, from)
	if err != nil {
		return res, err
	}
	srcs, err := s.copySources(ctx, c, from, to)
	if err != nil {
		return res, err
	}

	toKey := blobstore.GameKey(to)
	items := make([]copyItem, 0, len(srcs))
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	removeWritten := func() {
		for _, it := range items {
			if err := s.store.RemoveManifest(c.User, toKey, it.id); err != nil {
				s.log.Error("removing the manifest of a failed copy", "snapshot", it.id, "err", err)
			}
		}
	}
	for _, src := range srcs {
		it, release, err := s.copyManifest(ctx, c.User, from, to, src)
		if err != nil {
			removeWritten()
			return res, err
		}
		releases = append(releases, release)
		items = append(items, it)
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := upsertGame(ctx, tx, c.User, to, label); err != nil {
			return err
		}
		for _, it := range items {
			if err := copyRows(ctx, tx, c.User, to, toKey, it); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		removeWritten()
		return res, err
	}
	res.Copied = len(items)
	return res, nil
}

// copySources lists the restore points of from, oldest first, that to has
// no copy of yet.
func (s *Service) copySources(ctx context.Context, c Caller, from, to string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id FROM snapshots s
		WHERE s.user = ? AND s.game = ? AND s.expired = 0 AND NOT EXISTS (
			SELECT 1 FROM snapshots t WHERE t.pc = s.pc AND t.client_ref = 'copy.' || ? || '.' || s.id)
		ORDER BY s.id`, c.User, from, blobstore.GameKey(to))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// copyManifest writes the manifest of the copy of restore point src,
// rewritten for game to, under a new snapshot id with the original commit
// time, so lists keep their order. Its bytes are held against the quota
// until release.
func (s *Service) copyManifest(ctx context.Context, user, from, to, src string) (it copyItem, release func(), err error) {
	data, err := s.store.ReadManifest(user, blobstore.GameKey(from), src)
	if err != nil {
		return it, nil, err
	}
	m, err := protocol.UnmarshalManifest(data)
	if err != nil {
		return it, nil, err
	}
	toKey := blobstore.GameKey(to)
	m.Game, m.ClientRef = to, copyRef(toKey, src)
	if data, err = protocol.MarshalManifest(m); err != nil {
		return it, nil, err
	}
	if release, err = s.reserve(ctx, user, int64(len(data)), false); err != nil {
		return it, nil, err
	}
	for {
		id := blobstore.NewSnapshotID(m.CommittedAt)
		err := s.store.WriteManifest(user, toKey, id, data)
		switch {
		case err == nil:
			return copyItem{src: src, id: id, size: len(data)}, release, nil
		case !errors.Is(err, blobstore.ErrExists):
			release()
			return it, nil, err
		}
	}
}

// copyRows adds the index rows of copy it: the source's snapshot row with
// the copy's id, game, clientRef and manifest size, marked copied, and the
// source's blobs.
func copyRows(ctx context.Context, tx querier, user, to, toKey string, it copyItem) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO snapshots
		(id, user, game, pc, kind, note, saved_at, committed_at, tree, files, bytes, client_ref, pinned, pin_reason, copied, manifest_bytes)
		SELECT ?, user, ?, pc, kind, note, saved_at, committed_at, tree, files, bytes, ?, pinned, pin_reason, 1, ?
		FROM snapshots WHERE user = ? AND id = ?`, it.id, to, copyRef(toKey, it.src), it.size, user, it.src)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("copy of %s: %d source rows", it.src, n)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_blobs (snapshot, sha256)
		SELECT ?, sha256 FROM snapshot_blobs WHERE snapshot = ?`, it.id, it.src); err != nil {
		return err
	}
	// As linkBlobs: a blob waiting for deletion is referenced again.
	_, err = tx.ExecContext(ctx, `UPDATE blobs SET unreferenced_since = 0 WHERE user = ? AND unreferenced_since <> 0
		AND sha256 IN (SELECT sha256 FROM snapshot_blobs WHERE snapshot = ?)`, user, it.id)
	return err
}
