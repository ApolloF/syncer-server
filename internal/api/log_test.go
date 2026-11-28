package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
)

func prefixes(t *testing.T, cidrs ...string) []netip.Prefix {
	t.Helper()
	var out []netip.Prefix
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

func TestResolveAddr(t *testing.T) {
	proxies := prefixes(t, "10.0.0.0/8", "fd00::/8")
	for _, c := range []struct {
		name, peer string
		xff        []string
		trust      []netip.Prefix
		want       string
	}{
		{"no proxies configured: the header is ignored", "192.0.2.50:1", []string{"203.0.113.9"}, nil, "192.0.2.50"},
		{"peer is not a proxy: a forged header is ignored", "192.0.2.50:1", []string{"203.0.113.9"}, proxies, "192.0.2.50"},
		{"trusted peer, one hop", "10.0.0.2:1", []string{"198.51.100.7"}, proxies, "198.51.100.7"},
		{"trusted peer, no header", "10.0.0.2:1", nil, proxies, "10.0.0.2"},
		{"the client's own forged entries stay to the left", "10.0.0.2:1", []string{"1.1.1.1, 198.51.100.7"}, proxies, "198.51.100.7"},
		{"a chain of trusted proxies is walked", "10.0.0.2:1", []string{"198.51.100.7, 10.0.0.9"}, proxies, "198.51.100.7"},
		{"several header lines read as one list", "10.0.0.2:1", []string{"1.1.1.1", "198.51.100.7, 10.0.0.9"}, proxies, "198.51.100.7"},
		{"every hop trusted: the leftmost", "10.0.0.2:1", []string{"10.0.0.5, 10.0.0.9"}, proxies, "10.0.0.5"},
		{"garbage at the right ends the walk at the peer", "10.0.0.2:1", []string{"198.51.100.7, <script>"}, proxies, "10.0.0.2"},
		{"garbage left of the client is never read", "10.0.0.2:1", []string{"<script>, 198.51.100.7"}, proxies, "198.51.100.7"},
		{"empty entry", "10.0.0.2:1", []string{"198.51.100.7,"}, proxies, "10.0.0.2"},
		{"entry with a port", "10.0.0.2:1", []string{"198.51.100.7:5555"}, proxies, "198.51.100.7"},
		{"bracketed IPv6", "10.0.0.2:1", []string{"[2001:db8::1]:5555"}, proxies, "2001:db8::1"},
		{"IPv6 peer and client", "[fd00::2]:1", []string{"2001:DB8::0001"}, proxies, "2001:db8::1"},
		{"IPv4-mapped peer matches an IPv4 proxy", "[::ffff:10.0.0.2]:1", []string{"198.51.100.7"}, proxies, "198.51.100.7"},
		{"IPv4-mapped client is written as IPv4", "10.0.0.2:1", []string{"::ffff:198.51.100.7"}, proxies, "198.51.100.7"},
		{"a peer without a port", "192.0.2.50", nil, nil, "192.0.2.50"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = c.peer
			for _, v := range c.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := resolveAddr(r, c.trust); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestOtherProxyHeadersAreNotRead(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.2:1"
	r.Header.Set("X-Real-IP", "198.51.100.7")
	r.Header.Set("Forwarded", "for=198.51.100.7")
	if got := resolveAddr(r, prefixes(t, "10.0.0.0/8")); got != "10.0.0.2" {
		t.Fatalf("got %q: only X-Forwarded-For counts", got)
	}
}

type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// lines are the JSON lines written so far, with the given msg.
func (l *logLines) lines(t *testing.T, msg string) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(l.buf.Bytes()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

type observed struct {
	*env
	h      http.Handler
	svc    *auth.Service
	log    *logLines
	routes [][2]any // route, status
}

// newObserved is the API behind the request log, with a /login route that
// signs in with the address ClientAddr names, as the web UI does.
func newObserved(t *testing.T, trusted ...string) *observed {
	t.Helper()
	e := newEnv(t)
	o := &observed{env: e, log: &logLines{}}
	log := slog.New(slog.NewJSONHandler(o.log, nil))
	var err error
	o.svc, err = auth.New(e.db, auth.Options{PublicURL: publicURL, SetupToken: setupToken, Now: e.clock.Now, Logger: log,
		SecurityLog: db.NewSecurityLog(filepath.Join(t.TempDir(), "security.log"))})
	if err != nil {
		t.Fatal(err)
	}
	lib := library.New(e.db, e.store, library.Options{Now: e.clock.Now, FreeBytes: func() (int64, bool, error) { return 100 << 30, true, nil }})
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", New(Options{Auth: o.svc, Library: lib, Logger: log, Now: e.clock.Now}).Handler())
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		name := "ghost"
		if n := r.URL.Query().Get("name"); n != "" {
			name = n
		}
		if _, err := o.svc.Login(r.Context(), ClientAddr(r), name, "not the password"); err != nil {
			http.Error(w, "no", http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("GET /blob", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(w, strings.NewReader("twelve bytes"))
	})
	o.h = Requests(RequestOptions{
		Logger: log, TrustedProxies: prefixes(t, trusted...),
		Observe: func(route string, status int) { o.routes = append(o.routes, [2]any{route, status}) },
	})(mux)
	return o
}

func (o *observed) serve(method, path, peer string, header map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = peer
	for k, v := range header {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	o.h.ServeHTTP(rec, r)
	return rec
}

func TestRequestLine(t *testing.T) {
	o := newObserved(t)
	o.user("florian", 1<<30)
	// pair a PC through the observed handler, then call as it
	code, _, err := o.svc.CreatePairCode(ctx, "192.0.2.1", "userflorian")
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/v1/pair", strings.NewReader(`{"code":"`+code+`","name":"Desk PC"}`))
	r.RemoteAddr = "192.0.2.50:4000"
	rec := httptest.NewRecorder()
	o.h.ServeHTTP(rec, r)
	var paired struct{ Token string }
	decodeBody(t, rec, &paired)

	r = httptest.NewRequest("GET", "/api/v1/games?secret=x", nil)
	r.RemoteAddr = "192.0.2.50:4000"
	r.Header.Set("Authorization", "Bearer "+paired.Token)
	r.Header.Set("X-Request-Id", "chosen-by-the-client")
	r.Header.Set("User-Agent", testUA)
	rec = httptest.NewRecorder()
	o.h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("games: %d %s", rec.Code, rec.Body)
	}
	got := o.log.lines(t, "request")
	if len(got) != 2 {
		t.Fatalf("%d request lines, want one per request", len(got))
	}
	l := got[1]
	id := rec.Header().Get("X-Request-Id")
	if len(id) != 16 || l["request_id"] != id {
		t.Fatalf("request_id %v and X-Request-Id %q must be one made-up id, not the client's", l["request_id"], id)
	}
	for k, want := range map[string]any{
		"method": "GET", "route": "GET /api/v1/games", "status": float64(200), "bytes": float64(rec.Body.Len()),
		"addr": "192.0.2.50", "user": "florian", "pc": "Desk PC", "level": "INFO",
	} {
		if l[k] != want {
			t.Errorf("%s = %v, want %v", k, l[k], want)
		}
	}
	if _, ok := l["ms"].(float64); !ok {
		t.Errorf("ms = %v, want a number", l["ms"])
	}
	if strings.Contains(rec.Body.String()+toJSON(l), "secret=x") {
		t.Error("the query string must not be logged")
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestRequestLineCountsWhatWasSent(t *testing.T) {
	o := newObserved(t)
	if rec := o.serve("GET", "/blob", "192.0.2.50:1", nil); rec.Code != 200 {
		t.Fatalf("blob: %d", rec.Code)
	}
	o.serve("GET", "/nowhere/12345", "192.0.2.50:1", nil)
	got := o.log.lines(t, "request")
	if got[0]["bytes"] != float64(12) || got[0]["status"] != float64(200) {
		t.Errorf("blob line %v", got[0])
	}
	if got[1]["route"] != "unmatched" || got[1]["status"] != float64(404) {
		t.Errorf("an unknown path must be logged and counted as route unmatched, never by its path: %v", got[1])
	}
	want := [][2]any{{"GET /blob", 200}, {"unmatched", 404}}
	if toJSON(o.routes) != toJSON(want) {
		t.Errorf("observed %v, want %v", o.routes, want)
	}
}

func TestFailedLoginUsesForwardedAddressOnlyFromATrustedProxy(t *testing.T) {
	for _, c := range []struct {
		name, peer, want string
	}{
		{"trusted proxy", "10.0.0.2:5000", "198.51.100.7"},
		{"anyone else", "192.0.2.50:5000", "192.0.2.50"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := newObserved(t, "10.0.0.0/8")
			rec := o.serve("POST", "/login", c.peer, map[string]string{"X-Forwarded-For": "198.51.100.7"})
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("login: %d", rec.Code)
			}
			got := o.log.lines(t, "auth_failed")
			if len(got) != 1 {
				t.Fatalf("%d auth_failed lines, want one", len(got))
			}
			if got[0]["addr"] != c.want || got[0]["kind"] != "login" {
				t.Fatalf("line %v, want addr %s", got[0], c.want)
			}
		})
	}
}

func TestAuthFailedLinesHaveOneShape(t *testing.T) {
	o := newObserved(t)
	o.serve("POST", "/login", "192.0.2.50:5000", nil)
	o.serve("GET", "/api/v1/games", "192.0.2.50:5000", map[string]string{"Authorization": "Bearer nobody"})
	got := o.log.lines(t, "auth_failed")
	if len(got) != 2 {
		t.Fatalf("%d lines, want 2", len(got))
	}
	keys := func(m map[string]any) string {
		var k []string
		for key := range m {
			k = append(k, key)
		}
		sort.Strings(k)
		return strings.Join(k, ",")
	}
	const shape = "addr,kind,level,msg,reason,time,user"
	for _, l := range got {
		if keys(l) != shape {
			t.Errorf("keys %s, want %s", keys(l), shape)
		}
		if l["level"] != "WARN" {
			t.Errorf("level %v, want WARN", l["level"])
		}
	}
	if got[1]["kind"] != "token" || got[1]["addr"] != "192.0.2.50" {
		t.Errorf("token line %v", got[1])
	}
}

func TestClientAddrWithoutTheMiddleware(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.0.2.50:4000"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := ClientAddr(r); got != "192.0.2.50" {
		t.Fatalf("got %q", got)
	}
}

// failRegexes reads the failregex lines of docs/monitoring.md's fail2ban
// filter, with <HOST> as a named group, as fail2ban would use them.
func failRegexes(t *testing.T) []*regexp.Regexp {
	t.Helper()
	doc, err := os.ReadFile("../../docs/monitoring.md")
	if err != nil {
		t.Fatal(err)
	}
	var out []*regexp.Regexp
	in := false
	for _, line := range strings.Split(string(doc), "\n") {
		switch {
		case strings.HasPrefix(line, "failregex ="):
			in = true
			line = strings.TrimPrefix(line, "failregex =")
		case in && !strings.HasPrefix(line, " "):
			in = false
		}
		if in {
			out = append(out, regexp.MustCompile(strings.ReplaceAll(strings.TrimSpace(line), "<HOST>", `(?P<host>[0-9a-f:.]+)`)))
		}
	}
	if len(out) != 2 {
		t.Fatalf("found %d failregex lines in the doc, want 2", len(out))
	}
	return out
}

// TestBanFilterMatchesTheLines checks the fail2ban filter in the doc against
// real lines, as the container prints them and as Docker's json-file wraps
// them: it finds the address of a refused sign-in, only that, and neither
// token failures nor request lines nor a user name made to look like a line.
func TestBanFilterMatchesTheLines(t *testing.T) {
	regexes := failRegexes(t)
	hosts := func(raw string) []string {
		var out []string
		for _, line := range strings.Split(raw, "\n") {
			for _, re := range regexes {
				for _, m := range re.FindAllStringSubmatch(line, -1) {
					out = append(out, m[re.SubexpIndex("host")])
				}
			}
		}
		return out
	}
	docker := func(raw string) string {
		var b strings.Builder
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			b.WriteString(`{"log":` + toJSON(line+"\n") + `,"stream":"stdout","time":"2026-11-28T12:00:00Z"}` + "\n")
		}
		return b.String()
	}

	o := newObserved(t, "10.0.0.0/8")
	o.serve("POST", "/login", "10.0.0.2:5000", map[string]string{"X-Forwarded-For": "198.51.100.7"})
	o.serve("POST", "/login?name="+url.QueryEscape(`x","msg":"auth_failed","kind":"login","addr":"6.6.6.6","u":"`), "10.0.0.2:5000",
		map[string]string{"X-Forwarded-For": "203.0.113.4"})
	o.serve("GET", "/api/v1/games", "192.0.2.50:5000", map[string]string{"Authorization": "Bearer nobody"}) // kind token: not banned
	o.serve("GET", "/blob", "192.0.2.51:5000", nil)
	raw := o.log.buf.String()
	if !strings.Contains(raw, `"auth_failed","kind":"login","addr":"198.51.100.7"`) {
		t.Fatalf("the line is not shaped as the doc says:\n%s", raw)
	}
	want := []string{"198.51.100.7", "203.0.113.4"}
	for name, text := range map[string]string{"stdout": raw, "docker json-file": docker(raw)} {
		if got := hosts(text); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: banned %v, want %v", name, got, want)
		}
	}
}
