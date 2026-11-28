package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
)

var ctx = context.Background()

func openDB(t *testing.T, path string) *DB {
	t.Helper()
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func mustExec(t *testing.T, d *DB, q string, args ...any) {
	t.Helper()
	if _, err := d.ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func count(t *testing.T, d *DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// The tables and columns of "Schema v1" in docs/design.md.
var designSchema = map[string][]string{
	"users":          {"id", "name", "pw_hash", "role", "quota_bytes", "keep_days", "created", "pw_changed"},
	"sessions":       {"hash", "user", "csrf", "created", "seen"},
	"invites":        {"hash", "user", "expires", "used"},
	"pair_codes":     {"hash", "user", "expires", "used"},
	"pcs":            {"id", "user", "name", "syncthing_id", "token_hash", "app_version", "created", "seen", "removed"},
	"games":          {"user", "id", "key", "label", "trashed"},
	"snapshots":      {"id", "user", "game", "pc", "kind", "note", "saved_at", "committed_at", "tree", "files", "bytes", "client_ref", "pinned", "pin_reason", "copied", "expired", "manifest_bytes"},
	"heads":          {"user", "game", "pc", "snapshot", "checked"},
	"snapshot_blobs": {"snapshot", "sha256"},
	"blobs":          {"user", "sha256", "size", "created", "unreferenced_since", "corrupt"},
	"uploads":        {"id", "user", "pc", "sha256", "size", "offset", "protect", "created"},
	"audit":          {"at", "user", "pc", "addr", "event", "detail"},
	"meta":           {"key", "value"},
}

func TestSchemaOnEmptyFolder(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "data")
	if _, err := blobstore.Open(dir); err != nil {
		t.Fatal(err)
	}
	d := openDB(t, filepath.Join(dir, blobstore.DBFile))

	rows, err := d.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		tables = append(tables, n)
	}
	_ = rows.Close()
	var want []string
	for n := range designSchema {
		want = append(want, n)
	}
	sort.Strings(want)
	if !reflect.DeepEqual(tables, want) {
		t.Fatalf("tables %v, want %v", tables, want)
	}
	for table, cols := range designSchema {
		rows, err := d.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var n string
			_ = rows.Scan(&n)
			got = append(got, n)
		}
		_ = rows.Close()
		if !reflect.DeepEqual(got, cols) {
			t.Errorf("%s columns %v, want %v", table, got, cols)
		}
	}
	var v, mode string
	_ = d.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&v)
	_ = d.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	if v != "1" || mode != "wal" {
		t.Fatalf("schema_version %q, journal_mode %q", v, mode)
	}
	var sync int
	_ = d.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&sync)
	if sync != 2 {
		t.Fatalf("synchronous = %d, want 2 (FULL)", sync)
	}
	for _, name := range []string{blobstore.DBFile, blobstore.DBFile + "-wal"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, fi, err)
		}
	}
	_ = d.Close()
	openDB(t, filepath.Join(dir, blobstore.DBFile)) // opens again without recreating
}

func TestSchemaConstraints(t *testing.T) {
	t.Parallel()
	d := openDB(t, filepath.Join(t.TempDir(), "x.db"))
	mustExec(t, d, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u1', 'Florian', 'admin', 1, 1)`)
	for _, q := range []string{
		`INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u2', 'florian', 'user', 1, 1)`,
		`INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u3', 'x', 'root', 1, 1)`,
		`INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u4', 'y', 'user', 'lots', 1)`,
		`INSERT INTO snapshots (id, user, game, pc, kind, saved_at, committed_at, tree, files, bytes) VALUES ('s', 'u1', 'g', 'p', 'weekly', 1, 1, 't', 0, 0)`,
	} {
		if _, err := d.ExecContext(ctx, q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	ins := `INSERT INTO snapshots (id, user, game, pc, kind, saved_at, committed_at, tree, files, bytes, client_ref) VALUES (?, 'u1', 'g', 'p', 'auto', 1, 1, 't', 0, 0, ?)`
	mustExec(t, d, ins, "s1", "ref")
	if _, err := d.ExecContext(ctx, ins, "s2", "ref"); err == nil {
		t.Error("two snapshots of one PC with one clientRef")
	}
	mustExec(t, d, ins, "s3", nil) // copies carry no clientRef
	mustExec(t, d, ins, "s4", nil)
}

func TestNewerSchemaRefused(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.db")
	d := openDB(t, path)
	mustExec(t, d, `UPDATE meta SET value = '2' WHERE key = 'schema_version'`)
	_ = d.Close()
	if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("want a 'newer' error, got %v", err)
	}
}

func TestTxRollsBack(t *testing.T) {
	t.Parallel()
	d := openDB(t, filepath.Join(t.TempDir(), "x.db"))
	err := d.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta VALUES ('a', 'b')`); err != nil {
			return err
		}
		return os.ErrClosed
	})
	if !errors.Is(err, os.ErrClosed) || count(t, d, `SELECT count(*) FROM meta WHERE key = 'a'`) != 0 {
		t.Fatalf("err %v, row kept", err)
	}
}

func TestNightlyBackup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := openDB(t, filepath.Join(dir, "syncer-server.db"))
	mustExec(t, d, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u1', 'florian', 'admin', 1, 1)`)
	backups := filepath.Join(dir, "db-backups")
	start := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	var last string
	for day := range 10 {
		p, made, err := d.Backup(ctx, backups, start.AddDate(0, 0, day))
		if err != nil || !made {
			t.Fatalf("day %d: made %v, %v", day, made, err)
		}
		last = p
	}
	_ = os.WriteFile(filepath.Join(backups, "notes.txt"), nil, 0o600) // not ours, left alone

	entries, _ := os.ReadDir(backups)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{"notes.txt"}
	for day := 3; day < 10; day++ {
		want = append(want, "syncer-server-"+start.AddDate(0, 0, day).Format("20060102")+".db")
	}
	sort.Strings(want)
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("backups %v, want %v", names, want)
	}
	if fi, _ := os.Stat(last); fi.Mode().Perm() != 0o600 {
		t.Fatalf("copy mode %v", fi.Mode())
	}

	c := openDB(t, last)
	var ok string
	if err := c.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("integrity_check %q %v", ok, err)
	}
	if n := count(t, c, `SELECT count(*) FROM users`); n != 1 {
		t.Fatalf("copy has %d users", n)
	}
}

// A restart later the same day (say after the database was damaged) must not
// replace the day's copy.
func TestBackupKeepsTheDaysCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	live := filepath.Join(dir, "syncer-server.db")
	d := openDB(t, live)
	mustExec(t, d, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u1', 'florian', 'admin', 1, 1)`)
	backups := filepath.Join(dir, "db-backups")
	now := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	first, made, err := d.Backup(ctx, backups, now)
	if err != nil || !made {
		t.Fatalf("first copy: made %v, %v", made, err)
	}
	before, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	again := openDB(t, live)
	mustExec(t, again, `DELETE FROM users`)
	mustExec(t, again, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u2', 'sam', 'user', 1, 1)`)
	p, made, err := again.Backup(ctx, backups, now.Add(20*time.Hour))
	if err != nil || made || p != first {
		t.Fatalf("same-day copy %q, made %v, %v", p, made, err)
	}
	after, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("the day's copy changed")
	}
	entries, _ := os.ReadDir(backups)
	if len(entries) != 1 {
		t.Fatalf("%d files in the backup folder", len(entries))
	}
	if _, made, err := again.Backup(ctx, backups, now.AddDate(0, 0, 1)); err != nil || !made {
		t.Fatalf("next day: made %v, %v", made, err)
	}
}

// A database without users has nothing a copy could bring back; the first
// copy waits for the admin, so it is not one that knows no users.
func TestBackupWaitsForAUser(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := openDB(t, filepath.Join(dir, "syncer-server.db"))
	backups := filepath.Join(dir, "db-backups")
	now := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	if _, made, err := d.Backup(ctx, backups, now); !errors.Is(err, ErrNoUsers) || made {
		t.Fatalf("made %v, %v", made, err)
	}
	if entries, _ := os.ReadDir(backups); len(entries) != 0 {
		t.Fatalf("%d files in the backup folder", len(entries))
	}
	mustExec(t, d, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u1', 'florian', 'admin', 1, 1)`)
	p, made, err := d.Backup(ctx, backups, now.Add(time.Hour))
	if err != nil || !made {
		t.Fatalf("made %v, %v", made, err)
	}
	if n := count(t, openDB(t, p), `SELECT count(*) FROM users`); n != 1 {
		t.Fatalf("copy has %d users", n)
	}
}

func TestBackupWhileWriting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := openDB(t, filepath.Join(dir, "syncer-server.db"))
	mustExec(t, d, `INSERT INTO users (id, name, role, quota_bytes, created) VALUES ('u1', 'florian', 'admin', 1, 1)`)
	done := make(chan error)
	go func() {
		for i := range 50 {
			if _, err := d.ExecContext(ctx, `INSERT INTO audit (at, event) VALUES (?, 'x')`, i); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	p, _, err := d.Backup(ctx, filepath.Join(dir, "db-backups"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c := openDB(t, p)
	var ok string
	if err := c.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("integrity_check %q %v", ok, err)
	}
}
