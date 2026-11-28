package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// The page tests run the real pages, auth, index and data folder with a
// fake clock, through the same Session and Forms middleware as the server.

const (
	publicURL  = "https://saves.example.com"
	origin     = "https://saves.example.com"
	setupToken = "setup-token-for-the-web-tests"
	password   = "correct horse battery"
)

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
	h     http.Handler
	db    *db.DB
	store *blobstore.Store
	auth  *auth.Service
	lib   *library.Service
	clock *clock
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
	e.auth, err = auth.New(d, auth.Options{PublicURL: publicURL, SecurityLog: db.NewSecurityLog(filepath.Join(dir, blobstore.SecurityLogFile)),
		SetupToken: setupToken, Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	e.lib = library.New(d, store, library.Options{
		FreeBytes: func() (int64, bool, error) { return 50 << 30, true, nil },
		Now:       e.clock.Now,
	})
	w, err := New(Options{Auth: e.auth, Library: e.lib, DB: d, Version: "test", Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	e.h = w.Handler()
	return e
}

// browser is one signed-in (or not) browser: its cookie and form token.
type browser struct {
	e      *env
	cookie *http.Cookie
	csrf   string
	userID string
}

// admin runs setup and returns the admin's browser.
func (e *env) admin() *browser {
	e.t.Helper()
	token, err := e.auth.Setup(ctx, "192.0.2.1", setupToken, "alex", password)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.browser(token)
}

// user creates a user with a password and signs them in.
func (e *env) user(admin *browser, name string) *browser {
	e.t.Helper()
	if _, err := e.auth.CreateUser(ctx, "192.0.2.1", admin.userID, auth.NewUser{Name: name, Role: auth.RoleUser, QuotaBytes: 1 << 30, Password: password}); err != nil {
		e.t.Fatal(err)
	}
	token, err := e.auth.Login(ctx, "192.0.2.9", name, password)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.browser(token)
}

func (e *env) browser(token string) *browser {
	e.t.Helper()
	sess, _, err := e.auth.Session(ctx, token)
	if err != nil {
		e.t.Fatal(err)
	}
	return &browser{e: e, cookie: e.auth.SessionCookie(token), csrf: sess.FormToken, userID: sess.UserID}
}

// anon is a browser without a session.
func (e *env) anon() *browser { return &browser{e: e} }

func (b *browser) send(r *http.Request) *httptest.ResponseRecorder {
	if b.cookie != nil {
		r.AddCookie(b.cookie)
	}
	rec := httptest.NewRecorder()
	b.e.h.ServeHTTP(rec, r)
	for _, c := range rec.Result().Cookies() {
		if c.Name == b.e.auth.CookieName() {
			if c.MaxAge < 0 {
				b.cookie = nil
			} else {
				b.cookie = c
				if sess, _, err := b.e.auth.Session(ctx, c.Value); err == nil {
					b.csrf, b.userID = sess.FormToken, sess.UserID
				}
			}
		}
	}
	return rec
}

func (b *browser) get(path string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	return b.send(httptest.NewRequest(http.MethodGet, path, nil))
}

// post sends a form as a browser on this site does: Origin set and, with a
// session, the form token.
func (b *browser) post(path string, form url.Values) *httptest.ResponseRecorder {
	b.e.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	if b.csrf != "" && !form.Has("csrf") {
		form.Set("csrf", b.csrf)
	}
	return b.postRaw(path, form, origin)
}

func (b *browser) postRaw(path string, form url.Values, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return b.send(r)
}

// pc pairs a PC with the browser's library and returns it as a caller.
func (b *browser) pc(name string) library.Caller {
	b.e.t.Helper()
	code, _, err := b.e.auth.CreatePairCode(ctx, "192.0.2.1", b.userID)
	if err != nil {
		b.e.t.Fatal(err)
	}
	p, err := b.e.auth.Pair(ctx, "192.0.2.2", code, auth.Device{Name: name})
	if err != nil {
		b.e.t.Fatal(err)
	}
	return library.Caller{User: b.userID, PC: p.PCID}
}

// backup uploads files and commits them as an auto restore point.
func (e *env) backup(c library.Caller, game, label string, files map[string]string) protocol.Snapshot {
	e.t.Helper()
	m := &protocol.Manifest{Format: protocol.FormatVersion, Game: game, Label: label, Kind: protocol.KindAuto,
		ClientRef: "ref" + strings.ReplaceAll(e.clock.Now().Format("150405.000000000"), ".", "")}
	for p, content := range files {
		sum := sha256.Sum256([]byte(content))
		h := hex.EncodeToString(sum[:])
		if err := e.lib.PutBlob(ctx, c, h, int64(len(content)), false, strings.NewReader(content)); err != nil {
			e.t.Fatal(err)
		}
		m.Files = append(m.Files, protocol.File{Path: p, Size: int64(len(content)), MTime: e.clock.Now().Add(-time.Hour).UnixMilli(), Hash: h})
	}
	m.Tree = protocol.TreeHash(m.Files)
	snap, _, err := e.lib.Commit(ctx, c, game, m)
	if err != nil {
		e.t.Fatal(err)
	}
	e.clock.Add(time.Minute)
	return snap
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.ExecContext(ctx, q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func gameURL(game string) string { return "/games/" + blobstore.GameKey(game) }

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d; body:\n%s", rec.Code, status, rec.Body)
	}
}

func wantRedirect(t *testing.T, rec *httptest.ResponseRecorder, to string) {
	t.Helper()
	wantStatus(t, rec, http.StatusSeeOther)
	if got := rec.Header().Get("Location"); got != to {
		t.Fatalf("redirect to %q, want %q", got, to)
	}
}

var inviteRe = regexp.MustCompile(`https://saves\.example\.com/invite/([A-Za-z0-9_-]{43})`)

var linkRe = regexp.MustCompile(`https://saves\.example\.com/#pair=([A-Za-z0-9_-]{22})`)
