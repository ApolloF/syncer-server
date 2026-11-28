package scrub

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
)

// Repaired is what Repair changed.
type Repaired struct {
	// Dropped are the snapshots whose rows went because their manifest
	// file is gone.
	Dropped []string
	// Unused counts blobs that no restore point uses any more after the
	// drop. Their rows and files stay: a manifest put back later is added
	// again by rebuild-index, and cleanup decides about the rest.
	Unused int
}

// Repair drops the index rows of every snapshot whose manifest file is gone:
// the snapshot, its blob links and a head that points at it (that PC's next
// backup commits a new head). A manifest that is there but damaged is left
// alone and stays a verify problem. No file and no blob row is touched. It
// is for the offline verify --repair, with the server stopped.
func Repair(ctx context.Context, d *db.DB, store *blobstore.Store) (Repaired, error) {
	var rep Repaired
	rows, err := d.QueryContext(ctx, `SELECT id, user, game FROM snapshots ORDER BY id`)
	if err != nil {
		return rep, err
	}
	var gone []string
	for rows.Next() {
		var id, user, game string
		if err := rows.Scan(&id, &user, &game); err != nil {
			_ = rows.Close()
			return rep, err
		}
		_, err := store.ReadManifest(user, blobstore.GameKey(game), id)
		if errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, id)
		}
	}
	if err := rows.Close(); err != nil {
		return rep, err
	}
	if len(gone) == 0 {
		return rep, nil
	}
	err = d.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS repair_unused (user TEXT, sha256 TEXT)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM repair_unused`); err != nil {
			return err
		}
		for _, id := range gone {
			if _, err := tx.ExecContext(ctx, `INSERT INTO repair_unused SELECT s.user, b.sha256
				FROM snapshot_blobs b JOIN snapshots s ON s.id = b.snapshot WHERE s.id = ?`, id); err != nil {
				return err
			}
			for _, q := range []string{
				`DELETE FROM heads WHERE snapshot = ?`,
				`DELETE FROM snapshot_blobs WHERE snapshot = ?`,
				`DELETE FROM snapshots WHERE id = ?`,
			} {
				if _, err := tx.ExecContext(ctx, q, id); err != nil {
					return err
				}
			}
		}
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT DISTINCT user, sha256 FROM repair_unused u
			WHERE NOT EXISTS (SELECT 1 FROM snapshot_blobs b JOIN snapshots s ON s.id = b.snapshot
				WHERE b.sha256 = u.sha256 AND s.user = u.user))`).Scan(&rep.Unused)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DROP TABLE repair_unused`)
		return err
	})
	if err != nil {
		return Repaired{}, err
	}
	rep.Dropped = gone
	return rep, nil
}
