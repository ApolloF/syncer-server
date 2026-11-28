package retention

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// made is a restore point a test committed.
type made struct {
	id, pc, game, kind string
	at                 time.Time
	pinned             bool
}

func TestSixtyDaysFromTwoPCs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a, b, c := e.pc(u, "A"), e.pc(u, "B"), e.pc(u, "C")
	var all []made
	add := func(s protocol.Snapshot, pc library.Caller) {
		all = append(all, made{id: s.ID, pc: pc.PC, game: s.Game, kind: s.Kind, at: s.CommittedAt})
	}
	var protect, pinned, first, lone string
	for h := 1; h <= 60*24; h++ {
		e.clock.Add(time.Hour)
		now := e.clock.Now()
		switch now.Hour() % 12 { // A every 12 hours, B 6 hours later
		case 0:
			add(e.save(a, "stardew"), a)
		case 6:
			add(e.save(b, "stardew"), b)
		}
		switch h {
		case 5, 10: // C backs up another game twice, then is removed
			add(e.save(c, "terraria"), c)
			if first == "" {
				first = all[len(all)-1].id
			} else {
				lone = all[len(all)-1].id
			}
		case 20:
			e.exec(`UPDATE pcs SET removed = ? WHERE id = ?`, now.Unix(), c.PC)
		case 50:
			s := e.commit(a, "stardew", protocol.KindProtect, map[string]string{"save": "before a restore"})
			add(s, a)
			protect = s.ID
		case 80:
			pinned = all[len(all)-1].id // B's, made at 06:00
			if err := e.lib.Pin(ctx, b, pinned); err != nil {
				t.Fatal(err)
			}
			all[len(all)-1].pinned = true
		}
		if now.Hour() == 3 {
			e.seen(a)
			e.seen(b)
			e.run()
		}
	}
	end := e.clock.Now()

	heads := map[string]bool{}
	for _, g := range must(e.lib.Games(ctx, a)) {
		for _, h := range g.Heads {
			heads[h.Snapshot] = true
		}
	}
	if len(heads) != 2 {
		t.Fatalf("heads %v, want A's and B's of stardew (C was removed)", heads)
	}
	live := map[string]bool{}
	for _, m := range all {
		if e.state(m.id) == "live" {
			live[m.id] = true
		}
	}
	for id := range heads {
		if !live[id] {
			t.Errorf("head %s did not survive", id)
		}
	}
	for what, id := range map[string]string{"protect": protect, "pinned": pinned, "terraria's newest": lone} {
		if !live[id] {
			t.Errorf("the %s point %s did not survive", what, id)
		}
	}
	if e.state(first) != "gone" {
		t.Errorf("C's first terraria point is %s, want gone", e.state(first))
	}

	// Per PC: everything from the last 24 hours, one point per day for the
	// days that began less than a week ago, one per ISO week until 30 days.
	for _, pc := range []string{a.PC, b.PC} {
		days, weeks := map[string][]made{}, map[string][]made{}
		for _, m := range all {
			if m.pc != pc || m.kind != protocol.KindAuto || m.pinned || heads[m.id] {
				continue
			}
			age := end.Sub(m.at)
			dayStart := m.at.Truncate(24 * time.Hour)
			switch {
			case age < 24*time.Hour:
				if !live[m.id] {
					t.Errorf("%s: %s from the last day is gone", pc, m.at)
				}
			case age >= 30*24*time.Hour:
				if live[m.id] {
					t.Errorf("%s: %s is older than 30 days and still here", pc, m.at)
				}
			case end.Sub(dayStart) < 7*24*time.Hour:
				days[dayStart.Format(time.DateOnly)] = append(days[dayStart.Format(time.DateOnly)], m)
			default:
				y, w := m.at.ISOWeek()
				k := fmt.Sprintf("%d-W%02d", y, w)
				weeks[k] = append(weeks[k], m)
			}
		}
		if len(days) < 5 || len(weeks) < 4 {
			t.Fatalf("%s: %d days and %d weeks in the thinned range", pc, len(days), len(weeks))
		}
		for name, group := range map[string]map[string][]made{"day": days, "week": weeks} {
			for k, ms := range group {
				var kept []time.Time
				newest := ms[0].at
				for _, m := range ms {
					if live[m.id] {
						kept = append(kept, m.at)
					}
					if m.at.After(newest) {
						newest = m.at
					}
				}
				if len(kept) != 1 || !kept[0].Equal(newest) {
					t.Errorf("%s: %s %s keeps %v of %d points, want only the newest %s", pc, name, k, kept, len(ms), newest)
				}
			}
		}
	}

	// Thinning every day ends where thinning once would.
	var points []Point
	for _, m := range all {
		points = append(points, Point{ID: m.id, Game: m.game, PC: m.pc, Kind: m.kind, CommittedAt: m.at, Pinned: m.pinned})
	}
	once := map[string]bool{}
	for _, p := range points {
		once[p.ID] = true
	}
	for _, id := range Expire(points, heads, 30, end) {
		delete(once, id)
	}
	if !maps.Equal(once, live) {
		t.Errorf("%d points stay after daily runs, %d after one run at the end", len(live), len(once))
	}

	// PCs only see what is live.
	page := must(e.lib.Snapshots(ctx, a, "stardew", "", 200))
	n := 0
	for _, m := range all {
		if m.game == "stardew" && live[m.id] {
			n++
		}
	}
	if len(page.Snapshots) != n {
		t.Errorf("a PC lists %d restore points, want the %d live ones", len(page.Snapshots), n)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestRestoreExpired(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	old := e.commit(a, "stardew", protocol.KindAuto, map[string]string{"save": "old farm", "info": "shared"})
	e.clock.Add(time.Hour)
	e.commit(a, "stardew", protocol.KindAuto, map[string]string{"save": "new farm", "info": "shared"})
	other := e.commit(a, "terraria", protocol.KindAuto, map[string]string{"world": "old world"})
	e.clock.Add(time.Hour)
	e.commit(a, "terraria", protocol.KindAuto, map[string]string{"world": "new world"})

	e.days(30, func() { e.seen(a) })
	if e.state(old.ID) != "expired" || e.state(other.ID) != "expired" {
		t.Fatalf("after 30 days: %s and %s, want both expired", e.state(old.ID), e.state(other.ID))
	}
	if _, err := e.lib.Manifest(ctx, a, old.ID); !isCode(err, protocol.CodeNotFound) {
		t.Fatalf("a PC reads an expired point: %v", err)
	}
	e.days(6, func() { e.seen(a) })
	if !e.hasBlob(u, "old farm") || !e.hasBlob(u, "old world") {
		t.Fatal("an expired point lost its blobs within 7 days")
	}
	if err := e.lib.RestoreExpired(ctx, u, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lib.Manifest(ctx, a, old.ID); err != nil {
		t.Fatalf("restored point: %v", err)
	}
	if e.count(`SELECT count(*) FROM snapshots WHERE id = ? AND pinned = 1 AND pin_reason = ?`, old.ID, library.PinRestored) != 1 {
		t.Fatal("a restored point is not pinned, so the next run would expire it again")
	}
	if err := e.lib.RestoreExpired(ctx, "userbob", old.ID); !isCode(err, protocol.CodeNotFound) {
		t.Fatalf("restore from another library: %v", err)
	}

	e.days(1, func() { e.seen(a) })
	if e.state(old.ID) != "live" {
		t.Fatalf("the restored point is %s", e.state(old.ID))
	}
	if e.state(other.ID) != "gone" {
		t.Fatalf("7 days after expiry the other point is %s, want gone", e.state(other.ID))
	}
	if err := e.lib.RestoreExpired(ctx, u, other.ID); !isCode(err, protocol.CodeNotFound) {
		t.Fatalf("restore after 7 days: %v", err)
	}
	if _, err := e.store.ReadManifest(u, blobstore.GameKey("terraria"), other.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the removed point's manifest: %v", err)
	}
	if !e.hasBlob(u, "old world") {
		t.Fatal("a blob went less than a day after its last reference")
	}
	e.days(1, func() { e.seen(a) })
	if e.hasBlob(u, "old world") {
		t.Fatal("a blob unused for a day is still there")
	}
	for _, c := range []string{"old farm", "new farm", "shared", "new world"} {
		if !e.hasBlob(u, c) {
			t.Errorf("blob %q of a live point is gone", c)
		}
	}
}

func isCode(err error, code string) bool {
	var pe *protocol.Error
	return errors.As(err, &pe) && pe.Code == code
}

// A server that was off for three weeks catches up a week per run, but a
// restore point expired by one of those runs still stays in the trash for 7
// days, and a blob sent just before a run still waits a day.
func TestCatchUpKeepsTheWaits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	thinned := e.save(a, "stardew")
	e.clock.Add(time.Hour)
	e.save(a, "stardew")
	e.clock.Add(time.Hour)
	e.save(a, "stardew")
	e.run()

	e.clock.Add(21 * 24 * time.Hour) // off for three weeks, started at 02:59
	e.seen(a)
	content := "sent just before the run"
	if err := e.lib.PutBlob(ctx, a, hashOf(content), int64(len(content)), false, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	e.run() // the run at start
	if e.state(thinned.ID) != "expired" {
		t.Fatalf("the first catch-up run left the thinned point %s", e.state(thinned.ID))
	}
	e.clock.Add(time.Minute)
	e.run() // the 03:00 run, a minute later
	if e.state(thinned.ID) != "expired" {
		t.Fatalf("a point expired a minute ago is %s, want still in the trash", e.state(thinned.ID))
	}
	if err := e.lib.RestoreExpired(ctx, u, thinned.ID); err != nil {
		t.Fatalf("restoring a point expired a minute ago: %v", err)
	}
	if !e.hasBlob(u, content) {
		t.Fatal("a blob sent a minute before a run went at the next one")
	}
}

func TestClockJumpMovesOneStepPerRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	var all []protocol.Snapshot
	for range 40 {
		e.clock.Add(24 * time.Hour)
		all = append(all, e.save(a, "stardew"))
	}
	e.seen(a)
	e.skip(0)
	e.run()
	last := e.clock.Now()
	if got := e.meta(metaLast); !got.Equal(last) {
		t.Fatalf("last run %s, want %s", got, last)
	}

	liveBefore := map[string]bool{}
	for _, s := range all {
		if e.state(s.ID) == "live" {
			liveBefore[s.ID] = true
		}
	}

	e.clock.Add(400 * 24 * time.Hour)
	e.seen(a)
	res := e.run()
	if want := last.Add(MaxStep); !res.At.Equal(want) {
		t.Fatalf("job time %s, want %s", res.At, want)
	}
	// What stays is what a run 7 days after the last one keeps, and
	// nothing live before is removed for good: it waits 7 more days.
	head := all[len(all)-1].ID
	want := map[string]bool{}
	for _, s := range all {
		want[s.ID] = true
	}
	for _, id := range Expire(points(all), map[string]bool{head: true}, 30, res.At) {
		delete(want, id)
	}
	live := map[string]bool{}
	for _, s := range all {
		switch e.state(s.ID) {
		case "live":
			live[s.ID] = true
		case "gone":
			if liveBefore[s.ID] {
				t.Errorf("%s was removed for good by the jump", s.CommittedAt)
			}
		}
	}
	if !maps.Equal(live, want) || len(live) < 3 {
		t.Fatalf("%d points live after the jump, want %d (a 400-day step would leave only the head)", len(live), len(want))
	}
	if due, err := e.job.missed(ctx); err != nil || due {
		t.Fatalf("a restart right after the run would run it again: %v %v", due, err)
	}
	res = e.run()
	if want := last.Add(2 * MaxStep); !res.At.Equal(want) {
		t.Fatalf("second run at %s, want %s", res.At, want)
	}
}

func points(snaps []protocol.Snapshot) []Point {
	var out []Point
	for _, s := range snaps {
		out = append(out, Point{ID: s.ID, Game: s.Game, PC: s.PC, Kind: s.Kind, CommittedAt: s.CommittedAt})
	}
	return out
}

func TestClockBehindRunsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	old := e.save(a, "stardew")
	e.clock.Add(time.Hour)
	e.save(a, "stardew")
	e.clock.Add(40 * 24 * time.Hour)
	last := e.clock.Now().Add(2 * time.Hour)
	e.setMeta(metaLast, last)

	res := e.run()
	if !res.ClockBehind || e.state(old.ID) != "live" {
		t.Fatalf("clock 2 hours behind: %+v, old point %s", res, e.state(old.ID))
	}
	if got := e.meta(metaLast); !got.Equal(last) {
		t.Fatalf("the last run moved to %s", got)
	}
	if err := e.job.Check(ctx); !errors.Is(err, ErrClockBehind) {
		t.Fatalf("Check: %v", err)
	}

	e.clock.Add(90 * time.Minute) // 30 minutes behind: runs
	res = e.run()
	if res.ClockBehind || e.state(old.ID) != "expired" {
		t.Fatalf("clock 30 minutes behind: %+v, old point %s", res, e.state(old.ID))
	}
	if got := e.meta(metaLast); !got.Equal(last) {
		t.Fatalf("a run behind the last one moved it back to %s", got)
	}
	if err := e.job.Check(ctx); err != nil {
		t.Fatalf("Check: %v", err)
	}
}

func TestShrinkGuard(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	files := func(names ...string) map[string]string {
		m := map[string]string{}
		for _, n := range names {
			m[n] = "content of " + n
		}
		return m
	}
	pinnedFor := func(id string) string {
		var pinned int
		var reason string
		if err := e.db.QueryRowContext(ctx, `SELECT pinned, pin_reason FROM snapshots WHERE id = ?`, id).Scan(&pinned, &reason); err != nil {
			t.Fatal(err)
		}
		if pinned == 0 {
			return ""
		}
		return reason
	}
	steps := []struct {
		name  string
		files []string
		pin   bool // the previous head gets pinned
	}{
		{"first", []string{"a", "b", "c", "d"}, false},
		{"only added", []string{"a", "b", "c", "d", "e", "f", "g", "h"}, false},
		{"half went, more than came", []string{"a", "b", "c", "d", "x"}, true},
		{"less than half went", []string{"a", "b", "c", "x"}, false},
		{"more came than went", []string{"a", "n1", "n2", "n3", "n4"}, false},
		{"as many came as went", []string{"a", "m1", "m2", "m3", "m4"}, false},
		{"most went", []string{"a"}, true},
		{"nothing went", []string{"a", "z"}, false},
	}
	var prev protocol.Snapshot
	for _, s := range steps {
		e.clock.Add(time.Hour)
		snap := e.commit(a, "stardew", protocol.KindAuto, files(s.files...))
		if prev.ID != "" {
			want := ""
			if s.pin {
				want = library.PinShrink
			}
			if got := pinnedFor(prev.ID); got != want {
				t.Errorf("%s: previous head pinned %q, want %q", s.name, got, want)
			}
		}
		prev = snap
	}

	// A previous head whose manifest cannot be read is pinned too.
	if err := e.store.RemoveManifest(u, blobstore.GameKey("stardew"), prev.ID); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(time.Hour)
	e.commit(a, "stardew", protocol.KindAuto, files("a", "z", "y"))
	if got := pinnedFor(prev.ID); got != library.PinShrink {
		t.Fatalf("unreadable previous head pinned %q", got)
	}

	// Shrink pins outlast the thinning.
	e.skip(40 * 24 * time.Hour)
	e.seen(a)
	e.run()
	if n := e.count(`SELECT count(*) FROM snapshots WHERE expired = 0`); n != 4 {
		t.Fatalf("%d points live after 40 days, want the 3 pinned ones and the head", n)
	}
	if n := e.count(`SELECT count(*) FROM snapshots WHERE pinned = 1 AND expired = 0`); n != 3 {
		t.Fatalf("%d pinned points live after 40 days, want 3", n)
	}
}

func TestStaleHeads(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a, b, c := e.pc(u, "A"), e.pc(u, "B"), e.pc(u, "C")
	e.save(a, "stardew")
	e.clock.Add(time.Hour)
	headA := e.save(a, "stardew")
	e.clock.Add(time.Hour)
	headC := e.save(c, "stardew")
	e.clock.Add(time.Hour)
	headB := e.save(b, "stardew") // the game's newest

	e.exec(`UPDATE pcs SET removed = ? WHERE id = ?`, e.clock.Now().Unix(), c.PC)
	e.days(1, func() { e.seen(b) })
	if e.count(`SELECT count(*) FROM heads WHERE pc = ?`, c.PC) != 0 {
		t.Fatal("a removed PC still has a head")
	}

	e.skip(363 * 24 * time.Hour)
	e.seen(b)
	e.run()
	if e.count(`SELECT count(*) FROM heads WHERE pc = ?`, a.PC) != 1 || e.state(headA.ID) != "live" {
		t.Fatal("A lost its head before a year unseen")
	}
	e.days(1, func() { e.seen(b) })
	if e.count(`SELECT count(*) FROM heads WHERE pc = ?`, a.PC) != 0 {
		t.Fatal("A, unseen for 365 days, still has a head")
	}
	if e.state(headA.ID) != "expired" || e.state(headC.ID) == "live" {
		t.Fatalf("former heads: A's %s, C's %s; want both thinned", e.state(headA.ID), e.state(headC.ID))
	}
	if e.state(headB.ID) != "live" {
		t.Fatal("B's head is gone")
	}
}

func TestTrashedGameGoesAfter30Days(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	s1 := e.commit(a, "stardew", protocol.KindAuto, map[string]string{"save": "one"})
	e.clock.Add(time.Hour)
	e.commit(a, "stardew", protocol.KindAuto, map[string]string{"save": "two"})
	if res := must(e.lib.Trash(ctx, a, "stardew")); !res.Trashed {
		t.Fatal("not trashed")
	}
	e.days(29, func() { e.seen(a) })
	if e.count(`SELECT count(*) FROM snapshots WHERE game = 'stardew' AND expired = 0`) != 2 {
		t.Fatal("a game in the trash was thinned")
	}
	e.days(1, func() { e.seen(a) })
	if e.count(`SELECT count(*) FROM games`) != 0 || e.count(`SELECT count(*) FROM snapshots`) != 0 ||
		e.count(`SELECT count(*) FROM heads`) != 0 || e.count(`SELECT count(*) FROM snapshot_blobs`) != 0 {
		t.Fatal("a game 30 days in the trash is still there")
	}
	if _, err := e.store.ReadManifest(u, blobstore.GameKey("stardew"), s1.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest of a removed game: %v", err)
	}
	if !e.hasBlob(u, "one") {
		t.Fatal("blobs went at once")
	}
	e.days(1, func() { e.seen(a) })
	if e.hasBlob(u, "one") || e.hasBlob(u, "two") {
		t.Fatal("blobs of a removed game are still there a day later")
	}
}

func TestUnusedBlobs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	put := func(content string) {
		if err := e.lib.PutBlob(ctx, a, hashOf(content), int64(len(content)), false, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	put("never committed")
	put("sent again")
	e.run()
	e.clock.Add(23 * time.Hour)
	put("sent again") // the day starts over
	e.run()
	if !e.hasBlob(u, "never committed") {
		t.Fatal("an unused blob went within a day")
	}
	e.clock.Add(2 * time.Hour)
	e.run()
	if e.hasBlob(u, "never committed") {
		t.Fatal("a blob unused for a day is still there")
	}
	if !e.hasBlob(u, "sent again") {
		t.Fatal("a blob sent again went a day after the first upload")
	}
	// A commit references it again: it stays.
	e.commit(a, "stardew", protocol.KindAuto, map[string]string{"save": "sent again"})
	e.clock.Add(48 * time.Hour)
	e.seen(a)
	e.run()
	if !e.hasBlob(u, "sent again") {
		t.Fatal("a referenced blob went")
	}
}

func TestManifestsWithoutRow(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	live := e.save(a, "stardew") // committed with clientRef ref-1
	e.run()                      // the index has every commit until now
	e.clock.Add(2 * time.Hour)
	// A blob that only a manifest without a row names, unused for days.
	content := "only in the newer manifest"
	if err := e.lib.PutBlob(ctx, a, hashOf(content), int64(len(content)), false, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	// A commit that crashed after its manifest and was retried, a removed
	// point whose file stayed, the same written an hour ago, and one the
	// index lacks.
	retried := e.rowless(u, a.PC, "ref-1", now.Add(-time.Hour), now.Add(-25*time.Hour))
	removed := e.rowless(u, a.PC, "gone-ref", start.Add(-time.Hour), now.Add(-25*time.Hour))
	fresh := e.rowless(u, a.PC, "gone-ref-2", start.Add(-time.Hour), now.Add(-time.Hour))
	newer := e.rowless(u, a.PC, "lost-ref", now.Add(-time.Hour), now.Add(-72*time.Hour),
		protocol.File{Path: "save", Size: int64(len(content)), MTime: 1, Hash: hashOf(content)})

	res := e.run()
	if e.manifestExists(u, retried) || e.manifestExists(u, removed) || !e.manifestExists(u, fresh) || res.ManifestsRemoved != 2 {
		t.Fatalf("retried kept %v, removed kept %v, fresh kept %v, %d removed",
			e.manifestExists(u, retried), e.manifestExists(u, removed), e.manifestExists(u, fresh), res.ManifestsRemoved)
	}
	e.clock.Add(25 * time.Hour)
	e.seen(a)
	if res := e.run(); e.manifestExists(u, fresh) || res.ManifestsRemoved != 1 {
		t.Fatalf("fresh kept %v a day later, %d removed", e.manifestExists(u, fresh), res.ManifestsRemoved)
	}
	if !e.manifestExists(u, newer) {
		t.Fatal("a manifest the index lacks was removed: rebuild-index needs it")
	}
	if !e.manifestExists(u, live.ID) {
		t.Fatal("a manifest with a row was removed")
	}
	if !e.hasBlob(u, content) {
		t.Fatal("a blob named by a kept manifest was removed")
	}
}

// After an older copy of the index was put back, the manifests committed
// after it are the only record of those restore points: a PC backing up to
// the restored server must not make retention remove them, and
// rebuild-index must still add them afterwards.
func TestLostManifestsOutlastLaterCommits(t *testing.T) {
	t.Parallel()
	for _, firstDay := range []bool{false, true} {
		// The copy was taken after a run that saw its last commit, or on
		// the first day, when the only run so far came before any commit.
		t.Run(map[bool]string{false: "a run before the copy", true: "the first day"}[firstDay], func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			u := e.user("ann")
			a := e.pc(u, "A")
			if firstDay {
				e.run()
			}
			e.save(a, "stardew") // the copy's last commit
			if !firstDay {
				e.run()
			}
			// What the copy lacks: a commit and a copy made after it.
			content := "only the lost restore points have this"
			if err := e.lib.PutBlob(ctx, a, hashOf(content), int64(len(content)), false, strings.NewReader(content)); err != nil {
				t.Fatal(err)
			}
			file := protocol.File{Path: "save", Size: int64(len(content)), MTime: 1, Hash: hashOf(content)}
			lost := e.rowless(u, a.PC, "lost-ref", start.Add(time.Hour), start.Add(time.Hour), file)
			copied := e.rowless(u, a.PC, "copy."+blobstore.GameKey("stardew")+".20260801T000000Z-00000000",
				start.Add(-30*24*time.Hour), start.Add(time.Hour), file)

			e.clock.Add(2 * time.Hour)
			e.save(a, "stardew") // the PC backs up to the restored server
			for range 3 {
				e.clock.Add(25 * time.Hour)
				e.seen(a)
				if res := e.run(); res.ManifestsLost != 2 {
					t.Errorf("a run counted %d lost manifests, want 2", res.ManifestsLost)
				}
			}
			for what, id := range map[string]string{"commit": lost, "copy": copied} {
				if !e.manifestExists(u, id) {
					t.Errorf("the lost %s's manifest was removed", what)
				}
			}
			if !e.hasBlob(u, content) {
				t.Error("the blob only the lost manifests name was removed")
			}

			rep, err := e.lib.Rebuild(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for what, id := range map[string]string{"commit": lost, "copy": copied} {
				if !slices.Contains(rep.Added, id) {
					t.Errorf("rebuild-index did not add the lost %s: %+v", what, rep)
				}
			}
			e.clock.Add(time.Hour)
			if res := e.run(); res.ManifestsLost != 0 {
				t.Errorf("after rebuild-index a run counted %d lost manifests", res.ManifestsLost)
			}
		})
	}
}

func TestOrphanUploadFiles(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	u := e.user("ann")
	a := e.pc(u, "A")
	pending := must2(e.lib.StartUpload(ctx, a, hashOf("big"), 40<<20, false))
	tmp := e.store.TmpDir()
	orphan := filepath.Join(tmp, "upload-"+"0123456789abcdef0123456789abcdef")
	young := filepath.Join(tmp, "upload-"+"fedcba9876543210fedcba9876543210")
	other := filepath.Join(tmp, "notes.txt")
	for _, p := range []string{orphan, young, other} {
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := e.clock.Now()
	old := now.Add(-25 * time.Hour)
	for _, p := range []string{orphan, other, filepath.Join(tmp, "upload-"+pending.ID)} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(young, now, now); err != nil {
		t.Fatal(err)
	}
	res := e.run()
	if res.UploadsRemoved != 1 {
		t.Fatalf("%d upload files removed, want 1", res.UploadsRemoved)
	}
	for p, want := range map[string]bool{orphan: false, young: true, other: true, filepath.Join(tmp, "upload-"+pending.ID): true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s: exists %v, want %v", filepath.Base(p), err == nil, want)
		}
	}
	if _, err := e.lib.Upload(ctx, a, pending.ID); err != nil {
		t.Fatalf("the pending upload: %v", err)
	}
}

func must2[T any](v T, _ bool, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestMissedRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if due, err := e.job.missed(ctx); err != nil || !due {
		t.Fatalf("a first start: due %v, %v", due, err)
	}
	e.run()
	e.clock.Add(23*time.Hour + 59*time.Minute)
	if due, _ := e.job.missed(ctx); due {
		t.Fatal("due before the next 03:00")
	}
	e.clock.Add(time.Minute)
	if due, _ := e.job.missed(ctx); !due {
		t.Fatal("not due after a missed 03:00")
	}
}
