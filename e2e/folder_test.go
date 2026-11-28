package e2e

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/client"
	"github.com/ApolloF/syncer-server/protocol"
)

// This file is the test-only half of what Syncer does around the client:
// walk a folder into a manifest, upload what the server lacks, commit, and
// fetch a restore point into another folder. The client itself never walks.

const (
	// fullFolder is the folder of the acceptance test: 200 files.
	fullFolder = 200
	bigFile    = "Saves/Farm/big_world.sav"
	bigSize    = 40 << 20
)

// writeSaves makes the same folder every time it is called: files files,
// one of them of 40 MiB and the others small (some empty, some with the
// same content, one with a non-ASCII name), all generated here and never
// committed. files is at least 4.
func writeSaves(t *testing.T, root string, files int) {
	t.Helper()
	rng := mrand.New(mrand.NewPCG(1, 2))
	mtime := time.Date(2026, 11, 20, 18, 30, 0, 0, time.UTC)
	put := func(rel string, size int64, seed uint64) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		var seed32 [32]byte
		for i := range 8 {
			seed32[i] = byte(seed >> (8 * i))
		}
		if _, err := io.CopyN(f, mrand.NewChaCha8(seed32), size); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		mt := mtime.Add(time.Duration(seed) * time.Second).Add(123 * time.Millisecond)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	for i := range files - 4 {
		size := rng.Int64N(48 << 10)
		if i%40 == 7 {
			size = 0
		}
		put(fmt.Sprintf("Saves/Slot_%02d/file_%03d.dat", i%12, i), size, uint64(100+i))
	}
	put("Saves/Slot_00/épée du héros.sav", 1500, 9000)
	put("Config/twin_a.ini", 700, 9001)
	put("Config/twin_b.ini", 700, 9001) // the same content under another name
	put(bigFile, bigSize, 9002)
}

// scan is the test-only folder walker: every regular file as a manifest
// entry, sorted by path.
func scan(t *testing.T, root string) []protocol.File {
	t.Helper()
	var files []protocol.File
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		h, err := hashFile(p)
		if err != nil {
			return err
		}
		files = append(files, protocol.File{Path: filepath.ToSlash(rel), Size: fi.Size(), MTime: fi.ModTime().UnixMilli(), Hash: h})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(files, func(a, b protocol.File) int { return strings.Compare(a.Path, b.Path) })
	return files
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// manifestOf is what Syncer builds from a scan.
func manifestOf(game string, files []protocol.File) protocol.Manifest {
	var saved int64
	for _, f := range files {
		saved = max(saved, f.MTime)
	}
	return protocol.Manifest{
		Format: protocol.FormatVersion, Game: game, Label: "Test game " + game, Root: "C:/Users/test/Saves/" + game,
		Kind: protocol.KindAuto, SavedAt: time.UnixMilli(saved).UTC(), Tree: protocol.TreeHash(files), Files: files,
	}
}

func newRef(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// backup does a Syncer run for one game: checkin, send the files the server
// lacks, commit. It returns the snapshot and how many files it sent.
func backup(t *testing.T, c *client.Client, game, root string) (snap protocol.Snapshot, sent int) {
	t.Helper()
	files := scan(t, root)
	m := manifestOf(game, files)
	stale, err := c.Checkin(ctx, []protocol.GameTree{{ID: game, Tree: m.Tree}})
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if !slices.Contains(stale, game) {
		t.Fatalf("checkin: %q is not stale: %v", game, stale)
	}
	paths := map[string]string{} // hash -> a file with that content
	var hashes []string
	for _, f := range files {
		paths[f.Hash] = filepath.Join(root, filepath.FromSlash(f.Path))
		hashes = append(hashes, f.Hash)
	}
	missing, err := c.Missing(ctx, hashes)
	if err != nil {
		t.Fatalf("missing: %v", err)
	}
	sizes := map[string]int64{}
	for _, f := range files {
		sizes[f.Hash] = f.Size
	}
	each(t, missing, func(h string) error {
		p := paths[h]
		open := func() (io.ReadCloser, error) { return os.Open(p) }
		if err := c.Upload(ctx, h, sizes[h], open, false); err != nil {
			return fmt.Errorf("upload %s: %w", path.Base(p), err)
		}
		return nil
	})
	sent = len(missing)
	snap, err = c.Commit(ctx, m, newRef(t))
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	return snap, sent
}

// restore fetches a restore point into dst, as Syncer restores: every file
// through Fetch, then its mtime.
func restore(t *testing.T, c *client.Client, snapshotID, dst string) {
	t.Helper()
	m, err := c.Manifest(ctx, snapshotID)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	each(t, m.Files, func(f protocol.File) error {
		p := filepath.Join(dst, filepath.FromSlash(f.Path))
		if err := c.Fetch(ctx, f.Hash, f.Size, p); err != nil {
			return fmt.Errorf("fetch %s: %w", f.Path, err)
		}
		mt := time.UnixMilli(f.MTime)
		return os.Chtimes(p, mt, mt)
	})
}

// workers is how many files go at once, as in a real run: every file costs
// the server a few fsyncs, which overlap.
const workers = 8

// each runs fn on every item, workers at a time, and fails the test with
// the first error.
func each[T any](t *testing.T, items []T, fn func(T) error) {
	t.Helper()
	var wg sync.WaitGroup
	next := make(chan T)
	errs := make(chan error, len(items))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range next {
				if err := fn(it); err != nil {
					errs <- err
				}
			}
		}()
	}
	for _, it := range items {
		next <- it
	}
	close(next)
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
}

// sameFolder fails unless both folders hold the same files with the same
// bytes (compared by size and SHA-256, which the walker computes itself) and
// modification times.
func sameFolder(t *testing.T, want, got string) {
	t.Helper()
	a, b := scan(t, want), scan(t, got)
	if len(a) != len(b) {
		t.Fatalf("%d files restored, %d backed up", len(b), len(a))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("file %d differs:\n backed up %+v\n restored  %+v", i, a[i], b[i])
		}
	}
	// No leftovers of a download next to the files.
	err := filepath.WalkDir(got, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".part" {
			t.Errorf("left over: %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
