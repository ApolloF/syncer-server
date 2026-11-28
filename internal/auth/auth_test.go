package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/db"
)

var ctx = context.Background()

const setupToken = "test-setup-token-0123456789"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// countingHasher stands in for argon2id and counts every hash and check.
type countingHasher struct{ n atomic.Int64 }

func (h *countingHasher) hash(pw string) (string, error) {
	h.n.Add(1)
	return "fake$" + digest(pw), nil
}

func (h *countingHasher) verify(pw, encoded string) bool {
	h.n.Add(1)
	return encoded == "fake$"+digest(pw)
}

type env struct {
	svc    *Service
	db     *db.DB
	clock  *clock
	hashes *countingHasher
	dir    string
	seclog string
}

func newEnv(t *testing.T, publicURL string) *env {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "syncer-server.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	c := &clock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
	logPath := filepath.Join(dir, "security.log")
	svc, err := New(d, Options{PublicURL: publicURL, SecurityLog: db.NewSecurityLog(logPath), SetupToken: setupToken, Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	h := &countingHasher{}
	svc.pw = h
	return &env{svc: svc, db: d, clock: c, hashes: h, dir: dir, seclog: logPath}
}

// admin runs setup and returns the admin's id.
func (e *env) admin(t *testing.T) string {
	t.Helper()
	if _, err := e.svc.Setup(ctx, "192.0.2.1", setupToken, "florian", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := e.db.QueryRowContext(ctx, `SELECT id FROM users WHERE name = 'florian'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func want(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got error %v, want %v", err, target)
	}
}

func TestSetupWorksOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	if tok, open, err := e.svc.SetupToken(ctx); err != nil || !open || tok != setupToken {
		t.Fatalf("SetupToken = %q, %v, %v", tok, open, err)
	}
	_, err := e.svc.Setup(ctx, "192.0.2.1", "wrong-token-0123456789", "florian", "correct horse battery")
	want(t, err, ErrBadSetupToken)
	sessTok, err := e.svc.Setup(ctx, "192.0.2.1", setupToken, "florian", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	sess, _, err := e.svc.Session(ctx, sessTok)
	if err != nil || sess.UserName != "florian" || sess.Role != RoleAdmin {
		t.Fatalf("setup session = %+v, %v", sess, err)
	}
	_, err = e.svc.Setup(ctx, "192.0.2.2", setupToken, "mallory", "correct horse battery")
	want(t, err, ErrSetupDone)
	if _, open, _ := e.svc.SetupToken(ctx); open {
		t.Fatal("setup still open after it ran")
	}
}

func TestPairCodeOnceAnd15Minutes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	user := e.admin(t)
	code, expires, err := e.svc.CreatePairCode(ctx, "192.0.2.1", user)
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 22 || !expires.Equal(e.clock.Now().Add(15*time.Minute)) {
		t.Fatalf("code %q expires %v", code, expires)
	}
	if link := e.svc.PairLink(code); link != "https://saves.example.com/#pair="+code {
		t.Fatalf("link %q", link)
	}
	e.clock.Add(15*time.Minute - time.Second)
	p, err := e.svc.Pair(ctx, "192.0.2.9", code, Device{Name: "Desk PC", SyncthingID: "MFZWI3D-BONSGYC-YLTMRWG-C43ENR5-QXGZDMM-FZWI3DP-BONSGYY-LTMRWAD"})
	if err != nil {
		t.Fatal(err)
	}
	if p.UserName != "florian" || p.Token == "" || p.PCID == "" {
		t.Fatalf("paired %+v", p)
	}
	pc, err := e.svc.PC(ctx, p.Token)
	if err != nil || pc.ID != p.PCID || pc.UserID != user || pc.Name != "Desk PC" {
		t.Fatalf("PC = %+v, %v", pc, err)
	}
	_, err = e.svc.Pair(ctx, "192.0.2.9", code, Device{Name: "Second"})
	want(t, err, ErrBadCode)

	late, _, err := e.svc.CreatePairCode(ctx, "192.0.2.1", user)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Add(15 * time.Minute)
	_, err = e.svc.Pair(ctx, "192.0.2.10", late, Device{Name: "Late"})
	want(t, err, ErrBadCode)

	_, err = e.svc.Pair(ctx, "192.0.2.11", "not-a-code", Device{Name: "X"})
	want(t, err, ErrBadCode)
	_, err = e.svc.Pair(ctx, "192.0.2.11", late, Device{Name: "bad\x00name"})
	want(t, err, ErrInvalid)
	_, err = e.svc.Pair(ctx, "192.0.2.11", late, Device{Name: "X", SyncthingID: "../../etc"})
	want(t, err, ErrInvalid)
}

func TestInviteOnceAnd72Hours(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	admin := e.admin(t)
	sam, err := e.svc.CreateUser(ctx, "192.0.2.1", admin, NewUser{Name: "sam", Role: RoleUser, QuotaBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	code, expires, err := e.svc.CreateInvite(ctx, "192.0.2.1", admin, sam)
	if err != nil {
		t.Fatal(err)
	}
	if !expires.Equal(e.clock.Now().Add(72 * time.Hour)) {
		t.Fatalf("expires %v", expires)
	}
	// Only an admin invites.
	_, _, err = e.svc.CreateInvite(ctx, "192.0.2.1", sam, sam)
	want(t, err, ErrForbidden)

	e.clock.Add(72*time.Hour - time.Second)
	tok, err := e.svc.AcceptInvite(ctx, "192.0.2.5", code, "sam's own password")
	if err != nil {
		t.Fatal(err)
	}
	if sess, _, err := e.svc.Session(ctx, tok); err != nil || sess.UserID != sam {
		t.Fatalf("invite session %+v, %v", sess, err)
	}
	_, err = e.svc.AcceptInvite(ctx, "192.0.2.5", code, "another password!")
	want(t, err, ErrBadCode)
	if _, err := e.svc.Login(ctx, "192.0.2.5", "sam", "sam's own password"); err != nil {
		t.Fatalf("login with the invite's password: %v", err)
	}
	// A user with a password gets no invite.
	_, _, err = e.svc.CreateInvite(ctx, "192.0.2.1", admin, sam)
	want(t, err, ErrHasPassword)

	kim, err := e.svc.CreateUser(ctx, "192.0.2.1", admin, NewUser{Name: "kim", Role: RoleUser, QuotaBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	late, _, err := e.svc.CreateInvite(ctx, "192.0.2.1", admin, kim)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Add(72 * time.Hour)
	before := e.hashes.n.Load()
	_, err = e.svc.AcceptInvite(ctx, "192.0.2.6", late, "kim's own password")
	want(t, err, ErrBadCode)
	if e.hashes.n.Load() != before {
		t.Fatal("an expired invite was hashed for")
	}
}

func TestSecretsNotStoredInClear(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.svc.pw = argon2id{} // the real hash, so the password is checked too
	const adminPW = "correct horse battery"
	const userPW = "sam's own password"
	sess1, err := e.svc.Setup(ctx, "192.0.2.1", setupToken, "florian", adminPW)
	if err != nil {
		t.Fatal(err)
	}
	s1, _, err := e.svc.Session(ctx, sess1)
	if err != nil {
		t.Fatal(err)
	}
	admin := s1.UserID
	pairCode, _, err := e.svc.CreatePairCode(ctx, "192.0.2.1", admin)
	if err != nil {
		t.Fatal(err)
	}
	unusedPair, _, err := e.svc.CreatePairCode(ctx, "192.0.2.1", admin)
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.Pair(ctx, "192.0.2.2", pairCode, Device{Name: "Desk"})
	if err != nil {
		t.Fatal(err)
	}
	sam, err := e.svc.CreateUser(ctx, "192.0.2.1", admin, NewUser{Name: "sam", Role: RoleUser, QuotaBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := e.svc.CreateInvite(ctx, "192.0.2.1", admin, sam)
	if err != nil {
		t.Fatal(err)
	}
	kim, err := e.svc.CreateUser(ctx, "192.0.2.1", admin, NewUser{Name: "kim", Role: RoleUser, QuotaBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	unusedInvite, _, err := e.svc.CreateInvite(ctx, "192.0.2.1", admin, kim)
	if err != nil {
		t.Fatal(err)
	}
	sess2, err := e.svc.AcceptInvite(ctx, "192.0.2.3", invite, userPW)
	if err != nil {
		t.Fatal(err)
	}
	s2, _, err := e.svc.Session(ctx, sess2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.ExecContext(ctx, `PRAGMA wal_checkpoint(FULL)`); err != nil {
		t.Fatal(err)
	}

	secrets := map[string]string{
		"setup token": setupToken, "session": sess1, "invite session": sess2,
		"form token": s1.FormToken, "invite form token": s2.FormToken,
		"pairing code": pairCode, "unused pairing code": unusedPair, "PC token": p.Token,
		"invite": invite, "unused invite": unusedInvite, "admin password": adminPW, "user password": userPW,
	}
	files, _ := filepath.Glob(filepath.Join(e.dir, "syncer-server.db*"))
	files = append(files, e.seclog)
	if len(files) < 2 {
		t.Fatalf("found only %v", files)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for name, secret := range secrets {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s is in %s in clear", name, filepath.Base(f))
			}
		}
	}
}

func TestAddressLimitRefusesWithoutHashing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	start := e.hashes.n.Load()
	for i := range 5 {
		_, err := e.svc.Login(ctx, "198.51.100.7", "florian", fmt.Sprintf("wrong password %d", i))
		want(t, err, ErrLoginFailed)
	}
	if got := e.hashes.n.Load() - start; got != 5 {
		t.Fatalf("5 tries hashed %d times", got)
	}
	_, err := e.svc.Login(ctx, "198.51.100.7", "florian", "correct horse battery")
	want(t, err, ErrRateLimited)
	if got := e.hashes.n.Load() - start; got != 5 {
		t.Fatalf("the 6th try was hashed (%d hashes)", got)
	}
	// Another address is not limited; the same one is again after a minute.
	if _, err := e.svc.Login(ctx, "198.51.100.8", "florian", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	e.clock.Add(time.Minute)
	if _, err := e.svc.Login(ctx, "198.51.100.7", "florian", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
}

func TestAddressLimitIPv6By64(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	for i := range 5 {
		addr := fmt.Sprintf("2001:db8:1:2::%d", i+1)
		_, err := e.svc.Login(ctx, addr, "florian", "wrong password")
		want(t, err, ErrLoginFailed)
	}
	_, err := e.svc.Login(ctx, "2001:db8:1:2:ffff::9", "florian", "correct horse battery")
	want(t, err, ErrRateLimited)
	if _, err := e.svc.Login(ctx, "2001:db8:1:3::1", "florian", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
}

func TestNameLocksAfter10Failures(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"florian", "nobody"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "https://saves.example.com")
			e.admin(t)
			start := e.hashes.n.Load()
			for i := range 10 {
				addr := fmt.Sprintf("203.0.113.%d", i+1) // a new address each time
				_, err := e.svc.Login(ctx, addr, name, "wrong password")
				want(t, err, ErrLoginFailed)
			}
			hashed := e.hashes.n.Load() - start
			_, err := e.svc.Login(ctx, "203.0.113.200", name, "correct horse battery")
			want(t, err, ErrLoginFailed)
			if e.hashes.n.Load()-start != hashed {
				t.Fatal("the 11th try was hashed")
			}
			e.clock.Add(15*time.Minute - time.Second)
			_, err = e.svc.Login(ctx, "203.0.113.201", name, "correct horse battery")
			want(t, err, ErrLoginFailed)
			e.clock.Add(time.Second)
			_, err = e.svc.Login(ctx, "203.0.113.202", name, "correct horse battery")
			if name == "florian" && err != nil {
				t.Fatalf("still locked after 15 minutes: %v", err)
			}
			if name == "nobody" {
				want(t, err, ErrLoginFailed)
			}
		})
	}
	// The name is folded: FLORIAN shares florian's count.
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	for i := range 10 {
		_, _ = e.svc.Login(ctx, fmt.Sprintf("203.0.113.%d", i+1), "FLORIAN", "wrong password")
	}
	_, err := e.svc.Login(ctx, "203.0.113.99", "florian", "correct horse battery")
	want(t, err, ErrLoginFailed)
}

func TestRemovedPCIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	user := e.admin(t)
	code, _, _ := e.svc.CreatePairCode(ctx, "192.0.2.1", user)
	p, err := e.svc.Pair(ctx, "192.0.2.2", code, Device{Name: "Desk"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.PC(ctx, p.Token); err != nil {
		t.Fatal(err)
	}
	// Another user cannot remove it.
	other, _ := e.svc.CreateUser(ctx, "192.0.2.1", user, NewUser{Name: "sam", Role: RoleUser, QuotaBytes: 1})
	want(t, e.svc.RemovePC(ctx, "192.0.2.1", other, p.PCID, "web"), ErrNotFound)
	if err := e.svc.RemovePC(ctx, "192.0.2.1", user, p.PCID, "web"); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.PC(ctx, p.Token)
	want(t, err, ErrUnauthorized)
	b, _ := os.ReadFile(e.seclog)
	if !strings.Contains(string(b), `"event":"pc-removed","id":"`+p.PCID+`"`) {
		t.Fatalf("security.log has no pc-removed for the PC: %q", b)
	}
	want(t, e.svc.RemovePC(ctx, "192.0.2.1", user, p.PCID, "web"), ErrNotFound)
}

func TestCookieFollowsPublicURL(t *testing.T) {
	t.Parallel()
	secure := newEnv(t, "https://saves.example.com").svc.SessionCookie("x")
	if secure.Name != "__Host-syncer_session" || !secure.Secure || !secure.HttpOnly || secure.Path != "/" || secure.Domain != "" {
		t.Fatalf("https cookie %+v", secure)
	}
	plain := newEnv(t, "http://192.168.1.5:8080").svc.SessionCookie("x")
	if plain.Name != "syncer_session" || plain.Secure || strings.HasPrefix(plain.Name, "__Host-") || !plain.HttpOnly {
		t.Fatalf("http cookie %+v", plain)
	}
	if plain.SameSite != http.SameSiteStrictMode || secure.SameSite != http.SameSiteStrictMode {
		t.Fatal("cookie is not SameSite=Strict")
	}
}

func TestSessionSlidesAndExpires(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	tok, err := e.svc.Login(ctx, "192.0.2.1", "florian", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Add(29 * 24 * time.Hour)
	if _, refreshed, err := e.svc.Session(ctx, tok); err != nil || !refreshed {
		t.Fatalf("after 29 days: refreshed %v, %v", refreshed, err)
	}
	e.clock.Add(29 * 24 * time.Hour)
	if _, _, err := e.svc.Session(ctx, tok); err != nil {
		t.Fatalf("used 29 days ago: %v", err)
	}
	e.clock.Add(30 * 24 * time.Hour)
	_, _, err = e.svc.Session(ctx, tok)
	want(t, err, ErrNoSession)
	_, _, err = e.svc.Session(ctx, "made-up")
	want(t, err, ErrNoSession)
}

func TestFormToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	a, _ := e.svc.Login(ctx, "192.0.2.1", "florian", "correct horse battery")
	b, _ := e.svc.Login(ctx, "192.0.2.1", "florian", "correct horse battery")
	sa, _, _ := e.svc.Session(ctx, a)
	sb, _, _ := e.svc.Session(ctx, b)
	if !sa.CheckForm(sa.FormToken) || sa.CheckForm(sb.FormToken) || sa.CheckForm("") || (Session{}).CheckForm("") {
		t.Fatal("form tokens are not per session")
	}
}

func TestPasswordChangeEndsSessions(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	id := e.admin(t)
	other, _ := e.svc.Login(ctx, "192.0.2.1", "florian", "correct horse battery")
	_, err := e.svc.ChangePassword(ctx, "192.0.2.1", id, "wrong password", "a brand new password")
	want(t, err, ErrLoginFailed)
	fresh, err := e.svc.ChangePassword(ctx, "192.0.2.1", id, "correct horse battery", "a brand new password")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = e.svc.Session(ctx, other)
	want(t, err, ErrNoSession)
	if _, _, err := e.svc.Session(ctx, fresh); err != nil {
		t.Fatalf("the new session: %v", err)
	}
	// A second change in the same second still ends the session before it.
	again, err := e.svc.ChangePassword(ctx, "192.0.2.1", id, "a brand new password", "and another password")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = e.svc.Session(ctx, fresh)
	want(t, err, ErrNoSession)
	if _, _, err := e.svc.Session(ctx, again); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.Login(ctx, "192.0.2.2", "florian", "correct horse battery")
	want(t, err, ErrLoginFailed)
	if _, err := e.svc.Login(ctx, "192.0.2.2", "florian", "and another password"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(e.seclog)
	if strings.Count(string(b), `"event":"password-changed"`) != 2 {
		t.Fatalf("security.log: %q", b)
	}
}

func TestArgon2id(t *testing.T) {
	t.Parallel()
	h := argon2id{}
	enc, err := h.hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatalf("encoded %q", enc)
	}
	if !h.verify("correct horse battery", enc) || h.verify("correct horse batterz", enc) {
		t.Fatal("verify")
	}
	for _, bad := range []string{"", "fake$x", strings.Replace(enc, "m=65536", "m=99999999", 1), strings.Replace(enc, "argon2id", "argon2i", 1)} {
		if h.verify("correct horse battery", bad) {
			t.Errorf("verified against %q", bad)
		}
	}
}

func TestAudit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, "https://saves.example.com")
	e.admin(t)
	_, _ = e.svc.Login(ctx, "192.0.2.4", "florian", "wrong password")
	var n int
	if err := e.db.QueryRowContext(ctx, `SELECT count(*) FROM audit WHERE event IN ('setup', 'login_failed')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("audit rows %d, %v", n, err)
	}
}

func TestOrigin(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://Saves.Example.com":      "https://saves.example.com",
		"https://saves.example.com:443":  "https://saves.example.com",
		"https://saves.example.com:8443": "https://saves.example.com:8443",
		"http://192.168.1.5:80":          "http://192.168.1.5",
		"http://[fd00::5]:8080":          "http://[fd00::5]:8080",
		"http://[fd00::5]:80":            "http://[fd00::5]",
	} {
		svc, err := New(nil, Options{PublicURL: in, SecurityLog: db.NewSecurityLog("unused")})
		if err != nil {
			t.Fatal(err)
		}
		if got := svc.Origin(); got != want {
			t.Errorf("Origin of %s = %s, want %s", in, got, want)
		}
	}
}
