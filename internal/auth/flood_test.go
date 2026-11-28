package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A full address table must not lock everyone out: a try from a new
// address goes ahead untracked, and the tracked ones stay limited.
func TestFullAddressLimitLetsNewAddressesIn(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	user := e.admin(t)
	now := e.clock.Now()
	for i := range maxTracked {
		e.svc.webTries.allow(fmt.Sprintf("flood-%d", i), now)
		e.svc.pairTries.allow(fmt.Sprintf("flood-%d", i), now)
	}
	if _, err := e.svc.Login(ctx, "192.0.2.77", "florian", "correct horse battery"); err != nil {
		t.Fatalf("sign-in from a new address while the table is full: %v", err)
	}
	code, _, err := e.svc.CreatePairCode(ctx, "192.0.2.1", user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Pair(ctx, "192.0.2.78", code, Device{Name: "Desk"}); err != nil {
		t.Fatalf("pairing from a new address while the table is full: %v", err)
	}
	for range AddrTries - 1 {
		if !e.svc.webTries.allow("flood-0", now) {
			t.Fatal("a tracked address was refused before its limit")
		}
	}
	if e.svc.webTries.allow("flood-0", now) {
		t.Fatal("a tracked address got past its limit while the table is full")
	}
	// A minute on the flood has expired and a new address is tracked again.
	e.clock.Add(AddrWindow)
	later := e.clock.Now()
	for range AddrTries {
		e.svc.webTries.allow("198.51.100.1", later)
	}
	if e.svc.webTries.allow("198.51.100.1", later) {
		t.Fatal("after the flood expired a new address is not limited")
	}
}

// A try that learned nothing (the client went away, here before its query
// or while it waited for a hash slot) neither counts toward the name lock
// nor clears the failures before it.
func TestAbandonedTriesDoNotLockAName(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	gone, cancel := context.WithCancel(ctx)
	cancel()
	start := e.hashes.n.Load()
	for i := range NameFailures {
		_, err := e.svc.Login(gone, fmt.Sprintf("203.0.113.%d", i+1), "florian", "wrong password")
		want(t, err, context.Canceled)
	}
	// The same while queued for a hash: both slots are taken.
	e.svc.hashSlots <- struct{}{}
	e.svc.hashSlots <- struct{}{}
	for i := range NameFailures {
		queued, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := e.svc.Login(queued, fmt.Sprintf("203.0.113.%d", 100+i), "florian", "wrong password")
			done <- err
		}()
		for e.svc.hashWaiting.Load() == 0 {
			runtime.Gosched()
		}
		cancel()
		want(t, <-done, context.Canceled)
	}
	<-e.svc.hashSlots
	<-e.svc.hashSlots
	if n := e.hashes.n.Load() - start; n != 0 {
		t.Fatalf("abandoned tries hashed %d times", n)
	}
	if _, err := e.svc.Login(ctx, "203.0.113.50", "florian", "correct horse battery"); err != nil {
		t.Fatalf("%d abandoned tries locked the name: %v", 2*NameFailures, err)
	}

	// Nor does an abandoned try clear real failures.
	for i := range NameFailures - 1 {
		_, err := e.svc.Login(ctx, fmt.Sprintf("203.0.113.%d", 150+i), "florian", "wrong password")
		want(t, err, ErrLoginFailed)
	}
	_, err := e.svc.Login(gone, "203.0.113.200", "florian", "correct horse battery")
	want(t, err, context.Canceled)
	_, err = e.svc.Login(ctx, "203.0.113.201", "florian", "wrong password")
	want(t, err, ErrLoginFailed)
	_, err = e.svc.Login(ctx, "203.0.113.202", "florian", "correct horse battery")
	want(t, err, ErrLoginFailed) // locked by the 10th real failure
}

// blockingHasher holds every check until release is closed.
type blockingHasher struct {
	countingHasher
	release chan struct{}
}

func (h *blockingHasher) verify(pw, encoded string) bool {
	<-h.release
	return h.countingHasher.verify(pw, encoded)
}

// Tries past maxHashWaiting are refused at once instead of piling up
// behind the two hash slots.
func TestHashQueueIsBounded(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	h := &blockingHasher{release: make(chan struct{})}
	e.svc.pw = h
	const extra = 10
	n := maxHashes + maxHashWaiting + extra
	results := make(chan error, n)
	for i := range n {
		go func() {
			_, err := e.svc.Login(ctx, fmt.Sprintf("198.18.0.%d", i+1), fmt.Sprintf("user%d", i), "wrong password")
			results <- err
		}()
	}
	for range extra {
		select {
		case err := <-results:
			want(t, err, ErrRateLimited)
		case <-time.After(30 * time.Second):
			t.Fatal("tries past the queue wait for a hash slot")
		}
	}
	close(h.release)
	for range n - extra {
		if err := <-results; !errors.Is(err, ErrLoginFailed) && !errors.Is(err, ErrRateLimited) {
			t.Fatalf("a try ended with %v", err)
		}
	}
}

// Refused tries write at most failAuditPerMinute audit rows a minute, while
// every one of them still gets its auth_failed log line.
func TestFailureAuditRowsAreBounded(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	var logs bytes.Buffer
	e.svc.log = slog.New(slog.NewJSONHandler(&logs, nil))
	failedRows := func() int {
		var n int
		if err := e.db.QueryRowContext(ctx, `SELECT count(*) FROM audit WHERE event LIKE '%\_failed' ESCAPE '\'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	long := strings.Repeat("n", maxNameBytes+1)
	tries := failAuditPerMinute + 10
	for i := range tries {
		addr := fmt.Sprintf("2001:db8:%x::1", i) // a new /64 each time
		_, err := e.svc.Pair(ctx, addr, "AAAAAAAAAAAAAAAAAAAAAA", Device{Name: "X"})
		want(t, err, ErrBadCode)
		_, err = e.svc.Login(ctx, addr, long, "wrong password")
		want(t, err, ErrLoginFailed)
	}
	if got := failedRows(); got != failAuditPerMinute {
		t.Fatalf("%d refused tries wrote %d audit rows, want %d", 2*tries, got, failAuditPerMinute)
	}
	if got := strings.Count(logs.String(), `"msg":"auth_failed"`); got != 2*tries {
		t.Fatalf("%d auth_failed lines for %d refused tries", got, 2*tries)
	}
	e.clock.Add(time.Minute)
	_, err := e.svc.Pair(ctx, "2001:db8:ffff::1", "AAAAAAAAAAAAAAAAAAAAAA", Device{Name: "X"})
	want(t, err, ErrBadCode)
	if got := failedRows(); got != failAuditPerMinute+1 {
		t.Fatalf("a minute later: %d audit rows, want %d", got, failAuditPerMinute+1)
	}
}
