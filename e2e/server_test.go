package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/client"
	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

var ctx = context.Background()

const (
	userID   = "usere2e"
	userName = "e2e"
	// minClient is what the server accepts from a Syncer; the tests send
	// clients with another User-Agent, which it lets through.
	minClient = "1.2.0"
)

// server is the real handler on a real data folder, served on a loopback
// port, with one user whose library the tests' PCs pair with.
type server struct {
	t     *testing.T
	url   string
	store *blobstore.Store
	auth  *auth.Service
}

func newServer(t *testing.T) *server {
	t.Helper()
	dir := t.TempDir()
	store, err := blobstore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := db.Open(ctx, filepath.Join(dir, blobstore.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	svc, err := auth.New(idx, auth.Options{
		PublicURL:   "http://saves.example.test",
		SecurityLog: db.NewSecurityLog(filepath.Join(dir, blobstore.SecurityLogFile)),
	})
	if err != nil {
		t.Fatal(err)
	}
	// A user without a password: signing in is not what these tests are
	// about, and argon2id is slow under the race detector.
	if _, err := idx.ExecContext(ctx, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES (?, ?, 'user', ?, 1)`,
		userID, userName, int64(10<<30)); err != nil {
		t.Fatal(err)
	}
	lib := library.New(idx, store, library.Options{
		FreeBytes: func() (int64, bool, error) { return 1 << 40, true, nil },
	})
	ts := httptest.NewServer(api.New(api.Options{Auth: svc, Library: lib, Version: "e2e", MinClient: minClient}).Handler())
	t.Cleanup(ts.Close)
	return &server{t: t, url: ts.URL, store: store, auth: svc}
}

// noWait makes the clients retry at once: tests never sleep for real time.
func noWait(int) time.Duration { return 0 }

// pair pairs a new PC with the library over the given transport.
func (s *server) pair(name string, rt http.RoundTripper, o client.Options) *client.Client {
	s.t.Helper()
	c, _ := s.pairing(name, rt, o)
	return c
}

// pairing pairs a new PC the way Syncer does, through a pairing link, and
// also returns the answer, which holds the token for a client of a new
// process.
func (s *server) pairing(name string, rt http.RoundTripper, o client.Options) (*client.Client, protocol.Paired) {
	s.t.Helper()
	code, _, err := s.auth.CreatePairCode(ctx, "192.0.2.1", userID)
	if err != nil {
		s.t.Fatal(err)
	}
	o.HTTP = &http.Client{Transport: rt}
	o.Backoff = noWait
	c, paired, err := client.Pair(ctx, s.url+"/#pair="+code, name, "", o)
	if err != nil {
		s.t.Fatal(err)
	}
	return c, paired
}

// blobPath is where the server keeps a blob of the test library.
func (s *server) blobPath(hash string) string {
	return filepath.Join(s.store.Dir(), "libraries", userID, "blobs", hash[:2], hash)
}

// corrupt changes the blob's bytes on the server's disk with fix.
func (s *server) corrupt(hash string, fix func(data []byte) []byte) {
	s.t.Helper()
	p := s.blobPath(hash)
	data, err := os.ReadFile(p)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(p, fix(data), 0o600); err != nil {
		s.t.Fatal(err)
	}
}
