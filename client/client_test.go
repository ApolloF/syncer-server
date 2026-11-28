package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/protocol"
)

var ctx = context.Background()

func noWait(int) time.Duration { return 0 }

func hashOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func opener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// newTest serves h and returns a client for it with a token and no waiting.
func newTest(t *testing.T, h http.Handler, o Options) *Client {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	o.Backoff = noWait
	c, err := New(ts.URL, "tok", o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writeErr(w http.ResponseWriter, code, msg string) {
	e := protocol.NewError(code, msg)
	w.WriteHeader(e.Status)
	_, _ = w.Write(protocol.EncodeError(e))
}

func TestNewChecksTheAddressAndToken(t *testing.T) {
	for _, u := range []string{"", "saves.example.org", "ftp://x", "http://", "https://h/?a=b", "https://u:p@h", "https://h/#x"} {
		if _, err := New(u, "tok", Options{}); err == nil {
			t.Errorf("New(%q) did not fail", u)
		}
	}
	if _, err := New("https://h", "", Options{}); err == nil {
		t.Error("New without a token did not fail")
	}
	c, err := New("https://saves.example.org/", "tok", Options{})
	if err != nil || c.base != "https://saves.example.org" {
		t.Fatalf("%v, %v", c, err)
	}
}

func TestEveryCallSendsTheTokenAndUserAgent(t *testing.T) {
	var got http.Header
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"games":[]}`))
	}), Options{UserAgent: "Syncer/1.5.0 (windows)"})
	if _, err := c.Games(ctx); err != nil {
		t.Fatal(err)
	}
	if got.Get("Authorization") != "Bearer tok" || got.Get("User-Agent") != "Syncer/1.5.0 (windows)" {
		t.Errorf("headers %v", got)
	}
}

func TestPair(t *testing.T) {
	var calls atomic.Int64
	var req protocol.PairRequest
	var auth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		auth = r.Header.Get("Authorization")
		if r.URL.Path != "/api/v1/pair" || r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_, _ = w.Write([]byte(`{"token":"secret","pc":"pc1","user":"florian"}`))
	}))
	defer ts.Close()

	c, paired, err := Pair(ctx, ts.URL+"/#pair=abcDEF123_-xyzABC123456", "Desktop", "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if paired != (protocol.Paired{Token: "secret", PC: "pc1", User: "florian"}) || c.token != "secret" {
		t.Errorf("%+v", paired)
	}
	if req.Code != "abcDEF123_-xyzABC123456" || req.Name != "Desktop" || auth != "" {
		t.Errorf("request %+v, Authorization %q", req, auth)
	}
	for _, link := range []string{ts.URL, ts.URL + "/#pair=", ts.URL + "/#other=x", "no link"} {
		if _, _, err := Pair(ctx, link, "Desktop", "", Options{}); err == nil {
			t.Errorf("Pair(%q) did not fail", link)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d requests, want 1: a bad link sends nothing", calls.Load())
	}
}

func TestPairIsNotRetried(t *testing.T) {
	var calls atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ts.Close()
	_, _, err := Pair(ctx, ts.URL+"/#pair=x", "Desktop", "", Options{Backoff: noWait})
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Status != 503 || calls.Load() != 1 {
		t.Fatalf("%v after %d calls", err, calls.Load())
	}
}

func TestRetries(t *testing.T) {
	var calls atomic.Int64
	var waits []int
	status := []int{503, 502, 429, 200}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s := status[min(calls.Add(1)-1, int64(len(status)-1))]
		if s != 200 {
			writeErr(w, "internal", "later")
			w.WriteHeader(s)
			return
		}
		_, _ = w.Write([]byte(`{"user":"u"}`))
	}))
	defer ts.Close()
	c, err := New(ts.URL, "tok", Options{Backoff: func(n int) time.Duration { waits = append(waits, n); return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	lib, err := c.Library(ctx)
	if err != nil || lib.User != "u" || calls.Load() != 4 {
		t.Fatalf("%+v, %v after %d calls", lib, err, calls.Load())
	}
	if fmt.Sprint(waits) != "[1 2 3]" {
		t.Errorf("backoff asked for attempts %v", waits)
	}
}

func TestDefaultBackoffGrowsAndStops(t *testing.T) {
	prev := time.Duration(0)
	for n := 1; n <= 12; n++ {
		d := defaultBackoff(n)
		if d < prev || d > 15*time.Second {
			t.Errorf("attempt %d waits %v after %v", n, d, prev)
		}
		prev = d
	}
	if defaultBackoff(1) != 500*time.Millisecond || prev != 15*time.Second {
		t.Errorf("%v … %v", defaultBackoff(1), prev)
	}
}

func TestAnswersThatAreFinalAreNotRetried(t *testing.T) {
	for _, code := range []string{protocol.CodeUnauthorized, protocol.CodeNotFound, protocol.CodeInvalid, protocol.CodeQuotaExceeded,
		protocol.CodeServerFull, protocol.CodeClientTooOld, protocol.CodeHashMismatch, protocol.CodeMissingBlobs} {
		var calls atomic.Int64
		c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			writeErr(w, code, "no")
		}), Options{})
		_, err := c.Library(ctx)
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != code || calls.Load() != 1 {
			t.Errorf("%s: %v after %d calls", code, err, calls.Load())
		}
	}
}

func TestGivesUpWithTheLastError(t *testing.T) {
	var calls atomic.Int64
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>bad gateway</html>"))
	}), Options{MaxAttempts: 3})
	_, err := c.Library(ctx)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Status != 502 || !strings.Contains(pe.Message, "bad gateway") || calls.Load() != 3 {
		t.Fatalf("%v after %d calls", err, calls.Load())
	}
}

func TestACancelledContextStopsAtOnce(t *testing.T) {
	var calls atomic.Int64
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}), Options{})
	cctx, cancel := context.WithCancel(ctx)
	c.backoff = func(int) time.Duration { cancel(); return time.Hour }
	if _, err := c.Library(cctx); !errors.Is(err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("%v after %d calls", err, calls.Load())
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var elsewhere atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	var calls atomic.Int64
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, other.URL+"/api/v1/library", http.StatusTemporaryRedirect)
	}), Options{HTTP: &http.Client{}})
	_, err := c.Library(ctx)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Status != http.StatusTemporaryRedirect || elsewhere.Load() != 0 || calls.Load() != 1 {
		t.Fatalf("%v; %d calls, %d to the other host", err, calls.Load(), elsewhere.Load())
	}
}

func TestMissingAsksInBatchesOnceEach(t *testing.T) {
	var sizes []int
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.BlobCheck
		_ = json.NewDecoder(r.Body).Decode(&req)
		sizes = append(sizes, len(req.Hashes))
		_ = json.NewEncoder(w).Encode(protocol.BlobCheckResult{Missing: req.Hashes[:1]})
	}), Options{})
	var hashes []string
	for i := range 2500 {
		hashes = append(hashes, hashOf([]byte{byte(i), byte(i >> 8)}))
	}
	hashes = append(hashes, hashes[0], hashes[7]) // asked once
	missing, err := c.Missing(ctx, hashes)
	if err != nil || fmt.Sprint(sizes) != "[1000 1000 500]" || len(missing) != 3 {
		t.Fatalf("batches %v, missing %d, %v", sizes, len(missing), err)
	}
	if _, err := c.Missing(ctx, []string{"XYZ"}); err == nil {
		t.Error("a bad hash was sent")
	}
	if missing, err := c.Missing(ctx, nil); err != nil || len(missing) != 0 {
		t.Errorf("%v, %v", missing, err)
	}
}

func TestCommitSendsAValidManifestWithItsRef(t *testing.T) {
	var got protocol.Manifest
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/v1/games/Stardew%20Valley--pc/snapshots" {
			t.Errorf("path %s", r.URL.EscapedPath())
		}
		m, err := protocol.DecodeManifest(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		got = *m
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"s1","game":"Stardew Valley--pc"}`))
	}), Options{})
	files := []protocol.File{{Path: "a/b.sav", Size: 3, MTime: 1, Hash: hashOf([]byte("abc"))}}
	m := protocol.Manifest{Format: 1, Game: "Stardew Valley--pc", Kind: protocol.KindAuto, Tree: protocol.TreeHash(files), Files: files}
	snap, err := c.Commit(ctx, m, "ref-1")
	if err != nil || snap.ID != "s1" || got.ClientRef != "ref-1" || m.ClientRef != "" {
		t.Fatalf("%+v, %v; the server got %+v, the caller's manifest %+v", snap, err, got, m)
	}
	if _, err := c.Commit(ctx, m, ""); err == nil {
		t.Error("a commit without a clientRef was sent")
	}
	m.Tree = "bad"
	if _, err := c.Commit(ctx, m, "ref-2"); err == nil {
		t.Error("an invalid manifest was sent")
	}
}

func TestManifestIsValidated(t *testing.T) {
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"format":1,"game":"g","kind":"auto","tree":"wrong","files":[]}`))
	}), Options{MaxAttempts: 1})
	if _, err := c.Manifest(ctx, "s1"); err == nil {
		t.Fatal("a manifest with the wrong tree was accepted")
	}
}

func TestUploadOfAnEmptyFileSendsLengthZero(t *testing.T) {
	var got struct {
		method, path string
		length       int64
		purpose      string
	}
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.length, got.purpose = r.Method, r.URL.Path, r.ContentLength, r.Header.Get(protocol.HeaderPurpose)
		w.WriteHeader(http.StatusNoContent)
	}), Options{})
	h := hashOf(nil)
	if err := c.Upload(ctx, h, 0, opener(nil), true); err != nil {
		t.Fatal(err)
	}
	if got.method != "PUT" || got.path != "/api/v1/blobs/"+h || got.length != 0 || got.purpose != protocol.PurposeProtect {
		t.Errorf("%+v", got)
	}
}

func TestUploadOfAFileThatShrankIsNotRetried(t *testing.T) {
	var calls atomic.Int64
	c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}), Options{})
	short := []byte("short")
	err := c.Upload(ctx, hashOf([]byte("a longer file")), 13, opener(short), false)
	if !errors.Is(err, ErrFileChanged) || calls.Load() > 1 {
		t.Fatalf("%v after %d calls", err, calls.Load())
	}
}

func TestUploadChecksItsArguments(t *testing.T) {
	c := newTest(t, http.NotFoundHandler(), Options{})
	if err := c.Upload(ctx, "nothash", 1, opener([]byte("x")), false); err == nil {
		t.Error("a bad hash was accepted")
	}
	if err := c.Upload(ctx, hashOf(nil), -1, opener(nil), false); err == nil {
		t.Error("a negative size was accepted")
	}
	if err := c.Upload(ctx, hashOf(nil), protocol.MaxFileBytes+1, opener(nil), false); err == nil {
		t.Error("a file over the limit was accepted")
	}
}

func TestUploadErrorsInTheOpener(t *testing.T) {
	var calls atomic.Int64
	c := newTest(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }), Options{})
	boom := errors.New("file is locked")
	err := c.Upload(ctx, hashOf([]byte("x")), 1, func() (io.ReadCloser, error) { return nil, boom }, false)
	if !errors.Is(err, boom) || calls.Load() != 0 {
		t.Fatalf("%v after %d calls", err, calls.Load())
	}
}

// serveBlob answers like the server: whole blob, or a range.
func serveBlob(content []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
	})
}

func TestFetch(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 1000)
	h, size := hashOf(content), int64(len(content))

	t.Run("writes dst and removes the part", func(t *testing.T) {
		c := newTest(t, serveBlob(content), Options{})
		dst := filepath.Join(t.TempDir(), "deep", "er", "f.sav")
		if err := c.Fetch(ctx, h, size, dst); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(dst); !bytes.Equal(got, content) {
			t.Error("dst differs")
		}
		if _, err := os.Stat(dst + ".part"); !errors.Is(err, os.ErrNotExist) {
			t.Error("the part file is left")
		}
	})

	t.Run("continues a part file with a range", func(t *testing.T) {
		var ranges []string
		c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ranges = append(ranges, r.Header.Get("Range"))
			serveBlob(content).ServeHTTP(w, r)
		}), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := os.WriteFile(dst+".part", content[:4000], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.Fetch(ctx, h, size, dst); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(dst); !bytes.Equal(got, content) || fmt.Sprint(ranges) != "[bytes=4000-]" {
			t.Errorf("ranges %v", ranges)
		}
	})

	t.Run("takes the whole blob when the server ignores the range", func(t *testing.T) {
		c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(content)
		}), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := os.WriteFile(dst+".part", content[:4000], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.Fetch(ctx, h, size, dst); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(dst); !bytes.Equal(got, content) {
			t.Error("dst differs")
		}
	})

	t.Run("starts over when the part file is wrong", func(t *testing.T) {
		var calls atomic.Int64
		c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			serveBlob(content).ServeHTTP(w, r)
		}), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := os.WriteFile(dst+".part", bytes.Repeat([]byte("x"), 4000), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.Fetch(ctx, h, size, dst); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(dst); !bytes.Equal(got, content) || calls.Load() != 2 {
			t.Errorf("%d requests", calls.Load())
		}
	})

	t.Run("a part file longer than the blob is discarded", func(t *testing.T) {
		c := newTest(t, serveBlob(content), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := os.WriteFile(dst+".part", append(bytes.Clone(content), 'x'), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.Fetch(ctx, h, size, dst); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a complete part file is verified without a request", func(t *testing.T) {
		var calls atomic.Int64
		c := newTest(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := os.WriteFile(dst+".part", content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.Fetch(ctx, h, size, dst); err != nil || calls.Load() != 0 {
			t.Fatalf("%v after %d calls", err, calls.Load())
		}
	})

	t.Run("an empty file", func(t *testing.T) {
		c := newTest(t, serveBlob(nil), Options{})
		dst := filepath.Join(t.TempDir(), "empty")
		if err := c.Fetch(ctx, hashOf(nil), 0, dst); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(dst); err != nil || fi.Size() != 0 {
			t.Fatalf("%v, %v", fi, err)
		}
	})

	t.Run("a wrong hash leaves nothing", func(t *testing.T) {
		bad := bytes.Clone(content)
		bad[17] ^= 1
		c := newTest(t, serveBlob(bad), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := c.Fetch(ctx, h, size, dst); !errors.Is(err, ErrHashMismatch) {
			t.Fatalf("%v", err)
		}
		for _, p := range []string{dst, dst + ".part"} {
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s exists", p)
			}
		}
	})

	t.Run("a blob the server does not have", func(t *testing.T) {
		var calls atomic.Int64
		c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			writeErr(w, protocol.CodeNotFound, "no such blob")
		}), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		err := c.Fetch(ctx, h, size, dst)
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.CodeNotFound || calls.Load() != 1 {
			t.Fatalf("%v after %d calls", err, calls.Load())
		}
		if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Error("dst exists")
		}
	})

	t.Run("an answer the network cut is continued", func(t *testing.T) {
		var calls atomic.Int64
		c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if calls.Load() == 1 {
				w.Header().Set("Content-Length", fmt.Sprint(len(content)))
				_, _ = w.Write(content[:3000])
				hj, _ := w.(http.Hijacker)
				conn, _, _ := hj.Hijack()
				_ = conn.Close()
				return
			}
			serveBlob(content).ServeHTTP(w, r)
		}), Options{})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := c.Fetch(ctx, h, size, dst); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(dst); !bytes.Equal(got, content) || calls.Load() != 2 {
			t.Errorf("%d requests", calls.Load())
		}
	})

	t.Run("a cut download keeps its part file for the next call", func(t *testing.T) {
		c := newTest(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(len(content)))
			_, _ = w.Write(content[:3000])
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		}), Options{MaxAttempts: 1})
		dst := filepath.Join(t.TempDir(), "f.sav")
		if err := c.Fetch(ctx, h, size, dst); err == nil || errors.Is(err, ErrHashMismatch) {
			t.Fatalf("%v", err)
		}
		if fi, err := os.Stat(dst + ".part"); err != nil || fi.Size() != 3000 {
			t.Errorf("%v, %v", fi, err)
		}
		if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Error("dst exists")
		}
	})
}

// fakeUploads is the resumable-upload calls of a server that drops the
// first upload it is sent a part of.
type fakeUploads struct {
	posts, patches atomic.Int64
	present        bool // answer blobs/check with "nothing missing"
	offsets        []string
}

func (f *fakeUploads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == "POST" && r.URL.Path == "/api/v1/uploads":
		n := f.posts.Add(1)
		_ = json.NewEncoder(w).Encode(protocol.Upload{ID: fmt.Sprintf("u%d", n), Size: 25, Offset: 0})
	case r.Method == "PATCH" && r.URL.Path == "/api/v1/uploads/u1":
		f.patches.Add(1)
		writeErr(w, protocol.CodeNotFound, "no such upload")
	case r.Method == "PATCH":
		f.patches.Add(1)
		f.offsets = append(f.offsets, r.Header.Get(protocol.HeaderUploadOffset))
		var o int
		_, _ = fmt.Sscanf(r.Header.Get(protocol.HeaderUploadOffset), "%d", &o)
		_ = json.NewEncoder(w).Encode(protocol.Upload{ID: "u2", Size: 25, Offset: int64(o) + r.ContentLength})
	case r.URL.Path == "/api/v1/blobs/check":
		res := protocol.BlobCheckResult{Missing: []string{}}
		if !f.present {
			var req protocol.BlobCheck
			_ = json.NewDecoder(r.Body).Decode(&req)
			res.Missing = req.Hashes
		}
		_ = json.NewEncoder(w).Encode(res)
	default:
		http.NotFound(w, r)
	}
}

func TestUploadStartsAgainWhenTheServerDroppedIt(t *testing.T) {
	f := &fakeUploads{}
	c := newTest(t, f, Options{PartBytes: 10})
	content := []byte("0123456789abcdefghijklmno")
	if err := c.Upload(ctx, hashOf(content), 25, opener(content), false); err != nil {
		t.Fatal(err)
	}
	if f.posts.Load() != 2 || fmt.Sprint(f.offsets) != "[0 10 20]" {
		t.Errorf("%d uploads started, parts at %v", f.posts.Load(), f.offsets)
	}
}

func TestUploadTakesAVanishedUploadForDoneWhenTheBlobIsThere(t *testing.T) {
	f := &fakeUploads{present: true}
	c := newTest(t, f, Options{PartBytes: 10})
	content := []byte("0123456789abcdefghijklmno")
	if err := c.Upload(ctx, hashOf(content), 25, opener(content), false); err != nil {
		t.Fatal(err)
	}
	if f.posts.Load() != 1 || f.patches.Load() != 1 {
		t.Errorf("%d uploads started, %d parts sent", f.posts.Load(), f.patches.Load())
	}
}
