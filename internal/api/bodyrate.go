package api

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// MinBodyRate cuts off a request body that arrives slower than rate bytes a
// second on average once grace has passed (design: 16 KiB/s after 30 s).
//
// It works through the connection's read deadline: a body that has sent n
// bytes may take until start + max(grace, n/rate) for its next byte. A
// client that keeps up pushes the deadline ahead of it; one that stalls or
// trickles hits it, the read fails and the server drops the connection.
// Requests without a body are left alone.
func MinBodyRate(grace time.Duration, rate int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body == nil || r.Body == http.NoBody {
				next.ServeHTTP(w, r)
				return
			}
			b := &rateBody{
				body:  r.Body,
				rc:    http.NewResponseController(w),
				start: time.Now(),
				grace: grace,
				rate:  rate,
			}
			b.extend()
			r.Body = b
			next.ServeHTTP(w, r)
		})
	}
}

type rateBody struct {
	body  io.ReadCloser
	rc    *http.ResponseController
	start time.Time
	grace time.Duration
	rate  int64

	mu   sync.Mutex
	n    int64
	done bool
}

// deadline is when the next byte must have arrived after n bytes.
func deadline(start time.Time, n int64, grace time.Duration, rate int64) time.Time {
	earned := time.Duration(float64(n) / float64(rate) * float64(time.Second))
	return start.Add(max(grace, earned))
}

func (b *rateBody) extend() {
	// An error means the writer cannot set deadlines (a test recorder);
	// then there is no connection to protect either.
	_ = b.rc.SetReadDeadline(deadline(b.start, b.n, b.grace, b.rate))
}

func (b *rateBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return n, err
	}
	b.n += int64(n)
	if errors.Is(err, io.EOF) {
		// The whole body is in: the server sets the deadlines of the next
		// request itself.
		b.done = true
		_ = b.rc.SetReadDeadline(time.Time{})
		return n, err
	}
	if err != nil {
		// Cut off (or broken): the deadline stays in the past, so the
		// server's own read of what is left fails at once and it drops
		// the connection instead of waiting on the client.
		b.done = true
		return n, err
	}
	b.extend()
	return n, err
}

func (b *rateBody) Close() error { return b.body.Close() }
