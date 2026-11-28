// Package web serves the server's web pages: Setup, Sign in, Games, Game,
// PCs, Trash, Settings, Users and Status.
//
// Pages are rendered on the server with html/template, so every label and
// name is escaped, and every main action is a plain form post that works
// without JavaScript. The session, the per-session form token and the
// Origin check are internal/api's (Session, Forms, SetupOnly); this package
// adds no second mechanism. Responses carry a Content-Security-Policy that
// allows no inline script or style.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"

	_ "time/tzdata" // TZ works in the distroless image, which has no zoneinfo
)

//go:embed templates/*.html static/app.css
var files embed.FS

// maxFormBytes bounds a form body of a page without a session (sign in,
// setup, invite); api.Forms bounds the others.
const maxFormBytes = 64 << 10

// Options configures the pages.
type Options struct {
	Auth    *auth.Service
	Library *library.Service
	DB      *db.DB // for the Status page's facts
	// Retention is the retention job, for its last run and its clock check
	// on the Status page; nil leaves them out.
	Retention Retention
	Logger    *slog.Logger // nil discards
	Version   string
	Now       func() time.Time // nil is time.Now
}

// Retention is what the Status page asks the retention job.
type Retention interface {
	LastRun(ctx context.Context) (time.Time, error)
	Check(ctx context.Context) error
}

// Web serves the pages.
type Web struct {
	auth    *auth.Service
	lib     *library.Service
	db      *db.DB
	ret     Retention
	log     *slog.Logger
	version string
	now     func() time.Time
	pages   map[string]*template.Template
	css     []byte
	cssURL  string
}

// New parses the templates and returns the pages.
func New(o Options) (*Web, error) {
	w := &Web{auth: o.Auth, lib: o.Library, db: o.DB, ret: o.Retention, log: o.Logger, version: o.Version, now: o.Now}
	if w.log == nil {
		w.log = slog.New(slog.DiscardHandler)
	}
	if w.now == nil {
		w.now = time.Now
	}
	if w.version == "" {
		w.version = "dev"
	}
	css, err := fs.ReadFile(files, "static/app.css")
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(css)
	w.css, w.cssURL = css, "/static/app.css?v="+hex.EncodeToString(sum[:6])
	if w.pages, err = parsePages(w.funcs()); err != nil {
		return nil, err
	}
	return w, nil
}

// access says who may open a route.
type access int

const (
	public   access = iota // anyone
	setup                  // only while no user exists; 404 afterwards
	signedIn               // a session
	admin                  // a session of an admin
)

// route is one entry of the route table; web_test.go walks it.
type route struct {
	pattern string
	access  access
	handler func(http.ResponseWriter, *http.Request, *auth.Session)
}

func (w *Web) routes() []route {
	return []route{
		{"GET /{$}", public, w.home},
		{"GET /setup", setup, w.setupPage},
		{"POST /setup", setup, w.setupPost},
		{"GET /signin", public, w.signinPage},
		{"POST /signin", public, w.signinPost},
		{"POST /signout", signedIn, w.signout},
		{"GET /invite/{code}", public, w.invitePage},
		{"POST /invite", public, w.invitePost},

		{"GET /games", signedIn, w.gamesPage},
		{"GET /games/{key}", signedIn, w.gamePage},
		{"POST /games/{key}/trash", signedIn, w.trashGame},
		{"POST /games/{key}/points/{sid}/pin", signedIn, w.pin},
		{"POST /games/{key}/points/{sid}/unpin", signedIn, w.unpin},
		{"GET /games/{key}/points/{sid}/zip", signedIn, w.zip},

		{"GET /pcs", signedIn, w.pcsPage},
		{"POST /pcs/pair", signedIn, w.pair},
		{"POST /pcs/{id}/remove", signedIn, w.removePC},

		{"GET /trash", signedIn, w.trashPage},
		{"POST /trash/{key}/restore", signedIn, w.restoreGame},
		{"POST /trash/{key}/delete", signedIn, w.deleteGame},
		{"POST /trash/points/{sid}/restore", signedIn, w.restoreExpired},
		{"POST /trash/points/{sid}/delete", signedIn, w.deleteExpired},
		{"POST /trash/empty", signedIn, w.emptyTrash},

		{"GET /settings", signedIn, w.settingsPage},
		{"POST /settings/password", signedIn, w.changePassword},
		{"POST /settings/retention", signedIn, w.setRetention},

		{"GET /users", admin, w.usersPage},
		{"POST /users", admin, w.createUser},
		{"POST /users/{id}/invite", admin, w.invite},
		{"POST /users/{id}/quota", admin, w.setQuota},

		{"GET /status", signedIn, w.statusPage},
	}
}

// Handler serves the pages and the stylesheet. Mount it at "/" next to
// /api/v1/.
func (w *Web) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range w.routes() {
		mux.Handle(rt.pattern, w.guard(rt))
	}
	mux.HandleFunc("GET /static/app.css", w.serveCSS)
	mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		w.notFound(rw, r, sessionOf(r))
	})
	var h http.Handler = mux
	h = api.Forms(w.auth)(h)
	h = api.Session(w.auth, w.log)(h)
	return headers(h)
}

// guard runs a route's handler only for the access it needs: without a
// session a page sends the browser to Sign in, a non-admin gets 404 for an
// admin page, and setup pages are 404 once setup is done.
func (w *Web) guard(rt route) http.Handler {
	h := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		sess := sessionOf(r)
		switch rt.access {
		case signedIn, admin:
			if sess == nil {
				http.Redirect(rw, r, "/signin", http.StatusSeeOther)
				return
			}
			if rt.access == admin && sess.Role != auth.RoleAdmin {
				w.notFound(rw, r, sess)
				return
			}
		}
		rt.handler(rw, r, sess)
	})
	if rt.access == setup {
		return api.SetupOnly(w.auth, w.log)(h)
	}
	return h
}

func sessionOf(r *http.Request) *auth.Session {
	if s, ok := api.SessionOf(r); ok {
		return &s
	}
	return nil
}

// headers sets the security headers of every page: no inline script or
// style, no framing, no referrer to other sites (an invite code is in its
// page's path), and no caching (a pairing or invite link is shown once).
// The referrer policy must not be no-referrer: under it browsers send
// "Origin: null" with a form post, and api.Forms refuses every form.
func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (w *Web) serveCSS(rw http.ResponseWriter, _ *http.Request) {
	rw.Header().Set("Content-Type", "text/css; charset=utf-8")
	rw.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = rw.Write(w.css)
}
