package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/internal/retention"
)

func TestReadyzDegradedWhenClockBehind(t *testing.T) {
	ctx := context.Background()
	idx, store, err := openStorage(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	lib := library.New(idx, store, library.Options{Now: clock})
	job := retention.New(retention.Options{DB: idx, Store: store, Library: lib, Now: clock})
	h := newHandler(http.NotFoundHandler(), http.NotFoundHandler(), readyCheck{"database", idx.PingContext}, readyCheck{"retention", job.Check})

	get := func() (int, map[string]any) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%q: %v", rec.Body, err)
		}
		return rec.Code, body
	}
	if code, body := get(); code != http.StatusOK || body["status"] != "ok" {
		t.Fatalf("%d %v", code, body)
	}

	// The last run happened 2 hours ahead of the clock.
	if _, err := idx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('last_retention', ?)`,
		strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	res, err := job.Run(ctx)
	if err != nil || !res.ClockBehind {
		t.Fatalf("run: %+v %v", res, err)
	}
	code, body := get()
	problems, _ := body["problems"].(map[string]any)
	msg, _ := problems["retention"].(string)
	if code != http.StatusServiceUnavailable || body["status"] != "degraded" || !strings.Contains(msg, "clock") {
		t.Fatalf("%d %v", code, body)
	}
	if _, ok := problems["database"]; ok {
		t.Fatalf("database reported: %v", problems)
	}
}
