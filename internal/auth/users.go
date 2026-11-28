package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// NewUser is a user an admin creates. With an empty Password the user
// gets one through an invite.
type NewUser struct {
	Name       string
	Role       string
	QuotaBytes int64
	Password   string
}

// inviteCodeLen is 32 random bytes in base64url.
const inviteCodeLen = 43

// CreateUser creates a user; actorID must be an admin.
func (s *Service) CreateUser(ctx context.Context, addr, actorID string, u NewUser) (id string, err error) {
	if err := validName("user", u.Name); err != nil {
		return "", err
	}
	if u.Role != RoleAdmin && u.Role != RoleUser {
		return "", fmt.Errorf("%w: role is admin or user", ErrInvalid)
	}
	if u.QuotaBytes <= 0 {
		return "", fmt.Errorf("%w: the quota must be more than 0", ErrInvalid)
	}
	hash := ""
	if u.Password != "" {
		if err := validPassword(u.Password); err != nil {
			return "", err
		}
		if err := requireAdmin(ctx, s.db, actorID); err != nil {
			return "", err // before the costly hash
		}
		if hash, err = s.hashPassword(ctx, u.Password); err != nil {
			return "", err
		}
	}
	id = newID()
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := requireAdmin(ctx, tx, actorID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE name = ?`, u.Name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%w: that name is taken", ErrInvalid)
		}
		now := s.now().Unix()
		if _, err := tx.ExecContext(ctx, `INSERT INTO users (id, name, pw_hash, role, quota_bytes, created, pw_changed) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, u.Name, hash, u.Role, u.QuotaBytes, now, now); err != nil {
			return err
		}
		return s.audit(ctx, tx, now, event{name: "user_created", user: actorID, addr: addr, detail: id + " " + u.Name})
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// CreateInvite makes a one-time code, valid for InviteTTL, on which userID
// sets their password; actorID must be an admin. A user who has a password
// gets no invite (ErrHasPassword).
func (s *Service) CreateInvite(ctx context.Context, addr, actorID, userID string) (code string, expires time.Time, err error) {
	code = newSecret(32)
	now := s.now()
	expires = now.Add(InviteTTL)
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := requireAdmin(ctx, tx, actorID); err != nil {
			return err
		}
		var hash string
		err := tx.QueryRowContext(ctx, `SELECT pw_hash FROM users WHERE id = ?`, userID).Scan(&hash)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if hash != "" {
			return ErrHasPassword
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO invites (hash, user, expires) VALUES (?, ?, ?)`, digest(code), userID, expires.Unix()); err != nil {
			return err
		}
		return s.audit(ctx, tx, now.Unix(), event{name: "invite", user: actorID, addr: addr, detail: userID})
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return code, expires, nil
}

// AcceptInvite sets the invited user's password and signs them in. A code
// works once and only before it expires; a wrong, used or expired one is
// ErrBadCode. The code is checked before the password is hashed.
func (s *Service) AcceptInvite(ctx context.Context, addr, code, password string) (sessionToken string, err error) {
	if !s.webTries.allow(addrKey(addr), s.now()) {
		s.failed(ctx, "invite", addr, "", "rate_limited")
		return "", ErrRateLimited
	}
	if len(code) != inviteCodeLen || !codeChars.MatchString(code) {
		s.failed(ctx, "invite", addr, "", "bad_code")
		return "", ErrBadCode
	}
	if err := validPassword(password); err != nil {
		return "", err
	}
	if _, err := s.openInvite(ctx, s.db, code); err != nil {
		if errors.Is(err, ErrBadCode) {
			s.failed(ctx, "invite", addr, "", "bad_code")
		}
		return "", err
	}
	hash, err := s.hashPassword(ctx, password)
	if err != nil {
		return "", err
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		user, err := s.openInvite(ctx, tx, code)
		if err != nil {
			return err
		}
		at, err := s.setPassword(ctx, tx, user, hash, "")
		if errors.Is(err, errChanged) {
			return ErrBadCode
		}
		if err != nil {
			return err
		}
		if sessionToken, err = s.newSession(ctx, tx, user, at); err != nil {
			return err
		}
		return s.audit(ctx, tx, at, event{name: "invite_used", user: user, addr: addr})
	})
	if err != nil {
		return "", err
	}
	return sessionToken, nil
}

// openInvite returns the user of an unused, unexpired invite.
func (s *Service) openInvite(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, code string) (string, error) {
	var user string
	err := q.QueryRowContext(ctx, `SELECT user FROM invites WHERE hash = ? AND used = 0 AND expires > ?`, digest(code), s.now().Unix()).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrBadCode
	}
	return user, err
}
