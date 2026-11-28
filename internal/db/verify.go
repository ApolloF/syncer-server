package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// Files is what Verify needs from the data folder; *blobstore.Store has it.
type Files interface {
	ReadManifest(user, gameKey, snapshotID string) ([]byte, error)
	HasBlob(user, hash string) (bool, error)
}

// Problem is one thing wrong between the index and the files.
type Problem struct {
	Snapshot string // empty for problems of the database itself
	Detail   string
}

func (p Problem) String() string {
	if p.Snapshot == "" {
		return p.Detail
	}
	return "snapshot " + p.Snapshot + ": " + p.Detail
}

// manifest is the part of protocol.Manifest that Verify reads. It is defined
// here until the protocol package exists; decoders ignore unknown fields.
type manifest struct {
	Format int    `json:"format"`
	Game   string `json:"game"`
	Tree   string `json:"tree"`
	Files  []struct {
		P string `json:"p"`
		H string `json:"h"`
	} `json:"files"`
}

// treeHash is protocol.TreeHash: SHA-256 over the files sorted bytewise by
// path, each as path + NUL + hash + newline.
func (m manifest) treeHash() string {
	files := append(m.Files[:0:0], m.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].P < files[j].P })
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f.P + "\x00" + f.H + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Verify checks that the database is sound and that every snapshot row can
// be restored: its manifest file is there, describes the row's game and
// tree, names exactly the row's blobs, and each of those blobs has a row that
// is not marked corrupt and a file. Files without a row (a commit or an
// upload cut short before the database commit) are not problems; cleanup
// removes them. Verify does not re-hash blob content: Store.VerifyFiles does.
func (d *DB) Verify(ctx context.Context, files Files) ([]Problem, error) {
	var probs []Problem
	rows, err := d.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if s != "ok" {
			probs = append(probs, Problem{Detail: "database: " + s})
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	type snap struct{ id, user, game, key, tree string }
	var snaps []snap
	rows, err = d.QueryContext(ctx, `
		SELECT s.id, s.user, s.game, coalesce(g.key, ''), s.tree
		FROM snapshots s LEFT JOIN games g ON g.user = s.user AND g.id = s.game
		ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s snap
		if err := rows.Scan(&s.id, &s.user, &s.game, &s.key, &s.tree); err != nil {
			_ = rows.Close()
			return nil, err
		}
		snaps = append(snaps, s)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	for _, s := range snaps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		add := func(format string, a ...any) {
			probs = append(probs, Problem{Snapshot: s.id, Detail: fmt.Sprintf(format, a...)})
		}
		if s.key == "" {
			add("game %q has no row", s.game)
			continue
		}
		data, err := files.ReadManifest(s.user, s.key, s.id)
		if err != nil {
			add("manifest: %v", err)
			continue
		}
		var m manifest
		if err := json.Unmarshal(data, &m); err != nil {
			add("manifest is not valid: %v", err)
			continue
		}
		if m.Game != s.game {
			add("manifest is for game %q", m.Game)
		}
		if got := m.treeHash(); got != s.tree || m.Tree != s.tree {
			add("tree is %s in the row, %s in the manifest, %s from its files", s.tree, m.Tree, got)
		}
		want := map[string]bool{}
		for _, f := range m.Files {
			want[f.H] = true
		}
		listed, err := d.snapshotBlobs(ctx, s.id)
		if err != nil {
			return nil, err
		}
		for h := range want {
			if !listed[h] {
				add("blob %s is in the manifest but not in snapshot_blobs", h)
			}
		}
		for h := range listed {
			if !want[h] {
				add("blob %s is in snapshot_blobs but not in the manifest", h)
			}
		}
		for h := range want {
			p, err := d.blobProblem(ctx, files, s.user, h)
			if err != nil {
				return nil, err
			}
			if p != "" {
				add("blob %s %s", h, p)
			}
		}
	}
	sort.SliceStable(probs, func(i, j int) bool { return probs[i].String() < probs[j].String() })
	return probs, nil
}

func (d *DB) snapshotBlobs(ctx context.Context, id string) (map[string]bool, error) {
	rows, err := d.QueryContext(ctx, `SELECT sha256 FROM snapshot_blobs WHERE snapshot = ?`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = true
	}
	return out, rows.Err()
}

func (d *DB) blobProblem(ctx context.Context, files Files, user, hash string) (string, error) {
	var corrupt int
	err := d.QueryRowContext(ctx, `SELECT corrupt FROM blobs WHERE user = ? AND sha256 = ?`, user, hash).Scan(&corrupt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "has no row", nil
	case err != nil:
		return "", err
	case corrupt != 0:
		return "is marked corrupt", nil
	}
	ok, err := files.HasBlob(user, hash)
	if err != nil {
		return "file: " + err.Error(), nil
	}
	if !ok {
		return "file is missing", nil
	}
	return "", nil
}
