package library

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
)

// PinRestored is the pin reason of an expired restore point brought back
// from the trash: pinned, so the next retention run does not expire it
// again.
const PinRestored = "restored"

// RestoreExpired brings back a restore point of user's library that
// retention expired, as the Trash page's restore does. Its blobs are still
// there: an expired point keeps its references until it is removed for
// good, 7 days after it expired. The point is pinned, so it stays for a
// year. One that is not expired, or already removed, is not_found.
func (s *Service) RestoreExpired(ctx context.Context, user, id string) error {
	if !blobstore.ValidSnapshotID(id) {
		return notFound("expired restore point")
	}
	now := s.now().Unix()
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE snapshots SET expired = 0, pinned = 1,
			pin_reason = CASE WHEN pinned = 1 THEN pin_reason ELSE ? END
			WHERE user = ? AND id = ? AND expired <> 0`, PinRestored, user, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if err == nil {
				err = notFound("expired restore point")
			}
			return err
		}
		return s.audit(ctx, tx, Caller{User: user}, now, "snapshot_restored", id)
	})
}

// RemoveOrphanUploads removes upload files in the tmp folder that have no
// row and were last written before cutoff: what a crash between creating an
// upload's file and its row, or between dropping the row and the file,
// leaves behind. It returns how many it removed.
func (s *Service) RemoveOrphanUploads(ctx context.Context, cutoff time.Time) (int, error) {
	entries, err := os.ReadDir(s.store.TmpDir())
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.Name(), uploadPrefix)
		if !ok || !uploadIDRe.MatchString(id) || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		if !info.ModTime().Before(cutoff) {
			continue
		}
		gone, err := s.removeOrphanUpload(ctx, id)
		if err != nil {
			return removed, err
		}
		if gone {
			removed++
		}
	}
	return removed, nil
}

func (s *Service) removeOrphanUpload(ctx context.Context, id string) (bool, error) {
	unlock := s.uploads.lock(id)
	defer unlock()
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM uploads WHERE id = ?`, id).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	if err := os.Remove(s.uploadPath(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	s.log.Info("cleanup", "event", "orphan_upload_removed", "upload", id)
	return true, nil
}
