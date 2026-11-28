package retention

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// The job tests run against the real index, data folder and library, with
// a fake clock shared by all three.

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	t     *testing.T
	db    *db.DB
	store *blobstore.Store
	lib   *library.Service
	job   *Job
	clock *clock
	refs  int
}

// start is a Tuesday, 03:00 UTC: the daily run time.
var start = time.Date(2026, 9, 1, 3, 0, 0, 0, time.UTC)

func newEnv(t *testing.T) *env {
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
	e := &env{t: t, db: d, store: store, clock: &clock{t: start}}
	e.lib = library.New(d, store, library.Options{
		FreeBytes: func() (int64, bool, error) { return 0, false, nil },
		Now:       e.clock.Now,
	})
	e.job = New(Options{DB: d, Store: store, Library: e.lib, Now: e.clock.Now})
	return e
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.ExecContext(ctx, q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (e *env) user(name string) string {
	e.t.Helper()
	id := "user" + name
	e.exec(`INSERT INTO users (id, name, role, quota_bytes, created) VALUES (?, ?, 'user', ?, 1)`, id, name, int64(100<<30))
	return id
}

// pc adds a PC, seen now.
func (e *env) pc(user, name string) library.Caller {
	e.t.Helper()
	id := "pc" + name
	now := e.clock.Now().Unix()
	e.exec(`INSERT INTO pcs (id, user, name, token_hash, created, seen) VALUES (?, ?, ?, ?, ?, ?)`, id, user, name, "hash-"+id, now, now)
	return library.Caller{User: user, PC: id}
}

func (e *env) seen(c library.Caller) {
	e.exec(`UPDATE pcs SET seen = ? WHERE id = ?`, e.clock.Now().Unix(), c.PC)
}

func hashOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// commit uploads files (path -> content) and commits them.
func (e *env) commit(c library.Caller, game, kind string, files map[string]string) protocol.Snapshot {
	e.t.Helper()
	m := &protocol.Manifest{Format: 1, Game: game, Label: game, Kind: kind, Files: []protocol.File{}}
	for p, content := range files {
		if err := e.lib.PutBlob(ctx, c, hashOf(content), int64(len(content)), false, strings.NewReader(content)); err != nil {
			e.t.Fatal(err)
		}
		m.Files = append(m.Files, protocol.File{Path: p, Size: int64(len(content)), MTime: 1_700_000_000_000, Hash: hashOf(content)})
	}
	m.Tree = protocol.TreeHash(m.Files)
	e.refs++
	m.ClientRef = "ref-" + strconv.Itoa(e.refs)
	snap, _, err := e.lib.Commit(ctx, c, game, m)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

// save commits one file with content unique to this commit.
func (e *env) save(c library.Caller, game string) protocol.Snapshot {
	e.t.Helper()
	return e.commit(c, game, protocol.KindAuto, map[string]string{"save": c.PC + game + e.clock.Now().String()})
}

func (e *env) run() Result {
	e.t.Helper()
	res, err := e.job.Run(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

// days moves the clock on a day at a time, calling each (when set) and
// running the job after every step.
func (e *env) days(n int, each func()) {
	e.t.Helper()
	for range n {
		e.clock.Add(24 * time.Hour)
		if each != nil {
			each()
		}
		e.run()
	}
}

// skip moves the clock on by d as if the job had run every day meanwhile:
// the next run starts from a run a day before, not a 7-day step behind.
func (e *env) skip(d time.Duration) {
	e.clock.Add(d)
	e.setMeta(metaLast, e.clock.Now().Add(-24*time.Hour))
}

// state is a snapshot row's state: "live", "expired" or "gone".
func (e *env) state(id string) string {
	e.t.Helper()
	var expired int64
	err := e.db.QueryRowContext(ctx, `SELECT expired FROM snapshots WHERE id = ?`, id).Scan(&expired)
	switch {
	case err != nil:
		return "gone"
	case expired != 0:
		return "expired"
	}
	return "live"
}

func (e *env) hasBlob(user, content string) bool {
	e.t.Helper()
	ok, err := e.store.HasBlob(user, hashOf(content))
	if err != nil {
		e.t.Fatal(err)
	}
	return ok && e.count(`SELECT count(*) FROM blobs WHERE user = ? AND sha256 = ?`, user, hashOf(content)) == 1
}

func (e *env) setMeta(key string, at time.Time) {
	e.exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		key, strconv.FormatInt(at.Unix(), 10))
}

func (e *env) meta(key string) time.Time {
	e.t.Helper()
	v, err := e.job.meta(ctx, key)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

// rowless writes a manifest of game stardew that has no row, as a restored
// older copy of the index leaves it, last written at mod.
func (e *env) rowless(user, pc, ref string, committed, mod time.Time, files ...protocol.File) string {
	e.t.Helper()
	key := blobstore.GameKey("stardew")
	id := blobstore.NewSnapshotID(committed)
	m := &protocol.Manifest{Format: 1, Game: "stardew", Kind: protocol.KindAuto, PC: pc, CommittedAt: committed,
		SavedAt: committed, ClientRef: ref, Files: append([]protocol.File{}, files...)}
	m.Tree = protocol.TreeHash(m.Files)
	data, err := protocol.MarshalManifest(m)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.WriteManifest(user, key, id, data); err != nil {
		e.t.Fatal(err)
	}
	p := filepath.Join(e.store.Dir(), "libraries", user, "manifests", key, id+".json")
	if err := os.Chtimes(p, mod, mod); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) manifestExists(user, id string) bool {
	_, err := e.store.ReadManifest(user, blobstore.GameKey("stardew"), id)
	return err == nil
}
