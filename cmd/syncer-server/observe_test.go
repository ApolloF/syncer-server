package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/config"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestMetricsStayOnTheirOwnListener starts the real server: /metrics is on
// the metrics address and counts what the public address served, and the
// public address has no /metrics.
func TestMetricsStayOnTheirOwnListener(t *testing.T) {
	public, metrics := freeAddr(t), freeAddr(t)
	done := make(chan error, 1)
	go func() {
		done <- serve(config.Config{
			PublicURL: "http://localhost", DataDir: t.TempDir(), Listen: public, MetricsListen: metrics, MinFreeBytes: 0, ScrubMBPS: 50,
		})
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if resp, err := http.Get("http://" + public + "/healthz"); err == nil {
			_ = resp.Body.Close()
			if resp, err := http.Get("http://" + metrics + "/metrics"); err == nil {
				_ = resp.Body.Close()
				break
			}
		}
		select {
		case err := <-done:
			t.Fatalf("serve ended: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not start")
		}
	}

	if code, _ := get(t, "http://"+public+"/metrics"); code != http.StatusNotFound {
		t.Errorf("the public listener answered /metrics with %d", code)
	}
	if code, _ := get(t, "http://"+metrics+"/healthz"); code != http.StatusNotFound {
		t.Errorf("the metrics listener answered /healthz with %d", code)
	}
	code, body := get(t, "http://"+metrics+"/metrics")
	if code != http.StatusOK {
		t.Fatalf("/metrics: %d %s", code, body)
	}
	for _, want := range []string{
		`syncer_http_requests_total{route="GET /healthz",code="200"} `,
		`syncer_http_requests_total{route="unmatched",code="404"} `,
		`syncer_build_info{version="dev"} 1`,
	} {
		if !strings.Contains(body, "\n"+want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not stop")
	}
}
