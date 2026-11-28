package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/ApolloF/syncer-server/internal/db"
)

// PC is a paired device, as its token proves it. Its library is UserID's.
type PC struct {
	ID       string
	Name     string
	UserID   string
	UserName string
}

// Device is what a PC tells about itself when it pairs.
type Device struct {
	Name        string
	SyncthingID string // optional
}

// Paired is the answer to a pairing: the PC's token is shown only here.
type Paired struct {
	Token    string
	PCID     string
	UserName string
}

// pairCodeLen is 16 random bytes in base64url: the 22 characters of
// <SYNCER_PUBLIC_URL>/#pair=<code>.
const pairCodeLen = 22

var (
	codeChars   = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	syncthingID = regexp.MustCompile(`^[A-Z2-7]{7}(-[A-Z2-7]{7}){7}$`)
	appVersion  = regexp.MustCompile(`^[0-9A-Za-z.+-]*$`)
)

// CreatePairCode makes a one-time pairing code for userID's library, valid
// for PairCodeTTL. Only its hash is stored; PairLink turns it into the link.
func (s *Service) CreatePairCode(ctx context.Context, addr, userID string) (code string, expires time.Time, err error) {
	code = newSecret(16)
	now := s.now()
	expires = now.Add(PairCodeTTL)
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE id = ?`, userID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pair_codes (hash, user, expires) VALUES (?, ?, ?)`,
			digest(code), userID, expires.Unix()); err != nil {
			return err
		}
		return s.audit(ctx, tx, now.Unix(), event{name: "pair_code", user: userID, addr: addr})
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return code, expires, nil
}

// PairLink is the link a user pastes into Syncer. The code is in the
// fragment, so it never reaches a proxy's log.
func (s *Service) PairLink(code string) string { return s.publicURL + "/#pair=" + code }

// Pair exchanges a pairing code for a new PC and its token. A code works
// once and only before it expires; a wrong, used or expired one is
// ErrBadCode.
func (s *Service) Pair(ctx context.Context, addr, code string, d Device) (Paired, error) {
	if !s.pairTries.allow(addrKey(addr), s.now()) {
		s.failed(ctx, "pair", addr, "", "rate_limited")
		return Paired{}, ErrRateLimited
	}
	if err := validName("PC", d.Name); err != nil {
		return Paired{}, err
	}
	if d.SyncthingID != "" && !syncthingID.MatchString(d.SyncthingID) {
		return Paired{}, fmt.Errorf("%w: not a Syncthing device id", ErrInvalid)
	}
	if len(code) != pairCodeLen || !codeChars.MatchString(code) {
		s.failed(ctx, "pair", addr, "", "bad_code")
		return Paired{}, ErrBadCode
	}
	p := Paired{Token: newSecret(32), PCID: newID()}
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		now := s.now().Unix()
		var user string
		err := tx.QueryRowContext(ctx, `UPDATE pair_codes SET used = ? WHERE hash = ? AND used = 0 AND expires > ? RETURNING user`,
			now, digest(code), now).Scan(&user)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBadCode
		}
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT name FROM users WHERE id = ?`, user).Scan(&p.UserName)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBadCode
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pcs (id, user, name, syncthing_id, token_hash, created, seen) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			p.PCID, user, d.Name, d.SyncthingID, digest(p.Token), now, now); err != nil {
			return err
		}
		return s.audit(ctx, tx, now, event{name: "pair", user: user, pc: p.PCID, addr: addr, detail: d.Name})
	})
	if errors.Is(err, ErrBadCode) {
		s.failed(ctx, "pair", addr, "", "bad_code")
	}
	if err != nil {
		return Paired{}, err
	}
	return p, nil
}

// PC returns the PC a bearer token belongs to. A removed PC, or one whose
// user is gone, is ErrUnauthorized from its next call on.
func (s *Service) PC(ctx context.Context, token string) (PC, error) {
	if token == "" || len(token) > 128 {
		return PC{}, ErrUnauthorized
	}
	var pc PC
	var seen int64
	err := s.db.QueryRowContext(ctx, `SELECT p.id, p.name, p.user, u.name, p.seen FROM pcs p JOIN users u ON u.id = p.user
		WHERE p.token_hash = ? AND p.removed = 0`, digest(token)).Scan(&pc.ID, &pc.Name, &pc.UserID, &pc.UserName, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return PC{}, ErrUnauthorized
	}
	if err != nil {
		return PC{}, err
	}
	if now := s.now(); now.Sub(time.Unix(seen, 0)) >= seenEvery {
		if _, err := s.db.ExecContext(ctx, `UPDATE pcs SET seen = ? WHERE id = ?`, now.Unix(), pc.ID); err != nil {
			return PC{}, err
		}
	}
	return pc, nil
}

// RemovePC removes a PC of userID's library: from the web UI, or the PC
// itself unpairing (by says which). The removal goes to security.log first,
// so restoring an older database copy cannot bring the PC back. A PC that
// is not in the library, or already removed, is ErrNotFound.
func (s *Service) RemovePC(ctx context.Context, addr, userID, pcID, by string) error {
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pcs WHERE id = ? AND user = ? AND removed = 0`, pcID, userID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		at := s.now().Unix()
		if err := s.seclog.Append(db.SecurityEvent{At: at, Event: db.EventPCRemoved, ID: pcID}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pcs SET removed = ? WHERE id = ?`, at, pcID); err != nil {
			return err
		}
		return s.audit(ctx, tx, at, event{name: "pc_removed", user: userID, pc: pcID, addr: addr, detail: by})
	})
}

// DeviceUpdate is what a PC may change about itself; a nil field stays.
type DeviceUpdate struct {
	Name        *string
	SyncthingID *string // "" clears it
	AppVersion  *string
}

// maxAppVersion bounds the Syncer version a PC reports.
const maxAppVersion = 64

// UpdatePC renames a PC of userID's library or sets its Syncthing id or app
// version. A PC that is not in the library, or removed, is ErrNotFound.
func (s *Service) UpdatePC(ctx context.Context, addr, userID, pcID string, u DeviceUpdate) error {
	if u.Name != nil {
		if err := validName("PC", *u.Name); err != nil {
			return err
		}
	}
	if u.SyncthingID != nil && *u.SyncthingID != "" && !syncthingID.MatchString(*u.SyncthingID) {
		return fmt.Errorf("%w: not a Syncthing device id", ErrInvalid)
	}
	if u.AppVersion != nil && (len(*u.AppVersion) > maxAppVersion || !appVersion.MatchString(*u.AppVersion)) {
		return fmt.Errorf("%w: the app version is not a version", ErrInvalid)
	}
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		var name, sid, ver string
		err := tx.QueryRowContext(ctx, `SELECT name, syncthing_id, app_version FROM pcs WHERE id = ? AND user = ? AND removed = 0`,
			pcID, userID).Scan(&name, &sid, &ver)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		renamed := u.Name != nil && *u.Name != name
		if u.Name != nil {
			name = *u.Name
		}
		if u.SyncthingID != nil {
			sid = *u.SyncthingID
		}
		if u.AppVersion != nil {
			ver = *u.AppVersion
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pcs SET name = ?, syncthing_id = ?, app_version = ? WHERE id = ?`,
			name, sid, ver, pcID); err != nil {
			return err
		}
		if !renamed {
			return nil
		}
		return s.audit(ctx, tx, s.now().Unix(), event{name: "pc_renamed", user: userID, pc: pcID, addr: addr, detail: name})
	})
}
