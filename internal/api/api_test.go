package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/protocol"
)

var ctx = context.Background()

const (
	publicURL  = "https://saves.example.com"
	setupToken = "test-setup-token-0123456789"
	password   = "correct horse battery"
)

func newService(t *testing.T) (*auth.Service, *db.DB) {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "syncer-server.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	svc, err := auth.New(d, auth.Options{PublicURL: publicURL, SecurityLog: db.NewSecurityLog(filepath.Join(dir, "security.log")), SetupToken: setupToken})
	if err != nil {
		t.Fatal(err)
	}
	return svc, d
}

// newAdmin is a service with setup done (one real argon2id hash) and the
// admin's session.
func newAdmin(t *testing.T) (*auth.Service, *db.DB, string) {
	t.Helper()
	svc, d := newService(t)
	tok, err := svc.Setup(ctx, "192.0.2.1", setupToken, "florian", password)
	if err != nil {
		t.Fatal(err)
	}
	return svc, d, tok
}

// pairPC pairs a new PC with the admin's library and returns its token.
func pairPC(t *testing.T, svc *auth.Service, sess string, name string) string {
	t.Helper()
	s, _, err := svc.Session(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := svc.CreatePairCode(ctx, "192.0.2.1", s.UserID)
	if err != nil {
		t.Fatal(err)
	}
	rec := do(t, New(Options{Auth: svc}).Handler(), "POST", "/api/v1/pair", "", `{"code":"`+code+`","name":"`+name+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("pair: %d %s", rec.Code, rec.Body)
	}
	var p protocol.Paired
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Token == "" || p.User != "florian" || p.PC == "" {
		t.Fatalf("pair answer %s: %v", rec.Body, err)
	}
	return p.Token
}

func do(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "192.0.2.50:4000"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body %q: %v", rec.Body, err)
	}
	return body.Error.Code
}

// publicRoutes are the only /api/v1 routes served without a PC token.
var publicRoutes = map[string]bool{"GET /api/v1/server": true, "POST /api/v1/pair": true}

var wildcard = regexp.MustCompile(`\{[^}]*\}`)

// checkRoutes walks a route table through the mux built from it: only
// server and pair may skip the library middleware, and every other route
// must answer 401 unauthorized to a request without a token and to one with
// an unknown token. The first check catches a route that skips the
// middleware but answers 401 itself.
func checkRoutes(a *API, routes []route) []string {
	h := a.mux(routes)
	var bad []string
	for _, rt := range routes {
		method, path, ok := strings.Cut(rt.pattern, " ")
		if !ok || !strings.HasPrefix(path, "/api/v1/") {
			bad = append(bad, rt.pattern+": not a METHOD /api/v1/ pattern")
			continue
		}
		if publicRoutes[rt.pattern] {
			continue
		}
		if rt.public {
			bad = append(bad, rt.pattern+": outside the library middleware")
		}
		path = wildcard.ReplaceAllString(strings.TrimSuffix(path, "{$}"), "x")
		for _, token := range []string{"", "unknown-token"} {
			r := httptest.NewRequest(method, path, strings.NewReader("{}"))
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":"unauthorized"`) {
				bad = append(bad, rt.pattern+" answered "+rec.Result().Status+" without a valid PC token")
			}
		}
	}
	return bad
}

func TestEveryRouteNeedsTheLibraryMiddleware(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	a := New(Options{Auth: svc})
	if bad := checkRoutes(a, a.routes()); len(bad) > 0 {
		t.Fatalf("routes outside the library middleware:\n%s", strings.Join(bad, "\n"))
	}
}

// The walk itself catches a handler outside the middleware, also one that
// checks a token of its own and so answers 401 like the middleware.
func TestRouteWalkCatchesAnOpenHandler(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	a := New(Options{Auth: svc})
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	own := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer its-own-token" {
			writeError(w, protocol.CodeUnauthorized, "no")
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	routes := append(a.routes(),
		route{pattern: "GET /api/v1/test/{id}/open", public: true, handler: ok},
		route{pattern: "GET /api/v1/test/own", public: true, handler: own},
		route{pattern: "GET /api/v1/test/closed", handler: ok},
	)
	reported := map[string]int{}
	for _, b := range checkRoutes(a, routes) {
		pattern, _, _ := strings.Cut(b, ":")
		pattern, _, _ = strings.Cut(pattern, " answered")
		reported[pattern]++
	}
	if reported["GET /api/v1/test/{id}/open"] == 0 || reported["GET /api/v1/test/own"] == 0 || len(reported) != 2 {
		t.Fatalf("want the open and the self-checking route reported, got %v", reported)
	}
}

func TestPairHandler(t *testing.T) {
	t.Parallel()
	svc, d, sess := newAdmin(t)
	h := New(Options{Auth: svc}).Handler()
	token := pairPC(t, svc, sess, "Desk")
	var hash string
	if err := d.QueryRowContext(ctx, `SELECT token_hash FROM pcs WHERE name = 'Desk'`).Scan(&hash); err != nil || hash == token {
		t.Fatalf("token stored as %q, %v", hash, err)
	}
	for body, wantCode := range map[string]string{
		`not json`: "invalid",
		`{"code":"AAAAAAAAAAAAAAAAAAAAAA","name":"Desk"}`: "unauthorized",
		`{"code":"AAAAAAAAAAAAAAAAAAAAAA","name":""}`:     "invalid",
	} {
		rec := do(t, h, "POST", "/api/v1/pair", "", body)
		if got := errorCode(t, rec); got != wantCode {
			t.Errorf("%s: %d %s, want %s", body, rec.Code, rec.Body, wantCode)
		}
	}
}

func TestPairRateLimited(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	h := New(Options{Auth: svc}).Handler()
	var rec *httptest.ResponseRecorder
	for range 6 {
		rec = do(t, h, "POST", "/api/v1/pair", "", `{"code":"AAAAAAAAAAAAAAAAAAAAAA","name":"Desk"}`)
	}
	if rec.Code != http.StatusTooManyRequests || errorCode(t, rec) != "rate_limited" {
		t.Fatalf("6th pair try: %d %s", rec.Code, rec.Body)
	}
}

func TestRemovedPCGets401(t *testing.T) {
	t.Parallel()
	svc, _, sess := newAdmin(t)
	h := New(Options{Auth: svc}).Handler()

	// The PC unpairs itself; its next call is refused.
	self := pairPC(t, svc, sess, "Laptop")
	if rec := do(t, h, "DELETE", "/api/v1/device", self, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("unpair: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "DELETE", "/api/v1/device", self, ""); rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "unauthorized" {
		t.Fatalf("after unpair: %d %s", rec.Code, rec.Body)
	}

	// The web UI removes a PC; its next call is refused.
	web := pairPC(t, svc, sess, "Tower")
	pc, err := svc.PC(ctx, web)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RemovePC(ctx, "192.0.2.1", pc.UserID, pc.ID, "web"); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, "DELETE", "/api/v1/device", web, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after removal: %d %s", rec.Code, rec.Body)
	}
}

func TestUnknownAPIPathIs404(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	rec := do(t, New(Options{Auth: svc}).Handler(), "GET", "/api/v1/nothing", "", "")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "not_found" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestSetupIs404Afterwards(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	page := SetupOnly(svc, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	if rec := do(t, page, "GET", "/setup", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("before setup: %d", rec.Code)
	}
	if _, err := svc.Setup(ctx, "192.0.2.1", setupToken, "florian", password); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"GET", "POST"} {
		if rec := do(t, page, m, "/setup", "", ""); rec.Code != http.StatusNotFound {
			t.Fatalf("%s after setup: %d", m, rec.Code)
		}
	}
}

func TestFormsNeedOriginAndToken(t *testing.T) {
	t.Parallel()
	svc, _, sess := newAdmin(t)
	s, _, err := svc.Session(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	reached := false
	h := Session(svc, nil)(Forms(svc)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, signedIn := SessionOf(r)
		reached = signedIn
		w.WriteHeader(http.StatusOK)
	})))
	post := func(origin, cookie, csrf string) int {
		r := httptest.NewRequest("POST", "/pcs/pair", strings.NewReader(url.Values{"csrf": {csrf}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: svc.CookieName(), Value: cookie})
		}
		rec := httptest.NewRecorder()
		reached = false
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if got := post(publicURL, sess, s.FormToken); got != http.StatusOK || !reached {
		t.Fatalf("a good form: %d, reached %v", got, reached)
	}
	for name, code := range map[string]int{
		"foreign origin": post("https://evil.example", sess, s.FormToken),
		"no origin":      post("", sess, s.FormToken),
		"no form token":  post(publicURL, sess, ""),
		"wrong token":    post(publicURL, sess, "x"+s.FormToken),
	} {
		if code != http.StatusForbidden || reached {
			t.Errorf("%s: %d, reached %v", name, code, reached)
		}
	}
	// Without a session (sign-in, setup) only the Origin is checked.
	if got := post(publicURL, "", ""); got != http.StatusOK || reached {
		t.Fatalf("no session: %d, signed in %v", got, reached)
	}
	if got := post("https://evil.example", "", ""); got != http.StatusForbidden {
		t.Fatalf("no session, foreign origin: %d", got)
	}
}

func TestSessionMiddlewareDropsADeadCookie(t *testing.T) {
	t.Parallel()
	svc, _ := newService(t)
	h := Session(svc, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := SessionOf(r); ok {
			t.Error("a made-up cookie made a session")
		}
	}))
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: svc.CookieName(), Value: "made-up"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].MaxAge != -1 {
		t.Fatalf("cookies %v", c)
	}
}
