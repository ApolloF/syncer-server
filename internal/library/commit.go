package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// clientRefRe is what a client may send as clientRef. Copies use refs with
// a dot (copyRef), so a client cannot take one.
var clientRefRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// PinShrink is the pin reason of a head the shrink guard kept.
const PinShrink = "shrink"

// Commit stores m as a restore point of game gameID from the caller's PC.
//
// It stores nothing and answers missing_blobs with every absent hash when a
// file's content is not in the library. An auto commit whose tree equals
// this PC's head stores nothing either and returns that head with
// Unchanged set. A retry with the clientRef of an earlier commit returns
// that commit's snapshot. created reports whether a new snapshot was
// stored. The manifest file is written before the rows, so a crash in
// between leaves only a file without a row, which cleanup removes.
func (s *Service) Commit(ctx context.Context, c Caller, gameID string, m *protocol.Manifest) (snap protocol.Snapshot, created bool, err error) {
	if err := checkGameID(gameID); err != nil {
		return snap, false, err
	}
	if err := m.Validate(); err != nil {
		return snap, false, invalid("%v", err)
	}
	if m.Game != gameID {
		return snap, false, invalid("the manifest is for game %q, not %q", m.Game, gameID)
	}
	if !clientRefRe.MatchString(m.ClientRef) {
		return snap, false, invalid("clientRef must be 1 to 128 letters, digits, - or _")
	}
	if err := checkText("label", m.Label, maxLabelBytes); err != nil {
		return snap, false, err
	}
	if err := checkText("note", m.Note, maxNoteBytes); err != nil {
		return snap, false, err
	}
	need, err := blobSizes(m.Files)
	if err != nil {
		return snap, false, err
	}

	unlock := s.users.lock(c.User)
	defer unlock()

	if snap, ok, err := s.byClientRef(ctx, c, m.ClientRef); err != nil || ok {
		return snap, ok, err
	}
	if err := s.checkBlobs(ctx, s.db, c.User, need, true); err != nil {
		return snap, false, err
	}
	now := s.now().UTC().Truncate(time.Second)
	if m.Kind == protocol.KindAuto {
		headID, headTree, err := s.headOf(ctx, s.db, c, gameID)
		if err != nil {
			return snap, false, err
		}
		if headID != "" && headTree == m.Tree {
			return s.unchanged(ctx, c, gameID, headID, now)
		}
	}

	stored := *m
	stored.PC = c.PC
	stored.CommittedAt = now
	stored.SavedAt = savedAt(m, now)
	data, err := protocol.MarshalManifest(&stored)
	if err != nil {
		return snap, false, err
	}
	release, err := s.reserve(ctx, c.User, int64(len(data)), m.Kind == protocol.KindProtect)
	if err != nil {
		return snap, false, err
	}
	defer release()

	id := blobstore.NewSnapshotID(now)
	key := blobstore.GameKey(gameID)
	if err := s.store.WriteManifest(c.User, key, id, data); err != nil {
		return snap, false, err
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		// Again inside the transaction: cleanup may have dropped a blob
		// since the check above, and it deletes rows before files.
		if err := s.checkBlobs(ctx, tx, c.User, need, false); err != nil {
			return err
		}
		if err := upsertGame(ctx, tx, c.User, gameID, m.Label); err != nil {
			return err
		}
		if err := insertSnapshot(ctx, tx, c.User, id, &stored, len(data), false, ""); err != nil {
			return err
		}
		if err := linkBlobs(ctx, tx, c.User, id, need); err != nil {
			return err
		}
		if m.Kind == protocol.KindAuto {
			if err := s.moveHead(ctx, tx, c, gameID, id, &stored, now); err != nil {
				return err
			}
		}
		return setMeta(ctx, tx, "last_commit", now.Unix())
	})
	if err != nil {
		if rerr := s.store.RemoveManifest(c.User, key, id); rerr != nil {
			s.log.Error("removing the manifest of a failed commit", "snapshot", id, "err", rerr)
		}
		return snap, false, err
	}
	snap, err = s.snapshot(ctx, s.db, c.User, id)
	return snap, err == nil, err
}

// savedAt is the manifest's savedAt, or its newest file's mtime when it
// has none, capped at the server's time: a PC with a clock in the future
// cannot make its save look newer than every other.
func savedAt(m *protocol.Manifest, now time.Time) time.Time {
	t := m.SavedAt
	if t.IsZero() {
		var newest int64
		for _, f := range m.Files {
			newest = max(newest, f.MTime)
		}
		t = time.UnixMilli(newest)
	}
	if t.After(now) {
		t = now
	}
	return t.UTC()
}

// blobSizes maps each hash of files to its size; one hash with two sizes
// is invalid.
func blobSizes(files []protocol.File) (map[string]int64, error) {
	need := make(map[string]int64, len(files))
	for _, f := range files {
		if size, ok := need[f.Hash]; ok && size != f.Size {
			return nil, invalid("%s has the sizes %d and %d", f.Hash, size, f.Size)
		}
		need[f.Hash] = f.Size
	}
	return need, nil
}

// checkBlobs answers missing_blobs with every hash of need the library
// lacks, sorted, and invalid when a stored blob has another size than the
// manifest says. With stat set the blob files are looked at too.
func (s *Service) checkBlobs(ctx context.Context, q querier, user string, need map[string]int64, stat bool) error {
	var missing []string
	for h, want := range need {
		size, ok, err := present(ctx, q, user, h)
		if err != nil {
			return err
		}
		if ok && stat {
			if ok, err = s.store.HasBlob(user, h); err != nil {
				return err
			}
		}
		if !ok {
			missing = append(missing, h)
			continue
		}
		if size != want {
			return invalid("the manifest gives %s %d bytes, the stored file has %d", h, want, size)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	e := protocol.NewError(protocol.CodeMissingBlobs, fmt.Sprintf("%d files are not on the server yet: upload them, then commit again", len(missing)))
	e.Missing = missing
	return e
}

// byClientRef returns the snapshot this PC committed with ref, if any.
func (s *Service) byClientRef(ctx context.Context, c Caller, ref string) (protocol.Snapshot, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM snapshots WHERE user = ? AND pc = ? AND client_ref = ?`, c.User, c.PC, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.Snapshot{}, false, nil
	}
	if err != nil {
		return protocol.Snapshot{}, false, err
	}
	snap, err := s.snapshot(ctx, s.db, c.User, id)
	return snap, err == nil, err
}

// headOf is this PC's head of the game: its snapshot id and tree, or ""
// when it has none.
func (s *Service) headOf(ctx context.Context, q querier, c Caller, gameID string) (id, tree string, err error) {
	err = q.QueryRowContext(ctx, `SELECT h.snapshot, s.tree FROM heads h JOIN snapshots s ON s.id = h.snapshot
		WHERE h.user = ? AND h.game = ? AND h.pc = ?`, c.User, gameID, c.PC).Scan(&id, &tree)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, tree, err
}

// unchanged answers an auto commit that matches the head: the head counts
// as checked now, and the game leaves the trash, as with any commit.
func (s *Service) unchanged(ctx context.Context, c Caller, gameID, headID string, now time.Time) (protocol.Snapshot, bool, error) {
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE heads SET checked = ? WHERE user = ? AND game = ? AND pc = ?`,
			now.Unix(), c.User, gameID, c.PC); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE games SET trashed = 0 WHERE user = ? AND id = ?`, c.User, gameID)
		return err
	})
	if err != nil {
		return protocol.Snapshot{}, false, err
	}
	snap, err := s.snapshot(ctx, s.db, c.User, headID)
	snap.Unchanged = true
	return snap, false, err
}

// upsertGame creates the game, or takes it out of the trash. A label is
// set only on a game that has none: the web UI and PATCH own it after that.
func upsertGame(ctx context.Context, tx querier, user, gameID, label string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO games (user, id, key, label) VALUES (?, ?, ?, ?)
		ON CONFLICT (user, id) DO UPDATE SET trashed = 0, label = CASE WHEN games.label = '' THEN excluded.label ELSE games.label END`,
		user, gameID, blobstore.GameKey(gameID), label)
	return err
}

func insertSnapshot(ctx context.Context, tx querier, user, id string, m *protocol.Manifest, manifestBytes int, pinned bool, pinReason string) error {
	var total int64
	for _, f := range m.Files {
		total += f.Size
	}
	copied := 0
	if isCopyRef(m.ClientRef) {
		copied = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO snapshots
		(id, user, game, pc, kind, note, saved_at, committed_at, tree, files, bytes, client_ref, pinned, pin_reason, copied, manifest_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, user, m.Game, m.PC, m.Kind, m.Note, m.SavedAt.Unix(), m.CommittedAt.Unix(), m.Tree, len(m.Files), total,
		m.ClientRef, boolInt(pinned), pinReason, copied, manifestBytes)
	return err
}

// linkBlobs records the snapshot's blobs; a blob waiting for deletion is
// referenced again.
func linkBlobs(ctx context.Context, tx querier, user, id string, need map[string]int64) error {
	for h := range need {
		if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_blobs (snapshot, sha256) VALUES (?, ?)`, id, h); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE blobs SET unreferenced_since = 0 WHERE user = ? AND sha256 = ?`, user, h); err != nil {
			return err
		}
	}
	return nil
}

// moveHead makes snapshot id this PC's head of the game. When the commit
// lost paths of the previous head, more paths went than came, and at least
// half of the previous head's paths went, the previous head is pinned
// (the folder backup's shrink rule).
func (s *Service) moveHead(ctx context.Context, tx querier, c Caller, gameID, id string, m *protocol.Manifest, now time.Time) error {
	prevID, _, err := s.headOf(ctx, tx, c, gameID)
	if err != nil {
		return err
	}
	if prevID != "" {
		// A previous head whose manifest cannot be read is kept, rather
		// than blocking every later backup of the game; verify reports it.
		shrink := true
		data, err := s.store.ReadManifest(c.User, blobstore.GameKey(gameID), prevID)
		if err == nil {
			var prev *protocol.Manifest
			if prev, err = protocol.UnmarshalManifest(data); err == nil {
				shrink = shrinks(prev.Files, m.Files)
			}
		}
		if err != nil {
			s.log.Error("the previous head's manifest is unreadable: pinning it", "snapshot", prevID, "err", err)
		}
		if shrink {
			if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET pinned = 1, pin_reason = ? WHERE id = ? AND pinned = 0`,
				PinShrink, prevID); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO heads (user, game, pc, snapshot, checked) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (user, game, pc) DO UPDATE SET snapshot = excluded.snapshot, checked = excluded.checked`,
		c.User, gameID, c.PC, id, now.Unix())
	return err
}

// shrinks is the shrink rule between a previous head and a new commit.
func shrinks(prev, next []protocol.File) bool {
	in := func(files []protocol.File) map[string]bool {
		m := make(map[string]bool, len(files))
		for _, f := range files {
			m[f.Path] = true
		}
		return m
	}
	before, after := in(prev), in(next)
	went, came := 0, 0
	for p := range before {
		if !after[p] {
			went++
		}
	}
	for p := range after {
		if !before[p] {
			came++
		}
	}
	return went > 0 && went > came && 2*went >= len(before)
}

// snapshot reads one snapshot row of user's library as the API shows it.
func (s *Service) snapshot(ctx context.Context, q querier, user, id string) (protocol.Snapshot, error) {
	rows, err := q.QueryContext(ctx, snapshotSelect+` WHERE s.user = ? AND s.id = ?`, user, id)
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

const snapshotSelect = `SELECT s.id, s.game, s.pc, coalesce(p.name, ''), s.kind, s.note, s.saved_at, s.committed_at,
	s.tree, s.files, s.bytes, s.pinned, s.copied FROM snapshots s LEFT JOIN pcs p ON p.id = s.pc`

func scanSnapshots(rows *sql.Rows) ([]protocol.Snapshot, error) {
	defer func() { _ = rows.Close() }()
	out := []protocol.Snapshot{}
	for rows.Next() {
		var sn protocol.Snapshot
		var saved, committed int64
		var pinned, copied int
		if err := rows.Scan(&sn.ID, &sn.Game, &sn.PC, &sn.PCName, &sn.Kind, &sn.Note, &saved, &committed,
			&sn.Tree, &sn.Files, &sn.Bytes, &pinned, &copied); err != nil {
			return nil, err
		}
		sn.SavedAt, sn.CommittedAt = unix(saved), unix(committed)
		sn.Pinned, sn.Copied = pinned != 0, copied != 0
		out = append(out, sn)
	}
	return out, rows.Err()
}
