package retention

import (
	"slices"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/protocol"
)

func TestExpireShape(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) // a Saturday
	at := func(s string) time.Time {
		v, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	auto := func(id, pc, when string) Point {
		return Point{ID: id, Game: "g", PC: pc, Kind: protocol.KindAuto, CommittedAt: at(when)}
	}
	points := []Point{
		auto("hour", "a", "2026-11-28 11:00"),      // the last 24 hours all stay
		auto("day-23h", "a", "2026-11-27 13:00"),   //
		auto("day-25h", "a", "2026-11-27 11:00"),   // the newest of 11-27 past 24 hours
		auto("day-30h", "a", "2026-11-27 06:00"),   // goes
		auto("b-day-30h", "b", "2026-11-27 06:00"), // another PC's day: stays
		auto("tue-late", "a", "2026-11-24 20:00"),
		auto("tue-early", "a", "2026-11-24 10:00"), // goes
		auto("sun", "a", "2026-11-22 09:00"),       // 11-22 began 6.5 days ago: still daily
		auto("w47-fri", "a", "2026-11-20 08:00"),   // the newest of week 47 outside the daily days
		auto("w47-wed", "a", "2026-11-18 08:00"),   // goes
		auto("w46", "a", "2026-11-10 08:00"),
		auto("29d", "a", "2026-10-30 13:00"),
		auto("31d", "a", "2026-10-28 12:00"), // past keep days: goes
		{ID: "protect-200d", Game: "g", PC: "a", Kind: protocol.KindProtect, CommittedAt: now.AddDate(0, 0, -200)},
		{ID: "protect-366d", Game: "g", PC: "a", Kind: protocol.KindProtect, CommittedAt: now.AddDate(0, 0, -366)}, // goes
		{ID: "pinned-100d", Game: "g", PC: "a", Kind: protocol.KindAuto, CommittedAt: now.AddDate(0, 0, -100), Pinned: true},
		{ID: "pinned-w47", Game: "g", PC: "a", Kind: protocol.KindAuto, CommittedAt: at("2026-11-20 09:00"), Pinned: true},
		auto("head-60d", "c", "2026-09-29 12:00"),
		{ID: "newest-90d", Game: "h", PC: "a", Kind: protocol.KindAuto, CommittedAt: now.AddDate(0, 0, -90)},
		{ID: "older-91d", Game: "h", PC: "a", Kind: protocol.KindAuto, CommittedAt: now.AddDate(0, 0, -91)}, // goes
	}
	got := Expire(points, map[string]bool{"head-60d": true}, 30, now)
	slices.Sort(got)
	want := []string{"31d", "day-30h", "older-91d", "protect-366d", "tue-early", "w47-wed"}
	if !slices.Equal(got, want) {
		t.Fatalf("expired %v, want %v", got, want)
	}
}

func TestExpireKeepDays(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "new", Game: "g", PC: "a", Kind: protocol.KindAuto, CommittedAt: now},
		{ID: "40d", Game: "g", PC: "a", Kind: protocol.KindAuto, CommittedAt: now.AddDate(0, 0, -40)},
		{ID: "pin-380d", Game: "g", PC: "a", Kind: protocol.KindAuto, CommittedAt: now.AddDate(0, 0, -380), Pinned: true},
	}
	for _, c := range []struct {
		keepDays int
		want     []string
	}{
		{0, []string{"40d", "pin-380d"}}, // not set: 30 days
		{60, []string{"pin-380d"}},
		{400, nil}, // pinned points stay as long as keep days, when that is longer than a year
	} {
		got := Expire(points, nil, c.keepDays, now)
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("keep days %d: expired %v, want %v", c.keepDays, got, c.want)
		}
	}
}

func TestExpireFutureCommit(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "future", Game: "g", PC: "a", Kind: protocol.KindAuto, CommittedAt: now.Add(48 * time.Hour)},
		{ID: "now", Game: "g", PC: "a", Kind: protocol.KindAuto, CommittedAt: now},
	}
	if got := Expire(points, nil, 30, now); len(got) != 0 {
		t.Fatalf("expired %v, want nothing", got)
	}
}

func TestNextRun(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ at, want string }{
		{"2026-11-28T02:59:59Z", "2026-11-28T03:00:00Z"},
		{"2026-11-28T03:00:00Z", "2026-11-29T03:00:00Z"},
		{"2026-11-28T23:00:00Z", "2026-11-29T03:00:00Z"},
		{"2026-11-28T04:30:00+02:00", "2026-11-28T03:00:00Z"}, // 02:30 UTC,
	} {
		at, _ := time.Parse(time.RFC3339, c.at)
		want, _ := time.Parse(time.RFC3339, c.want)
		if got := NextRun(at); !got.Equal(want) {
			t.Errorf("NextRun(%s) = %s, want %s", c.at, got, c.want)
		}
	}
}
