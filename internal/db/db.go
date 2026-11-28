// Package db is the SQLite index of the data folder. The files in the data
// folder are the truth for content; the index says what belongs to whom.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// DB is an open index. Its embedded *sql.DB is there for the queries of the
// packages that own them; writes that belong together go through Tx.
type DB struct {
	*sql.DB
	// beforeCommit, when set (tests only), runs after a Tx's function
	// succeeded and before the transaction commits.
	beforeCommit func()
	// beforeBackupLink, when set (tests only), runs after a database copy
	// was written to its temp file and before it is linked into place.
	beforeBackupLink func()
}

// Open opens or creates the index at path and creates schema v1 when the
// database is new. A database with a newer schema is refused.
//
// Every connection runs in WAL mode with synchronous=FULL, so a commit that
// returned is on disk; writers take the lock at BEGIN (immediate), so two
// writers wait for each other instead of failing halfway.
func Open(ctx context.Context, path string) (*DB, error) {
	// SQLite gives -wal and -shm the main file's mode: create it 0600 first.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "busy_timeout(10000)")
	// The container's root filesystem is read-only: keep SQLite's temp data in memory.
	q.Add("_pragma", "temp_store(MEMORY)")
	q.Set("_txlock", "immediate")
	sqldb, err := sql.Open("sqlite", (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	d := &DB{DB: sqldb}
	if err := d.migrate(ctx); err != nil {
		_ = sqldb.Close()
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	return d, nil
}

func (d *DB) migrate(ctx context.Context) error {
	return d.Tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'meta'`).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := tx.ExecContext(ctx, schemaV1); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('schema_version', ?)`, strconv.Itoa(SchemaVersion))
			return err
		}
		var v string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("no schema version in meta")
		}
		if err != nil {
			return err
		}
		got, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("schema version %q is not a number", v)
		}
		if got > SchemaVersion {
			return fmt.Errorf("schema version %d is newer than this server understands (%d): run a newer syncer-server", got, SchemaVersion)
		}
		return nil
	})
}

// Tx runs fn in one write transaction and commits when fn returns nil.
func (d *DB) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if d.beforeCommit != nil {
		d.beforeCommit()
	}
	return tx.Commit()
}
