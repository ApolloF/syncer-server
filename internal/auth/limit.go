package auth

import (
	"net/netip"
	"strings"
	"sync"
	"time"
)

// maxTracked bounds each limiter's memory. What happens to a new address or
// name when that many are live is up to the limiter: see window and lockout.
const maxTracked = 100_000

// sweepEvery is how often a full limiter looks for entries to drop, so a
// flood of new keys does not cost a walk over every entry each.
const sweepEvery = time.Second

// addrKey is the key an address is limited by: the address itself for
// IPv4, its /64 for IPv6 (one host usually has the whole /64).
func addrKey(addr string) string {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return addr
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, _ := a.WithZone("").Prefix(64)
	return p.String()
}

// nameKey folds a user name the way the users table compares it, and more
// (NOCASE folds only ASCII): two spellings of one name share one limit.
func nameKey(name string) string { return strings.ToLower(name) }

// window allows at most max tries per key within per, as a sliding window.
//
// When maxTracked keys are live, a try from a new key goes ahead untracked.
// Refusing it would let anyone with that many addresses (two IPv6 /48s are
// enough) lock everyone out, and an attacker with that many addresses is not
// slowed by a per-address limit anyway; the name lock still bounds guessing.
type window struct {
	mu    sync.Mutex
	max   int
	per   time.Duration
	tries map[string][]time.Time
	swept time.Time
}

func newWindow(max int, per time.Duration) *window {
	return &window{max: max, per: per, tries: map[string][]time.Time{}}
}

// allow records a try for key at now and says whether it may go ahead.
func (w *window) allow(key string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	ts, tracked := w.tries[key]
	live := w.live(ts, now)
	if len(live) >= w.max {
		w.tries[key] = live
		return false
	}
	if !tracked && len(w.tries) >= maxTracked {
		if now.Sub(w.swept) >= sweepEvery || now.Before(w.swept) {
			w.sweep(now)
		}
		if len(w.tries) >= maxTracked {
			return true
		}
	}
	w.tries[key] = append(live, now)
	return true
}

func (w *window) live(ts []time.Time, now time.Time) []time.Time {
	i := 0
	for i < len(ts) && now.Sub(ts[i]) >= w.per {
		i++
	}
	return ts[i:]
}

func (w *window) sweep(now time.Time) {
	w.swept = now
	for k, ts := range w.tries {
		if len(w.live(ts, now)) == 0 {
			delete(w.tries, k)
		}
	}
}

// lockout counts failures per key: max failures within per lock the key
// for lock. Tries in flight count against the limit, so concurrent tries
// cannot get past it either. When maxTracked keys are live a new key is
// refused: letting it through untracked would lift the lock for that name.
type lockout struct {
	mu      sync.Mutex
	max     int
	per     time.Duration
	lock    time.Duration
	entries map[string]*lockEntry
	swept   time.Time
}

// outcome is how a try that lockout.begin let through ended.
type outcome int

const (
	// tryAbandoned learned nothing about the password (the client went
	// away, the database failed, no hash slot was free): it neither counts
	// as a failure nor clears the failures before it.
	tryAbandoned outcome = iota
	tryFailed
	trySucceeded
)

type lockEntry struct {
	fails    []time.Time
	inFlight int
	until    time.Time
}

func newLockout(max int, per, lock time.Duration) *lockout {
	return &lockout{max: max, per: per, lock: lock, entries: map[string]*lockEntry{}}
}

// begin says whether a try for key may go ahead now; when it may, the
// caller must call end with its outcome.
func (l *lockout) begin(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	if e == nil {
		if len(l.entries) >= maxTracked {
			if now.Sub(l.swept) >= sweepEvery || now.Before(l.swept) {
				l.sweep(now)
			}
			if len(l.entries) >= maxTracked {
				return false
			}
		}
		e = &lockEntry{}
		l.entries[key] = e
	}
	if now.Before(e.until) {
		return false
	}
	e.fails = l.live(e.fails, now)
	if len(e.fails)+e.inFlight >= l.max {
		return false
	}
	e.inFlight++
	return true
}

// end records the outcome of a try begin allowed. A success forgets the
// key's failures; the max-th failure locks the key.
func (l *lockout) end(key string, now time.Time, o outcome) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	if e == nil {
		return
	}
	e.inFlight--
	switch o {
	case tryAbandoned:
		return
	case trySucceeded:
		e.fails = nil
		return
	}
	e.fails = append(l.live(e.fails, now), now)
	if len(e.fails) >= l.max {
		e.fails = nil
		e.until = now.Add(l.lock)
	}
}

func (l *lockout) live(ts []time.Time, now time.Time) []time.Time {
	i := 0
	for i < len(ts) && now.Sub(ts[i]) >= l.per {
		i++
	}
	return ts[i:]
}

func (l *lockout) sweep(now time.Time) {
	l.swept = now
	for k, e := range l.entries {
		if e.inFlight == 0 && !now.Before(e.until) && len(l.live(e.fails, now)) == 0 {
			delete(l.entries, k)
		}
	}
}

// budget allows at most max events a minute, counted in one-minute steps.
type budget struct {
	mu    sync.Mutex
	max   int
	start time.Time
	n     int
}

func (b *budget) take(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Sub(b.start) >= time.Minute || now.Before(b.start) {
		b.start, b.n = now, 0
	}
	if b.n >= b.max {
		return false
	}
	b.n++
	return true
}
