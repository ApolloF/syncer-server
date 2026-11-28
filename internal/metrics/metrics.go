// Package metrics serves the server's numbers in the Prometheus text format
// (docs/monitoring.md). It has no dependency: the format is a few lines.
//
// Two kinds of numbers: counters of what the server did since it started
// (requests, failed sign-ins), which Counters keeps, and facts about the data
// (usage, last scrub, disk), which Handler reads from the index and the other
// packages at every scrape, so no state is kept twice.
package metrics

import (
	"context"
	"log/slog"
	"sort"
	"strconv"
	"sync"
)

// Counters count requests and failed sign-ins since the start.
type Counters struct {
	mu       sync.Mutex
	requests map[[2]string]int64 // route, code
	failures map[string]int64    // kind
}

// NewCounters returns empty counters.
func NewCounters() *Counters {
	return &Counters{requests: map[[2]string]int64{}, failures: map[string]int64{}}
}

// Request counts a finished request. route is a route pattern, never a
// path, so the number of series stays small.
func (c *Counters) Request(route string, status int) {
	c.mu.Lock()
	c.requests[[2]string{route, strconv.Itoa(status)}]++
	c.mu.Unlock()
}

// AuthFailure counts a refused credential of this kind.
func (c *Counters) AuthFailure(kind string) {
	c.mu.Lock()
	c.failures[kind]++
	c.mu.Unlock()
}

// LogHandler wraps next so that every "auth_failed" record is counted by its
// kind: the counter and the lines the ban tools read cannot disagree.
func (c *Counters) LogHandler(next slog.Handler) slog.Handler {
	return countingHandler{next, c}
}

type countingHandler struct {
	slog.Handler
	c *Counters
}

func (h countingHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "auth_failed" {
		kind := "other"
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "kind" {
				kind = a.Value.String()
				return false
			}
			return true
		})
		h.c.AuthFailure(kind)
	}
	return h.Handler.Handle(ctx, r)
}

func (h countingHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return countingHandler{h.Handler.WithAttrs(as), h.c}
}

func (h countingHandler) WithGroup(name string) slog.Handler {
	return countingHandler{h.Handler.WithGroup(name), h.c}
}

// families writes the counters in a stable order.
func (c *Counters) families() []family {
	c.mu.Lock()
	defer c.mu.Unlock()
	req := family{name: "syncer_http_requests_total", help: "HTTP requests by route pattern and status code.", typ: "counter"}
	for k, n := range c.requests {
		req.samples = append(req.samples, sample{[]label{{"route", k[0]}, {"code", k[1]}}, n})
	}
	fail := family{name: "syncer_auth_failures_total", help: "Refused credentials by kind (the auth_failed log lines).", typ: "counter"}
	for k, n := range c.failures {
		fail.samples = append(fail.samples, sample{[]label{{"kind", k}}, n})
	}
	sort.Slice(req.samples, func(i, j int) bool { return less(req.samples[i], req.samples[j]) })
	sort.Slice(fail.samples, func(i, j int) bool { return less(fail.samples[i], fail.samples[j]) })
	return []family{req, fail}
}
