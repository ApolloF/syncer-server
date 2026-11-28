package auth

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// User is a user as the admin's Users page lists it.
type User struct {
	ID          string
	Name        string
	Role        string
	QuotaBytes  int64
	HasPassword bool // false until an invite is used
	Created     time.Time
}

// Users lists every user by name; actorID must be an admin.
func (s *Service) Users(ctx context.Context, actorID string) ([]User, error) {
	if err := requireAdmin(ctx, s.db, actorID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, role, quota_bytes, pw_hash <> '', created FROM users ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []User{}
	for rows.Next() {
		var u User
		var created int64
		if err := rows.Scan(&u.ID, &u.Name, &u.Role, &u.QuotaBytes, &u.HasPassword, &created); err != nil {
			return nil, err
		}
		u.Created = time.Unix(created, 0).UTC()
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetQuota sets a user's quota in bytes; actorID must be an admin.
func (s *Service) SetQuota(ctx context.Context, addr, actorID, userID string, quotaBytes int64) error {
	if quotaBytes <= 0 {
		return fmt.Errorf("%w: the quota must be more than 0", ErrInvalid)
	}
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := requireAdmin(ctx, tx, actorID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE users SET quota_bytes = ? WHERE id = ?`, quotaBytes, userID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if err == nil {
				err = ErrNotFound
			}
			return err
		}
		return s.audit(ctx, tx, s.now().Unix(), event{name: "quota_set", user: actorID, addr: addr, detail: fmt.Sprintf("%s %d", userID, quotaBytes)})
	})
}

// InviteLink is the link an invited user opens to set their password.
// Unlike the pairing link the code is in the path, so the page works
// without JavaScript; it works once and the pages send no referrer to
// other sites.
func (s *Service) InviteLink(code string) string { return s.publicURL + "/invite/" + code }
