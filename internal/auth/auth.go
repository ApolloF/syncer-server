// Package auth holds the server's credentials: the setup token, user
// passwords and web sessions, invites, pairing codes and PC tokens.
//
// No secret is stored in clear: tokens, codes and sessions are kept as their
// SHA-256 and looked up by it, passwords as argon2id. Every security event
// goes to the audit table and the log; the ones that must survive restoring
// an older database copy also go to security.log first.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ApolloF/syncer-server/internal/db"
)

// Lifetimes and limits from docs/design.md ("Auth", "Pairing").
const (
	PairCodeTTL = 15 * time.Minute
	InviteTTL   = 72 * time.Hour
	SessionTTL  = 30 * 24 * time.Hour // sliding: every use starts it again

	AddrTries    = 5           // login, setup and invite tries per address...
	AddrWindow   = time.Minute // ...within this window
	NameFailures = 10          // failed logins per user name...
	NameWindow   = 15 * time.Minute
	NameLock     = 15 * time.Minute // ...lock the name for this long

	defaultQuota = 10 << 30
	// seenEvery is how often a session or PC writes its last-seen time.
	seenEvery = time.Minute
	// failAuditPerMinute bounds the audit rows that refused credentials
	// write, server-wide. Past it a refusal gets only its auth_failed log
	// line, so a flood from many addresses cannot grow the database (and
	// hold its write lock) without end.
	failAuditPerMinute = 30
)

// Roles of a user.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Errors callers map to answers. A login that fails for any reason other
// than the address limit is ErrLoginFailed, so the answer does not tell
// whether the name exists or is locked.
var (
	ErrLoginFailed   = errors.New("wrong name or password")
	ErrRateLimited   = errors.New("too many tries: wait a minute")
	ErrSetupDone     = errors.New("setup is done")
	ErrBadSetupToken = errors.New("wrong setup token")
	ErrBadCode       = errors.New("the link is wrong, used or expired")
	ErrUnauthorized  = errors.New("unknown or removed credential")
	ErrNoSession     = errors.New("not signed in")
	ErrNotFound      = errors.New("not found")
	ErrForbidden     = errors.New("only an admin can do that")
	ErrInvalid       = errors.New("invalid")
	ErrHasPassword   = errors.New("the user already has a password")
	errChanged       = errors.New("changed meanwhile")
)

// Options configures a Service.
type Options struct {
	// PublicURL is SYNCER_PUBLIC_URL. It names the session cookie (no
	// __Host- prefix and no Secure flag for http://) and the one Origin
	// forms are accepted from.
	PublicURL string
	// SecurityLog gets pc-removed and password-changed before the database.
	SecurityLog *db.SecurityLog
	// SetupToken is SYNCER_SETUP_TOKEN; empty means one is made at start.
	SetupToken string
	// DefaultQuotaBytes is the quota of the admin made at setup; 0 is 10 GiB.
	DefaultQuotaBytes int64
	Logger            *slog.Logger     // nil discards
	Now               func() time.Time // nil is time.Now
}

// Service checks and hands out credentials. It is safe for concurrent use.
type Service struct {
	db         *db.DB
	seclog     *db.SecurityLog
	log        *slog.Logger
	now        func() time.Time
	quota      int64
	publicURL  string
	origin     string
	cookieName string
	secure     bool
	setupToken string

	pw          hasher
	hashSlots   chan struct{}
	hashWaiting atomic.Int32 // tries in slot, waiting or about to hash
	dummyOnce   sync.Once
	dummy       string

	webTries  *window  // login, setup, invite: tries per address
	pairTries *window  // pair: tries per address
	names     *lockout // login failures per user name
	failRows  *budget  // audit rows of refused credentials
}

// New returns a Service on the index d.
func New(d *db.DB, o Options) (*Service, error) {
	u, err := url.Parse(o.PublicURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("auth: public URL %q is not an http(s) URL", o.PublicURL)
	}
	if o.SecurityLog == nil {
		return nil, errors.New("auth: no security log")
	}
	s := &Service{
		db:         d,
		seclog:     o.SecurityLog,
		log:        o.Logger,
		now:        o.Now,
		quota:      o.DefaultQuotaBytes,
		publicURL:  strings.TrimSuffix(o.PublicURL, "/"),
		origin:     origin(u),
		secure:     u.Scheme == "https",
		setupToken: o.SetupToken,
		pw:         argon2id{},
		hashSlots:  make(chan struct{}, maxHashes),
		webTries:   newWindow(AddrTries, AddrWindow),
		pairTries:  newWindow(AddrTries, AddrWindow),
		names:      newLockout(NameFailures, NameWindow, NameLock),
		failRows:   &budget{max: failAuditPerMinute},
	}
	s.cookieName = "syncer_session"
	if s.secure {
		s.cookieName = "__Host-syncer_session"
	}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.quota == 0 {
		s.quota = defaultQuota
	}
	if s.setupToken == "" {
		s.setupToken = newSecret(32)
	}
	return s, nil
}

// origin is what a browser sends as Origin for u: scheme and lower-case
// host, without a default port.
func origin(u *url.URL) string {
	host := strings.ToLower(u.Host)
	if p := u.Port(); (u.Scheme == "https" && p == "443") || (u.Scheme == "http" && p == "80") {
		host = strings.ToLower(u.Hostname())
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	return u.Scheme + "://" + host
}

// Origin is the scheme and host of the public URL, the only Origin a form
// post is accepted from.
func (s *Service) Origin() string { return s.origin }

// newSecret returns n random bytes as unpadded base64url.
func newSecret(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// newID returns a random id for a user or PC: 16 hex characters, safe as a
// path segment.
func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// digest is how a secret is stored and looked up: its SHA-256 in hex.
func digest(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// sameSecret compares two secrets in constant time.
func sameSecret(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(digest(a)), []byte(digest(b))) == 1
}

// formToken derives a session's form token from its cookie value, so the
// token is never stored in clear and needs no second secret.
func formToken(session string) string {
	m := hmac.New(sha256.New, []byte(session))
	m.Write([]byte("syncer form token"))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// event is one row of the audit table and one log line.
type event struct {
	name   string
	user   string
	pc     string
	addr   string
	detail string
}

func (s *Service) audit(ctx context.Context, ex execer, at int64, e event) error {
	if _, err := ex.ExecContext(ctx, `INSERT INTO audit (at, user, pc, addr, event, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		at, e.user, e.pc, e.addr, e.name, e.detail); err != nil {
		return fmt.Errorf("audit %s: %w", e.name, err)
	}
	s.log.Info("security", "event", e.name, "user", e.user, "pc", e.pc, "addr", e.addr, "detail", e.detail)
	return nil
}

// failed records a refused credential: an auth_failed log line and, unless
// the address limit refused it or failAuditPerMinute rows were written this
// minute (either would let a flood write rows), an audit row.
func (s *Service) failed(ctx context.Context, kind, addr, name, reason string) {
	if len(name) > maxNameBytes {
		name = name[:maxNameBytes]
	}
	s.log.Warn("auth_failed", "kind", kind, "addr", addr, "user", name, "reason", reason)
	if reason == "rate_limited" || !s.failRows.take(s.now()) {
		return
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audit (at, user, addr, event, detail) VALUES (?, ?, ?, ?, ?)`,
		s.now().Unix(), name, addr, kind+"_failed", reason); err != nil {
		s.log.Error("audit failed", "event", kind+"_failed", "err", err)
	}
}

// requireAdmin checks the acting user's role in the database, not in what
// the caller holds.
func requireAdmin(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, actorID string) error {
	var role string
	err := q.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, actorID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && role != RoleAdmin) {
		return ErrForbidden
	}
	return err
}
