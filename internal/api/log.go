package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// RequestOptions configures Requests.
type RequestOptions struct {
	Logger *slog.Logger // nil discards
	// TrustedProxies are the networks whose X-Forwarded-For is believed.
	// Empty trusts no one, and the address is the peer's.
	TrustedProxies []netip.Prefix
	// Observe is told of every finished request: its route and status.
	Observe func(route string, status int)
}

// request is what the middleware keeps for one request: the address and id
// it made, and the user and PC the auth middleware found.
type request struct {
	addr, id string
	user, pc string
}

type requestKey struct{}

// Requests is the outermost middleware: it settles the client address (see
// ClientAddr), gives the request an id (sent back as X-Request-Id; an id
// from the client is never used) and writes one "request" log line when the
// request is done, with method, route, status, bytes, ms, addr, user, pc and
// request_id. The path and query are not logged: they can hold ids. The
// route is the matched pattern, never the raw path.
func Requests(o RequestOptions) func(http.Handler) http.Handler {
	log := orDiscard(o.Logger)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			req := &request{addr: resolveAddr(r, o.TrustedProxies), id: newRequestID()}
			r = r.WithContext(context.WithValue(r.Context(), requestKey{}, req))
			w.Header().Set("X-Request-Id", req.id)
			rec := &recorder{ResponseWriter: w}
			defer func() {
				// r is the request the mux saw, so its Pattern is the route.
				route := r.Pattern
				if route == "" {
					route = "unmatched"
				}
				status := rec.status()
				if o.Observe != nil {
					o.Observe(route, status)
				}
				level := slog.LevelInfo
				if status >= 500 {
					level = slog.LevelError
				}
				log.Log(r.Context(), level, "request",
					"method", r.Method, "route", route, "status", status, "bytes", rec.bytes,
					"ms", float64(time.Since(start).Microseconds())/1000,
					"addr", req.addr, "user", req.user, "pc", req.pc, "request_id", req.id)
			}()
			next.ServeHTTP(rec, r)
		})
	}
}

// noteActor tells the request log who the request is from.
func noteActor(r *http.Request, user, pc string) {
	if req, ok := r.Context().Value(requestKey{}).(*request); ok {
		req.user, req.pc = user, pc
	}
}

// ClientAddr is the address a request came from, for limits, the audit and
// the auth_failed lines: the peer's, or with Requests in front and a trusted
// peer, the one X-Forwarded-For names. Everything that records an address
// calls this; none may read RemoteAddr or the header itself.
func ClientAddr(r *http.Request) string {
	if req, ok := r.Context().Value(requestKey{}).(*request); ok {
		return req.addr
	}
	return peerAddr(r)
}

func peerAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// resolveAddr applies the trusted-proxy rule: X-Forwarded-For counts only
// when the peer is a trusted proxy. The header is then read from the right,
// where the proxies we trust append, and the first address that is not a
// trusted proxy is the client; anything to its left was written by the
// client and is never used. A hop that is not an address ends the walk at
// the hop before it. The result is always a parsed, canonical address, so a
// forged header cannot put other text into a log line.
func resolveAddr(r *http.Request, trusted []netip.Prefix) string {
	peer, err := netip.ParseAddr(peerAddr(r))
	if err != nil {
		return peerAddr(r)
	}
	cur := normalize(peer)
	if !contains(trusted, cur) {
		return cur.String()
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, ok := parseHop(hops[i])
		if !ok {
			return cur.String()
		}
		if !contains(trusted, hop) {
			return hop.String()
		}
		cur = hop
	}
	return cur.String()
}

func contains(nets []netip.Prefix, a netip.Addr) bool {
	for _, n := range nets {
		if n.Contains(a) {
			return true
		}
	}
	return false
}

// normalize drops an IPv4-in-IPv6 form and an IPv6 zone, so one address has
// one spelling.
func normalize(a netip.Addr) netip.Addr { return a.Unmap().WithZone("") }

// parseHop reads one X-Forwarded-For entry: an address, with or without a
// port or brackets.
func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil {
		return normalize(a), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return normalize(ap.Addr()), true
	}
	if t := strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"); t != s {
		if a, err := netip.ParseAddr(t); err == nil {
			return normalize(a), true
		}
	}
	return netip.Addr{}, false
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails on the platforms we run on
	return hex.EncodeToString(b[:])
}

// recorder remembers a response's status and size.
type recorder struct {
	http.ResponseWriter
	code  int
	bytes int64
}

func (w *recorder) status() int {
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}

func (w *recorder) WriteHeader(code int) {
	if w.code == 0 && code >= 200 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recorder) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// ReadFrom keeps the file-to-socket copy of the real writer when it has one.
func (w *recorder) ReadFrom(src io.Reader) (int64, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	var n int64
	var err error
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(src)
	} else {
		n, err = io.Copy(struct{ io.Writer }{w.ResponseWriter}, src)
	}
	w.bytes += n
	return n, err
}

// Unwrap lets http.ResponseController reach the real writer (Flush, deadlines).
func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush sends buffered output when the real writer can.
func (w *recorder) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }
