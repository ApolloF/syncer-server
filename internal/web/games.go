package web

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strings"
	"unicode"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// pointsPage is how many restore points the Game page lists at a time.
const pointsPage = 50

func caller(sess *auth.Session) library.Caller { return library.Caller{User: sess.UserID} }

type gamesData struct {
	Used, Limit, Trash int64
	Games              []library.GameSummary // the ones outside the trash
	PCs                int
}

func (w *Web) gamesPage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx, c := r.Context(), caller(sess)
	info, err := w.lib.Info(ctx, c)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	all, err := w.lib.GameList(ctx, c)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	d := gamesData{Used: info.Quota.Used, Limit: info.Quota.Limit, Trash: info.Quota.Trash, PCs: len(info.PCs)}
	for _, g := range all {
		if !g.Trashed {
			d.Games = append(d.Games, g)
		}
	}
	w.render(rw, r, http.StatusOK, "games", view{Title: "Games", Tab: "games", Session: sess, Data: d})
}

// point is one row of the Game page.
type point struct {
	protocol.Snapshot
	Latest bool // a PC's head
}

type gameData struct {
	Game         library.GameSummary
	Points       []point
	Next         string // before= of the next page, "" on the last
	ConfirmTrash bool
}

func (w *Web) gamePage(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx, c := r.Context(), caller(sess)
	g, err := w.lib.GameByKey(ctx, c, r.PathValue("key"))
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	page, err := w.lib.Snapshots(ctx, c, g.ID, r.URL.Query().Get("before"), pointsPage)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	heads := map[string]bool{}
	for _, h := range g.Heads {
		heads[h.Snapshot] = true
	}
	d := gameData{Game: g, Next: page.Next, ConfirmTrash: r.URL.Query().Get("confirm") == "trash" && !g.Trashed}
	for _, s := range page.Snapshots {
		d.Points = append(d.Points, point{Snapshot: s, Latest: heads[s.ID]})
	}
	w.render(rw, r, http.StatusOK, "game", view{Title: g.Title(), Tab: "games", Session: sess, Data: d})
}

func (w *Web) trashGame(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx, c := r.Context(), caller(sess)
	g, err := w.lib.GameByKey(ctx, c, r.PathValue("key"))
	if err == nil {
		err = w.lib.TrashGame(ctx, c, g.ID)
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	redirect(rw, r, "/trash", "trashed")
}

func (w *Web) pin(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.pinAction(rw, r, sess, w.lib.PinFromWeb, "pinned")
}

func (w *Web) unpin(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.pinAction(rw, r, sess, w.lib.Unpin, "unpinned")
}

type pinFunc func(ctx context.Context, c library.Caller, id string) error

// pinAction pins or unpins a restore point of the game in the path; a
// point of another game is not found.
func (w *Web) pinAction(rw http.ResponseWriter, r *http.Request, sess *auth.Session, do pinFunc, done string) {
	ctx, c := r.Context(), caller(sess)
	g, sid, err := w.pointOf(r, sess)
	if err == nil {
		err = do(ctx, c, sid)
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	redirect(rw, r, "/games/"+g.Key, done)
}

// pointOf checks that the restore point in the path belongs to the game in
// the path, so a page never acts on a point it did not show.
func (w *Web) pointOf(r *http.Request, sess *auth.Session) (library.GameSummary, string, error) {
	ctx, c := r.Context(), caller(sess)
	g, err := w.lib.GameByKey(ctx, c, r.PathValue("key"))
	if err != nil {
		return g, "", err
	}
	sid := r.PathValue("sid")
	p, err := w.lib.Point(ctx, c, sid)
	if err != nil {
		return g, "", err
	}
	if p.Game != g.ID {
		return g, "", protocol.NewError(protocol.CodeNotFound, "no such restore point")
	}
	return g, sid, nil
}

func (w *Web) zip(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	ctx, c := r.Context(), caller(sess)
	g, sid, err := w.pointOf(r, sess)
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	z, err := w.lib.OpenZip(ctx, c, sid)
	if errors.Is(err, library.ErrDamaged) {
		w.render(rw, r, http.StatusConflict, "message", view{Title: "Damaged restore point", Tab: "games", Session: sess,
			Data: message{Heading: "This restore point can't be downloaded yet",
				Text: "A file of it is damaged on the server. The next PC that still has the file uploads it again; try once that PC has backed up.",
				Back: "/games/" + g.Key}})
		return
	}
	if err != nil {
		w.fail(rw, r, sess, err)
		return
	}
	name := fileName(g.Title()) + " " + z.Snapshot.CommittedAt.UTC().Format("2006-01-02 150405") + ".zip"
	rw.Header().Set("Content-Type", "application/zip")
	rw.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	if _, err := z.WriteTo(rw); err != nil {
		// Headers are gone; the zip is left without its directory, so it
		// does not unpack. The log says which file.
		w.log.Error("zip download failed", "snapshot", sid, "err", err)
	}
}

// fileName keeps letters, digits, spaces and a few marks of a title, so a
// label cannot steer where a browser saves the file.
func fileName(title string) string {
	var b strings.Builder
	for _, r := range title {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '_' || r == '\'' || r == '.' || r == '(' || r == ')':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
		if b.Len() > 100 {
			break
		}
	}
	s := strings.Trim(b.String(), " .")
	if s == "" {
		return "restore point"
	}
	return s
}
