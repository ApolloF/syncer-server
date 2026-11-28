package api

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

var farm = map[string]string{"Saves/Farm_1/Farm_1": "farm data", "Saves/Farm_1/SaveGameInfo": "info", "Saves/copy": "farm data"}

func TestCommit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, pcID := e.pc(e.user("ann", 10<<30), "Desk")
	snap := e.backup(tok, "stardew", "auto", "ref-1", farm)
	m := manifest("stardew", "auto", "ref-1", farm)
	if snap.ID == "" || snap.Game != "stardew" || snap.PC != pcID || snap.PCName != "Desk" || snap.Kind != "auto" ||
		snap.Tree != m.Tree || snap.Files != 3 || snap.Bytes != int64(len("farm data")*2+len("info")) || snap.Unchanged {
		t.Fatalf("snapshot %+v", snap)
	}
	if !snap.CommittedAt.Equal(e.clock.Now()) {
		t.Errorf("committedAt %v, want the server's time", snap.CommittedAt)
	}
	g := e.games(tok)["stardew"]
	if g.Label != "Label of stardew" || len(g.Heads) != 1 || g.Heads[0].Snapshot != snap.ID || g.Heads[0].Tree != m.Tree {
		t.Fatalf("game %+v", g)
	}
	// Each blob once in the index.
	if n := e.count(`SELECT count(*) FROM snapshot_blobs WHERE snapshot = ?`, snap.ID); n != 2 {
		t.Errorf("%d snapshot_blobs rows, want 2", n)
	}
	// The stored manifest has the server's fields.
	rec := e.do("GET", "/api/v1/snapshots/"+snap.ID, tok, "")
	expect(t, rec, http.StatusOK, "")
	stored, err := protocol.UnmarshalManifest(rec.Body.Bytes())
	if err != nil || stored.PC != pcID || stored.ClientRef != "ref-1" || !stored.CommittedAt.Equal(e.clock.Now()) {
		t.Fatalf("stored manifest %+v, %v", stored, err)
	}
}

func TestCommitMissingBlobsStoresNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	files := map[string]string{"a": "one", "b": "two", "c": "three", "d": "one"}
	have := e.putBlob(tok, "two")
	rec := e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, manifest("stardew", "auto", "r1", files)))
	expect(t, rec, http.StatusConflict, protocol.CodeMissingBlobs)
	got := protocol.DecodeError(rec.Code, rec.Body.Bytes())
	want := []string{hashOf([]byte("one")), hashOf([]byte("three"))}
	slices.Sort(want)
	if !slices.Equal(got.Missing, want) {
		t.Fatalf("missing %v, want exactly %v (not %s)", got.Missing, want, have)
	}
	if n := e.count(`SELECT count(*) FROM snapshots`) + e.count(`SELECT count(*) FROM games`) +
		e.count(`SELECT count(*) FROM heads`) + e.count(`SELECT count(*) FROM snapshot_blobs`); n != 0 {
		t.Errorf("%d rows stored", n)
	}
	if n := e.manifestFiles(); n != 0 {
		t.Errorf("%d manifest files stored", n)
	}
	// A blob marked corrupt counts as missing.
	e.putBlob(tok, "one")
	e.putBlob(tok, "three")
	e.exec(`UPDATE blobs SET corrupt = 1 WHERE sha256 = ?`, have)
	rec = e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, manifest("stardew", "auto", "r1", files)))
	expect(t, rec, http.StatusConflict, protocol.CodeMissingBlobs)
	if got := protocol.DecodeError(rec.Code, rec.Body.Bytes()).Missing; !slices.Equal(got, []string{have}) {
		t.Fatalf("missing %v, want the corrupt one", got)
	}
}

func TestCommitUnchangedAndRetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	first := e.backup(tok, "stardew", "auto", "r1", farm)

	// The same clientRef returns the first result, even with another body.
	other := manifest("stardew", "auto", "r1", map[string]string{"x": "farm data"})
	rec := e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, other))
	expect(t, rec, http.StatusCreated, "")
	var again protocol.Snapshot
	decodeBody(t, rec, &again)
	if again.ID != first.ID {
		t.Fatalf("retry made %s, want %s", again.ID, first.ID)
	}

	// The same tree under a new clientRef stores nothing.
	e.clock.Add(time.Hour)
	rec = e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, manifest("stardew", "auto", "r2", farm)))
	expect(t, rec, http.StatusOK, "")
	var same protocol.Snapshot
	decodeBody(t, rec, &same)
	if !same.Unchanged || same.ID != first.ID {
		t.Fatalf("unchanged answer %+v", same)
	}
	if n := e.count(`SELECT count(*) FROM snapshots`); n != 1 {
		t.Fatalf("%d snapshots, want 1", n)
	}
	if h := e.games(tok)["stardew"].Heads[0]; !h.CheckedAt.Equal(e.clock.Now()) {
		t.Errorf("checkedAt %v, want now", h.CheckedAt)
	}
}

func TestConcurrentCommitsOfOneClientRef(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	for _, c := range farm {
		e.putBlob(tok, c)
	}
	b := body(t, manifest("stardew", "auto", "same-ref", farm))
	const n = 8
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			rec := e.do("POST", "/api/v1/games/stardew/snapshots", tok, b)
			if rec.Code != http.StatusCreated {
				t.Errorf("commit %d: %d %s", i, rec.Code, rec.Body)
				return
			}
			var s protocol.Snapshot
			decodeBody(t, rec, &s)
			ids[i] = s.ID
		})
	}
	wg.Wait()
	for _, id := range ids[1:] {
		if id != ids[0] {
			t.Fatalf("answers name different snapshots: %v", ids)
		}
	}
	if got := e.count(`SELECT count(*) FROM snapshots`); got != 1 {
		t.Fatalf("%d snapshots, want 1", got)
	}
	if got := e.manifestFiles(); got != 1 {
		t.Fatalf("%d manifest files, want 1", got)
	}
}

func TestProtectCommitLeavesTheHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	head := e.backup(tok, "stardew", "auto", "r1", farm)
	e.clock.Add(time.Minute)
	changed := map[string]string{"Saves/Farm_1/Farm_1": "newer farm"}
	p := e.backup(tok, "stardew", "protect", "r2", changed)
	if p.Kind != "protect" || p.Unchanged {
		t.Fatalf("protect snapshot %+v", p)
	}
	if h := e.games(tok)["stardew"].Heads; len(h) != 1 || h[0].Snapshot != head.ID {
		t.Fatalf("heads %+v, want the auto one", h)
	}
	// A protect commit with the head's tree is stored all the same.
	p2 := e.backup(tok, "stardew", "protect", "r3", farm)
	if p2.Unchanged || p2.ID == head.ID {
		t.Fatalf("protect with the head's tree: %+v", p2)
	}
}

func TestFutureSavedAtIsServerTime(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	for _, c := range farm {
		e.putBlob(tok, c)
	}
	m := manifest("stardew", "auto", "r1", farm)
	m.SavedAt = e.clock.Now().Add(400 * 24 * time.Hour)
	rec := e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, m))
	expect(t, rec, http.StatusCreated, "")
	var s protocol.Snapshot
	decodeBody(t, rec, &s)
	if !s.SavedAt.Equal(e.clock.Now()) {
		t.Fatalf("savedAt %v, want the server's %v", s.SavedAt, e.clock.Now())
	}
	if h := e.games(tok)["stardew"].Heads[0]; !h.SavedAt.Equal(e.clock.Now()) {
		t.Fatalf("head savedAt %v", h.SavedAt)
	}
	stored, err := protocol.UnmarshalManifest(e.do("GET", "/api/v1/snapshots/"+s.ID, tok, "").Body.Bytes())
	if err != nil || !stored.SavedAt.Equal(e.clock.Now()) {
		t.Fatalf("stored savedAt %v, %v", stored.SavedAt, err)
	}

	// A past savedAt stays; none at all is the newest mtime.
	past := e.clock.Now().Add(-time.Hour)
	m = manifest("stardew", "auto", "r2", map[string]string{"Saves/copy": "farm data"})
	m.SavedAt = past
	decodeBody(t, e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, m)), &s)
	if !s.SavedAt.Equal(past) {
		t.Errorf("past savedAt %v, want %v", s.SavedAt, past)
	}
	m = manifest("stardew", "auto", "r3", map[string]string{"info": "info"})
	decodeBody(t, e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, m)), &s)
	if want := time.UnixMilli(m.Files[0].MTime).Truncate(time.Second); !s.SavedAt.Equal(want) {
		t.Errorf("savedAt %v, want the newest mtime %v", s.SavedAt, want)
	}
}

func TestShrinkGuardPinsThePreviousHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	four := map[string]string{"a": "1", "b": "2", "c": "3", "d": "4"}
	first := e.backup(tok, "g", "auto", "r1", four)
	// Files only added: no pin.
	more := map[string]string{"a": "1", "b": "2", "c": "3", "d": "4", "e": "5"}
	second := e.backup(tok, "g", "auto", "r2", more)
	// Three of five went, none came: the previous head is pinned.
	e.backup(tok, "g", "auto", "r3", map[string]string{"a": "1", "b": "2"})
	pinned := map[string]string{}
	rows, err := e.db.QueryContext(ctx, `SELECT id, pin_reason FROM snapshots WHERE pinned = 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, reason string
		if err := rows.Scan(&id, &reason); err != nil {
			t.Fatal(err)
		}
		pinned[id] = reason
	}
	if len(pinned) != 1 || pinned[second.ID] != "shrink" {
		t.Fatalf("pinned %v, want only %s (not %s) for shrink", pinned, second.ID, first.ID)
	}
}

func TestCommitErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	for _, c := range farm {
		e.putBlob(tok, c)
	}
	good := manifest("stardew", "auto", "r1", farm)
	mod := func(f func(m *protocol.Manifest)) string {
		m := manifest("stardew", "auto", "r1", farm)
		f(m)
		return body(t, m)
	}
	for name, b := range map[string]string{
		"not json":       "{",
		"other game":     mod(func(m *protocol.Manifest) { m.Game = "other" }),
		"no clientRef":   mod(func(m *protocol.Manifest) { m.ClientRef = "" }),
		"copy clientRef": mod(func(m *protocol.Manifest) { m.ClientRef = "copy.x.y" }),
		"wrong tree":     mod(func(m *protocol.Manifest) { m.Tree = strings.Repeat("0", 64) }),
		"bad path":       mod(func(m *protocol.Manifest) { m.Files[0].Path = "../evil"; m.Tree = protocol.TreeHash(m.Files) }),
		"bad kind":       mod(func(m *protocol.Manifest) { m.Kind = "weekly" }),
		"label control":  mod(func(m *protocol.Manifest) { m.Label = "a\x07b" }),
		"wrong size":     mod(func(m *protocol.Manifest) { m.Files[0].Size++ }),
		"format 2":       mod(func(m *protocol.Manifest) { m.Format = 2 }),
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, e.do("POST", "/api/v1/games/stardew/snapshots", tok, b), http.StatusBadRequest, protocol.CodeInvalid)
		})
	}
	if n := e.count(`SELECT count(*) FROM snapshots`); n != 0 {
		t.Fatalf("%d snapshots stored by bad commits", n)
	}

	rec := e.send(req{method: "POST", path: "/api/v1/games/stardew/snapshots", token: tok, body: strings.NewReader(body(t, good)),
		length: protocol.MaxManifestBytes + 1})
	expect(t, rec, http.StatusRequestEntityTooLarge, protocol.CodeTooLarge)
	huge := strings.Repeat(" ", protocol.MaxManifestBytes+1)
	rec = e.send(req{method: "POST", path: "/api/v1/games/stardew/snapshots", token: tok, body: strings.NewReader(huge), length: -1})
	expect(t, rec, http.StatusRequestEntityTooLarge, protocol.CodeTooLarge)

	e.free.Store(testMinFree)
	expect(t, e.do("POST", "/api/v1/games/stardew/snapshots", tok, body(t, good)), http.StatusInsufficientStorage, protocol.CodeServerFull)
	if e.manifestFiles() != 0 {
		t.Fatal("server_full stored a manifest")
	}
}

func TestCommitQuotaAndProtectReserve(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	files := map[string]string{"save": strings.Repeat("x", 100)}
	tok, _ := e.pc(e.user("ann", 150), "Desk")
	e.putBlob(tok, files["save"])
	// The blob fits, its manifest does not: an auto commit is refused...
	rec := e.do("POST", "/api/v1/games/g/snapshots", tok, body(t, manifest("g", "auto", "r1", files)))
	expect(t, rec, http.StatusInsufficientStorage, protocol.CodeQuotaExceeded)
	if e.manifestFiles() != 0 || e.count(`SELECT count(*) FROM snapshots`) != 0 {
		t.Fatal("a refused commit stored something")
	}
	// ...a protect commit may use the reserve.
	rec = e.do("POST", "/api/v1/games/g/snapshots", tok, body(t, manifest("g", "protect", "r2", files)))
	expect(t, rec, http.StatusCreated, "")
}

func TestCommitTakesAGameOutOfTheTrash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	e.backup(tok, "stardew", "auto", "r1", farm)
	var res protocol.TrashResult
	decodeBody(t, e.do("POST", "/api/v1/games/stardew/trash", tok, ""), &res)
	if !res.Trashed || !e.games(tok)["stardew"].Trashed {
		t.Fatalf("trash: %+v", res)
	}
	// Still backed up here: checkin calls it stale, and the commit, even
	// an unchanged one, takes it out.
	var ci protocol.CheckinResult
	decodeBody(t, e.do("POST", "/api/v1/checkin", tok, `{"games":[{"id":"stardew","tree":"`+manifest("stardew", "auto", "", farm).Tree+`"}]}`), &ci)
	if !slices.Equal(ci.Stale, []string{"stardew"}) {
		t.Fatalf("stale %v", ci.Stale)
	}
	e.backup(tok, "stardew", "auto", "r2", farm)
	if e.games(tok)["stardew"].Trashed {
		t.Fatal("an unchanged commit left the game in the trash")
	}
	decodeBody(t, e.do("POST", "/api/v1/games/stardew/trash", tok, ""), &res)
	e.backup(tok, "stardew", "auto", "r3", map[string]string{"new": "content"})
	if e.games(tok)["stardew"].Trashed {
		t.Fatal("a new commit left the game in the trash")
	}
}

func TestCommitAfterAnUnreadableHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 10<<30)
	tok, _ := e.pc(user, "Desk")
	first := e.backup(tok, "g", "auto", "r1", map[string]string{"a": "1"})
	if err := e.store.RemoveManifest(user, blobstore.GameKey("g"), first.ID); err != nil {
		t.Fatal(err)
	}
	second := e.backup(tok, "g", "auto", "r2", map[string]string{"a": "1", "b": "2"})
	if h := e.games(tok)["g"].Heads[0]; h.Snapshot != second.ID {
		t.Fatalf("head %s, want %s", h.Snapshot, second.ID)
	}
	if e.count(`SELECT count(*) FROM snapshots WHERE id = ? AND pinned = 1`, first.ID) != 1 {
		t.Fatal("the unreadable head was not kept")
	}
}
