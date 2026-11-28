package web

import (
	"errors"
	"net/http"
	"time"

	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/library"
)

// activeWithin is how recently a PC must have been seen to show as Active:
// the same 60 days after which its head no longer keeps a game out of the
// trash.
const activeWithin = library.HeadFresh

// shownLink is a link shown once, with when it stops working.
type shownLink struct {
	URL     string
	Expires time.Time
}

type pcRow struct {
	library.PCSummary
	Active bool
}

type pcsData struct {
	PCs     []pcRow
	Link    *shownLink // the pairing link, only in the answer that made it
	Confirm *pcRow     // the PC whose removal is being confirmed
}

func (w *Web) pcsPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.renderPCs(rw, r, sess, nil)
}

func (w *Web) renderPCs(rw http.ResponseWriter, r *http.Request, sess *auth.Session, link *shownLink) {
	list, err := w.lib.PCList(r.Context(), caller(sess))
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	d := pcsData{Link: link}
	now := w.now()
	remove := r.URL.Query().Get("remove")
	for _, p := range list {
		row := pcRow{PCSummary: p, Active: now.Sub(p.LastSeen) < activeWithin}
		d.PCs = append(d.PCs, row)
		if link == nil && remove != "" && p.ID == remove {
			d.Confirm = &row
		}
	}
	w.render(rw, r, http.StatusOK, "pcs", view{Title: "PCs", Tab: "pcs", Session: sess, Data: d})
}

// pair makes a pairing link and shows it in this answer only: the server
// keeps just its hash, so no later page can show it again.
func (w *Web) pair(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	code, expires, err := w.auth.CreatePairCode(r.Context(), api.ClientAddr(r), sess.UserID)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	w.renderPCs(rw, r, sess, &shownLink{URL: w.auth.PairLink(code), Expires: expires})
}

func (w *Web) removePC(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	err := w.auth.RemovePC(r.Context(), api.ClientAddr(r), sess.UserID, r.PathValue("id"), "web")
	if errors.Is(err, auth.ErrNotFound) {
		w.notFound(rw, r, sess)
		return
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	redirect(rw, r, "/pcs", "removed")
}
