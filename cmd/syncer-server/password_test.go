package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
)

func resetCmd(t *testing.T, dir, stdin string, args ...string) (int, string) {
	t.Helper()
	lookup := func(k string) (string, bool) {
		if k == "SYNCER_DATA" {
			return dir, true
		}
		return "", false
	}
	var out, errb bytes.Buffer
	code := run(append([]string{"user"}, args...), lookup, strings.NewReader(stdin), &out, &errb)
	return code, out.String() + errb.String()
}

// setupAdmin makes the admin through the setup page's function.
func setupAdmin(t *testing.T, s *server, name, password string) string {
	t.Helper()
	ctx := context.Background()
	token, _, err := s.auth.SetupToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.auth.Setup(ctx, "192.0.2.1", token, name, password)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func TestResetPassword(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clock := &fakeClock{t: time.Now()}
	s := newServer(t, dir, clock)
	session := setupAdmin(t, s, "florian", "old password 1")
	s.close()

	// The password never comes from the arguments.
	if code, out := resetCmd(t, dir, "", "reset-password", "florian", "new password 2"); code != 2 {
		t.Fatalf("a password in argv: code %d, %s", code, out)
	}
	for _, c := range []struct{ name, stdin, want string }{
		{"nobody", "new password 2\n", "no user called"},
		{"florian", "", "no password on stdin"},
		{"florian", "short\n", "at least 10 characters"},
	} {
		if code, out := resetCmd(t, dir, c.stdin, "reset-password", c.name); code != 1 || !strings.Contains(out, c.want) {
			t.Fatalf("%s with %q: code %d, %q; want 1 and %q", c.name, c.stdin, code, out, c.want)
		}
	}
	if code, out := resetCmd(t, dir, "new password 2\r\n", "reset-password", "florian"); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}

	s = newServer(t, dir, clock)
	defer s.close()
	if _, _, err := s.auth.Session(ctx, session); !errors.Is(err, auth.ErrNoSession) {
		t.Fatalf("the old session still works: %v", err)
	}
	if _, err := s.auth.Login(ctx, "192.0.2.2", "florian", "old password 1"); err == nil {
		t.Fatal("the old password still works")
	}
	if _, err := s.auth.Login(ctx, "192.0.2.3", "florian", "new password 2"); err != nil {
		t.Fatalf("the new password (without the \\r\\n) does not work: %v", err)
	}
	var n int
	if err := s.idx.QueryRowContext(ctx, `SELECT count(*) FROM audit WHERE event = 'password_reset' AND user = (SELECT id FROM users WHERE name = 'florian')`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d password_reset audit rows (%v), want 1", n, err)
	}
	log, err := os.ReadFile(filepath.Join(dir, blobstore.SecurityLogFile))
	if err != nil || !strings.Contains(string(log), `"event":"password-changed"`) {
		t.Fatalf("security.log has no password-changed: %q, %v", log, err)
	}
}

// After a restore from an older database copy, security.log leaves a user
// whose password changed later without one; reset-password lets them in.
func TestResetPasswordAfterReplayLockout(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clock := &fakeClock{t: time.Now()}
	s := newServer(t, dir, clock)
	setupAdmin(t, s, "florian", "old password 1")
	s.exec(`UPDATE users SET pw_hash = ''`)
	s.close()
	if code, out := resetCmd(t, dir, "new password 2\n", "reset-password", "florian"); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	s = newServer(t, dir, clock)
	defer s.close()
	if _, err := s.auth.Login(ctx, "192.0.2.3", "florian", "new password 2"); err != nil {
		t.Fatalf("can't sign in after the reset: %v", err)
	}
}
