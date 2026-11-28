//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/client"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/protocol"
)

// dialHook stands in for every way the standard library opens a connection
// on its own: the DNS resolver and http.DefaultTransport (which
// http.Get, http.DefaultClient and a zero http.Client use). It refuses each
// dial and remembers where it went.
type dialHook struct {
	mu    sync.Mutex
	dials []string
}

func (h *dialHook) dial(_ context.Context, network, addr string) (net.Conn, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dials = append(h.dials, network+" "+addr)
	return nil, errors.New("outbound connection refused by the test")
}

func (h *dialHook) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.dials
	h.dials = nil
	return d
}

func installDialHook(t *testing.T) *dialHook {
	t.Helper()
	h := &dialHook{}
	tr := http.DefaultTransport.(*http.Transport)
	oldDial, oldTLS, oldResolver := tr.DialContext, tr.DialTLSContext, net.DefaultResolver
	tr.DialContext = h.dial
	tr.DialTLSContext = h.dial
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: h.dial}
	t.Cleanup(func() {
		tr.DialContext, tr.DialTLSContext, net.DefaultResolver = oldDial, oldTLS, oldResolver
	})
	return h
}

// TestServerOpensNoOutboundConnection runs the real serve command with
// the hook in place and drives it the way people and PCs do: pairing,
// uploads (whole and in parts), a commit, a restore, every page, the
// readiness check and the metrics. Not one dial may reach the hook.
func TestServerOpensNoOutboundConnection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	listen, metricsAddr := freeAddr(t), freeAddr(t)
	base := "http://" + listen

	// An admin with a session and a pairing code, made before the start.
	idx, _, err := openStorage(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.New(idx, auth.Options{PublicURL: base, SecurityLog: db.NewSecurityLog(filepath.Join(dir, blobstore.SecurityLogFile))})
	if err != nil {
		t.Fatal(err)
	}
	setup, _, err := svc.SetupToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session, err := svc.Setup(ctx, "192.0.2.1", setup, "admin", "a long password")
	if err != nil {
		t.Fatal(err)
	}
	sess, _, err := svc.Session(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := svc.CreatePairCode(ctx, "192.0.2.1", sess.UserID)
	if err != nil {
		t.Fatal(err)
	}
	_ = idx.Close()

	hook := installDialHook(t)
	// The hook sees what it should: a name lookup and a default-client request.
	_, _ = net.LookupHost("example.com")
	if resp, err := http.Get("http://203.0.113.9/"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a request got through the hook")
	}
	if got := hook.take(); len(got) < 2 {
		t.Fatalf("the hook missed a dial: %v", got)
	}

	env := map[string]string{
		"SYNCER_PUBLIC_URL": base, "SYNCER_DATA": dir, "SYNCER_LISTEN": listen,
		"SYNCER_METRICS_LISTEN": metricsAddr, "SYNCER_SCRUB_MBPS": "1000",
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run([]string{"serve"}, lookup, nil, &out, &errb) }()

	// The test's own requests go through a transport of its own.
	own := &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{}).DialContext}}
	get := func(url string, cookie bool) int {
		t.Helper()
		req, _ := http.NewRequest("GET", url, nil)
		if cookie {
			req.AddCookie(&http.Cookie{Name: "syncer_session", Value: session})
		}
		resp, err := own.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for start := time.Now(); ; {
		if resp, err := own.Get(base + "/healthz"); err == nil {
			_ = resp.Body.Close()
			break
		}
		select {
		case code := <-done:
			t.Fatalf("serve stopped with %d: %s%s", code, out.String(), errb.String())
		default:
		}
		if time.Since(start) > 20*time.Second {
			t.Fatal("the server did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	pc, _, err := client.Pair(ctx, base+"/#pair="+code, "pc1", "", client.Options{HTTP: own, UserAgent: "Syncer/9.0.0", PartBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	small := []byte("a save")
	large := make([]byte, 3<<20+5) // sent in parts
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	var files []protocol.File
	for i, content := range [][]byte{small, large} {
		sum := sha256.Sum256(content)
		h := hex.EncodeToString(sum[:])
		if err := pc.Upload(ctx, h, int64(len(content)), func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(content)), nil }, false); err != nil {
			t.Fatal(err)
		}
		files = append(files, protocol.File{Path: fmt.Sprintf("Saves/file%d", i), Size: int64(len(content)), MTime: 1_700_000_000_000, Hash: h})
	}
	snap, err := pc.Commit(ctx, protocol.Manifest{
		Format: protocol.FormatVersion, Game: "farm", Label: "Farm", Kind: protocol.KindAuto,
		SavedAt: time.UnixMilli(1_700_000_000_000), Tree: protocol.TreeHash(files), Files: files,
	}, "ref-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.Games(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pc.Fetch(ctx, files[1].Hash, files[1].Size, filepath.Join(t.TempDir(), "restored")); err != nil {
		t.Fatal(err)
	}
	game := blobstore.GameKey("farm")
	for _, p := range []string{"/games", "/games/" + game, "/games/" + game + "/points/" + snap.ID + "/zip", "/pcs", "/trash", "/settings", "/users", "/status"} {
		if code := get(base+p, true); code != http.StatusOK {
			t.Fatalf("GET %s: %d", p, code)
		}
	}
	for _, p := range []string{base + "/readyz", base + "/signin", "http://" + metricsAddr + "/metrics"} {
		if code := get(p, false); code != http.StatusOK {
			t.Fatalf("GET %s: %d", p, code)
		}
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve ended with %d: %s", code, errb.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not stop on SIGTERM")
	}
	if got := hook.take(); len(got) > 0 {
		t.Fatalf("the server dialled out: %s", strings.Join(got, ", "))
	}
}
