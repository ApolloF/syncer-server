package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthz(t *testing.T) {
	srv := httptest.NewServer(newHandler(http.NotFoundHandler(), http.NotFoundHandler()))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err := healthcheck("127.0.0.1:" + port); err != nil {
		t.Fatal(err)
	}
}

func TestHealthcheckDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	if err := healthcheck(addr); err == nil {
		t.Fatal("expected an error with nothing listening")
	}
}

func TestServeStopsOnBadPublicURL(t *testing.T) {
	for _, v := range []string{"", "not a url"} {
		var out, errb bytes.Buffer
		lookup := func(k string) (string, bool) {
			if k == "SYNCER_PUBLIC_URL" {
				return v, v != ""
			}
			return "", false
		}
		if code := run([]string{"serve"}, lookup, nil, &out, &errb); code != 1 {
			t.Fatalf("code %d for %q", code, v)
		}
		msg := strings.TrimSpace(errb.String())
		if strings.Contains(msg, "\n") || !strings.Contains(msg, "SYNCER_PUBLIC_URL") {
			t.Fatalf("want a one-line error naming SYNCER_PUBLIC_URL, got %q", msg)
		}
	}
}
