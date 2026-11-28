package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// The PC API tests run against the real handler, index and data folder,
// with a fake clock and a fake free-disk reading.

const (
	testMinFree = 1 << 30
	testUA      = "Syncer/1.5.0 (windows)"
	testMin     = "1.2.0"
)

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
	h     http.Handler
	db    *db.DB
	store *blobstore.Store
	auth  *auth.Service
	clock *clock
	free  atomic.Int64
}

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
	e := &env{t: t, db: d, store: store, clock: &clock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}}
	e.free.Store(100 << 30)
	e.auth, err = auth.New(d, auth.Options{PublicURL: publicURL, SecurityLog: db.NewSecurityLog(filepath.Join(dir, blobstore.SecurityLogFile)),
		SetupToken: setupToken, Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	lib := library.New(d, store, library.Options{
		MinFreeBytes: testMinFree,
		FreeBytes:    func() (int64, bool, error) { return e.free.Load(), true, nil },
		Now:          e.clock.Now,
	})
	e.h = New(Options{Auth: e.auth, Library: lib, Version: "test", MinClient: testMin, Now: e.clock.Now}).Handler()
	return e
}

// user adds a user without a password (no argon2 in these tests) and
// returns its id.
func (e *env) user(name string, quota int64) string {
	e.t.Helper()
	id := "user" + name
	e.exec(`INSERT INTO users (id, name, role, quota_bytes, created) VALUES (?, ?, 'user', ?, 1)`, id, name, quota)
	return id
}

// pc pairs a PC with the user's library and returns its token and id.
func (e *env) pc(user, name string) (token, id string) {
	e.t.Helper()
	code, _, err := e.auth.CreatePairCode(ctx, "192.0.2.1", user)
	if err != nil {
		e.t.Fatal(err)
	}
	rec := e.do("POST", "/api/v1/pair", "", `{"code":"`+code+`","name":"`+name+`"}`)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("pair: %d %s", rec.Code, rec.Body)
	}
	var p protocol.Paired
	decodeBody(e.t, rec, &p)
	return p.Token, p.PC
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

// req is one request; zero fields are left out.
type req struct {
	method, path, token string
	body                io.Reader
	length              int64 // Content-Length; 0 takes the body's, -1 sends none
	header              map[string]string
	ua                  string
}

func (e *env) send(q req) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(q.method, q.path, q.body)
	r.RemoteAddr = "192.0.2.50:4000"
	if q.token != "" {
		r.Header.Set("Authorization", "Bearer "+q.token)
	}
	switch q.length {
	case 0:
	case -1:
		r.ContentLength = -1
	default:
		r.ContentLength = q.length
	}
	r.Header.Set("User-Agent", testUA)
	if q.ua != "" {
		r.Header.Set("User-Agent", q.ua)
	}
	for k, v := range q.header {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return rec
}

func (e *env) do(method, path, token, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.send(req{method: method, path: path, token: token, body: strings.NewReader(body)})
}

// expect checks an answer's status and, for an error, its code.
func expect(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body)
	}
	if code != "" {
		if got := errorCode(t, rec); got != code {
			t.Fatalf("code %q, want %q: %s", got, code, rec.Body)
		}
	}
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
}

func hashOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// putBlob uploads content in one PUT and returns its hash.
func (e *env) putBlob(token, content string) string {
	e.t.Helper()
	h := hashOf([]byte(content))
	rec := e.do("PUT", "/api/v1/blobs/"+h, token, content)
	expect(e.t, rec, http.StatusNoContent, "")
	return h
}

// manifest builds a commit body for files (path -> content).
func manifest(game, kind, ref string, files map[string]string) *protocol.Manifest {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	m := &protocol.Manifest{Format: 1, Game: game, Label: "Label of " + game, Kind: kind, ClientRef: ref, Files: []protocol.File{}}
	for i, p := range paths {
		m.Files = append(m.Files, protocol.File{Path: p, Size: int64(len(files[p])), MTime: int64(1_700_000_000_000 + i), Hash: hashOf([]byte(files[p]))})
	}
	m.Tree = protocol.TreeHash(m.Files)
	return m
}

func body(t *testing.T, m *protocol.Manifest) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// upload puts every file's content, then commits.
func (e *env) backup(token, game, kind, ref string, files map[string]string) protocol.Snapshot {
	e.t.Helper()
	for _, c := range files {
		e.putBlob(token, c)
	}
	rec := e.do("POST", "/api/v1/games/"+game+"/snapshots", token, body(e.t, manifest(game, kind, ref, files)))
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		e.t.Fatalf("commit: %d %s", rec.Code, rec.Body)
	}
	var s protocol.Snapshot
	decodeBody(e.t, rec, &s)
	return s
}

func (e *env) games(token string) map[string]protocol.Game {
	e.t.Helper()
	rec := e.do("GET", "/api/v1/games", token, "")
	expect(e.t, rec, http.StatusOK, "")
	var list protocol.GameList
	decodeBody(e.t, rec, &list)
	out := map[string]protocol.Game{}
	for _, g := range list.Games {
		out[g.ID] = g
	}
	return out
}

// manifestFiles counts the manifest files on disk.
func (e *env) manifestFiles() int {
	e.t.Helper()
	n := 0
	err := filepath.WalkDir(filepath.Join(e.store.Dir(), "libraries"), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".json") {
			n++
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}
