package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/internal/scrub"
	"github.com/ApolloF/syncer-server/protocol"
)

// These tests drive the real PC API, the scrub and the offline commands on
// one data folder, with a fake clock.

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type server struct {
	t     *testing.T
	dir   string
	idx   *db.DB
	store *blobstore.Store
	auth  *auth.Service
	h     http.Handler
	clock *fakeClock
}

func newServer(t *testing.T, dir string, clock *fakeClock) *server {
	t.Helper()
	ctx := context.Background()
	idx, store, err := openStorage(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, dir: dir, idx: idx, store: store, clock: clock}
	s.auth, err = auth.New(idx, auth.Options{
		PublicURL: "http://localhost:8080", SecurityLog: db.NewSecurityLog(filepath.Join(dir, blobstore.SecurityLogFile)),
		SetupToken: "a-long-enough-setup-token", Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	lib := library.New(idx, store, library.Options{FreeBytes: func() (int64, bool, error) { return 0, false, nil }, Now: clock.Now})
	s.h = api.New(api.Options{Auth: s.auth, Library: lib, Version: "test", Now: clock.Now}).Handler()
	return s
}

func (s *server) close() { _ = s.idx.Close() }

func (s *server) exec(q string, args ...any) {
	s.t.Helper()
	if _, err := s.idx.ExecContext(context.Background(), q, args...); err != nil {
		s.t.Fatalf("%s: %v", q, err)
	}
}

func (s *server) user(name string) string {
	id := "user" + name
	s.exec(`INSERT INTO users (id, name, role, quota_bytes, created) VALUES (?, ?, 'user', ?, 1)`, id, name, 1<<30)
	return id
}

func (s *server) do(method, path, token string, body []byte) *httptest.ResponseRecorder {
	s.t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.RemoteAddr = "192.0.2.50:4000"
	r.Header.Set("User-Agent", "Syncer/1.5.0 (windows)")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, r)
	return rec
}

func (s *server) must(rec *httptest.ResponseRecorder, status int) *httptest.ResponseRecorder {
	s.t.Helper()
	if rec.Code != status {
		s.t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body)
	}
	return rec
}

func (s *server) pc(user, name string) string {
	s.t.Helper()
	code, _, err := s.auth.CreatePairCode(context.Background(), "192.0.2.1", user)
	if err != nil {
		s.t.Fatal(err)
	}
	rec := s.must(s.do("POST", "/api/v1/pair", "", []byte(`{"code":"`+code+`","name":"`+name+`"}`)), http.StatusOK)
	var p protocol.Paired
	decode(s.t, rec, &p)
	return p.Token
}

func (s *server) put(token, content string) string {
	s.t.Helper()
	h := hashOf(content)
	s.must(s.do("PUT", "/api/v1/blobs/"+h, token, []byte(content)), http.StatusNoContent)
	return h
}

func (s *server) missing(token string, hashes ...string) []string {
	s.t.Helper()
	b, _ := json.Marshal(protocol.BlobCheck{Hashes: hashes})
	rec := s.must(s.do("POST", "/api/v1/blobs/check", token, b), http.StatusOK)
	var res protocol.BlobCheckResult
	decode(s.t, rec, &res)
	return res.Missing
}

// backup uploads files (path -> content) and commits them; the clock moves
// a minute first, so every commit has its own time.
func (s *server) backup(token, game, kind string, files map[string]string) protocol.Snapshot {
	s.t.Helper()
	s.clock.Add(time.Minute)
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	m := protocol.Manifest{Format: 1, Game: game, Label: "Label of " + game, Kind: kind, ClientRef: randomRef(), Files: []protocol.File{}}
	for _, p := range paths {
		s.put(token, files[p])
		m.Files = append(m.Files, protocol.File{Path: p, Size: int64(len(files[p])), MTime: 1_700_000_000_000, Hash: hashOf(files[p])})
	}
	m.Tree = protocol.TreeHash(m.Files)
	b, _ := json.Marshal(&m)
	rec := s.must(s.do("POST", "/api/v1/games/"+game+"/snapshots", token, b), http.StatusCreated)
	var snap protocol.Snapshot
	decode(s.t, rec, &snap)
	return snap
}

var refN int

func randomRef() string {
	refN++
	return "ref" + strconv.Itoa(refN)
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func decode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
}

func blobPath(dir, user, hash string) string {
	return filepath.Join(dir, "libraries", user, "blobs", hash[:2], hash)
}

func flip(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x01
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runCmd(t *testing.T, dir string, args ...string) (int, string) {
	t.Helper()
	lookup := func(k string) (string, bool) {
		if k == "SYNCER_DATA" {
			return dir, true
		}
		return "", false
	}
	var out, errb bytes.Buffer
	code := run(args, lookup, nil, &out, &errb)
	return code, out.String() + errb.String()
}

func TestScrubMarksFlippedBlobAndUploadHealsIt(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
	s := newServer(t, dir, clock)
	defer s.close()
	u := s.user("ann")
	tok := s.pc(u, "Desk")
	s.backup(tok, "stardew", protocol.KindAuto, map[string]string{"Farm": "farm save", "Info": "game info"})
	bad, good := hashOf("farm save"), hashOf("game info")

	flip(t, blobPath(dir, u, bad))
	sleeps := 0
	res, err := scrub.Run(context.Background(), s.idx, s.store, scrub.Options{MBPS: 50, Now: clock.Now,
		Sleep: func(_ context.Context, d time.Duration) error { sleeps++; clock.Add(d); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Corrupt) != 1 || res.Corrupt[0] != (scrub.Blob{User: u, Hash: bad}) || res.Blobs != 2 || res.Manifests != 1 {
		t.Fatalf("scrub: %+v", res)
	}
	if sleeps == 0 {
		t.Error("the scrub never held back at 50 MB/s")
	}
	if got := s.missing(tok, bad, good); !slices.Equal(got, []string{bad}) {
		t.Fatalf("blobs/check after the scrub: %v, want [%s]", got, bad)
	}
	s.must(s.do("GET", "/api/v1/blobs/"+bad, tok, nil), http.StatusNotFound)

	s.put(tok, "farm save") // the next backup sends it again
	if got := s.missing(tok, bad, good); len(got) != 0 {
		t.Fatalf("blobs/check after the upload: %v", got)
	}
	rec := s.must(s.do("GET", "/api/v1/blobs/"+bad, tok, nil), http.StatusOK)
	if rec.Body.String() != "farm save" {
		t.Fatalf("healed blob reads %q", rec.Body)
	}
	if res, err = scrub.Run(context.Background(), s.idx, s.store, scrub.Options{}); err != nil || len(res.Corrupt) != 0 {
		t.Fatalf("second scrub: %+v, %v", res, err)
	}
}

func TestVerifyNamesTheSnapshotsABadBlobBreaks(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
	s := newServer(t, dir, clock)
	u := s.user("ann")
	desk, laptop := s.pc(u, "Desk"), s.pc(u, "Laptop")
	shared := s.backup(desk, "stardew", protocol.KindAuto, map[string]string{"Farm": "shared bytes"})
	other := s.backup(laptop, "stardew", protocol.KindAuto, map[string]string{"Farm": "shared bytes", "Extra": "x"})
	safe := s.backup(desk, "celeste", protocol.KindAuto, map[string]string{"Save": "celeste save"})
	s.close()

	if code, out := runCmd(t, dir, "verify"); code != 0 || !strings.Contains(out, "every restore point can be restored") {
		t.Fatalf("clean verify: %d\n%s", code, out)
	}
	flip(t, blobPath(dir, u, hashOf("shared bytes")))
	code, out := runCmd(t, dir, "verify")
	if code == 0 {
		t.Fatalf("verify exited 0 with a flipped blob:\n%s", out)
	}
	for _, id := range []string{shared.ID, other.ID} {
		if !strings.Contains(out, id+"  Label of stardew from ") {
			t.Errorf("verify does not name %s:\n%s", id, out)
		}
	}
	if strings.Contains(out, safe.ID) {
		t.Errorf("verify names %s, which is fine:\n%s", safe.ID, out)
	}
	if !strings.Contains(out, "2 restore points can't be restored") || !strings.Contains(out, "marked corrupt: blob "+hashOf("shared bytes")) {
		t.Errorf("verify output:\n%s", out)
	}
	// Offline, verify marks as the scrub does: the PCs are asked again.
	s = newServer(t, dir, clock)
	defer s.close()
	if got := s.missing(desk, hashOf("shared bytes")); len(got) != 1 {
		t.Fatalf("blobs/check after verify: %v", got)
	}
}

func TestRestoreFromDatabaseCopy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	s := newServer(t, dir, clock)
	ann := s.user("ann")
	desk := s.pc(ann, "Desk")
	s.backup(desk, "stardew", protocol.KindAuto, map[string]string{"Farm": "v1", "Info": "info"})
	pinned := s.backup(desk, "stardew", protocol.KindAuto, map[string]string{"Farm": "v2", "Info": "info"})
	s.must(s.do("POST", "/api/v1/snapshots/"+pinned.ID+"/pin", desk, nil), http.StatusNoContent)
	gone := s.backup(desk, "celeste", protocol.KindAuto, map[string]string{"Save": "c1"})
	// A manifest without a row from before the copy (a commit cut short):
	// rebuild-index must not bring it back.
	orphan := writeOrphan(t, s, ann, "stardew", clock.Now().Add(-time.Hour))

	clock.Add(time.Hour)
	copyPath, _, err := s.idx.Backup(ctx, filepath.Join(dir, blobstore.DBBackupsDir), clock.Now())
	if err != nil {
		t.Fatal(err)
	}

	// After the copy: new commits, a new PC, a copy of a game with a pinned
	// point, a shrink, a new user, and a manifest lost from disk.
	clock.Add(time.Hour)
	laptop := s.pc(ann, "Laptop")
	newer := s.backup(desk, "stardew", protocol.KindAuto, map[string]string{"Farm": "v3", "Info": "info", "Extra": "e"})
	s.backup(desk, "stardew", protocol.KindAuto, map[string]string{"Farm": "v4"})
	fromLaptop := s.backup(laptop, "stardew", protocol.KindAuto, map[string]string{"Farm": "laptop"})
	s.backup(laptop, "stardew", protocol.KindProtect, map[string]string{"Farm": "before restore"})
	s.must(s.do("POST", "/api/v1/games/stardew/copy", desk, []byte(`{"to":"stardew-split"}`)), http.StatusOK)
	bob := s.user("bob")
	bobPC := s.pc(bob, "Bob's PC")
	bobs := s.backup(bobPC, "doom", protocol.KindAuto, map[string]string{"Save": "doom"})
	lost := s.backup(desk, "celeste", protocol.KindAuto, map[string]string{"Save": "c2"})
	removeManifest(t, dir, ann, "celeste", gone.ID)
	removeManifest(t, dir, ann, "celeste", lost.ID)

	type row struct {
		ID, Game, PC, Kind string
		Pinned, Copied     int
	}
	rowsOf := func(idx *db.DB) map[string]row {
		t.Helper()
		rows, err := idx.QueryContext(ctx, `SELECT id, game, pc, kind, pinned, copied FROM snapshots WHERE user = ?`, ann)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]row{}
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.ID, &r.Game, &r.PC, &r.Kind, &r.Pinned, &r.Copied); err != nil {
				t.Fatal(err)
			}
			out[r.ID] = r
		}
		return out
	}
	want := rowsOf(s.idx)
	delete(want, gone.ID)
	delete(want, lost.ID)
	var copies int
	for _, r := range want {
		if r.Copied == 1 {
			copies++
			if src := want[sourceOf(t, s, r.ID)]; r.Pinned != src.Pinned {
				t.Fatalf("copy %s has pin %d, its source %s %d", r.ID, r.Pinned, src.ID, src.Pinned)
			}
		}
	}
	if copies != 6 { // old, pinned, newer, shrunk, fromLaptop, protect
		t.Fatalf("%d copies, want 6", copies)
	}
	heads := headsOf(t, s.idx, ann)
	for k, v := range heads {
		if v == gone.ID || v == lost.ID {
			delete(heads, k) // a head on a lost manifest goes; the PC's next backup makes a new one
		}
	}
	s.close()

	// The live database is lost; the newest copy goes back in its place.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(filepath.Join(dir, blobstore.DBFile+suffix)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, blobstore.DBFile), data, 0o600); err != nil {
		t.Fatal(err)
	}

	code, out := runCmd(t, dir, "rebuild-index")
	if code != 0 {
		t.Fatalf("rebuild-index: %d\n%s", code, out)
	}
	if !strings.Contains(out, "the database has no user "+bob) || strings.Contains(out, "added snapshot "+bobs.ID) {
		t.Errorf("bob's manifest was not skipped and reported:\n%s", out)
	}
	if strings.Contains(out, orphan) {
		t.Errorf("rebuild-index touched the old orphan %s:\n%s", orphan, out)
	}
	code, out = runCmd(t, dir, "verify", "--repair")
	if code != 0 {
		t.Fatalf("verify --repair: %d\n%s", code, out)
	}
	if !strings.Contains(out, "dropped snapshot "+gone.ID) {
		t.Errorf("verify --repair did not drop %s:\n%s", gone.ID, out)
	}

	s = newServer(t, dir, clock)
	defer s.close()
	got := rowsOf(s.idx)
	for id, w := range want {
		g, ok := got[id]
		switch {
		case !ok:
			t.Errorf("snapshot %s (%+v) is not back", id, w)
		case g != w:
			t.Errorf("snapshot %s came back as %+v, want %+v", id, g, w)
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			t.Errorf("snapshot %s is listed but should not be", id)
		}
	}
	if gotHeads := headsOf(t, s.idx, ann); !equalMaps(gotHeads, heads) {
		t.Errorf("heads %v, want %v", gotHeads, heads)
	}
	var removed int
	if err := s.idx.QueryRowContext(ctx, `SELECT removed FROM pcs WHERE id = ?`, fromLaptop.PC).Scan(&removed); err != nil || removed == 0 {
		t.Errorf("the laptop, paired after the copy, is not shown as removed: %d, %v", removed, err)
	}
	var reason string
	if err := s.idx.QueryRowContext(ctx, `SELECT pin_reason FROM snapshots WHERE id = ?`, newer.ID).Scan(&reason); err != nil || reason != library.PinShrink {
		t.Errorf("the head before the shrink is not pinned again: %q, %v", reason, err)
	}
	if code, out := runCmd(t, dir, "verify"); code != 0 {
		t.Errorf("verify after the restore: %d\n%s", code, out)
	}
}

// sourceOf is the snapshot id that copy id was copied from.
func sourceOf(t *testing.T, s *server, id string) string {
	t.Helper()
	var ref string
	if err := s.idx.QueryRowContext(context.Background(), `SELECT client_ref FROM snapshots WHERE id = ?`, id).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	return ref[strings.LastIndexByte(ref, '.')+1:]
}

func headsOf(t *testing.T, idx *db.DB, user string) map[string]string {
	t.Helper()
	rows, err := idx.QueryContext(context.Background(), `SELECT game || '/' || pc, snapshot FROM heads WHERE user = ?`, user)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func removeManifest(t *testing.T, dir, user, game, id string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, "libraries", user, "manifests", blobstore.GameKey(game), id+".json")); err != nil {
		t.Fatal(err)
	}
}

func writeOrphan(t *testing.T, s *server, user, game string, at time.Time) string {
	t.Helper()
	m := protocol.Manifest{Format: 1, Game: game, Kind: protocol.KindAuto, PC: "pc-gone", ClientRef: "orphan",
		CommittedAt: at, SavedAt: at, Files: []protocol.File{}}
	m.Tree = protocol.TreeHash(m.Files)
	data, err := protocol.MarshalManifest(&m)
	if err != nil {
		t.Fatal(err)
	}
	id := blobstore.NewSnapshotID(at)
	if err := s.store.WriteManifest(user, blobstore.GameKey(game), id, data); err != nil {
		t.Fatal(err)
	}
	return id
}
