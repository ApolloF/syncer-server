package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/ApolloF/syncer-server/internal/db"
)

// Session is a signed-in browser.
type Session struct {
	UserID   string
	UserName string
	Role     string
	// FormToken goes into every form of the session's pages.
	FormToken string
	formHash  string
}

// SetupToken returns the token setup needs and whether setup is still
// open (no user exists yet). The token lives only in memory: from
// SYNCER_SETUP_TOKEN, or made at this start.
func (s *Service) SetupToken(ctx context.Context) (token string, open bool, err error) {
	open, err = s.SetupOpen(ctx)
	if err != nil || !open {
		return "", false, err
	}
	return s.setupToken, true, nil
}

// SetupOpen says whether setup can still run: no user exists yet.
func (s *Service) SetupOpen(ctx context.Context) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil {
		return false, err
	}
	return n == 0, nil
}

// Setup creates the first user, an admin, when token is the setup token
// and no user exists, and signs them in. Once any user exists it answers
// ErrSetupDone, whatever the token.
func (s *Service) Setup(ctx context.Context, addr, token, name, password string) (sessionToken string, err error) {
	if !s.webTries.allow(addrKey(addr), s.now()) {
		s.failed(ctx, "setup", addr, name, "rate_limited")
		return "", ErrRateLimited
	}
	open, err := s.SetupOpen(ctx)
	if err != nil {
		return "", err
	}
	if !open {
		return "", ErrSetupDone
	}
	if !sameSecret(token, s.setupToken) {
		s.failed(ctx, "setup", addr, name, "bad_token")
		return "", ErrBadSetupToken
	}
	if err := validName("user", name); err != nil {
		return "", err
	}
	if err := validPassword(password); err != nil {
		return "", err
	}
	hash, err := s.hashPassword(ctx, password)
	if err != nil {
		return "", err
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrSetupDone
		}
		now := s.now().Unix()
		id := newID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO users (id, name, pw_hash, role, quota_bytes, created, pw_changed) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, name, hash, RoleAdmin, s.quota, now, now); err != nil {
			return err
		}
		if sessionToken, err = s.newSession(ctx, tx, id, now); err != nil {
			return err
		}
		return s.audit(ctx, tx, now, event{name: "setup", user: id, addr: addr, detail: name})
	})
	if err != nil {
		return "", err
	}
	return sessionToken, nil
}

// Login checks a name and password from addr and returns a new session.
//
// The address limit comes first and refuses without hashing; then the name
// lock, which also refuses without hashing. Unknown names are hashed against
// a dummy and locked like real ones, so neither timing nor the answer tells
// whether a name exists.
func (s *Service) Login(ctx context.Context, addr, name, password string) (sessionToken string, err error) {
	if !s.webTries.allow(addrKey(addr), s.now()) {
		s.failed(ctx, "login", addr, name, "rate_limited")
		return "", ErrRateLimited
	}
	if len(name) > maxNameBytes {
		// No user has such a name; it is not worth a slot in the lock map.
		s.failed(ctx, "login", addr, name, "bad_name")
		return "", ErrLoginFailed
	}
	key := nameKey(name)
	if !s.names.begin(key, s.now()) {
		s.failed(ctx, "login", addr, name, "locked")
		return "", ErrLoginFailed
	}
	try := tryAbandoned
	defer func() { s.names.end(key, s.now(), try) }()

	var id, hash string
	err = s.db.QueryRowContext(ctx, `SELECT id, pw_hash FROM users WHERE name = ?`, name).Scan(&id, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if len(password) > maxPassword {
		password = password[:maxPassword] // still hashed: same time, and it cannot match
		hash = ""
	}
	match, err := s.checkPassword(ctx, password, hash)
	if err != nil {
		return "", err
	}
	if !match {
		try = tryFailed
		s.failed(ctx, "login", addr, name, "bad_password")
		return "", ErrLoginFailed
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		now := s.now().Unix()
		var err error
		if sessionToken, err = s.newSession(ctx, tx, id, now); err != nil {
			return err
		}
		return s.audit(ctx, tx, now, event{name: "login", user: id, addr: addr})
	})
	if err != nil {
		return "", err
	}
	try = trySucceeded
	return sessionToken, nil
}

func (s *Service) newSession(ctx context.Context, ex execer, userID string, now int64) (string, error) {
	token := newSecret(32)
	if _, err := ex.ExecContext(ctx, `INSERT INTO sessions (hash, user, csrf, created, seen) VALUES (?, ?, ?, ?, ?)`,
		digest(token), userID, digest(formToken(token)), now, now); err != nil {
		return "", err
	}
	return token, nil
}

// Session returns the session for a cookie value. A session unused for
// SessionTTL, or older than its user's last password change, is gone.
// refreshed says the last-seen time moved, so the cookie should be sent
// again to slide its expiry too.
func (s *Service) Session(ctx context.Context, token string) (sess Session, refreshed bool, err error) {
	if token == "" || len(token) > 128 {
		return Session{}, false, ErrNoSession
	}
	h := digest(token)
	var created, seen, pwChanged int64
	err = s.db.QueryRowContext(ctx, `SELECT s.user, s.csrf, s.created, s.seen, u.name, u.role, u.pw_changed
		FROM sessions s JOIN users u ON u.id = s.user WHERE s.hash = ?`, h).
		Scan(&sess.UserID, &sess.formHash, &created, &seen, &sess.UserName, &sess.Role, &pwChanged)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, false, ErrNoSession
	}
	if err != nil {
		return Session{}, false, err
	}
	now := s.now()
	if now.Sub(time.Unix(seen, 0)) >= SessionTTL || created < pwChanged {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE hash = ?`, h); err != nil {
			return Session{}, false, err
		}
		return Session{}, false, ErrNoSession
	}
	if now.Sub(time.Unix(seen, 0)) >= seenEvery {
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET seen = ? WHERE hash = ?`, now.Unix(), h); err != nil {
			return Session{}, false, err
		}
		refreshed = true
	}
	sess.FormToken = formToken(token)
	return sess, refreshed, nil
}

// CheckForm says whether a submitted form token belongs to sess.
func (sess Session) CheckForm(token string) bool {
	return sess.formHash != "" && subtle.ConstantTimeCompare([]byte(digest(token)), []byte(sess.formHash)) == 1
}

// Logout ends the session of a cookie value.
func (s *Service) Logout(ctx context.Context, addr, token string) error {
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		var user string
		err := tx.QueryRowContext(ctx, `DELETE FROM sessions WHERE hash = ? RETURNING user`, digest(token)).Scan(&user)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, s.now().Unix(), event{name: "logout", user: user, addr: addr})
	})
}

// ChangePassword sets a new password after checking the old one (with the
// same name lock as a login). Every session of the user ends; the returned
// one replaces the caller's.
func (s *Service) ChangePassword(ctx context.Context, addr, userID, old, password string) (sessionToken string, err error) {
	if err := validPassword(password); err != nil {
		return "", err
	}
	var name, hash string
	err = s.db.QueryRowContext(ctx, `SELECT name, pw_hash FROM users WHERE id = ?`, userID).Scan(&name, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	key := nameKey(name)
	if !s.names.begin(key, s.now()) {
		s.failed(ctx, "password", addr, name, "locked")
		return "", ErrLoginFailed
	}
	try := tryAbandoned
	defer func() { s.names.end(key, s.now(), try) }()
	match, err := s.checkPassword(ctx, old, hash)
	if err != nil {
		return "", err
	}
	if !match {
		try = tryFailed
		s.failed(ctx, "password", addr, name, "bad_password")
		return "", ErrLoginFailed
	}
	newHash, err := s.hashPassword(ctx, password)
	if err != nil {
		return "", err
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		at, err := s.setPassword(ctx, tx, userID, newHash, hash)
		if errors.Is(err, errChanged) {
			return ErrLoginFailed // changed meanwhile
		}
		if err != nil {
			return err
		}
		if sessionToken, err = s.newSession(ctx, tx, userID, at); err != nil {
			return err
		}
		return s.audit(ctx, tx, at, event{name: "password_changed", user: userID, addr: addr})
	})
	if err != nil {
		return "", err
	}
	try = trySucceeded
	return sessionToken, nil
}

// setPassword sets the hash of a user whose current hash is still was
// (the old one, or empty for an invite), inside tx: it appends
// password-changed to security.log, then sets pw_changed, ends every
// session and drops open invites. It returns the change's time: now, or one
// second after the previous change, so any session made before it is older.
//
// The writer lock is held from BEGIN, so the check and the update see the
// same row; security.log only gets an event the update will apply.
func (s *Service) setPassword(ctx context.Context, tx *sql.Tx, userID, hash, was string) (at int64, err error) {
	var cur string
	var pwChanged int64
	err = tx.QueryRowContext(ctx, `SELECT pw_hash, pw_changed FROM users WHERE id = ?`, userID).Scan(&cur, &pwChanged)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && cur != was) {
		return 0, errChanged
	}
	if err != nil {
		return 0, err
	}
	at = max(s.now().Unix(), pwChanged+1)
	if err := s.seclog.Append(db.SecurityEvent{At: at, Event: db.EventPasswordChanged, ID: userID}); err != nil {
		return 0, err
	}
	for _, q := range []string{
		`UPDATE users SET pw_hash = ?2, pw_changed = ?3 WHERE id = ?1`,
		`DELETE FROM sessions WHERE user = ?1`,
		`DELETE FROM invites WHERE user = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, userID, hash, at); err != nil {
			return 0, err
		}
	}
	return at, nil
}

// SessionCookie is the cookie that carries token: __Host-syncer_session,
// Secure, HttpOnly, SameSite=Strict for an https:// public URL, and
// syncer_session without Secure for http://.
func (s *Service) SessionCookie(token string) *http.Cookie {
	return &http.Cookie{
		Name:     s.cookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(SessionTTL / time.Second),
		Secure:   s.secure,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
}

// ClearCookie removes the session cookie from the browser.
func (s *Service) ClearCookie() *http.Cookie {
	c := s.SessionCookie("")
	c.MaxAge = -1
	return c
}

// CookieName is the session cookie's name.
func (s *Service) CookieName() string { return s.cookieName }

// ResetPassword sets a new password for the user called name. It is for
// the server's operator (the user reset-password command), so it needs no
// old password: it ends every session of the user, drops their open
// invites, appends password-changed to security.log and writes
// password_reset to the audit table. It also lets in again a user whose
// password a restored database copy no longer had.
func (s *Service) ResetPassword(ctx context.Context, by, name, password string) error {
	if err := validPassword(password); err != nil {
		return err
	}
	hash, err := s.hashPassword(ctx, password)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		var id, cur string
		err := tx.QueryRowContext(ctx, `SELECT id, pw_hash FROM users WHERE name = ?`, name).Scan(&id, &cur)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		at, err := s.setPassword(ctx, tx, id, hash, cur)
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, at, event{name: "password_reset", user: id, addr: by})
	})
}
