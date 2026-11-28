package library

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// Info is the library as GET /library shows it.
func (s *Service) Info(ctx context.Context, c Caller) (protocol.Library, error) {
	lib := protocol.Library{PC: c.PC, PCs: []protocol.PCInfo{}, Time: s.now().UTC().Truncate(time.Second)}
	used, limit, err := usage(ctx, s.db, c.User)
	if err != nil {
		return lib, err
	}
	lib.Quota.Used, lib.Quota.Limit = used, limit
	if err := s.db.QueryRowContext(ctx, `SELECT name, keep_days FROM users WHERE id = ?`, c.User).
		Scan(&lib.User, &lib.Retention.KeepDays); err != nil {
		return lib, err
	}
	// The trash holds the blobs that no live restore point (not expired,
	// in a game outside the trash) references.
	if err := s.db.QueryRowContext(ctx, `SELECT coalesce(sum(b.size), 0) FROM blobs b WHERE b.user = ? AND NOT EXISTS (
			SELECT 1 FROM snapshot_blobs sb JOIN snapshots s ON s.id = sb.snapshot
			JOIN games g ON g.user = s.user AND g.id = s.game
			WHERE sb.sha256 = b.sha256 AND s.user = b.user AND s.expired = 0 AND g.trashed = 0)`, c.User).
		Scan(&lib.Quota.Trash); err != nil {
		return lib, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, syncthing_id, seen FROM pcs WHERE user = ? AND removed = 0 ORDER BY name, id`, c.User)
	if err != nil {
		return lib, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p protocol.PCInfo
		var seen int64
		if err := rows.Scan(&p.ID, &p.Name, &p.SyncthingID, &seen); err != nil {
			return lib, err
		}
		p.LastSeen = unix(seen)
		lib.PCs = append(lib.PCs, p)
	}
	return lib, rows.Err()
}

// Games lists the library's games, the trashed ones included, with every
// PC's head. Heads of removed PCs are left out: such a PC may be a stolen
// one, and its saves must not be offered as newer.
func (s *Service) Games(ctx context.Context, c Caller) ([]protocol.Game, error) {
	games := []protocol.Game{}
	index := map[string]int{}
	rows, err := s.db.QueryContext(ctx, `SELECT id, label, trashed FROM games WHERE user = ? ORDER BY id`, c.User)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var g protocol.Game
		var trashed int64
		if err := rows.Scan(&g.ID, &g.Label, &trashed); err != nil {
			_ = rows.Close()
			return nil, err
		}
		g.Trashed, g.Heads = trashed != 0, []protocol.Head{}
		index[g.ID] = len(games)
		games = append(games, g)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	rows, err = s.db.QueryContext(ctx, `SELECT x.game, coalesce(sum(b.size), 0) FROM (
			SELECT DISTINCT s.game, sb.sha256 FROM snapshots s JOIN snapshot_blobs sb ON sb.snapshot = s.id
			WHERE s.user = ? AND s.expired = 0) x
		JOIN blobs b ON b.user = ? AND b.sha256 = x.sha256 GROUP BY x.game`, c.User, c.User)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if i, ok := index[id]; ok {
			games[i].Bytes = n
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	rows, err = s.db.QueryContext(ctx, `SELECT h.game, h.pc, p.name, p.syncthing_id, h.snapshot, s.tree, s.saved_at,
			s.committed_at, h.checked, s.files, s.bytes
		FROM heads h JOIN pcs p ON p.id = h.pc AND p.removed = 0 JOIN snapshots s ON s.id = h.snapshot
		WHERE h.user = ? ORDER BY h.game, p.name, h.pc`, c.User)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var game string
		var h protocol.Head
		var saved, committed, checked int64
		if err := rows.Scan(&game, &h.PC, &h.PCName, &h.SyncthingID, &h.Snapshot, &h.Tree, &saved, &committed,
			&checked, &h.Files, &h.Bytes); err != nil {
			return nil, err
		}
		h.SavedAt, h.CommittedAt, h.CheckedAt = unix(saved), unix(committed), unix(checked)
		if i, ok := index[game]; ok {
			games[i].Heads = append(games[i].Heads, h)
		}
	}
	return games, rows.Err()
}

// Checkin compares the PC's trees with its heads. It returns the games
// whose head has another tree, is missing, or that are in the trash (so
// the PC commits, which takes them out); the others count as checked now.
func (s *Service) Checkin(ctx context.Context, c Caller, games []protocol.GameTree) ([]string, error) {
	if len(games) > MaxCheckinGames {
		return nil, invalid("at most %d games per checkin", MaxCheckinGames)
	}
	for _, g := range games {
		if err := checkGameID(g.ID); err != nil {
			return nil, err
		}
		if !protocol.ValidHash(g.Tree) {
			return nil, invalid("the tree of %q is not a SHA-256 in lowercase hex", g.ID)
		}
	}
	stale := []string{}
	now := s.now().Unix()
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		seen := map[string]bool{}
		for _, g := range games {
			if seen[g.ID] {
				continue
			}
			seen[g.ID] = true
			var tree string
			var trashed int64
			err := tx.QueryRowContext(ctx, `SELECT s.tree, g.trashed FROM heads h
				JOIN snapshots s ON s.id = h.snapshot JOIN games g ON g.user = h.user AND g.id = h.game
				WHERE h.user = ? AND h.game = ? AND h.pc = ?`, c.User, g.ID, c.PC).Scan(&tree, &trashed)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err != nil || tree != g.Tree || trashed != 0 {
				stale = append(stale, g.ID)
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE heads SET checked = ? WHERE user = ? AND game = ? AND pc = ?`,
				now, c.User, g.ID, c.PC); err != nil {
				return err
			}
		}
		return nil
	})
	return stale, err
}

// gameExists answers not_found for a game outside the library.
func gameExists(ctx context.Context, q querier, user, gameID string) (label string, trashed int64, err error) {
	if protocol.ValidGameID(gameID) != nil {
		return "", 0, notFound("game")
	}
	err = q.QueryRowContext(ctx, `SELECT label, trashed FROM games WHERE user = ? AND id = ?`, user, gameID).Scan(&label, &trashed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, notFound("game")
	}
	return label, trashed, err
}

// DefaultSnapshotPage is the page size when the request gives none.
const DefaultSnapshotPage = 50

// Snapshots lists a game's restore points of every PC, newest first and
// without the expired ones, limit at a time, starting after before.
func (s *Service) Snapshots(ctx context.Context, c Caller, gameID, before string, limit int) (protocol.SnapshotPage, error) {
	page := protocol.SnapshotPage{}
	if limit < 1 || limit > protocol.MaxSnapshotPage {
		return page, invalid("limit is 1 to %d", protocol.MaxSnapshotPage)
	}
	if before != "" && !blobstore.ValidSnapshotID(before) {
		return page, invalid("before is not a restore point id")
	}
	if _, _, err := gameExists(ctx, s.db, c.User, gameID); err != nil {
		return page, err
	}
	rows, err := s.db.QueryContext(ctx, snapshotSelect+` WHERE s.user = ? AND s.game = ? AND s.expired = 0 AND (? = '' OR s.id < ?)
		ORDER BY s.id DESC LIMIT ?`, c.User, gameID, before, before, limit+1)
	if err != nil {
		return page, err
	}
	list, err := scanSnapshots(rows)
	if err != nil {
		return page, err
	}
	if len(list) > limit {
		list = list[:limit]
		page.Next = list[limit-1].ID
	}
	page.Snapshots = list
	return page, nil
}

// Manifest returns a restore point's stored manifest.
func (s *Service) Manifest(ctx context.Context, c Caller, id string) ([]byte, error) {
	if !blobstore.ValidSnapshotID(id) {
		return nil, notFound("restore point")
	}
	var game string
	err := s.db.QueryRowContext(ctx, `SELECT game FROM snapshots WHERE user = ? AND id = ? AND expired = 0`, c.User, id).Scan(&game)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("restore point")
	}
	if err != nil {
		return nil, err
	}
	return s.store.ReadManifest(c.User, blobstore.GameKey(game), id)
}

// SetLabel sets a game's label.
func (s *Service) SetLabel(ctx context.Context, c Caller, gameID, label string) error {
	if err := checkText("label", label, maxLabelBytes); err != nil {
		return err
	}
	if protocol.ValidGameID(gameID) != nil {
		return notFound("game")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE games SET label = ? WHERE user = ? AND id = ?`, label, c.User, gameID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = notFound("game")
		}
		return err
	}
	return nil
}

// Pin pins a restore point, so retention keeps it for a year. Unpinning is
// web-only.
func (s *Service) Pin(ctx context.Context, c Caller, id string) error {
	if !blobstore.ValidSnapshotID(id) {
		return notFound("restore point")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE snapshots SET pinned = 1,
		pin_reason = CASE WHEN pinned = 1 THEN pin_reason ELSE 'pc' END
		WHERE user = ? AND id = ? AND expired = 0`, c.User, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = notFound("restore point")
		}
		return err
	}
	return nil
}

// Trash asks to move a game to the trash. When another PC (not removed)
// has a head of it checked within HeadFresh, only this PC's head goes (its
// restore points stay) and the game stays, kept by those PCs. Otherwise
// the game goes to the trash, from where the web UI can restore it for 30
// days.
func (s *Service) Trash(ctx context.Context, c Caller, gameID string) (protocol.TrashResult, error) {
	res := protocol.TrashResult{}
	unlock := s.users.lock(c.User)
	defer unlock()
	now := s.now().Unix()
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, _, err := gameExists(ctx, tx, c.User, gameID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT p.name FROM heads h JOIN pcs p ON p.id = h.pc AND p.removed = 0
			WHERE h.user = ? AND h.game = ? AND h.pc <> ? AND h.checked >= ? ORDER BY p.name`,
			c.User, gameID, c.PC, s.now().Add(-HeadFresh).Unix())
		if err != nil {
			return err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				_ = rows.Close()
				return err
			}
			res.KeptBy = append(res.KeptBy, name)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(res.KeptBy) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM heads WHERE user = ? AND game = ? AND pc = ?`, c.User, gameID, c.PC); err != nil {
				return err
			}
			return s.audit(ctx, tx, c, now, "game_kept", gameID+" kept by "+strings.Join(res.KeptBy, ", "))
		}
		res.Trashed = true
		r, err := tx.ExecContext(ctx, `UPDATE games SET trashed = ? WHERE user = ? AND id = ? AND trashed = 0`, now, c.User, gameID)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return err // already in the trash: nothing to record
		}
		return s.audit(ctx, tx, c, now, "game_trashed", gameID)
	})
	if err != nil {
		return protocol.TrashResult{}, err
	}
	return res, nil
}
