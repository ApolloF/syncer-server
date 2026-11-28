package api

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/protocol"
)

func TestServer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rec := e.send(req{method: "GET", path: "/api/v1/server", ua: "Syncer/0.1.0"}) // answers even a too-old Syncer
	expect(t, rec, http.StatusOK, "")
	var s protocol.ServerInfo
	decodeBody(t, rec, &s)
	if s.Product != "syncer-server" || s.Version != "test" || !slices.Equal(s.API, []int{1}) || s.MinClient != testMin ||
		!s.Time.Equal(e.clock.Now()) || s.Limits != protocol.DefaultLimits() {
		t.Fatalf("server %+v", s)
	}
}

func TestClientTooOld(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	a := New(Options{Auth: e.auth, MinClient: testMin})
	for _, rt := range a.routes() {
		if rt.pattern == "GET /api/v1/server" {
			continue
		}
		method, path, _ := strings.Cut(rt.pattern, " ")
		path = wildcard.ReplaceAllString(path, "x")
		for _, ua := range []string{"Syncer/1.1.9", "Syncer/1.2.0-rc.1 (windows)", "Syncer/v0.19.0"} {
			rec := e.send(req{method: method, path: path, token: tok, body: strings.NewReader("{}"), ua: ua})
			if rec.Code != http.StatusUpgradeRequired {
				t.Fatalf("%s with %s: %d %s", rt.pattern, ua, rec.Code, rec.Body)
			}
			if method != "HEAD" {
				if got := protocol.DecodeError(rec.Code, rec.Body.Bytes()); got.Code != protocol.CodeClientTooOld || got.MinClient != testMin {
					t.Fatalf("%s with %s: %+v", rt.pattern, ua, got)
				}
			}
		}
	}
	// The minimum itself, newer ones, development builds and other clients pass.
	for _, ua := range []string{"Syncer/1.2.0", "Syncer/1.10.0", "Syncer/dev", "curl/8.0"} {
		if rec := e.send(req{method: "GET", path: "/api/v1/library", token: tok, ua: ua}); rec.Code != http.StatusOK {
			t.Errorf("%s: %d", ua, rec.Code)
		}
	}
}

func TestLibrary(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 5000)
	tok, pcID := e.pc(user, "Desk")
	tok2, pc2 := e.pc(user, "Attic")
	e.backup(tok, "stardew", "auto", "r1", map[string]string{"save": strings.Repeat("s", 100)})
	e.backup(tok, "old", "auto", "r2", map[string]string{"save": strings.Repeat("o", 200)})
	var u protocol.Upload
	decodeBody(t, e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+hashOf([]byte("u"))+`","size":50}`), &u)
	var res protocol.TrashResult
	decodeBody(t, e.do("POST", "/api/v1/games/old/trash", tok, ""), &res)
	expect(t, e.do("DELETE", "/api/v1/device", tok2, ""), http.StatusNoContent, "")

	rec := e.do("GET", "/api/v1/library", tok, "")
	expect(t, rec, http.StatusOK, "")
	var lib protocol.Library
	decodeBody(t, rec, &lib)
	manifests := int64(e.count(`SELECT sum(manifest_bytes) FROM snapshots`))
	if lib.User != "ann" || lib.PC != pcID || lib.Quota.Limit != 5000 || lib.Quota.Used != 100+200+50+manifests ||
		lib.Quota.Trash != 200 || lib.Retention.KeepDays != 30 || !lib.Time.Equal(e.clock.Now()) {
		t.Fatalf("library %+v (manifests %d)", lib, manifests)
	}
	if len(lib.PCs) != 1 || lib.PCs[0].ID != pcID || lib.PCs[0].Name != "Desk" || lib.PCs[0].ID == pc2 {
		t.Fatalf("pcs %+v, want only Desk", lib.PCs)
	}
}

func TestDevice(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	sid := "ABCDEFG-HIJKLMN-OPQRSTU-VWXYZ23-4567ABC-DEFGHIJ-KLMNOPQ-RSTUVWX"
	expect(t, e.do("PATCH", "/api/v1/device", tok, `{"name":"Big desk","syncthingId":"`+sid+`","appVersion":"1.5.0"}`), http.StatusNoContent, "")
	var lib protocol.Library
	decodeBody(t, e.do("GET", "/api/v1/library", tok, ""), &lib)
	if lib.PCs[0].Name != "Big desk" || lib.PCs[0].SyncthingID != sid {
		t.Fatalf("pc %+v", lib.PCs[0])
	}
	if e.count(`SELECT count(*) FROM pcs WHERE app_version = '1.5.0'`) != 1 {
		t.Fatal("app version not stored")
	}
	// Only the fields sent change; "" clears the Syncthing id.
	expect(t, e.do("PATCH", "/api/v1/device", tok, `{"syncthingId":""}`), http.StatusNoContent, "")
	lib = protocol.Library{}
	decodeBody(t, e.do("GET", "/api/v1/library", tok, ""), &lib)
	if lib.PCs[0].Name != "Big desk" || lib.PCs[0].SyncthingID != "" {
		t.Fatalf("pc %+v", lib.PCs[0])
	}
	for name, b := range map[string]string{
		"not json":      "{",
		"empty name":    `{"name":""}`,
		"syncthing id":  `{"syncthingId":"nope"}`,
		"app version":   `{"appVersion":"1.0 <script>"}`,
		"control chars": `{"name":"a\u0007b"}`,
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, e.do("PATCH", "/api/v1/device", tok, b), http.StatusBadRequest, protocol.CodeInvalid)
		})
	}
	expect(t, e.do("PATCH", "/api/v1/device", tok, `{"name":"`+strings.Repeat("x", maxSmallBody)+`"}`), http.StatusRequestEntityTooLarge, protocol.CodeTooLarge)

	// DELETE /device unpairs; the token is dead from then on.
	expect(t, e.do("DELETE", "/api/v1/device", tok, ""), http.StatusNoContent, "")
	expect(t, e.do("GET", "/api/v1/library", tok, ""), http.StatusUnauthorized, protocol.CodeUnauthorized)
	expect(t, e.do("DELETE", "/api/v1/device", tok, ""), http.StatusUnauthorized, protocol.CodeUnauthorized)
}

func TestGames(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 10<<30)
	desk, deskID := e.pc(user, "Desk")
	attic, _ := e.pc(user, "Attic")
	stolen, _ := e.pc(user, "Stolen")
	e.backup(desk, "stardew", "auto", "r1", map[string]string{"a": "aaaa", "b": "bb"})
	e.backup(attic, "stardew", "auto", "r1", map[string]string{"a": "aaaa"})
	e.backup(stolen, "stardew", "auto", "r1", map[string]string{"a": "evil"})
	e.backup(desk, "other", "auto", "r2", map[string]string{"x": "x"})
	expect(t, e.do("DELETE", "/api/v1/device", stolen, ""), http.StatusNoContent, "")

	games := e.games(desk)
	g := games["stardew"]
	if len(games) != 2 || g.Label != "Label of stardew" || g.Trashed || g.Bytes != int64(len("aaaa")+len("bb")+len("evil")) {
		t.Fatalf("games %+v", games)
	}
	if len(g.Heads) != 2 || g.Heads[0].PCName != "Attic" || g.Heads[1].PCName != "Desk" || g.Heads[1].PC != deskID ||
		g.Heads[1].Files != 2 || g.Heads[1].Bytes != 6 || g.Heads[0].Tree == g.Heads[1].Tree {
		t.Fatalf("heads %+v, want Attic and Desk without the removed PC", g.Heads)
	}
}

func TestCheckin(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	files := map[string]string{"a": "1"}
	e.backup(tok, "stardew", "auto", "r1", files)
	tree := manifest("stardew", "auto", "", files).Tree
	other := strings.Repeat("e", 64)
	e.clock.Add(time.Hour)
	rec := e.do("POST", "/api/v1/checkin", tok, `{"games":[{"id":"stardew","tree":"`+tree+`"},{"id":"new","tree":"`+tree+`"},{"id":"new","tree":"`+tree+`"}]}`)
	expect(t, rec, http.StatusOK, "")
	var res protocol.CheckinResult
	decodeBody(t, rec, &res)
	if !slices.Equal(res.Stale, []string{"new"}) {
		t.Fatalf("stale %v", res.Stale)
	}
	if h := e.games(tok)["stardew"].Heads[0]; !h.CheckedAt.Equal(e.clock.Now()) {
		t.Fatalf("checkedAt %v, want now", h.CheckedAt)
	}
	decodeBody(t, e.do("POST", "/api/v1/checkin", tok, `{"games":[{"id":"stardew","tree":"`+other+`"}]}`), &res)
	if !slices.Equal(res.Stale, []string{"stardew"}) {
		t.Fatalf("changed tree: stale %v", res.Stale)
	}
	for name, b := range map[string]string{
		"not json": "[",
		"bad id":   `{"games":[{"id":"a/b","tree":"` + tree + `"}]}`,
		"bad tree": `{"games":[{"id":"a","tree":"xyz"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, e.do("POST", "/api/v1/checkin", tok, b), http.StatusBadRequest, protocol.CodeInvalid)
		})
	}
}

func TestSnapshotList(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 10<<30)
	desk, _ := e.pc(user, "Desk")
	attic, _ := e.pc(user, "Attic")
	var ids []string
	for i := range 5 {
		tok := desk
		if i%2 == 1 {
			tok = attic
		}
		ids = append(ids, e.backup(tok, "stardew", "auto", "r"+string(rune('a'+i)), map[string]string{"f": strings.Repeat("x", i+1)}).ID)
		e.clock.Add(time.Hour)
	}
	e.exec(`UPDATE snapshots SET expired = 1 WHERE id = ?`, ids[2])
	list := func(q string) protocol.SnapshotPage {
		t.Helper()
		rec := e.do("GET", "/api/v1/games/stardew/snapshots"+q, desk, "")
		expect(t, rec, http.StatusOK, "")
		var p protocol.SnapshotPage
		decodeBody(t, rec, &p)
		return p
	}
	pageIDs := func(p protocol.SnapshotPage) []string {
		var out []string
		for _, s := range p.Snapshots {
			out = append(out, s.ID)
		}
		return out
	}
	p := list("?limit=2")
	if got := pageIDs(p); !slices.Equal(got, []string{ids[4], ids[3]}) || p.Next != ids[3] {
		t.Fatalf("page 1 %v next %q", got, p.Next)
	}
	if p.Snapshots[1].PCName != "Attic" {
		t.Errorf("pcName %q", p.Snapshots[1].PCName)
	}
	p = list("?limit=2&before=" + p.Next)
	if got := pageIDs(p); !slices.Equal(got, []string{ids[1], ids[0]}) || p.Next != "" {
		t.Fatalf("page 2 %v next %q, want the expired one left out", got, p.Next)
	}
	if got := pageIDs(list("")); len(got) != 4 {
		t.Fatalf("default page %v", got)
	}
	expect(t, e.do("GET", "/api/v1/games/nothing/snapshots", desk, ""), http.StatusNotFound, protocol.CodeNotFound)
	for _, q := range []string{"?limit=0", "?limit=201", "?limit=x", "?before=nonsense"} {
		expect(t, e.do("GET", "/api/v1/games/stardew/snapshots"+q, desk, ""), http.StatusBadRequest, protocol.CodeInvalid)
	}

	// One manifest.
	expect(t, e.do("GET", "/api/v1/snapshots/"+ids[0], desk, ""), http.StatusOK, "")
	expect(t, e.do("GET", "/api/v1/snapshots/"+ids[2], desk, ""), http.StatusNotFound, protocol.CodeNotFound) // expired
	expect(t, e.do("GET", "/api/v1/snapshots/20261128T120000Z-00000000", desk, ""), http.StatusNotFound, protocol.CodeNotFound)
}

func TestGameIDsWithURLCharacters(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	id := "Stardew Valley--my pc?#%"
	files := map[string]string{"a": "1"}
	e.putBlob(tok, "1")
	path := "/api/v1/games/" + url.PathEscape(id) + "/snapshots"
	expect(t, e.do("POST", path, tok, body(t, manifest(id, "auto", "r1", files))), http.StatusCreated, "")
	if _, ok := e.games(tok)[id]; !ok {
		t.Fatalf("games %v", e.games(tok))
	}
	expect(t, e.do("GET", path, tok, ""), http.StatusOK, "")
}

func TestSetLabel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	e.backup(tok, "stardew", "auto", "r1", farm)
	expect(t, e.do("PATCH", "/api/v1/games/stardew", tok, `{"label":"Stardew Valley"}`), http.StatusNoContent, "")
	if l := e.games(tok)["stardew"].Label; l != "Stardew Valley" {
		t.Fatalf("label %q", l)
	}
	// A later commit keeps the label that was set.
	e.backup(tok, "stardew", "auto", "r2", map[string]string{"x": "y"})
	if l := e.games(tok)["stardew"].Label; l != "Stardew Valley" {
		t.Fatalf("label after a commit %q", l)
	}
	for name, b := range map[string]string{
		"not json": "{",
		"control":  `{"label":"a\nb"}`,
		"too long": `{"label":"` + strings.Repeat("x", 201) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, e.do("PATCH", "/api/v1/games/stardew", tok, b), http.StatusBadRequest, protocol.CodeInvalid)
		})
	}
	expect(t, e.do("PATCH", "/api/v1/games/nothing", tok, `{"label":"x"}`), http.StatusNotFound, protocol.CodeNotFound)
}

func TestTrash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 10<<30)
	desk, _ := e.pc(user, "Desk")
	attic, _ := e.pc(user, "Attic")
	e.backup(desk, "stardew", "auto", "r1", farm)
	e.backup(attic, "stardew", "auto", "r1", farm)

	// Attic backed it up recently: Desk's head goes, the game stays.
	e.clock.Add(59 * 24 * time.Hour)
	rec := e.do("POST", "/api/v1/games/stardew/trash", desk, "")
	expect(t, rec, http.StatusOK, "")
	var res protocol.TrashResult
	decodeBody(t, rec, &res)
	if res.Trashed || !slices.Equal(res.KeptBy, []string{"Attic"}) {
		t.Fatalf("trash %+v", res)
	}
	g := e.games(desk)["stardew"]
	if g.Trashed || len(g.Heads) != 1 || g.Heads[0].PCName != "Attic" {
		t.Fatalf("game %+v", g)
	}
	if e.count(`SELECT count(*) FROM snapshots`) != 2 {
		t.Fatal("restore points went with the head")
	}
	// Attic's head is now over 60 days old: the game goes to the trash.
	e.clock.Add(2 * 24 * time.Hour)
	res = protocol.TrashResult{}
	decodeBody(t, e.do("POST", "/api/v1/games/stardew/trash", desk, ""), &res)
	if !res.Trashed || len(res.KeptBy) != 0 || !e.games(desk)["stardew"].Trashed {
		t.Fatalf("trash of a stale game %+v", res)
	}
	if e.count(`SELECT count(*) FROM audit WHERE event IN ('game_kept', 'game_trashed')`) != 2 {
		t.Error("the trash calls were not audited")
	}
	expect(t, e.do("POST", "/api/v1/games/nothing/trash", desk, ""), http.StatusNotFound, protocol.CodeNotFound)
}

func TestCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 10<<30)
	tok, deskID := e.pc(user, "Desk")
	a := e.backup(tok, "stardew", "auto", "r1", farm)
	e.clock.Add(time.Hour)
	p := e.backup(tok, "stardew", "protect", "r2", map[string]string{"x": "y"})
	expect(t, e.do("POST", "/api/v1/snapshots/"+p.ID+"/pin", tok, ""), http.StatusNoContent, "")

	rec := e.do("POST", "/api/v1/games/stardew/copy", tok, `{"to":"stardew##ann"}`)
	expect(t, rec, http.StatusOK, "")
	var res protocol.CopyResult
	decodeBody(t, rec, &res)
	if res.Copied != 2 {
		t.Fatalf("copied %d", res.Copied)
	}
	g := e.games(tok)["stardew##ann"]
	if g.Label != "Label of stardew" || len(g.Heads) != 0 {
		t.Fatalf("copy target %+v, want the label and no head", g)
	}
	var page protocol.SnapshotPage
	decodeBody(t, e.do("GET", "/api/v1/games/"+url.PathEscape("stardew##ann")+"/snapshots", tok, ""), &page)
	if len(page.Snapshots) != 2 {
		t.Fatalf("copies %+v", page.Snapshots)
	}
	for _, s := range page.Snapshots {
		if !s.Copied || s.PC != deskID || s.Game != "stardew##ann" {
			t.Errorf("copy %+v", s)
		}
	}
	if c := page.Snapshots[0]; c.Kind != "protect" || !c.Pinned || !c.CommittedAt.Equal(p.CommittedAt) || c.Tree != p.Tree {
		t.Errorf("copy of the pinned protect point %+v", c)
	}
	if c := page.Snapshots[1]; c.Kind != "auto" || c.Tree != a.Tree || c.ID == a.ID {
		t.Errorf("copy of the auto point %+v", c)
	}
	// The copies are restorable on their own.
	m, err := protocol.UnmarshalManifest(e.do("GET", "/api/v1/snapshots/"+page.Snapshots[1].ID, tok, "").Body.Bytes())
	if err != nil || m.Game != "stardew##ann" || m.Tree != a.Tree {
		t.Fatalf("copied manifest %+v, %v", m, err)
	}
	probs, err := e.db.Verify(ctx, e.store)
	if err != nil || len(probs) != 0 {
		t.Fatalf("verify after copy: %v %v", probs, err)
	}
	// A repeat adds nothing.
	decodeBody(t, e.do("POST", "/api/v1/games/stardew/copy", tok, `{"to":"stardew##ann"}`), &res)
	if res.Copied != 0 || e.count(`SELECT count(*) FROM snapshots`) != 4 {
		t.Fatalf("repeat copied %d", res.Copied)
	}
	for name, b := range map[string]string{
		"not json": "{",
		"self":     `{"to":"stardew"}`,
		"bad to":   `{"to":"a/b"}`,
		"empty":    `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, e.do("POST", "/api/v1/games/stardew/copy", tok, b), http.StatusBadRequest, protocol.CodeInvalid)
		})
	}
	expect(t, e.do("POST", "/api/v1/games/nothing/copy", tok, `{"to":"x"}`), http.StatusNotFound, protocol.CodeNotFound)

	// A copy's manifests count against the quota.
	e.exec(`UPDATE users SET quota_bytes = ? WHERE id = ?`, e.count(`SELECT sum(size) FROM blobs`)+e.count(`SELECT sum(manifest_bytes) FROM snapshots`), user)
	expect(t, e.do("POST", "/api/v1/games/stardew/copy", tok, `{"to":"third"}`), http.StatusInsufficientStorage, protocol.CodeQuotaExceeded)
}

func TestPin(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	s := e.backup(tok, "stardew", "auto", "r1", farm)
	expect(t, e.do("POST", "/api/v1/snapshots/"+s.ID+"/pin", tok, ""), http.StatusNoContent, "")
	if e.count(`SELECT count(*) FROM snapshots WHERE pinned = 1 AND pin_reason = 'pc'`) != 1 {
		t.Fatal("not pinned")
	}
	expect(t, e.do("POST", "/api/v1/snapshots/"+s.ID+"/pin", tok, ""), http.StatusNoContent, "")
	expect(t, e.do("POST", "/api/v1/snapshots/20261128T120000Z-00000000/pin", tok, ""), http.StatusNotFound, protocol.CodeNotFound)
	e.exec(`UPDATE snapshots SET expired = 1`)
	expect(t, e.do("POST", "/api/v1/snapshots/"+s.ID+"/pin", tok, ""), http.StatusNotFound, protocol.CodeNotFound)
}

// User B's token never reaches user A's library: every id of A's answers
// 404, as an unknown one would.
func TestOtherLibrariesAre404(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, _ := e.pc(e.user("ann", 10<<30), "Desk")
	b, _ := e.pc(e.user("bob", 10<<30), "Laptop")
	snap := e.backup(a, "stardew", "auto", "r1", farm)
	blob := hashOf([]byte("farm data"))

	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/v1/snapshots/" + snap.ID, ""},
		{"POST", "/api/v1/snapshots/" + snap.ID + "/pin", ""},
		{"GET", "/api/v1/blobs/" + blob, ""},
		{"GET", "/api/v1/games/stardew/snapshots", ""},
		{"PATCH", "/api/v1/games/stardew", `{"label":"mine now"}`},
		{"POST", "/api/v1/games/stardew/trash", ""},
		{"POST", "/api/v1/games/stardew/copy", `{"to":"stolen"}`},
	} {
		rec := e.do(c.method, c.path, b, c.body)
		if rec.Code != http.StatusNotFound || errorCode(t, rec) != protocol.CodeNotFound {
			t.Errorf("%s %s with B's token: %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	if len(e.games(b)) != 0 {
		t.Error("B lists A's games")
	}
	var res protocol.BlobCheckResult
	decodeBody(t, e.do("POST", "/api/v1/blobs/check", b, `{"hashes":["`+blob+`"]}`), &res)
	if !slices.Equal(res.Missing, []string{blob}) {
		t.Errorf("B sees A's blob: %v", res.Missing)
	}
	// B committing A's hashes needs B's own uploads.
	rec := e.do("POST", "/api/v1/games/stardew/snapshots", b, body(t, manifest("stardew", "auto", "r1", farm)))
	expect(t, rec, http.StatusConflict, protocol.CodeMissingBlobs)
	var checkin protocol.CheckinResult
	decodeBody(t, e.do("POST", "/api/v1/checkin", b, `{"games":[{"id":"stardew","tree":"`+snap.Tree+`"}]}`), &checkin)
	if !slices.Equal(checkin.Stale, []string{"stardew"}) {
		t.Errorf("B's checkin matched A's head: %v", checkin.Stale)
	}
	// Nothing of A's changed.
	if g := e.games(a)["stardew"]; g.Label != "Label of stardew" || g.Trashed || len(g.Heads) != 1 {
		t.Fatalf("A's game changed: %+v", g)
	}
	if e.count(`SELECT count(*) FROM snapshots WHERE pinned = 1`) != 0 {
		t.Fatal("B pinned A's snapshot")
	}
}
