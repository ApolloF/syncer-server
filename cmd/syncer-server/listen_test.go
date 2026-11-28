package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// These tests run the public listener's real timeouts over real
// connections, so unlike the rest they take real time: a connection's
// deadlines cannot run on a fake clock. Every limit and rate is scaled by
// the same factor (1/100), which keeps each case's shape. To run them at
// the stated limits (about four minutes): SYNCER_REAL_TIMEOUTS=1.

func timeScale() float64 {
	if os.Getenv("SYNCER_REAL_TIMEOUTS") == "1" {
		return 1
	}
	return 0.01
}

func scaled(l limits, s float64) limits {
	return limits{
		header:    time.Duration(float64(l.header) * s),
		idle:      time.Duration(float64(l.idle) * s),
		bodyGrace: time.Duration(float64(l.bodyGrace) * s),
		bodyRate:  int64(float64(l.bodyRate) / s),
	}
}

func TestPublicLimitsAreTheDesigns(t *testing.T) {
	want := limits{header: 10 * time.Second, idle: 120 * time.Second, bodyGrace: 30 * time.Second, bodyRate: 16 * 1024}
	if publicLimits != want {
		t.Fatalf("publicLimits = %+v, want %+v", publicLimits, want)
	}
}

type bodyResult struct {
	n       int64
	err     error
	elapsed time.Duration
}

// startPublic serves a handler that reads the whole body and reports how
// it went, behind publicServer with the scaled limits.
func startPublic(t *testing.T, l limits) (addr string, results chan bodyResult) {
	t.Helper()
	results = make(chan bodyResult, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		n, err := io.Copy(io.Discard, r.Body)
		results <- bodyResult{n, err, time.Since(start)}
		if err == nil {
			fmt.Fprint(w, n)
		}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := publicServer("", h, l)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String(), results
}

// within fails unless got is at least limit and not much past it.
func within(t *testing.T, what string, got, limit time.Duration) {
	t.Helper()
	slack := max(limit/2, 500*time.Millisecond)
	if got < limit-limit/50 || got > limit+slack {
		t.Fatalf("%s cut after %v, want at %v (+%v)", what, got, limit, slack)
	}
}

// trickle writes data in pieces so that it averages rate bytes a second,
// and stops at the first write error.
func trickle(w io.Writer, data []byte, rate int64) error {
	const tick = 10 * time.Millisecond
	piece := max(int(rate*int64(tick)/int64(time.Second)), 1)
	start := time.Now()
	sent := 0
	for sent < len(data) {
		end := min(sent+piece, len(data))
		if _, err := w.Write(data[sent:end]); err != nil {
			return err
		}
		sent = end
		due := start.Add(time.Duration(float64(sent) / float64(rate) * float64(time.Second)))
		time.Sleep(time.Until(due))
	}
	return nil
}

func TestSlowHeadersAreCut(t *testing.T) {
	l := scaled(publicLimits, timeScale())
	addr, _ := startPublic(t, l)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	start := time.Now()
	closed := make(chan time.Duration, 1)
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		closed <- time.Since(start)
	}()
	// Headers that keep coming in small pieces, so only a limit on the
	// headers as a whole stops them; all of them would take 4 times that.
	head := "GET /healthz HTTP/1.1\r\nHost: x\r\n" + strings.Repeat("X-Slow: aaaaaaaaaaaaaaaa\r\n", 1000)
	go func() { _ = trickle(conn, []byte(head), int64(float64(len(head))/(l.header.Seconds()*4))) }()
	select {
	case got := <-closed:
		within(t, "slow headers", got, l.header)
	case <-time.After(l.header * 4):
		t.Fatal("slow headers were not cut")
	}
}

func TestSlowBodyIsCut(t *testing.T) {
	l := scaled(publicLimits, timeScale())
	burst := 2 * l.bodyRate * int64(l.bodyGrace/time.Second+1)
	cases := []struct {
		name  string
		size  int64   // Content-Length
		first int64   // bytes sent at once
		rate  float64 // then this share of the minimum rate
		limit func() time.Duration
	}{
		// Half the minimum rate: cut when the grace ends.
		{"trickle", 16 << 20, 0, 0.5, func() time.Duration { return l.bodyGrace }},
		// Nothing at all after the headers.
		{"stall", 16 << 20, 0, 0, func() time.Duration { return l.bodyGrace }},
		// A small body, so little is left that the server would read the
		// rest itself after the handler: that read must not hang either.
		{"stall of a small body", 64 << 10, 10, 0, func() time.Duration { return l.bodyGrace }},
		// A fast start buys time, then a stall: cut once the average drops
		// below the minimum, at first/rate.
		{"stall after a burst", 16 << 20, burst, 0, func() time.Duration {
			return time.Duration(float64(burst) / float64(l.bodyRate) * float64(time.Second))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			addr, results := startPublic(t, l)
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			size := c.size
			if _, err := fmt.Fprintf(conn, "PUT /x HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size); err != nil {
				t.Fatal(err)
			}
			go func() {
				if c.first > 0 {
					if _, err := conn.Write(make([]byte, c.first)); err != nil {
						return
					}
				}
				if c.rate > 0 {
					_ = trickle(conn, make([]byte, size-c.first), int64(c.rate*float64(l.bodyRate)))
				}
			}()
			select {
			case res := <-results:
				var ne net.Error
				if res.err == nil || !errors.As(res.err, &ne) || !ne.Timeout() {
					t.Fatalf("body read ended with %v after %d bytes, want a timeout", res.err, res.n)
				}
				within(t, c.name, res.elapsed, c.limit())
				// And the server lets go of the connection.
				_ = conn.SetReadDeadline(time.Now().Add(c.limit() + time.Second))
				_, err := io.Copy(io.Discard, conn)
				var ce net.Error
				if errors.As(err, &ce) && ce.Timeout() {
					t.Fatal("the server kept the connection open after cutting the body")
				}
			case <-time.After(c.limit() * 4):
				t.Fatal("slow body was not cut")
			}
		})
	}
}

// A 16 MiB part (the largest a PC sends) at 100 KiB/s goes through: about
// 164 s at the real limits, well past the grace, but above the minimum rate.
func TestPartAt100KiBPerSecondCompletes(t *testing.T) {
	s := timeScale()
	l := scaled(publicLimits, s)
	addr, results := startPublic(t, l)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	size := 16 << 20
	if _, err := fmt.Fprintf(conn, "PUT /x HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size); err != nil {
		t.Fatal(err)
	}
	rate := int64(float64(100<<10) / s)
	start := time.Now()
	if err := trickle(conn, make([]byte, size), rate); err != nil {
		t.Fatalf("write failed after %v: %v", time.Since(start), err)
	}
	res := <-results
	if res.err != nil || res.n != int64(size) {
		t.Fatalf("read %d bytes, err %v", res.n, res.err)
	}
	if res.elapsed < l.bodyGrace {
		t.Fatalf("took %v, which is inside the grace of %v and proves nothing", res.elapsed, l.bodyGrace)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
