// Package retention thins and expires restore points on the server's
// clock and removes what nothing uses any more (docs/design.md, "Retention
// and cleanup"). It runs at start when a daily run was missed and every day
// at 03:00 UTC.
package retention

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/ApolloF/syncer-server/protocol"
)

// The shape of a library's history and the waits before anything goes for
// good.
const (
	// DefaultKeepDays is used when a library's keep_days is not a positive
	// number.
	DefaultKeepDays = 30
	// keepAll is how long every restore point stays.
	keepAll = 24 * time.Hour
	// keepDaily is how long one restore point per day stays; after that
	// one per week until keep days.
	keepDaily = 7 * 24 * time.Hour
	// keepPinned is how long protect and pinned restore points stay (or
	// keep days, when that is longer).
	keepPinned = 365 * 24 * time.Hour

	// ExpiredFor is how long an expired restore point can be restored from
	// the trash before it is removed for good.
	ExpiredFor = 7 * 24 * time.Hour
	// TrashFor is how long a game stays in the trash.
	TrashFor = 30 * 24 * time.Hour
	// UnusedFor is how long a blob nothing references, a manifest file
	// without a row and an upload file without a row are kept.
	UnusedFor = 24 * time.Hour
	// PCGone is how long a PC may stay unseen before its heads stop being
	// heads.
	PCGone = 365 * 24 * time.Hour

	// MaxStep is the most the job's time moves on per run: a server that
	// was off, or whose clock jumped ahead, catches up a week per run.
	MaxStep = 7 * 24 * time.Hour
	// MaxBehind is how far the clock may be behind the last run before the
	// job refuses to run.
	MaxBehind = time.Hour
)

// Point is a restore point as the policy sees it.
type Point struct {
	ID          string
	Game        string
	PC          string
	Kind        string // protocol.KindAuto or protocol.KindProtect
	CommittedAt time.Time
	Pinned      bool
}

// Expire returns the ids of points (the live restore points of one
// library) that expire at t:
//
//   - heads and each game's newest point always stay;
//   - protect and pinned points stay for a year (or keepDays, if longer);
//   - every other point stays for 24 hours; after that, per game and PC,
//     the newest point of each UTC day stays while that day began less
//     than a week ago, then the newest of each ISO week (UTC) until the
//     point is keepDays old.
//
// Points that stay for one of the first two reasons do not count as their
// day's or week's point, so the newest plain point of that day or week
// stays as well. A whole day moves from daily to weekly at once, so a
// point kept as its day's newest is the one its week keeps later: running
// this every day ends in the same shape as running it once.
func Expire(points []Point, heads map[string]bool, keepDays int, t time.Time) []string {
	if keepDays <= 0 {
		keepDays = DefaultKeepDays
	}
	keepFor := time.Duration(keepDays) * 24 * time.Hour
	pinnedFor := max(keepPinned, keepFor)

	sorted := slices.Clone(points)
	slices.SortFunc(sorted, func(a, b Point) int { // newest first
		if c := b.CommittedAt.Compare(a.CommittedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})
	newest := map[string]string{} // game -> its newest point
	for _, p := range sorted {
		if _, ok := newest[p.Game]; !ok {
			newest[p.Game] = p.ID
		}
	}
	keep := func(p Point) bool { return heads[p.ID] || newest[p.Game] == p.ID }

	type bucketKey struct{ game, pc, name string }
	taken := map[bucketKey]bool{}
	var out []string
	for _, p := range sorted {
		if keep(p) {
			continue
		}
		age := t.Sub(p.CommittedAt)
		if p.Kind != protocol.KindAuto || p.Pinned {
			if age >= pinnedFor {
				out = append(out, p.ID)
			}
			continue
		}
		switch {
		case age < keepAll:
		case age >= keepFor:
			out = append(out, p.ID)
		default:
			b := bucketKey{p.Game, p.PC, bucket(p.CommittedAt, t)}
			if taken[b] {
				out = append(out, p.ID)
			}
			taken[b] = true
		}
	}
	return out
}

// bucket names the UTC day or ISO week a point made at at is thinned
// within at time t.
func bucket(at, t time.Time) string {
	at = at.UTC()
	day := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
	if t.Sub(day) < keepDaily {
		return day.Format("2006-01-02")
	}
	y, w := at.ISOWeek()
	return fmt.Sprintf("%d-W%02d", y, w)
}

// NextRun is the first daily run time (03:00 UTC) after t.
func NextRun(t time.Time) time.Time {
	t = t.UTC()
	next := time.Date(t.Year(), t.Month(), t.Day(), 3, 0, 0, 0, time.UTC)
	if !next.After(t) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}
