package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/protocol"
)

type libraryKey struct{}
type sessionKey struct{}

// maxFormBytes bounds a web form body (the forms are a few fields).
const maxFormBytes = 64 << 10

// clientAddr is the address a request came from, for limits and the audit.
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ClientAddr is the address a request came from, as the API and the web
// pages record it.
func ClientAddr(r *http.Request) string { return clientAddr(r) }

func orDiscard(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return log
}

// requireLibrary derives the library from the PC token, the only place that does:
// a handler gets its user and PC from LibraryOf, never from the request. A
// missing, unknown or removed token answers 401 before the handler runs.
func requireLibrary(svc *auth.Service, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearer(r)
		if !ok {
			writeError(w, protocol.CodeUnauthorized, "this needs a PC token")
			return
		}
		pc, err := svc.PC(r.Context(), token)
		if errors.Is(err, auth.ErrUnauthorized) {
			log.Warn("auth_failed", "kind", "token", "addr", clientAddr(r), "route", r.Pattern)
			writeError(w, protocol.CodeUnauthorized, "this PC is not paired with the server")
			return
		}
		if err != nil {
			log.Error("token check failed", "err", err)
			writeProtocolError(w, &protocol.Error{Status: http.StatusInternalServerError, Code: codeInternal, Message: "server error"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), libraryKey{}, pc)))
	})
}

// LibraryOf returns the PC, and so the library, the library middleware
// found for r.
func LibraryOf(r *http.Request) (auth.PC, bool) {
	pc, ok := r.Context().Value(libraryKey{}).(auth.PC)
	return pc, ok
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(prefix):]), true
}

// Session attaches the browser's session, if its cookie names a live one,
// and sends the cookie again when the session slid. Pages that need a
// signed-in user check SessionOf.
func Session(svc *auth.Service, log *slog.Logger) func(http.Handler) http.Handler {
	log = orDiscard(log)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := r.Cookie(svc.CookieName())
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			sess, refreshed, err := svc.Session(r.Context(), c.Value)
			switch {
			case errors.Is(err, auth.ErrNoSession):
				http.SetCookie(w, svc.ClearCookie())
				next.ServeHTTP(w, r)
				return
			case err != nil:
				log.Error("session check failed", "err", err)
				http.Error(w, "server error", http.StatusInternalServerError)
				return
			}
			if refreshed {
				http.SetCookie(w, svc.SessionCookie(c.Value))
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess)))
		})
	}
}

// SessionOf returns the session the Session middleware found for r.
func SessionOf(r *http.Request) (auth.Session, bool) {
	sess, ok := r.Context().Value(sessionKey{}).(auth.Session)
	return sess, ok
}

// Forms guards every web request that changes something (any method but
// GET and HEAD): its Origin must be the public URL's, and with a session
// its "csrf" form field must be the session's form token. It runs after
// Session. A request without Origin is refused too.
func Forms(svc *auth.Service) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				next.ServeHTTP(w, r)
				return
			}
			if r.Header.Get("Origin") != svc.Origin() {
				http.Error(w, "This form came from another site.", http.StatusForbidden)
				return
			}
			if sess, ok := SessionOf(r); ok {
				r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
				if !sess.CheckForm(r.PostFormValue("csrf")) {
					http.Error(w, "This form has expired. Go back, reload the page and try again.", http.StatusForbidden)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// SetupOnly serves next while setup is open and answers 404 once any user
// exists.
func SetupOnly(svc *auth.Service, log *slog.Logger) func(http.Handler) http.Handler {
	log = orDiscard(log)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			open, err := svc.SetupOpen(r.Context())
			if err != nil {
				log.Error("setup check failed", "err", err)
				http.Error(w, "server error", http.StatusInternalServerError)
				return
			}
			if !open {
				http.NotFound(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
