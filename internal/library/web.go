package library

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// This file holds what the web pages read and the web-only actions (unpin,
// moving a whole game to the trash and back). A web caller is the signed-in
// user: Caller.PC is empty.

// GameSummary is a game as the web pages list it.
type GameSummary struct {
	protocol.Game
	// Key is the game's key (blobstore.GameKey): the pages address a game
	// by it, since a game id may hold characters a URL path cannot.
	Key       string
	Points    int       // restore points, expired ones left out
	Damaged   int       // files of those points whose content is marked corrupt
	TrashedAt time.Time // zero when not in the trash
}

// Title is what a page calls the game: its label, else its id.
func (g GameSummary) Title() string {
	if g.Label != "" {
		return g.Label
	}
	return g.ID
}

// GameList is every game of the library, the trashed ones included, sorted
// by title.
func (s *Service) GameList(ctx context.Context, c Caller) ([]GameSummary, error) {
	games, err := s.Games(ctx, c)
	if err != nil {
		return nil, err
	}
	stats, err := s.gameStats(ctx, c.User, "")
	if err != nil {
		return nil, err
	}
	out := make([]GameSummary, 0, len(games))
	for _, g := range games {
		st := stats[g.ID]
		st.Game = g
		newestFirst(st.Heads)
		out = append(out, st)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := strings.ToLower(out[i].Title()), strings.ToLower(out[j].Title())
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// GameByKey is one game of the library by its key; another library's key,
// or an unknown one, is not_found.
func (s *Service) GameByKey(ctx context.Context, c Caller, key string) (GameSummary, error) {
	if !gameKeyRe(key) {
		return GameSummary{}, notFound("game")
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM games WHERE user = ? AND key = ?`, c.User, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return GameSummary{}, notFound("game")
	}
	if err != nil {
		return GameSummary{}, err
	}
	games, err := s.Games(ctx, c)
	if err != nil {
		return GameSummary{}, err
	}
	stats, err := s.gameStats(ctx, c.User, id)
	if err != nil {
		return GameSummary{}, err
	}
	for _, g := range games {
		if g.ID == id {
			st := stats[id]
			st.Game = g
			newestFirst(st.Heads)
			return st, nil
		}
	}
	return GameSummary{}, notFound("game")
}

// newestFirst sorts heads by their last backup, the newest first.
func newestFirst(heads []protocol.Head) {
	sort.SliceStable(heads, func(i, j int) bool { return heads[i].CommittedAt.After(heads[j].CommittedAt) })
}

func gameKeyRe(key string) bool {
	if len(key) != 32 {
		return false
	}
	for _, r := range key {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// gameStats returns key, trash time, restore points and damaged files per
// game of user; only gameID when it is set.
func (s *Service) gameStats(ctx context.Context, user, gameID string) (map[string]GameSummary, error) {
	out := map[string]GameSummary{}
	rows, err := s.db.QueryContext(ctx, `SELECT g.id, g.key, g.trashed,
			(SELECT count(*) FROM snapshots s WHERE s.user = g.user AND s.game = g.id AND s.expired = 0),
			(SELECT count(DISTINCT sb.sha256) FROM snapshots s JOIN snapshot_blobs sb ON sb.snapshot = s.id
				JOIN blobs b ON b.user = s.user AND b.sha256 = sb.sha256
				WHERE s.user = g.user AND s.game = g.id AND s.expired = 0 AND b.corrupt <> 0)
		FROM games g WHERE g.user = ? AND (? = '' OR g.id = ?)`, user, gameID, gameID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var g GameSummary
		var trashed int64
		if err := rows.Scan(&id, &g.Key, &trashed, &g.Points, &g.Damaged); err != nil {
			return nil, err
		}
		g.TrashedAt = unix(trashed)
		out[id] = g
	}
	return out, rows.Err()
}

// Unpin lets retention thin a pinned restore point again. It is web-only:
// a PC can pin but not unpin.
func (s *Service) Unpin(ctx context.Context, c Caller, id string) error {
	if !blobstore.ValidSnapshotID(id) {
		return notFound("restore point")
	}
	now := s.now().Unix()
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE snapshots SET pinned = 0, pin_reason = ''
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
		return s.audit(ctx, tx, c, now, "unpinned", id)
	})
}

// PinFromWeb pins a restore point for the signed-in user.
func (s *Service) PinFromWeb(ctx context.Context, c Caller, id string) error {
	if !blobstore.ValidSnapshotID(id) {
		return notFound("restore point")
	}
	now := s.now().Unix()
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE snapshots SET pinned = 1, pin_reason = 'web'
			WHERE user = ? AND id = ? AND expired = 0 AND pinned = 0`, c.User, id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			// Already pinned, or not in the library.
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM snapshots WHERE user = ? AND id = ? AND expired = 0`, c.User, id).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return notFound("restore point")
			}
			return err
		}
		return s.audit(ctx, tx, c, now, "pinned", id)
	})
}

// TrashGame moves a whole game to the trash, whichever PC backs it up: the
// user asked in the web UI. A PC that still backs it up takes it out again
// with its next commit, as the API says.
func (s *Service) TrashGame(ctx context.Context, c Caller, gameID string) error {
	unlock := s.users.lock(c.User)
	defer unlock()
	now := s.now().Unix()
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, _, err := gameExists(ctx, tx, c.User, gameID); err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `UPDATE games SET trashed = ? WHERE user = ? AND id = ? AND trashed = 0`, now, c.User, gameID)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return s.audit(ctx, tx, c, now, "game_trashed", gameID)
	})
}

// RestoreGame takes a game out of the trash.
func (s *Service) RestoreGame(ctx context.Context, c Caller, gameID string) error {
	unlock := s.users.lock(c.User)
	defer unlock()
	now := s.now().Unix()
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, _, err := gameExists(ctx, tx, c.User, gameID); err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `UPDATE games SET trashed = 0 WHERE user = ? AND id = ? AND trashed <> 0`, c.User, gameID)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return s.audit(ctx, tx, c, now, "game_restored", gameID)
	})
}

// Usage is a library's used bytes and quota, as the API counts them.
func (s *Service) Usage(ctx context.Context, user string) (used, limit int64, err error) {
	return usage(ctx, s.db, user)
}

// PCSummary is a paired PC as the PCs page lists it.
type PCSummary struct {
	ID          string
	Name        string
	SyncthingID string
	AppVersion  string
	Paired      time.Time
	LastSeen    time.Time
	LastBackup  time.Time // its newest restore point, zero when none
}

// PCList is the library's PCs that are not removed, by name.
func (s *Service) PCList(ctx context.Context, c Caller) ([]PCSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.id, p.name, p.syncthing_id, p.app_version, p.created, p.seen,
			coalesce((SELECT max(s.committed_at) FROM snapshots s WHERE s.user = p.user AND s.pc = p.id AND s.copied = 0), 0)
		FROM pcs p WHERE p.user = ? AND p.removed = 0 ORDER BY p.name, p.id`, c.User)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []PCSummary{}
	for rows.Next() {
		var p PCSummary
		var created, seen, last int64
		if err := rows.Scan(&p.ID, &p.Name, &p.SyncthingID, &p.AppVersion, &created, &seen, &last); err != nil {
			return nil, err
		}
		p.Paired, p.LastSeen, p.LastBackup = unix(created), unix(seen), unix(last)
		out = append(out, p)
	}
	return out, rows.Err()
}

// Facts are the server-wide numbers of the Status page.
type Facts struct {
	FreeBytes   int64
	FreeKnown   bool
	CorruptBlob int
	LastCommit  time.Time
}

// Facts reads the Status page's server-wide numbers.
func (s *Service) Facts(ctx context.Context) (Facts, error) {
	var f Facts
	free, ok, err := s.free()
	if err != nil {
		return f, err
	}
	f.FreeBytes, f.FreeKnown = free, ok
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE corrupt <> 0`).Scan(&f.CorruptBlob); err != nil {
		return f, err
	}
	last, err := metaInt(ctx, s.db, "last_commit")
	if err != nil {
		return f, err
	}
	f.LastCommit = unix(last)
	return f, nil
}

// AuditEntry is one row of the audit log.
type AuditEntry struct {
	At     time.Time
	User   string // the user's name when known, else the id or name recorded
	PC     string // the PC's name when known
	Addr   string
	Event  string
	Detail string
}

// Audit is the newest limit audit rows: of user's library, or of the whole
// server when user is empty.
func (s *Service) Audit(ctx context.Context, user string, limit int) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.at, coalesce(u.name, a.user), coalesce(p.name, a.pc), a.addr, a.event, a.detail
		FROM audit a LEFT JOIN users u ON u.id = a.user LEFT JOIN pcs p ON p.id = a.pc
		WHERE ? = '' OR a.user = ? ORDER BY a.at DESC, a.rowid DESC LIMIT ?`, user, user, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&at, &e.User, &e.PC, &e.Addr, &e.Event, &e.Detail); err != nil {
			return nil, err
		}
		e.At = unix(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Point is one restore point of the library, expired ones left out.
func (s *Service) Point(ctx context.Context, c Caller, id string) (protocol.Snapshot, error) {
	if !blobstore.ValidSnapshotID(id) {
		return protocol.Snapshot{}, notFound("restore point")
	}
	rows, err := s.db.QueryContext(ctx, snapshotSelect+` WHERE s.user = ? AND s.id = ? AND s.expired = 0`, c.User, id)
	if err != nil {
		return protocol.Snapshot{}, err
	}
	list, err := scanSnapshots(rows)
	if err != nil {
		return protocol.Snapshot{}, err
	}
	if len(list) == 0 {
		return protocol.Snapshot{}, notFound("restore point")
	}
	return list[0], nil
}

// Retention limits a user may set on the Settings page: at least the 7
// days of daily points, at most ten years.
const (
	MinKeepDays = 7
	MaxKeepDays = 3650
)

// SetKeepDays sets how long the library keeps weekly restore points; the
// next retention run thins to it.
func (s *Service) SetKeepDays(ctx context.Context, c Caller, days int) error {
	if days < MinKeepDays || days > MaxKeepDays {
		return invalid("keep restore points for %d to %d days", MinKeepDays, MaxKeepDays)
	}
	now := s.now().Unix()
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET keep_days = ? WHERE id = ?`, days, c.User); err != nil {
			return err
		}
		return s.audit(ctx, tx, c, now, "retention_set", strconv.Itoa(days))
	})
}

// ExpiredPoint is a restore point retention expired, listed on the Trash
// page until it is removed for good.
type ExpiredPoint struct {
	protocol.Snapshot
	GameKey   string
	GameTitle string
	ExpiredAt time.Time
}

// ExpiredPoints lists the library's expired restore points, the newest
// first, at most limit.
func (s *Service) ExpiredPoints(ctx context.Context, c Caller, limit int) ([]ExpiredPoint, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, s.game, coalesce(p.name, ''), s.kind, s.committed_at, s.files, s.bytes,
			s.expired, g.key, g.label
		FROM snapshots s JOIN games g ON g.user = s.user AND g.id = s.game LEFT JOIN pcs p ON p.id = s.pc
		WHERE s.user = ? AND s.expired <> 0 ORDER BY s.id DESC LIMIT ?`, c.User, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []ExpiredPoint{}
	for rows.Next() {
		var p ExpiredPoint
		var committed, expired int64
		var label string
		if err := rows.Scan(&p.ID, &p.Game, &p.PCName, &p.Kind, &committed, &p.Files, &p.Bytes, &expired, &p.GameKey, &label); err != nil {
			return nil, err
		}
		p.CommittedAt, p.ExpiredAt = unix(committed), unix(expired)
		p.GameTitle = label
		if label == "" {
			p.GameTitle = p.Game
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteGame deletes a game in the trash for good, with all its restore
// points. A game outside the trash is not_found: it has to go to the trash
// first.
func (s *Service) DeleteGame(ctx context.Context, c Caller, gameID string) error {
	return s.deleteForGood(ctx, c, `g.id = ?1 AND g.trashed <> 0`, `g.id = ?1`, gameID)
}

// DeleteExpired deletes one expired restore point for good.
func (s *Service) DeleteExpired(ctx context.Context, c Caller, id string) error {
	if !blobstore.ValidSnapshotID(id) {
		return notFound("expired restore point")
	}
	return s.deleteForGood(ctx, c, `s.id = ?1 AND s.expired <> 0`, `0`, id)
}

// EmptyTrash deletes every game in the trash and every expired restore
// point for good.
func (s *Service) EmptyTrash(ctx context.Context, c Caller) error {
	err := s.deleteForGood(ctx, c, `(g.trashed <> 0 OR s.expired <> 0)`, `1`, "")
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.Code == protocol.CodeNotFound {
		return nil // nothing in the trash
	}
	return err
}

// deleteForGood removes the restore points that match points (over
// snapshots s joined with games g) and the trashed games that match games
// (over games g), both with arg as ?1, the way retention's purge does: rows first, under the
// library lock, then the manifest files. Blobs nothing references any
// more are marked unused, and retention deletes them a day later; a crash
// before the files go leaves manifests without a row, which it sweeps.
func (s *Service) deleteForGood(ctx context.Context, c Caller, points, games, arg string) error {
	unlock := s.users.lock(c.User)
	defer unlock()
	now := s.now()
	type removal struct{ id, game string }
	var gone []removal
	var trashed []string
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT s.id, s.game FROM snapshots s JOIN games g ON g.user = s.user AND g.id = s.game
			WHERE s.user = ?2 AND `+points, arg, c.User)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r removal
			if err := rows.Scan(&r.id, &r.game); err != nil {
				_ = rows.Close()
				return err
			}
			gone = append(gone, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT g.id FROM games g WHERE g.user = ?2 AND g.trashed <> 0 AND `+games, arg, c.User)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			trashed = append(trashed, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(gone) == 0 && len(trashed) == 0 {
			return notFound("restore point")
		}
		for _, r := range gone {
			for _, q := range []string{`DELETE FROM heads WHERE snapshot = ?`, `DELETE FROM snapshot_blobs WHERE snapshot = ?`, `DELETE FROM snapshots WHERE id = ?`} {
				if _, err := tx.ExecContext(ctx, q, r.id); err != nil {
					return err
				}
			}
		}
		for _, g := range trashed {
			for _, q := range []string{`DELETE FROM heads WHERE user = ? AND game = ?`, `DELETE FROM games WHERE user = ? AND id = ?`} {
				if _, err := tx.ExecContext(ctx, q, c.User, g); err != nil {
					return err
				}
			}
			if err := s.audit(ctx, tx, c, now.Unix(), "game_deleted", g); err != nil {
				return err
			}
		}
		if len(trashed) == 0 {
			if err := s.audit(ctx, tx, c, now.Unix(), "points_deleted", strconv.Itoa(len(gone))); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE blobs SET unreferenced_since = ? WHERE user = ? AND unreferenced_since = 0
			AND NOT EXISTS (SELECT 1 FROM snapshot_blobs sb JOIN snapshots s ON s.id = sb.snapshot
				WHERE sb.sha256 = blobs.sha256 AND s.user = blobs.user)`, now.Unix(), c.User)
		return err
	})
	if err != nil {
		return err
	}
	for _, r := range gone {
		if err := s.store.RemoveManifest(c.User, blobstore.GameKey(r.game), r.id); err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.log.Error("removing a deleted restore point's manifest", "snapshot", r.id, "err", err)
		}
	}
	return nil
}
