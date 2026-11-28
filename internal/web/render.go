package web

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"math"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/protocol"
)

// view is what every page template gets.
type view struct {
	Title   string
	Tab     string // the nav entry to mark as current
	Session *auth.Session
	CSS     string
	Notice  string // a fixed message after a redirect
	Error   string
	Data    any
}

// parsePages parses each page with the layout. Each page file defines
// "content"; the layout is shared.
func parsePages(funcs template.FuncMap) (map[string]*template.Template, error) {
	base, err := template.New("layout.html").Funcs(funcs).ParseFS(files, "templates/layout.html")
	if err != nil {
		return nil, err
	}
	names, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, name := range names {
		if path.Base(name) == "layout.html" {
			continue
		}
		t, err := template.Must(base.Clone()).ParseFS(files, name)
		if err != nil {
			return nil, err
		}
		pages[strings.TrimSuffix(path.Base(name), ".html")] = t
	}
	return pages, nil
}

// render writes page with status. It renders into a buffer first, so a
// template error answers 500 instead of half a page.
func (w *Web) render(rw http.ResponseWriter, r *http.Request, status int, page string, v view) {
	t, ok := w.pages[page]
	if !ok {
		w.log.Error("no such page template", "page", page)
		http.Error(rw, "server error", http.StatusInternalServerError)
		return
	}
	v.CSS = w.cssURL
	if v.Notice == "" {
		v.Notice = notices[r.URL.Query().Get("done")]
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", v); err != nil {
		w.log.Error("rendering a page failed", "page", page, "err", err)
		http.Error(rw, "server error", http.StatusInternalServerError)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	_, _ = buf.WriteTo(rw)
}

// notices are the messages a redirect can ask for with ?done=; anything
// else shows nothing, so the query cannot put text on a page.
var notices = map[string]string{
	"pinned":     "Pinned. It is kept for a year.",
	"unpinned":   "Unpinned. It is thinned like any other restore point.",
	"trashed":    "Moved to the trash. It stays there for 30 days.",
	"restored":   "Taken out of the trash.",
	"removed":    "PC removed. It can no longer back up here; its restore points stay.",
	"password":   "Password changed. Every other browser is signed out.",
	"quota":      "Quota saved.",
	"userexists": "User created.",
	"deleted":    "Deleted for good. The space is free within a day.",
	"emptied":    "The trash is empty. The space is free within a day.",
	"pointback":  "Restore point brought back. It is pinned, so it stays for a year.",
	"retention":  "Saved. The next cleanup, at 03:00 UTC, keeps restore points that long.",
}

func redirect(rw http.ResponseWriter, r *http.Request, to, done string) {
	if done != "" {
		to += "?done=" + done
	}
	http.Redirect(rw, r, to, http.StatusSeeOther)
}

func (w *Web) notFound(rw http.ResponseWriter, r *http.Request, sess *auth.Session) {
	w.render(rw, r, http.StatusNotFound, "message", view{Title: "Not found", Session: sess,
		Data: message{Heading: "Not found", Text: "There is nothing at this address."}})
}

// message is the data of the plain message page.
type message struct {
	Heading string
	Text    string
	Back    string // a link back, if any
}

// fail answers an error of the library or auth: not found as 404, a
// client mistake as 400 with its message, anything else as 500 without
// detail.
func (w *Web) fail(rw http.ResponseWriter, r *http.Request, sess *auth.Session, err error) {
	var pe *protocol.Error
	switch {
	case errors.As(err, &pe) && pe.Code == protocol.CodeNotFound, errors.Is(err, auth.ErrNotFound):
		w.notFound(rw, r, sess)
	case errors.As(err, &pe) && pe.Status >= 400 && pe.Status < 500:
		w.render(rw, r, pe.Status, "message", view{Title: "That didn't work", Session: sess,
			Data: message{Heading: "That didn't work", Text: sentence(pe.Message)}})
	case errors.Is(err, auth.ErrInvalid):
		w.render(rw, r, http.StatusBadRequest, "message", view{Title: "That didn't work", Session: sess,
			Data: message{Heading: "That didn't work", Text: userMessage(err)}})
	default:
		w.log.Error("page failed", "route", r.Pattern, "err", err)
		w.render(rw, r, http.StatusInternalServerError, "message", view{Title: "Server error", Session: sess,
			Data: message{Heading: "Something went wrong", Text: "The server could not do that. Its log says why."}})
	}
}

// userMessage turns an auth error into a sentence for the page.
func userMessage(err error) string {
	msg := err.Error()
	if errors.Is(err, auth.ErrInvalid) {
		msg = strings.TrimPrefix(msg, auth.ErrInvalid.Error()+": ")
	}
	return sentence(msg)
}

func sentence(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

func (w *Web) funcs() template.FuncMap {
	return template.FuncMap{
		"ago":     func(t time.Time) string { return ago(w.now(), t) },
		"span":    func(t time.Time) string { return span(w.now(), t) },
		"when":    when,
		"day":     day,
		"stamp":   func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"size":    size,
		"percent": percent,
		"plural":  plural,
		"gib":     func(b int64) string { return trimFloat(float64(b) / (1 << 30)) },
	}
}

// when is a time as the pages show it, in the server's time zone (TZ).
func when(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.In(time.Local).Format("2 Jan 2006 15:04")
}

func day(t time.Time) string { return t.In(time.Local).Format("2 Jan 2006") }

// ago is how long before now t was, in the words the mock uses.
func ago(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute") + " ago"
	case d < 24*time.Hour:
		return plural(int(d/time.Hour), "hour") + " ago"
	case d < 48*time.Hour:
		return "yesterday"
	case d < 45*24*time.Hour:
		return plural(int(d/(24*time.Hour)), "day") + " ago"
	case d < 2*365*24*time.Hour:
		return plural(int(d/(30*24*time.Hour)), "month") + " ago"
	default:
		return plural(int(d/(365*24*time.Hour)), "year") + " ago"
	}
}

// span is how long ago t was without "ago", for "Not seen for ...".
func span(now, t time.Time) string {
	if t.IsZero() {
		return "ever"
	}
	s := strings.TrimSuffix(ago(now, t), " ago")
	switch {
	case s == "yesterday":
		return "a day"
	case strings.HasPrefix(s, "1 "):
		return "a " + s[2:]
	}
	return s
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// size is a byte count in the units Windows shows (1 KB = 1024 bytes), so a
// player sees the numbers Explorer and Syncer show.
func size(b int64) string {
	if b < 1024 {
		return plural(int(b), "byte")
	}
	v := float64(b)
	for _, unit := range []string{"KB", "MB", "GB", "TB", "PB"} {
		v /= 1024
		if v < 1024 || unit == "PB" {
			if v < 10 {
				return trimFloat(math.Floor(v*10)/10) + " " + unit
			}
			return fmt.Sprintf("%.0f %s", math.Floor(v), unit)
		}
	}
	return ""
}

func trimFloat(v float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.1f", v), "0"), ".")
}

func percent(used, limit int64) int {
	if limit <= 0 {
		return 0
	}
	return int(min(100, used*100/limit))
}
