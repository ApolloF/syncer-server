package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenStorageOnEmptyFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	idx, _, err := openStorage(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = idx.Close()
	for _, name := range []string{"VERSION", "syncer-server.db", "libraries", "tmp"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestServeRefusesNewerDataVersion(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"SYNCER_PUBLIC_URL": "http://localhost:8080",
		"SYNCER_DATA":       dir,
		"SYNCER_LISTEN":     "127.0.0.1:0",
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	var out, errb bytes.Buffer
	if code := run([]string{"serve"}, lookup, nil, &out, &errb); code != 1 {
		t.Fatalf("code %d", code)
	}
	msg := strings.TrimSpace(errb.String())
	if strings.Contains(msg, "\n") || !strings.Contains(msg, "VERSION 2") {
		t.Fatalf("want a one-line error naming VERSION 2, got %q", msg)
	}
	if _, err := os.Stat(filepath.Join(dir, "syncer-server.db")); !os.IsNotExist(err) {
		t.Fatal("the database was created in a refused folder")
	}
}
