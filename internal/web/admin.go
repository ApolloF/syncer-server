package web

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/internal/scrub"
)

// The Trash, Users and Status pages.

// TrashDays is how long a game stays in the trash (docs/design.md).
const TrashDays = 30

type trashRow struct {
	library.GameSummary
	Until time.Time // when cleanup deletes it for good
}

type trashData struct {
	Games []trashRow
	Trash int64
}

func (w *Web) trashPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx, c := r.Context(), caller(sess)
	all, err := w.lib.GameList(ctx, c)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	info, err := w.lib.Info(ctx, c)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	d := trashData{Trash: info.Quota.Trash}
	for _, g := range all {
		if g.Trashed {
			d.Games = append(d.Games, trashRow{GameSummary: g, Until: g.TrashedAt.Add(TrashDays * 24 * time.Hour)})
		}
	}
	w.render(rw, r, http.StatusOK, "trash", view{Title: "Trash", Tab: "trash", Session: sess, Data: d})
}

func (w *Web) restoreGame(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx, c := r.Context(), caller(sess)
	g, err := w.lib.GameByKey(ctx, c, r.PathValue("key"))
	if err == nil {
		err = w.lib.RestoreGame(ctx, c, g.ID)
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	redirect(rw, r, "/games/"+g.Key, "restored")
}

type userRow struct {
	auth.User
	Used int64
}

type usersData struct {
	Users  []userRow
	Invite *shownLink // an invite link, only in the answer that made it
	For    string     // whose invite it is
	Form   newUserForm
}

// newUserForm keeps what was typed into Create a user when it is refused.
type newUserForm struct {
	Name  string
	Role  string
	Quota string
}

const defaultQuotaGB = "10"

func (w *Web) usersPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.renderUsers(rw, r, sess, http.StatusOK, usersData{Form: newUserForm{Role: auth.RoleUser, Quota: defaultQuotaGB}}, "")
}

func (w *Web) renderUsers(rw http.ResponseWriter, r *http.Request, sess *auth.Session, status int, d usersData, errMsg string) {
	users, err := w.auth.Users(r.Context(), sess.UserID)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	for _, u := range users {
		used, _, err := w.lib.Usage(r.Context(), u.ID)
		if err != nil {
			w.fail(rw, r, sess, err)
			return
		}
		d.Users = append(d.Users, userRow{User: u, Used: used})
	}
	w.render(rw, r, status, "users", view{Title: "Users", Tab: "users", Session: sess, Error: errMsg, Data: d})
}

// parseGB reads a quota typed in GB (1 GB = 2^30 bytes, as the pages show
// sizes).
func parseGB(s string) (int64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || v <= 0 || v > 1<<20 {
		return 0, false
	}
	return int64(v * (1 << 30)), true
}

const msgQuota = "The quota is a number of GB, like 10."

func (w *Web) createUser(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	form := newUserForm{Name: r.PostFormValue("name"), Role: r.PostFormValue("role"), Quota: r.PostFormValue("quota")}
	refuse := func(msg string) {
		w.renderUsers(rw, r, sess, http.StatusBadRequest, usersData{Form: form}, msg)
	}
	quota, ok := parseGB(form.Quota)
	if !ok {
		refuse(msgQuota)
		return
	}
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("again") {
		refuse(msgMismatch)
		return
	}
	addr := api.ClientAddr(r)
	id, err := w.auth.CreateUser(r.Context(), addr, sess.UserID, auth.NewUser{Name: form.Name, Role: form.Role, QuotaBytes: quota, Password: pw})
	if errors.Is(err, auth.ErrInvalid) {
		refuse(userMessage(err))
		return
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	if pw != "" {
		redirect(rw, r, "/users", "userexists")
		return
	}
	w.showInvite(rw, r, sess, addr, id, form.Name)
}

func (w *Web) invite(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	id := r.PathValue("id")
	users, err := w.auth.Users(r.Context(), sess.UserID)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	for _, u := range users {
		if u.ID == id {
			w.showInvite(rw, r, sess, api.ClientAddr(r), id, u.Name)
			return
		}
	}
	w.notFound(rw, r, sess)
}

// showInvite makes an invite and shows its link in this answer only.
func (w *Web) showInvite(rw http.ResponseWriter, r *http.Request, sess *auth.Session, addr, id, name string) {
	code, expires, err := w.auth.CreateInvite(r.Context(), addr, sess.UserID, id)
	if errors.Is(err, auth.ErrHasPassword) {
		w.renderUsers(rw, r, sess, http.StatusBadRequest, usersData{Form: newUserForm{Role: auth.RoleUser, Quota: defaultQuotaGB}},
			"That user already has a password.")
		return
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	w.renderUsers(rw, r, sess, http.StatusOK, usersData{
		Invite: &shownLink{URL: w.auth.InviteLink(code), Expires: expires}, For: name,
		Form: newUserForm{Role: auth.RoleUser, Quota: defaultQuotaGB},
	}, "")
}

func (w *Web) setQuota(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	quota, ok := parseGB(r.PostFormValue("quota"))
	if !ok {
		w.renderUsers(rw, r, sess, http.StatusBadRequest, usersData{Form: newUserForm{Role: auth.RoleUser, Quota: defaultQuotaGB}}, msgQuota)
		return
	}
	if err := w.auth.SetQuota(r.Context(), api.ClientAddr(r), sess.UserID, r.PathValue("id"), quota); err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	redirect(rw, r, "/users", "quota")
}

// auditRows is how many audit rows the Status page shows.
const auditRows = 100

type statusData struct {
	Version   string
	Admin     bool // the server-wide facts and the whole audit log
	Facts     library.Facts
	LastScrub time.Time
	Audit     []library.AuditEntry
}

// statusPage shows the server's facts to an admin and the audit log: the
// whole server's to an admin, the own library's to anyone else.
func (w *Web) statusPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx := r.Context()
	d := statusData{Version: w.version, Admin: sess.Role == auth.RoleAdmin}
	scope := sess.UserID
	if d.Admin {
		scope = ""
		var err error
		if d.Facts, err = w.lib.Facts(ctx); err != nil {
			w.fail(rw, r, sess, err)
			return
		}
		if d.LastScrub, err = scrub.LastRun(ctx, w.db); err != nil {
			w.fail(rw, r, sess, err)
			return
		}
	}
	var err error
	if d.Audit, err = w.lib.Audit(ctx, scope, auditRows); err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	w.render(rw, r, http.StatusOK, "status", view{Title: "Status", Tab: "status", Session: sess, Data: d})
}
