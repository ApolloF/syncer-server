package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// The pages that sign a browser in: Setup, Sign in (and its invite form)
// and the password on Settings.

const (
	msgRateLimited = "Too many tries. Wait a minute and try again."
	msgMismatch    = "The two passwords are not the same."
)

// accountForm is the data of the Setup, Sign in and invite pages. It never
// carries a password or token back into a page.
type accountForm struct {
	Name      string
	Code      string // the invite code, on the invite page
	SetupOpen bool   // Sign in links to Setup while no user exists
}

// limitForm bounds the body of a form posted without a session, before the
// handler parses it.
func limitForm(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, maxFormBytes)
}

func (w *Web) home(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if sess != nil {
		http.Redirect(rw, r, "/games", http.StatusSeeOther)
		return
	}
	open, err := w.auth.SetupOpen(r.Context())
	if err != nil {
		w.fail(rw, r, nil, err)
		return
	}
	if open {
		http.Redirect(rw, r, "/setup", http.StatusSeeOther)
		return
	}
	http.Redirect(rw, r, "/signin", http.StatusSeeOther)
}

func (w *Web) setupPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.render(rw, r, http.StatusOK, "setup", view{Title: "Set up", Session: sess, Data: accountForm{}})
}

func (w *Web) setupPost(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	limitForm(rw, r)
	name := r.PostFormValue("name")
	again := func(status int, msg string) {
		w.render(rw, r, status, "setup", view{Title: "Set up", Session: sess, Error: msg, Data: accountForm{Name: name}})
	}
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("again") {
		again(http.StatusBadRequest, msgMismatch)
		return
	}
	token, err := w.auth.Setup(r.Context(), api.ClientAddr(r), r.PostFormValue("token"), name, pw)
	switch {
	case err == nil:
		http.SetCookie(rw, w.auth.SessionCookie(token))
		http.Redirect(rw, r, "/games", http.StatusSeeOther)
	case errors.Is(err, auth.ErrRateLimited):
		again(http.StatusTooManyRequests, msgRateLimited)
	case errors.Is(err, auth.ErrBadSetupToken):
		again(http.StatusForbidden, "That is not the setup token. The server printed it to its log at start.")
	case errors.Is(err, auth.ErrSetupDone):
		w.notFound(rw, r, sess)
	case errors.Is(err, auth.ErrInvalid):
		again(http.StatusBadRequest, userMessage(err))
	default:
		w.fail(rw, r, sess, err)
	}
}

func (w *Web) signinPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if sess != nil {
		http.Redirect(rw, r, "/games", http.StatusSeeOther)
		return
	}
	open, err := w.auth.SetupOpen(r.Context())
	if err != nil {
		w.fail(rw, r, nil, err)
		return
	}
	w.render(rw, r, http.StatusOK, "signin", view{Title: "Sign in", Data: accountForm{SetupOpen: open}})
}

func (w *Web) signinPost(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	limitForm(rw, r)
	name := r.PostFormValue("name")
	token, err := w.auth.Login(r.Context(), api.ClientAddr(r), name, r.PostFormValue("password"))
	again := func(status int, msg string) {
		w.render(rw, r, status, "signin", view{Title: "Sign in", Session: sess, Error: msg, Data: accountForm{Name: name}})
	}
	switch {
	case err == nil:
		http.SetCookie(rw, w.auth.SessionCookie(token))
		http.Redirect(rw, r, "/games", http.StatusSeeOther)
	case errors.Is(err, auth.ErrRateLimited):
		again(http.StatusTooManyRequests, msgRateLimited)
	case errors.Is(err, auth.ErrLoginFailed):
		again(http.StatusUnauthorized, "Wrong name or password.")
	default:
		w.fail(rw, r, sess, err)
	}
}

func (w *Web) signout(rw http.ResponseWriter, r *http.Request, _ *auth.Session) {
	if c, err := r.Cookie(w.auth.CookieName()); err == nil {
		if err := w.auth.Logout(r.Context(), api.ClientAddr(r), c.Value); err != nil {
			w.log.Error("sign out failed", "err", err)
		}
	}
	http.SetCookie(rw, w.auth.ClearCookie())
	http.Redirect(rw, r, "/signin", http.StatusSeeOther)
}

// invitePage is the form an invited user sets their password on. The code
// is checked only when the form is sent, so this page tells nothing about
// whether a code is good.
func (w *Web) invitePage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.render(rw, r, http.StatusOK, "invite", view{Title: "Set your password", Session: sess,
		Data: accountForm{Code: r.PathValue("code")}})
}

func (w *Web) invitePost(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	limitForm(rw, r)
	code := r.PostFormValue("code")
	again := func(status int, msg string) {
		w.render(rw, r, status, "invite", view{Title: "Set your password", Session: sess, Error: msg, Data: accountForm{Code: code}})
	}
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("again") {
		again(http.StatusBadRequest, msgMismatch)
		return
	}
	token, err := w.auth.AcceptInvite(r.Context(), api.ClientAddr(r), code, pw)
	switch {
	case err == nil:
		http.SetCookie(rw, w.auth.SessionCookie(token))
		http.Redirect(rw, r, "/games", http.StatusSeeOther)
	case errors.Is(err, auth.ErrRateLimited):
		again(http.StatusTooManyRequests, msgRateLimited)
	case errors.Is(err, auth.ErrBadCode):
		again(http.StatusBadRequest, "This invite link is wrong, used or expired. Ask the server's admin for a new one.")
	case errors.Is(err, auth.ErrInvalid):
		again(http.StatusBadRequest, userMessage(err))
	default:
		w.fail(rw, r, sess, err)
	}
}

func (w *Web) settingsPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.renderSettings(rw, r, sess, http.StatusOK, "")
}

type settingsData struct {
	KeepDays, MinDays, MaxDays int
}

func (w *Web) renderSettings(rw http.ResponseWriter, r *http.Request, sess *auth.Session, status int, errMsg string) {
	info, err := w.lib.Info(r.Context(), caller(sess))
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	d := settingsData{KeepDays: info.Retention.KeepDays, MinDays: library.MinKeepDays, MaxDays: library.MaxKeepDays}
	w.render(rw, r, status, "settings", view{Title: "Settings", Tab: "settings", Session: sess, Error: errMsg, Data: d})
}

func (w *Web) setRetention(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	days, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("days")))
	if err != nil {
		days = -1
	}
	err = w.lib.SetKeepDays(r.Context(), caller(sess), days)
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.Code == protocol.CodeInvalid {
		w.renderSettings(rw, r, sess, http.StatusBadRequest, sentence(pe.Message))
		return
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	redirect(rw, r, "/settings", "retention")
}

func (w *Web) changePassword(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("again") {
		w.renderSettings(rw, r, sess, http.StatusBadRequest, msgMismatch)
		return
	}
	token, err := w.auth.ChangePassword(r.Context(), api.ClientAddr(r), sess.UserID, r.PostFormValue("current"), pw)
	switch {
	case err == nil:
		http.SetCookie(rw, w.auth.SessionCookie(token))
		redirect(rw, r, "/settings", "password")
	case errors.Is(err, auth.ErrLoginFailed):
		w.renderSettings(rw, r, sess, http.StatusBadRequest, "The current password is wrong, or there were too many tries. Wait a few minutes if so.")
	case errors.Is(err, auth.ErrInvalid):
		w.renderSettings(rw, r, sess, http.StatusBadRequest, userMessage(err))
	default:
		w.fail(rw, r, sess, err)
	}
}
