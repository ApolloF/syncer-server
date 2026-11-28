package web

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
)

// TestRouteTable walks the routes: every page but the public ones sends a
// browser without a session to Sign in, and changes nothing; admin pages
// are 404 for a user; setup pages are 404 once a user exists.
func TestRouteTable(t *testing.T) {
	e := newEnv(t)
	w, err := New(Options{Auth: e.auth, Library: e.lib, DB: e.db, Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	publicOK := map[string]bool{"GET /{$}": true, "GET /signin": true, "POST /signin": true, "GET /invite/{code}": true, "POST /invite": true}
	for _, rt := range w.routes() {
		if rt.access == public && !publicOK[rt.pattern] {
			t.Errorf("%s is public; only sign in, invite and / may be", rt.pattern)
		}
	}
	root := e.admin()
	user := e.user(root, "sam")
	anon := e.anon()
	fill := strings.NewReplacer("{key}", strings.Repeat("a", 32), "{sid}", "20261128T120000Z-00000000", "{id}", "x", "{code}", "x", "{$}", "")
	for _, rt := range w.routes() {
		method, path, _ := strings.Cut(rt.pattern, " ")
		path = fill.Replace(path)
		do := func(b *browser) int {
			if method == http.MethodGet {
				return b.get(path).Code
			}
			return b.post(path, nil).Code
		}
		switch rt.access {
		case signedIn, admin:
			if rec := anon.send(newReq(method, path)); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin" {
				t.Errorf("%s without a session: %d %q, want a redirect to /signin", rt.pattern, rec.Code, rec.Header().Get("Location"))
			}
			if rt.access == admin {
				if code := do(user); code != http.StatusNotFound {
					t.Errorf("%s as a user: %d, want 404", rt.pattern, code)
				}
			}
		case setup:
			if code := do(anon); code != http.StatusNotFound {
				t.Errorf("%s after setup: %d, want 404", rt.pattern, code)
			}
		}
	}
	if n := e.count(`SELECT count(*) FROM users`); n != 2 {
		t.Fatalf("%d users after the walk, want 2", n)
	}
}

func newReq(method, path string) *http.Request {
	r, _ := http.NewRequest(method, path, strings.NewReader(""))
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

// TestSetupAndSignIn does the first two pages with plain forms: setup once,
// sign out, sign in, a wrong password.
func TestSetupAndSignIn(t *testing.T) {
	e := newEnv(t)
	b := e.anon()
	wantRedirect(t, b.get("/"), "/setup")
	wantStatus(t, b.get("/setup"), http.StatusOK)
	rec := b.post("/setup", url.Values{"token": {"wrong token, long enough"}, "name": {"alex"}, "password": {password}, "again": {password}})
	wantStatus(t, rec, http.StatusForbidden)
	if strings.Contains(rec.Body.String(), password) {
		t.Fatal("the setup page sent the password back")
	}
	wantRedirect(t, b.post("/setup", url.Values{"token": {setupToken}, "name": {"alex"}, "password": {password}, "again": {password}}), "/games")
	wantStatus(t, b.get("/games"), http.StatusOK)
	wantStatus(t, b.get("/setup"), http.StatusNotFound)

	wantRedirect(t, b.post("/signout", nil), "/signin")
	if b.cookie != nil {
		t.Fatal("sign out left the cookie")
	}
	wantRedirect(t, b.get("/games"), "/signin")
	rec = b.post("/signin", url.Values{"name": {"alex"}, "password": {"not the password"}})
	wantStatus(t, rec, http.StatusUnauthorized)
	if !strings.Contains(rec.Body.String(), "Wrong name or password.") {
		t.Fatalf("no uniform message:\n%s", rec.Body)
	}
	wantRedirect(t, b.post("/signin", url.Values{"name": {"alex"}, "password": {password}}), "/games")
	wantStatus(t, b.get("/games"), http.StatusOK)
}

// TestPagesWithoutJS opens each signed-in page and does its main action as
// a plain form post or link, and checks that no page holds a script or an
// inline style (the CSP would block them).
func TestPagesWithoutJS(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	c := admin.pc("DESKTOP")
	first := e.backup(c, "stardew", "Stardew Valley", map[string]string{"Saves/Farm_1/Farm_1": "farm one"})
	e.backup(c, "stardew", "Stardew Valley", map[string]string{"Saves/Farm_1/Farm_1": "farm two"})

	for _, p := range []string{"/games", gameURL("stardew"), "/pcs", "/trash", "/settings", "/users", "/status"} {
		rec := admin.get(p)
		wantStatus(t, rec, http.StatusOK)
		body := rec.Body.String()
		if strings.Contains(body, "<script") || strings.Contains(body, "style=") || strings.Contains(body, " on") && strings.Contains(body, "onclick") {
			t.Errorf("%s has script or inline style", p)
		}
		if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s lacks the security headers", p)
		}
	}
	for _, p := range []string{"/signin", "/invite/abc"} {
		wantStatus(t, e.anon().get(p), http.StatusOK)
	}

	// Game: pin, unpin, download, move to trash.
	pin := gameURL("stardew") + "/points/" + first.ID
	wantRedirect(t, admin.post(pin+"/pin", nil), gameURL("stardew")+"?done=pinned")
	if n := e.count(`SELECT pinned FROM snapshots WHERE id = ?`, first.ID); n != 1 {
		t.Fatal("not pinned")
	}
	if !strings.Contains(admin.get(gameURL("stardew")).Body.String(), "Pinned · a year") {
		t.Fatal("the Game page does not show the pin")
	}
	wantRedirect(t, admin.post(pin+"/unpin", nil), gameURL("stardew")+"?done=unpinned")
	if n := e.count(`SELECT pinned FROM snapshots WHERE id = ?`, first.ID); n != 0 {
		t.Fatal("not unpinned")
	}
	wantStatus(t, admin.get(pin+"/zip"), http.StatusOK)
	if !strings.Contains(admin.get(gameURL("stardew")+"?confirm=trash").Body.String(), `action="`+gameURL("stardew")+`/trash"`) {
		t.Fatal("no confirm form for the trash")
	}
	wantRedirect(t, admin.post(gameURL("stardew")+"/trash", nil), "/trash?done=trashed")
	if strings.Contains(admin.get("/games").Body.String(), "Stardew Valley") {
		t.Fatal("a trashed game is on the Games page")
	}
	// Trash: restore.
	if !strings.Contains(admin.get("/trash").Body.String(), "Stardew Valley") {
		t.Fatal("the trashed game is not on the Trash page")
	}
	wantRedirect(t, admin.post("/trash/"+blobstore.GameKey("stardew")+"/restore", nil), gameURL("stardew")+"?done=restored")
	if n := e.count(`SELECT trashed FROM games WHERE id = 'stardew'`); n != 0 {
		t.Fatal("still in the trash")
	}

	// PCs: pair (TestPairLinkShownOnce), remove with a confirm step.
	if !strings.Contains(admin.get("/pcs?remove="+c.PC).Body.String(), `action="/pcs/`+c.PC+`/remove"`) {
		t.Fatal("no confirm form for removing a PC")
	}
	wantRedirect(t, admin.post("/pcs/"+c.PC+"/remove", nil), "/pcs?done=removed")
	if n := e.count(`SELECT count(*) FROM pcs WHERE id = ? AND removed <> 0`, c.PC); n != 1 {
		t.Fatal("the PC is not removed")
	}
	if _, err := e.auth.PC(ctx, "whatever"); err == nil {
		t.Fatal("a bad token passed")
	}

	// Users: create with a password, set a quota.
	wantRedirect(t, admin.post("/users", url.Values{"name": {"sam"}, "role": {"user"}, "quota": {"5"}, "password": {password}, "again": {password}}), "/users?done=userexists")
	var samID string
	if err := e.db.QueryRowContext(ctx, `SELECT id FROM users WHERE name = 'sam'`).Scan(&samID); err != nil {
		t.Fatal(err)
	}
	wantRedirect(t, admin.post("/users/"+samID+"/quota", url.Values{"quota": {"2.5"}}), "/users?done=quota")
	if n := e.count(`SELECT quota_bytes FROM users WHERE id = ?`, samID); n != 5<<29 {
		t.Fatalf("quota %d, want 2.5 GB", n)
	}
	wantStatus(t, admin.post("/users/"+samID+"/quota", url.Values{"quota": {"lots"}}), http.StatusBadRequest)

	// Settings: change the password; the old one stops working.
	wantStatus(t, admin.post("/settings/password", url.Values{"current": {"wrong one!"}, "password": {"a new password here"}, "again": {"a new password here"}}), http.StatusBadRequest)
	wantRedirect(t, admin.post("/settings/password", url.Values{"current": {password}, "password": {"a new password here"}, "again": {"a new password here"}}), "/settings?done=password")
	wantStatus(t, admin.get("/settings"), http.StatusOK) // the new cookie works
	if _, err := e.auth.Login(ctx, "192.0.2.50", "alex", password); err == nil {
		t.Fatal("the old password still works")
	}

	// Status: the audit log shows what happened.
	body := admin.get("/status").Body.String()
	for _, want := range []string{"pc_removed", "password_changed", "game_trashed", "Damaged files"} {
		if !strings.Contains(body, want) {
			t.Errorf("Status lacks %q", want)
		}
	}
}

// TestPairLinkShownOnce: the link is in the answer to the form post only;
// it works once with Syncer's pair call.
func TestPairLinkShownOnce(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	rec := admin.post("/pcs/pair", nil)
	wantStatus(t, rec, http.StatusOK)
	m := linkRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("no pairing link:\n%s", rec.Body)
	}
	code := m[1]
	for _, p := range []string{"/pcs", "/games", "/status"} {
		if strings.Contains(admin.get(p).Body.String(), code) {
			t.Fatalf("%s shows the pairing code again", p)
		}
	}
	if e.count(`SELECT count(*) FROM pair_codes WHERE hash = ?`, code) != 0 {
		t.Fatal("the code is stored in clear")
	}
	if _, err := e.auth.Pair(ctx, "192.0.2.3", code, auth.Device{Name: "LAPTOP"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.Pair(ctx, "192.0.2.3", code, auth.Device{Name: "LAPTOP"}); err == nil {
		t.Fatal("the link worked twice")
	}
	if !strings.Contains(admin.get("/pcs").Body.String(), "LAPTOP") {
		t.Fatal("the paired PC is not listed")
	}
}

// TestZipHashes: a restore point's zip unpacks to the manifest's files,
// byte for byte, with their mtimes.
func TestZipHashes(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	c := admin.pc("DESKTOP")
	files := map[string]string{
		"Saves/Farm_1/Farm_1":             strings.Repeat("crops and cows ", 5000),
		"Saves/Farm_1/SaveGameInfo":       "info",
		"Saves/Farm_1/Ünïcødé name.dat":   "\x00\x01\x02 binary",
		"startup_preferences":             "",
		"deep/a/b/c/d/e/f/g/h/i/file.bin": string(bytes.Repeat([]byte{0xff, 0x00}, 70000)),
	}
	snap := e.backup(c, "stardew", "Stardew <Valley>", files)
	rec := admin.get(gameURL("stardew") + "/points/" + snap.ID + "/zip")
	wantStatus(t, rec, http.StatusOK)
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("content type %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") || strings.ContainsAny(cd, "<>/\\") {
		t.Fatalf("content disposition %q", cd)
	}
	data, _ := e.lib.Manifest(ctx, c, snap.ID)
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		got[f.Name] = hex.EncodeToString(sum[:])
		if want := e.clock.Now().Add(-2 * time.Hour); f.Modified.Sub(want).Abs() > time.Hour {
			t.Errorf("%s mtime %v", f.Name, f.Modified)
		}
	}
	if len(got) != len(files) {
		t.Fatalf("%d entries, want %d", len(got), len(files))
	}
	for p, content := range files {
		sum := sha256.Sum256([]byte(content))
		if got[p] != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: hash %s, want %x", p, got[p], sum)
		}
		if !bytes.Contains(data, []byte(hex.EncodeToString(sum[:]))) {
			t.Errorf("%s: hash not in the manifest", p)
		}
	}
}

// TestZipDamaged: a blob marked corrupt makes the download refuse up front;
// a blob changed on disk without a mark leaves a zip that does not open.
func TestZipDamaged(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	c := admin.pc("DESKTOP")
	snap := e.backup(c, "stardew", "Stardew Valley", map[string]string{"a": "first file", "b": "second file"})
	sum := sha256.Sum256([]byte("second file"))
	hash := hex.EncodeToString(sum[:])
	zipURL := gameURL("stardew") + "/points/" + snap.ID + "/zip"

	path := filepath.Join(e.store.Dir(), "libraries", c.User, "blobs", hash[:2], hash)
	if err := os.WriteFile(path, []byte("second fil3"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := admin.get(zipURL)
	if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); err == nil {
		t.Fatal("a zip with a changed file opens")
	}

	e.exec(`UPDATE blobs SET corrupt = 1 WHERE sha256 = ?`, hash)
	rec = admin.get(zipURL)
	wantStatus(t, rec, http.StatusConflict)
	if !strings.Contains(rec.Body.String(), "damaged") {
		t.Fatal("no damage message")
	}
	if !strings.Contains(admin.get("/games").Body.String(), "1 damaged file · waiting for a PC") {
		t.Fatal("the Games page does not show the damaged file")
	}
}

// TestLabelsAreText: labels, PC names and user names are escaped.
func TestLabelsAreText(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	const evil = `<script>alert(1)</script>`
	c := admin.pc(evil)
	e.backup(c, `game"><img src=x onerror=alert(1)>`, evil, map[string]string{"a": "x"})
	if _, err := e.auth.CreateUser(ctx, "192.0.2.1", admin.userID, auth.NewUser{Name: evil, Role: auth.RoleUser, QuotaBytes: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	pages := []string{"/games", gameURL(`game"><img src=x onerror=alert(1)>`), "/pcs", "/users", "/status"}
	for _, p := range pages {
		rec := admin.get(p)
		wantStatus(t, rec, http.StatusOK)
		body := rec.Body.String()
		if strings.Contains(body, "<script") || strings.Contains(body, "<img") {
			t.Errorf("%s renders markup from data:\n%s", p, body)
		}
	}
	if !strings.Contains(admin.get("/games").Body.String(), "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatal("the label is not shown as text")
	}
}

// TestFormsRefused: a post without the form token, with another one, from
// another Origin or without one changes nothing.
func TestFormsRefused(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	c := admin.pc("DESKTOP")
	snap := e.backup(c, "stardew", "Stardew Valley", map[string]string{"a": "x"})
	pin := gameURL("stardew") + "/points/" + snap.ID + "/pin"
	other := e.user(admin, "sam")

	cases := []struct {
		name   string
		form   url.Values
		origin string
	}{
		{"no token", url.Values{}, origin},
		{"another session's token", url.Values{"csrf": {other.csrf}}, origin},
		{"foreign origin", url.Values{"csrf": {admin.csrf}}, "https://evil.example"},
		{"no origin", url.Values{"csrf": {admin.csrf}}, ""},
		{"origin with another port", url.Values{"csrf": {admin.csrf}}, "https://saves.example.com:8443"},
	}
	for _, tc := range cases {
		rec := admin.postRaw(pin, tc.form, tc.origin)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", tc.name, rec.Code)
		}
	}
	// Sign in has no session yet, so the Origin is its guard.
	if rec := e.anon().postRaw("/signin", url.Values{"name": {"alex"}, "password": {password}}, "https://evil.example"); rec.Code != http.StatusForbidden {
		t.Errorf("sign in from another site: %d", rec.Code)
	}
	if n := e.count(`SELECT pinned FROM snapshots WHERE id = ?`, snap.ID); n != 0 {
		t.Fatal("a refused form pinned the restore point")
	}
	wantRedirect(t, admin.post(pin, nil), gameURL("stardew")+"?done=pinned")
}

// TestOtherLibrary: one user's pages never reach another's game, point or
// PC.
func TestOtherLibrary(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	c := admin.pc("DESKTOP")
	snap := e.backup(c, "stardew", "Stardew Valley", map[string]string{"a": "x"})
	sam := e.user(admin, "sam")
	mine := sam.pc("SAMS-PC")
	samSnap := e.backup(mine, "celeste", "Celeste", map[string]string{"b": "y"})

	point := gameURL("stardew") + "/points/" + snap.ID
	for _, p := range []string{gameURL("stardew"), point + "/zip"} {
		wantStatus(t, sam.get(p), http.StatusNotFound)
	}
	for _, p := range []string{point + "/pin", gameURL("stardew") + "/trash", "/trash/" + blobstore.GameKey("stardew") + "/restore", "/pcs/" + c.PC + "/remove"} {
		wantStatus(t, sam.post(p, nil), http.StatusNotFound)
	}
	// A point of another game, even of the same user, is not found on this
	// game's address.
	wantStatus(t, sam.get(gameURL("celeste")+"/points/"+snap.ID+"/zip"), http.StatusNotFound)
	wantStatus(t, admin.get(gameURL("stardew")+"/points/"+samSnap.ID+"/zip"), http.StatusNotFound)
	if strings.Contains(sam.get("/games").Body.String(), "Stardew") || strings.Contains(sam.get("/pcs").Body.String(), "DESKTOP") {
		t.Fatal("sam sees alex's library")
	}
	if n := e.count(`SELECT count(*) FROM pcs WHERE removed <> 0`); n != 0 {
		t.Fatal("a PC was removed from another library")
	}
	body := sam.get("/status").Body.String()
	if strings.Contains(body, "Free disk") || strings.Contains(body, "setup") {
		t.Fatal("a user sees the server's facts or other users' events")
	}
	if strings.Contains(sam.get("/games").Body.String(), `href="/users"`) {
		t.Fatal("a user's nav links to Users")
	}
}

// TestInvite: an admin makes a user without a password, the invite link is
// shown once, and the invited user sets a password on it and is signed in.
func TestInvite(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	rec := admin.post("/users", url.Values{"name": {"sam"}, "role": {"user"}, "quota": {"10"}})
	wantStatus(t, rec, http.StatusOK)
	i := strings.Index(rec.Body.String(), publicURL+"/invite/")
	if i < 0 {
		t.Fatalf("no invite link:\n%s", rec.Body)
	}
	code := rec.Body.String()[i+len(publicURL+"/invite/"):]
	code = code[:strings.IndexByte(code, '"')]
	if strings.Contains(admin.get("/users").Body.String(), code) {
		t.Fatal("the Users page shows the invite again")
	}
	sam := e.anon()
	wantStatus(t, sam.get("/invite/"+code), http.StatusOK)
	wantStatus(t, sam.post("/invite", url.Values{"code": {code}, "password": {"sams password"}, "again": {"other password"}}), http.StatusBadRequest)
	wantRedirect(t, sam.post("/invite", url.Values{"code": {code}, "password": {"sams password"}, "again": {"sams password"}}), "/games")
	wantStatus(t, sam.get("/games"), http.StatusOK)
	wantStatus(t, e.anon().post("/invite", url.Values{"code": {code}, "password": {"sams password"}, "again": {"sams password"}}), http.StatusBadRequest)
}

func TestFormat(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{
		30 * time.Second: "just now", 12 * time.Minute: "12 minutes ago", 2 * time.Hour: "2 hours ago",
		30 * time.Hour: "yesterday", 3 * 24 * time.Hour: "3 days ago", 14 * 30 * 24 * time.Hour: "14 months ago",
		3 * 365 * 24 * time.Hour: "3 years ago",
	} {
		if got := ago(now, now.Add(-d)); got != want {
			t.Errorf("ago %v: %q, want %q", d, got, want)
		}
	}
	if got := span(now, now.Add(-400*24*time.Hour)); got != "13 months" {
		t.Errorf("span: %q", got)
	}
	if got := span(now, now.Add(-800*24*time.Hour)); got != "2 years" {
		t.Errorf("span: %q", got)
	}
	for b, want := range map[int64]string{0: "0 bytes", 1: "1 byte", 2048: "2 KB", 42 << 20: "42 MB", 3436 << 20: "3.3 GB", 20 << 30: "20 GB"} {
		if got := size(b); got != want {
			t.Errorf("size %d: %q, want %q", b, got, want)
		}
	}
	if got := fileName(`../..\evil<>:"name`); strings.ContainsAny(got, `/\<>:"`) {
		t.Errorf("fileName kept a separator: %q", got)
	}
}

// TestTrashAndRetention: expired restore points are listed and can be
// brought back or deleted for good; a trashed game can be deleted for
// good; Empty trash takes the rest; the retention setting is saved.
func TestTrashAndRetention(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	c := admin.pc("DESKTOP")
	old := e.backup(c, "stardew", "Stardew Valley", map[string]string{"a": "old save"})
	older := e.backup(c, "stardew", "Stardew Valley", map[string]string{"a": "older save"})
	e.backup(c, "stardew", "Stardew Valley", map[string]string{"a": "new save"})
	e.backup(c, "celeste", "Celeste", map[string]string{"b": "celeste save"})
	e.exec(`UPDATE snapshots SET expired = ? WHERE id IN (?, ?)`, e.clock.Now().Unix(), old.ID, older.ID)

	body := admin.get("/trash").Body.String()
	if !strings.Contains(body, `action="/trash/points/`+old.ID+`/restore"`) {
		t.Fatalf("the expired point is not listed:\n%s", body)
	}
	if strings.Contains(admin.get(gameURL("stardew")).Body.String(), old.ID) {
		t.Fatal("the Game page lists an expired point")
	}
	wantRedirect(t, admin.post("/trash/points/"+old.ID+"/restore", nil), "/trash?done=pointback")
	if e.count(`SELECT count(*) FROM snapshots WHERE id = ? AND expired = 0 AND pinned = 1`, old.ID) != 1 {
		t.Fatal("not brought back pinned")
	}
	wantStatus(t, admin.post("/trash/points/"+old.ID+"/delete", nil), http.StatusNotFound) // not expired now

	if !strings.Contains(admin.get("/trash?deletepoint="+older.ID).Body.String(), `action="/trash/points/`+older.ID+`/delete"`) {
		t.Fatal("no confirm step")
	}
	wantRedirect(t, admin.post("/trash/points/"+older.ID+"/delete", nil), "/trash?done=deleted")
	if e.count(`SELECT count(*) FROM snapshots WHERE id = ?`, older.ID) != 0 {
		t.Fatal("the point is still there")
	}
	if _, err := e.store.ReadManifest(c.User, blobstore.GameKey("stardew"), older.ID); err == nil {
		t.Fatal("its manifest is still there")
	}
	if e.count(`SELECT count(*) FROM blobs WHERE unreferenced_since <> 0`) != 1 {
		t.Fatal("its blob is not marked unused")
	}

	// A game outside the trash cannot be deleted for good.
	wantStatus(t, admin.post("/trash/"+blobstore.GameKey("celeste")+"/delete", nil), http.StatusNotFound)
	wantRedirect(t, admin.post(gameURL("celeste")+"/trash", nil), "/trash?done=trashed")
	wantRedirect(t, admin.post("/trash/"+blobstore.GameKey("celeste")+"/delete", nil), "/trash?done=deleted")
	if e.count(`SELECT count(*) FROM games WHERE id = 'celeste'`)+e.count(`SELECT count(*) FROM snapshots WHERE game = 'celeste'`)+
		e.count(`SELECT count(*) FROM heads WHERE game = 'celeste'`) != 0 {
		t.Fatal("celeste is not gone")
	}

	wantRedirect(t, admin.post(gameURL("stardew")+"/trash", nil), "/trash?done=trashed")
	wantRedirect(t, admin.post("/trash/empty", nil), "/trash?done=emptied")
	if e.count(`SELECT count(*) FROM games`)+e.count(`SELECT count(*) FROM snapshots`) != 0 {
		t.Fatal("the trash is not empty")
	}
	wantRedirect(t, admin.post("/trash/empty", nil), "/trash?done=emptied") // nothing left: fine

	wantRedirect(t, admin.post("/settings/retention", url.Values{"days": {"90"}}), "/settings?done=retention")
	if e.count(`SELECT keep_days FROM users WHERE id = ?`, admin.userID) != 90 {
		t.Fatal("retention not saved")
	}
	if !strings.Contains(admin.get("/settings").Body.String(), `value="90"`) {
		t.Fatal("Settings does not show the retention")
	}
	for _, bad := range []string{"3", "99999", "a month"} {
		wantStatus(t, admin.post("/settings/retention", url.Values{"days": {bad}}), http.StatusBadRequest)
	}
}

type fakeRetention struct {
	last time.Time
	err  error
}

func (f fakeRetention) LastRun(context.Context) (time.Time, error) { return f.last, nil }
func (f fakeRetention) Check(context.Context) error                { return f.err }

// TestStatusRetention: an admin's Status page names the last cleanup and
// what keeps it from running.
func TestStatusRetention(t *testing.T) {
	e := newEnv(t)
	w, err := New(Options{Auth: e.auth, Library: e.lib, DB: e.db, Now: e.clock.Now,
		Retention: fakeRetention{last: e.clock.Now().Add(-3 * time.Hour), err: errors.New("the clock is behind the last retention run")}})
	if err != nil {
		t.Fatal(err)
	}
	e.h = w.Handler()
	body := e.admin().get("/status").Body.String()
	for _, want := range []string{"Last cleanup", "3 hours ago", "The clock is behind the last retention run."} {
		if !strings.Contains(body, want) {
			t.Errorf("Status lacks %q", want)
		}
	}
}
