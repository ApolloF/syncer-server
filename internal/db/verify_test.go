package db

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ApolloF/syncer-server/internal/blobstore"
)

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type testFile struct {
	P string `json:"p"`
	S int    `json:"s"`
	M int64  `json:"m"`
	H string `json:"h"`
}

// testManifest builds a manifest the way protocol will, with the tree
// computed independently of Verify's.
func testManifest(game string, content map[string]string) ([]byte, string, []string) {
	var files []testFile
	var hashes []string
	paths := make([]string, 0, len(content))
	for p := range content {
		paths = append(paths, p)
	}
	for i := 1; i < len(paths); i++ { // insertion sort, bytewise
		for j := i; j > 0 && paths[j] < paths[j-1]; j-- {
			paths[j], paths[j-1] = paths[j-1], paths[j]
		}
	}
	var tree bytes.Buffer
	for _, p := range paths {
		h := sum([]byte(content[p]))
		files = append(files, testFile{P: p, S: len(content[p]), M: 1, H: h})
		hashes = append(hashes, h)
		tree.WriteString(p + "\x00" + h + "\n")
	}
	treeHash := sum(tree.Bytes())
	b, _ := json.Marshal(map[string]any{
		"format": 1, "game": game, "pc": "p1", "kind": "auto", "tree": treeHash, "files": files, "future": "ignored",
	})
	return b, treeHash, hashes
}

type fixture struct {
	dir   string
	store *blobstore.Store
	db    *DB
}

func newFixture(t *testing.T, dir string) fixture {
	t.Helper()
	s, err := blobstore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return fixture{dir: dir, store: s, db: openDB(t, filepath.Join(dir, blobstore.DBFile))}
}

var saveFiles = map[string]string{"Saves/Farm_1/Farm_1": "farm", "Saves/Farm_1/SaveGameInfo": "info", "Saves/extra": "farm"}

// putBlobs stores the content and its blob rows, as an upload does.
func (f fixture) putBlobs(t *testing.T, content map[string]string) {
	t.Helper()
	for _, c := range content {
		h := sum([]byte(c))
		if _, err := f.store.Put("u1", h, int64(len(c)), bytes.NewReader([]byte(c))); err != nil {
			t.Fatal(err)
		}
		mustExec(t, f.db, `INSERT OR IGNORE INTO blobs (user, sha256, size, created) VALUES ('u1', ?, ?, 1)`, h, len(c))
	}
}

// commit writes the manifest, then the rows in one transaction: the order a
// commit uses.
func (f fixture) commit(t *testing.T, id string, content map[string]string) error {
	t.Helper()
	m, tree, hashes := testManifest("stardew", content)
	if err := f.store.WriteManifest("u1", blobstore.GameKey("stardew"), id, m); err != nil {
		t.Fatal(err)
	}
	return f.db.Tx(ctx, func(tx *sql.Tx) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT OR IGNORE INTO games (user, id, key, label) VALUES ('u1', 'stardew', ?, 'Stardew Valley')`, []any{blobstore.GameKey("stardew")}},
			{`INSERT INTO snapshots (id, user, game, pc, kind, saved_at, committed_at, tree, files, bytes, client_ref)
				VALUES (?, 'u1', 'stardew', 'p1', 'auto', 1, 2, ?, ?, 12, ?)`, []any{id, tree, len(content), id}},
			{`INSERT INTO heads (user, game, pc, snapshot, checked) VALUES ('u1', 'stardew', 'p1', ?, 2)
				ON CONFLICT DO UPDATE SET snapshot = excluded.snapshot`, []any{id}},
		}
		for _, h := range hashes {
			stmts = append(stmts, struct {
				q    string
				args []any
			}{`INSERT OR IGNORE INTO snapshot_blobs (snapshot, sha256) VALUES (?, ?)`, []any{id, h}})
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
}

func verify(t *testing.T, f fixture) []string {
	t.Helper()
	probs, err := f.db.Verify(ctx, f.store)
	if err != nil {
		t.Fatal(err)
	}
	fprobs, err := f.store.VerifyFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range probs {
		out = append(out, p.String())
	}
	for _, p := range fprobs {
		out = append(out, p.String())
	}
	return out
}

const sid = "20261128T100000Z-00000001"

func TestVerifyPassesAGoodStore(t *testing.T) {
	t.Parallel()
	f := newFixture(t, t.TempDir())
	f.putBlobs(t, saveFiles)
	if err := f.commit(t, sid, saveFiles); err != nil {
		t.Fatal(err)
	}
	if p := verify(t, f); len(p) != 0 {
		t.Fatalf("problems: %v", p)
	}
}

func TestVerifyFindsBrokenSnapshots(t *testing.T) {
	t.Parallel()
	farm := sum([]byte("farm"))
	for name, breakIt := range map[string]func(t *testing.T, f fixture){
		"manifest gone": func(t *testing.T, f fixture) {
			_ = f.store.RemoveManifest("u1", blobstore.GameKey("stardew"), sid)
		},
		"blob file gone": func(t *testing.T, f fixture) {
			_ = f.store.RemoveBlob("u1", farm)
		},
		"blob row gone": func(t *testing.T, f fixture) {
			mustExec(t, f.db, `DELETE FROM blobs WHERE sha256 = ?`, farm)
		},
		"blob marked corrupt": func(t *testing.T, f fixture) {
			mustExec(t, f.db, `UPDATE blobs SET corrupt = 1 WHERE sha256 = ?`, farm)
		},
		"blob flipped on disk": func(t *testing.T, f fixture) {
			_ = os.WriteFile(filepath.Join(f.dir, "libraries", "u1", "blobs", farm[:2], farm), []byte("farn"), 0o600)
		},
		"tree differs": func(t *testing.T, f fixture) {
			mustExec(t, f.db, `UPDATE snapshots SET tree = 'x'`)
		},
		"snapshot_blobs incomplete": func(t *testing.T, f fixture) {
			mustExec(t, f.db, `DELETE FROM snapshot_blobs WHERE sha256 = ?`, farm)
		},
		"game row gone": func(t *testing.T, f fixture) {
			mustExec(t, f.db, `DELETE FROM games`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, t.TempDir())
			f.putBlobs(t, saveFiles)
			if err := f.commit(t, sid, saveFiles); err != nil {
				t.Fatal(err)
			}
			breakIt(t, f)
			if p := verify(t, f); len(p) == 0 {
				t.Fatal("verify passed")
			}
		})
	}
}
