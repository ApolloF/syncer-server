package blobstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const user = "u1"

func hashOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// files lists the regular files under dir, relative and with / separators.
func files(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOpenEmptyFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	open(t, dir)
	b, err := os.ReadFile(filepath.Join(dir, "VERSION"))
	if err != nil || string(b) != "1\n" {
		t.Fatalf("VERSION = %q, %v", b, err)
	}
	for _, d := range []string{"libraries", "tmp"} {
		if fi, err := os.Stat(filepath.Join(dir, d)); err != nil || !fi.IsDir() {
			t.Fatalf("%s: %v", d, err)
		}
	}
	open(t, dir) // and again, now that it has a VERSION
}

func TestOpenEmptyVolumeWithLostAndFound(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	open(t, dir)
}

func TestOpenRefuses(t *testing.T) {
	for name, setup := range map[string]func(dir string) error{
		"newer VERSION": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "VERSION"), []byte("2\n"), 0o600)
		},
		"garbage VERSION": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "VERSION"), []byte("one"), 0o600)
		},
		"database without VERSION": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, DBFile), nil, 0o600)
		},
		"libraries without VERSION": func(dir string) error {
			return os.Mkdir(filepath.Join(dir, "libraries"), 0o700)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := setup(dir); err != nil {
				t.Fatal(err)
			}
			before := files(t, dir)
			_, err := Open(dir)
			if err == nil {
				t.Fatal("Open succeeded")
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatalf("error is not one line: %q", err)
			}
			if after := files(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Fatalf("Open wrote files: %v -> %v", before, after)
			}
			if _, err := os.Stat(filepath.Join(dir, "tmp")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("Open created tmp/ in a refused folder")
			}
		})
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "VERSION"), []byte("2\n"), 0o600)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("want a 'newer' error, got %v", err)
	}
}

func TestPutAndRead(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	data := []byte("farm")
	h := hashOf(data)
	n, err := s.Put(user, h, int64(len(data)), bytes.NewReader(data))
	if err != nil || n != 4 {
		t.Fatal(n, err)
	}
	f, err := s.Open(user, h)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("read %q", got)
	}
	fi, err := os.Stat(filepath.Join(dir, "libraries", user, "blobs", h[:2], h))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("blob file: %v %v", fi, err)
	}
	if ok, err := s.HasBlob(user, h); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := s.HasBlob("u2", h); ok {
		t.Fatal("blob visible in another library")
	}
	if got := files(t, s.TmpDir()); len(got) != 0 {
		t.Fatalf("tmp/ left with %v", got)
	}
	if err := s.RemoveBlob(user, h); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasBlob(user, h); ok {
		t.Fatal("removed blob still there")
	}
}

func TestPutWrongContentLeavesNothing(t *testing.T) {
	data := []byte("farm")
	for name, tc := range map[string]struct {
		hash string
		size int64
		want error
	}{
		"wrong hash":    {hashOf([]byte("other")), 4, ErrHashMismatch},
		"unknown size":  {hashOf([]byte("other")), -1, ErrHashMismatch},
		"too short":     {hashOf(data), 5, ErrSizeMismatch},
		"too long":      {hashOf(data), 3, ErrSizeMismatch},
		"bad hash name": {strings.ToUpper(hashOf(data)), 4, ErrInvalid},
		"short hash":    {"abcd", 4, ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := open(t, dir)
			before := files(t, dir)
			_, err := s.Put(user, tc.hash, tc.size, bytes.NewReader(data))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if after := files(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Fatalf("files changed: %v -> %v", before, after)
			}
			if ok, _ := s.HasBlob(user, tc.hash); ok {
				t.Fatal("blob visible")
			}
		})
	}
}

func TestPutReaderErrorLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	before := files(t, dir)
	r := io.MultiReader(strings.NewReader("half"), errReader{})
	if _, err := s.Put(user, hashOf([]byte("half and more")), -1, r); err == nil {
		t.Fatal("Put succeeded")
	}
	if after := files(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
		t.Fatalf("files changed: %v -> %v", before, after)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection cut") }

func TestInvalidNamesNeverReachTheDisk(t *testing.T) {
	s := open(t, t.TempDir())
	h := hashOf([]byte("x"))
	for _, u := range []string{"", "..", "../u2", "u/1", `u\1`, strings.Repeat("a", 65)} {
		if _, err := s.Put(u, h, 1, strings.NewReader("x")); !errors.Is(err, ErrInvalid) {
			t.Fatalf("user %q: %v", u, err)
		}
		if err := s.WriteManifest(u, GameKey("g"), NewSnapshotID(time.Now()), []byte("{}")); !errors.Is(err, ErrInvalid) {
			t.Fatalf("user %q: %v", u, err)
		}
	}
	for _, k := range []string{"../x", "Stardew Valley", GameKey("g")[:31]} {
		if err := s.WriteManifest(user, k, NewSnapshotID(time.Now()), []byte("{}")); !errors.Is(err, ErrInvalid) {
			t.Fatalf("key %q: %v", k, err)
		}
	}
	for _, id := range []string{"../x", "20261128T101010Z", "20261128T101010Z-abcdefgh"} {
		if err := s.WriteManifest(user, GameKey("g"), id, []byte("{}")); !errors.Is(err, ErrInvalid) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
}

func TestPutHealsCorruptBlob(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	data := []byte("farm")
	h := hashOf(data)
	if _, err := s.Put(user, h, 4, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "libraries", user, "blobs", h[:2], h)
	if err := os.WriteFile(p, []byte("farn"), 0o600); err != nil {
		t.Fatal(err)
	}
	if probs, _ := s.VerifyFiles(context.Background()); len(probs) != 1 {
		t.Fatalf("problems = %v", probs)
	}
	if _, err := s.Put(user, h, 4, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if probs, err := s.VerifyFiles(context.Background()); len(probs) != 0 || err != nil {
		t.Fatalf("after healing: %v %v", probs, err)
	}
}

func TestImport(t *testing.T) {
	s := open(t, t.TempDir())
	data := []byte("big save")
	h := hashOf(data)
	up := filepath.Join(s.TmpDir(), "upload-1")
	if err := os.WriteFile(up, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(user, hashOf([]byte("other")), up); !errors.Is(err, ErrHashMismatch) {
		t.Fatal(err)
	}
	if _, err := os.Stat(up); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a mismatched upload was left in tmp/")
	}
	_ = os.WriteFile(up, data, 0o600)
	if _, err := s.Import(user, h, up); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasBlob(user, h); !ok {
		t.Fatal("imported blob missing")
	}
	if got := files(t, s.TmpDir()); len(got) != 0 {
		t.Fatalf("tmp/ left with %v", got)
	}
	outside := filepath.Join(t.TempDir(), "x")
	_ = os.WriteFile(outside, data, 0o600)
	if _, err := s.Import(user, h, outside); err == nil {
		t.Fatal("imported a file from outside tmp/")
	}
}

func TestManifestIsWrittenOnce(t *testing.T) {
	s := open(t, t.TempDir())
	key, id := GameKey("stardew"), NewSnapshotID(time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC))
	if !strings.HasPrefix(id, "20261128T100000Z-") || !ValidSnapshotID(id) {
		t.Fatalf("snapshot id %q", id)
	}
	if err := s.WriteManifest(user, key, id, []byte(`{"format":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteManifest(user, key, id, []byte(`{"format":2}`)); !errors.Is(err, ErrExists) {
		t.Fatalf("second write: %v", err)
	}
	b, err := s.ReadManifest(user, key, id)
	if err != nil || string(b) != `{"format":1}` {
		t.Fatalf("manifest %q %v", b, err)
	}
	if got := files(t, s.TmpDir()); len(got) != 0 {
		t.Fatalf("tmp/ left with %v", got)
	}
	if err := s.RemoveManifest(user, key, id); err != nil {
		t.Fatal(err)
	}
}

func TestGameKey(t *testing.T) {
	k := GameKey("stardew-valley")
	if len(k) != 32 || k != hashOf([]byte("stardew-valley"))[:32] {
		t.Fatalf("GameKey = %q", k)
	}
}

func TestVerifyFilesFindsProblems(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	ctx := context.Background()
	data := []byte("farm")
	h := hashOf(data)
	_, _ = s.Put(user, h, 4, bytes.NewReader(data))
	key, id := GameKey("g"), NewSnapshotID(time.Now())
	_ = s.WriteManifest(user, key, id, []byte(`{"format":1}`))
	// Writes in progress are not problems.
	_ = os.WriteFile(filepath.Join(s.TmpDir(), "upload-x"), []byte("partial"), 0o600)
	if probs, err := s.VerifyFiles(ctx); len(probs) != 0 || err != nil {
		t.Fatalf("clean store: %v %v", probs, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "libraries", user, "blobs", h[:2], "stray"), nil, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "libraries", user, "manifests", key, "broken.json"), nil, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "libraries", user, "manifests", key, NewSnapshotID(time.Now())+".json"), []byte("{"), 0o600)
	_ = os.Mkdir(filepath.Join(dir, "libraries", user, "other"), 0o700)
	probs, err := s.VerifyFiles(ctx)
	if err != nil || len(probs) != 4 {
		t.Fatalf("want 4 problems, got %v %v", probs, err)
	}
}

func TestManifestsListsOnlyLayoutNames(t *testing.T) {
	s := open(t, t.TempDir())
	key := GameKey("game")
	ids := []string{"20261128T030000Z-00000001", "20261128T030100Z-00000002"}
	for _, id := range ids {
		if err := s.WriteManifest("u1", key, id, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	stray := filepath.Join(s.Dir(), "libraries", "u1", "manifests", key, "notes.txt")
	if err := os.WriteFile(stray, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var got []string
	err := s.Manifests(func(user, gameKey, id string) error {
		if user != "u1" || gameKey != key {
			t.Errorf("got %s %s", user, gameKey)
		}
		got = append(got, id)
		return nil
	})
	if err != nil || len(got) != 2 || got[0] != ids[0] || got[1] != ids[1] {
		t.Fatalf("got %v, %v", got, err)
	}
}
