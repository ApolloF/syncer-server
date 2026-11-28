package library

import (
	"context"
	"database/sql"
	"errors"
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

type copyItem struct {
	id        string
	m         *protocol.Manifest
	data      []byte
	pinned    bool
	pinReason string
}

// Copy adds every restore point of game from (expired ones left out) to
// game to, by reference: the blobs are shared, each copy keeps its PC,
// kind, times and pin and is marked copied, and none becomes a head. A to
// that does not exist is created with from's label; one in the trash
// leaves it. Points copied by an earlier call are skipped.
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
	items, err := s.copyItems(ctx, c, from, to)
	if err != nil {
		return res, err
	}
	var total int64
	for _, it := range items {
		total += int64(len(it.data))
	}
	release, err := s.reserve(ctx, c.User, total, false)
	if err != nil {
		return res, err
	}
	defer release()

	toKey := blobstore.GameKey(to)
	var written []string
	removeWritten := func() {
		for _, id := range written {
			if err := s.store.RemoveManifest(c.User, toKey, id); err != nil {
				s.log.Error("removing the manifest of a failed copy", "snapshot", id, "err", err)
			}
		}
	}
	for i := range items {
		id, err := s.writeNewManifest(c.User, toKey, items[i])
		if err != nil {
			removeWritten()
			return res, err
		}
		items[i].id = id
		written = append(written, id)
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := upsertGame(ctx, tx, c.User, to, label); err != nil {
			return err
		}
		for _, it := range items {
			if err := insertSnapshot(ctx, tx, c.User, it.id, it.m, len(it.data), it.pinned, it.pinReason); err != nil {
				return err
			}
			need, err := blobSizes(it.m.Files)
			if err != nil {
				return err
			}
			if err := linkBlobs(ctx, tx, c.User, it.id, need); err != nil {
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

// copyItems reads the manifests to copy, rewritten for game to.
func (s *Service) copyItems(ctx context.Context, c Caller, from, to string) ([]copyItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, s.pinned, s.pin_reason FROM snapshots s
		WHERE s.user = ? AND s.game = ? AND s.expired = 0 AND NOT EXISTS (
			SELECT 1 FROM snapshots t WHERE t.pc = s.pc AND t.client_ref = 'copy.' || ? || '.' || s.id)
		ORDER BY s.id`, c.User, from, blobstore.GameKey(to))
	if err != nil {
		return nil, err
	}
	var items []copyItem
	for rows.Next() {
		var it copyItem
		var pinned int
		if err := rows.Scan(&it.id, &pinned, &it.pinReason); err != nil {
			_ = rows.Close()
			return nil, err
		}
		it.pinned = pinned != 0
		items = append(items, it)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	fromKey, toKey := blobstore.GameKey(from), blobstore.GameKey(to)
	for i, it := range items {
		data, err := s.store.ReadManifest(c.User, fromKey, it.id)
		if err != nil {
			return nil, err
		}
		m, err := protocol.UnmarshalManifest(data)
		if err != nil {
			return nil, err
		}
		m.Game, m.ClientRef = to, copyRef(toKey, it.id)
		if items[i].data, err = protocol.MarshalManifest(m); err != nil {
			return nil, err
		}
		items[i].m = m
	}
	return items, nil
}

// writeNewManifest writes a copy's manifest under a new snapshot id with
// the original commit time, so lists keep their order.
func (s *Service) writeNewManifest(user, toKey string, it copyItem) (string, error) {
	for {
		id := blobstore.NewSnapshotID(it.m.CommittedAt)
		err := s.store.WriteManifest(user, toKey, id, it.data)
		if !errors.Is(err, blobstore.ErrExists) {
			return id, err
		}
	}
}
