package main

import (
	"bytes"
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
	if err != nil || !first.Equal(now) || copies() != 0 {
		t.Fatalf("first tick: scrub %v (%v), %d copies before any user", first, err, copies())
	}
	if _, err := idx.ExecContext(ctx, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u1', 'ann', 'admin', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	m.tick(ctx)
	if last, _ := scrub.LastRun(ctx, idx); !last.Equal(first) || copies() != 1 {
		t.Fatalf("after setup: scrub %v, %d copies", last, copies())
	}
	todays := filepath.Join(dir, blobstore.DBBackupsDir, "syncer-server-20261128.db")
	before, err := os.ReadFile(todays)
	if err != nil {
		t.Fatal(err)
	}

	// A restart the same day, after the users were lost, keeps the copy.
	if _, err := idx.ExecContext(ctx, `DELETE FROM users`); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.ExecContext(ctx, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u2', 'bob', 'admin', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	restarted := m
	restarted.copiedOn = ""
	now = now.Add(time.Hour)
	restarted.tick(ctx)
	if after, err := os.ReadFile(todays); err != nil || !bytes.Equal(before, after) || copies() != 1 {
		t.Fatalf("restart the same day changed the copy (%v), %d copies", err, copies())
	}
	if restarted.copiedOn != "20261128" {
		t.Fatalf("copiedOn %q after keeping the copy", restarted.copiedOn)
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
