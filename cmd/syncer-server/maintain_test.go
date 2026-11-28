package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/config"
	"github.com/ApolloF/syncer-server/internal/scrub"
)

func TestMaintainCopiesDailyAndScrubsWeekly(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	idx, store, err := openStorage(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	m := maintainer{idx: idx, store: store, cfg: config.Config{DataDir: dir, ScrubMBPS: 50},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: func() time.Time { return now }}
	copies := func() int {
		entries, err := os.ReadDir(filepath.Join(dir, blobstore.DBBackupsDir))
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}

	m.tick(ctx)
	first, err := scrub.LastRun(ctx, idx)
	if err != nil || !first.Equal(now) || copies() != 1 {
		t.Fatalf("first tick: scrub %v (%v), %d copies", first, err, copies())
	}
	now = now.Add(time.Hour)
	m.tick(ctx)
	if last, _ := scrub.LastRun(ctx, idx); !last.Equal(first) || copies() != 1 {
		t.Fatalf("same day: scrub %v, %d copies", last, copies())
	}
	now = now.Add(24 * time.Hour)
	m.tick(ctx)
	if last, _ := scrub.LastRun(ctx, idx); !last.Equal(first) || copies() != 2 {
		t.Fatalf("next day: scrub %v, %d copies", last, copies())
	}
	now = first.Add(scrub.Every)
	m.tick(ctx)
	if last, _ := scrub.LastRun(ctx, idx); !last.Equal(now) {
		t.Fatalf("a week later the scrub did not run: %v", last)
	}
}
