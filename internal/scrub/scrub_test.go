package scrub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/protocol"
)

var ctx = context.Background()

type fixture struct {
	t     *testing.T
	dir   string
	d     *db.DB
	store *blobstore.Store
	now   time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	store, err := blobstore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(ctx, filepath.Join(dir, blobstore.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return &fixture{t: t, dir: dir, d: d, store: store, now: time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)}
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.d.ExecContext(ctx, q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func hashOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (f *fixture) blob(user string, content []byte) string {
	f.t.Helper()
	h := hashOf(content)
	if _, err := f.store.Put(user, h, int64(len(content)), bytes.NewReader(content)); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO blobs (user, sha256, size, created) VALUES (?, ?, ?, 1)`, user, h, len(content))
	return h
}

func (f *fixture) path(user, h string) string {
	return filepath.Join(f.dir, "libraries", user, "blobs", h[:2], h)
}

func (f *fixture) corrupt(user, h string) int {
	f.t.Helper()
	var c int
	if err := f.d.QueryRowContext(ctx, `SELECT corrupt FROM blobs WHERE user = ? AND sha256 = ?`, user, h).Scan(&c); err != nil {
		f.t.Fatal(err)
	}
	return c
}

// snapshot stores a manifest of one file and its rows, and makes it the
// PC's head.
func (f *fixture) snapshot(user, game, id string, content []byte) {
	f.t.Helper()
	h := hashOf(content)
	m := protocol.Manifest{Format: 1, Game: game, Kind: protocol.KindAuto, PC: "pc1", CommittedAt: f.now,
		Files: []protocol.File{{Path: "save", Size: int64(len(content)), Hash: h}}}
	m.Tree = protocol.TreeHash(m.Files)
	data, err := protocol.MarshalManifest(&m)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.WriteManifest(user, blobstore.GameKey(game), id, data); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT OR IGNORE INTO games (user, id, key) VALUES (?, ?, ?)`, user, game, blobstore.GameKey(game))
	f.exec(`INSERT INTO snapshots (id, user, game, pc, kind, saved_at, committed_at, tree, files, bytes)
		VALUES (?, ?, ?, 'pc1', 'auto', 1, 1, ?, 1, ?)`, id, user, game, m.Tree, len(content))
	f.exec(`INSERT INTO snapshot_blobs (snapshot, sha256) VALUES (?, ?)`, id, h)
	f.exec(`INSERT INTO heads (user, game, pc, snapshot) VALUES (?, ?, 'pc1', ?)
		ON CONFLICT (user, game, pc) DO UPDATE SET snapshot = excluded.snapshot`, user, game, id)
}

func TestRunMarksAndClears(t *testing.T) {
	f := newFixture(t)
	good := f.blob("u1", []byte("good"))
	flipped := f.blob("u1", []byte("flipped"))
	gone := f.blob("u2", []byte("gone"))
	back := f.blob("u2", []byte("was corrupt"))
	f.exec(`UPDATE blobs SET corrupt = 1 WHERE sha256 = ?`, back)
	if err := os.WriteFile(f.path("u1", flipped), []byte("flipPed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path("u2", gone)); err != nil {
		t.Fatal(err)
	}

	res, err := Run(ctx, f.d, f.store, Options{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	if res.Blobs != 4 || len(res.Corrupt) != 2 || len(res.Cleared) != 1 || res.Cleared[0].Hash != back {
		t.Fatalf("result %+v", res)
	}
	for h, want := range map[string]int{good: 0, flipped: 1, back: 0} {
		user := "u1"
		if h == back {
			user = "u2"
		}
		if got := f.corrupt(user, h); got != want {
			t.Errorf("%s: corrupt %d, want %d", h, got, want)
		}
	}
	if f.corrupt("u2", gone) != 1 {
		t.Error("a blob whose file is gone was not marked")
	}
	// The files are left as they are: a scrub never deletes.
	if _, err := os.Stat(f.path("u1", flipped)); err != nil {
		t.Fatal(err)
	}
	if last, err := LastRun(ctx, f.d); err != nil || !last.Equal(f.now) {
		t.Fatalf("last run %v, %v", last, err)
	}
	// A second run changes nothing.
	if res, err = Run(ctx, f.d, f.store, Options{}); err != nil || len(res.Corrupt)+len(res.Cleared) != 0 {
		t.Fatalf("second run %+v, %v", res, err)
	}
}

func TestMarkLeavesAHealedFileAlone(t *testing.T) {
	f := newFixture(t)
	content := []byte("save bytes")
	h := f.blob("u1", content)
	if err := os.WriteFile(f.path("u1", h), []byte("Save bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &run{d: f.d, store: f.store, o: Options{}}
	seen, got, err := r.hash(ctx, Blob{"u1", h})
	if err != nil || got == h {
		t.Fatalf("hash %s, %v", got, err)
	}
	// An upload heals the blob after the scrub read it and before it marks.
	if _, err := f.store.Put("u1", h, int64(len(content)), bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	changed, err := r.mark(ctx, Blob{"u1", h}, seen, false)
	if err != nil || changed || f.corrupt("u1", h) != 0 {
		t.Fatalf("a healed blob was marked: changed %v, corrupt %d, %v", changed, f.corrupt("u1", h), err)
	}
}

func TestRunKeepsToTheRate(t *testing.T) {
	f := newFixture(t)
	for i := range 3 {
		f.blob("u1", bytes.Repeat([]byte{byte(i)}, 1_000_000))
	}
	clock := f.now
	res, err := Run(ctx, f.d, f.store, Options{
		MBPS: 1,
		Now:  func() time.Time { return clock },
		Sleep: func(_ context.Context, d time.Duration) error {
			clock = clock.Add(d)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if took := clock.Sub(f.now); took < 3*time.Second || took > 3*time.Second+time.Millisecond {
		t.Fatalf("3 MB at 1 MB/s took %v (read %d bytes)", took, res.Bytes)
	}
}

func TestRunStopsWithContext(t *testing.T) {
	f := newFixture(t)
	f.blob("u1", bytes.Repeat([]byte{1}, 2_000_000))
	c, cancel := context.WithCancel(ctx)
	_, err := Run(c, f.d, f.store, Options{MBPS: 1, Sleep: func(context.Context, time.Duration) error { cancel(); return context.Canceled }})
	if err == nil {
		t.Fatal("a cancelled scrub returned no error")
	}
	if last, _ := LastRun(ctx, f.d); !last.IsZero() {
		t.Fatal("a cancelled scrub was recorded as done")
	}
}

func TestDue(t *testing.T) {
	f := newFixture(t)
	if due, err := Due(ctx, f.d, f.now); err != nil || !due {
		t.Fatalf("never scrubbed: %v, %v", due, err)
	}
	if _, err := Run(ctx, f.d, f.store, Options{Now: func() time.Time { return f.now }}); err != nil {
		t.Fatal(err)
	}
	if due, _ := Due(ctx, f.d, f.now.Add(Every-time.Second)); due {
		t.Fatal("due before a week")
	}
	if due, _ := Due(ctx, f.d, f.now.Add(Every)); !due {
		t.Fatal("not due after a week")
	}
}

func TestRunReportsManifestProblems(t *testing.T) {
	f := newFixture(t)
	f.blob("u1", []byte("a"))
	f.snapshot("u1", "game", "20261128T030000Z-00000001", []byte("a"))
	f.snapshot("u1", "game", "20261128T030000Z-00000002", []byte("a"))
	f.exec(`UPDATE snapshots SET tree = 'other' WHERE id = '20261128T030000Z-00000002'`)
	res, err := Run(ctx, f.d, f.store, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Manifests != 2 || len(res.ManifestProblems) != 1 || res.ManifestProblems[0].Snapshot != "20261128T030000Z-00000002" {
		t.Fatalf("result %+v", res)
	}
}

func TestRepairDropsOnlyRowsWhoseManifestIsGone(t *testing.T) {
	f := newFixture(t)
	f.blob("u1", []byte("kept"))
	f.blob("u1", []byte("only in the lost one"))
	keep, lost := "20261128T030000Z-0000000a", "20261128T030100Z-0000000b"
	f.snapshot("u1", "game", keep, []byte("kept"))
	f.snapshot("u1", "game", lost, []byte("only in the lost one")) // the head
	if err := os.Remove(filepath.Join(f.dir, "libraries", "u1", "manifests", blobstore.GameKey("game"), lost+".json")); err != nil {
		t.Fatal(err)
	}
	rep, err := Repair(ctx, f.d, f.store)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Dropped) != 1 || rep.Dropped[0] != lost || rep.Unused != 1 {
		t.Fatalf("repair %+v", rep)
	}
	count := func(q string, args ...any) int {
		var n int
		if err := f.d.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(`SELECT count(*) FROM snapshots WHERE id = ?`, keep) != 1 || count(`SELECT count(*) FROM snapshots WHERE id = ?`, lost) != 0 {
		t.Fatal("wrong rows dropped")
	}
	if count(`SELECT count(*) FROM snapshot_blobs WHERE snapshot = ?`, lost) != 0 || count(`SELECT count(*) FROM heads`) != 0 {
		t.Fatal("links or the head of the dropped snapshot are left")
	}
	// Blob rows and files stay, unmarked.
	h := hashOf([]byte("only in the lost one"))
	if count(`SELECT count(*) FROM blobs WHERE sha256 = ? AND unreferenced_since = 0 AND corrupt = 0`, h) != 1 {
		t.Fatal("the blob row was changed")
	}
	if _, err := os.Stat(f.path("u1", h)); err != nil {
		t.Fatal(err)
	}
	if probs, err := f.d.Verify(ctx, f.store); err != nil || len(probs) != 0 {
		t.Fatalf("verify after repair: %v, %v", probs, err)
	}
	if rep, err := Repair(ctx, f.d, f.store); err != nil || len(rep.Dropped) != 0 {
		t.Fatalf("second repair %+v, %v", rep, err)
	}
}
