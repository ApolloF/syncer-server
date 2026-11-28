package db

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// BackupsKept is how many nightly copies stay in the backup folder.
const BackupsKept = 7

const (
	backupPrefix = "syncer-server-"
	backupSuffix = ".db"
	tmpSuffix    = ".tmp"
)

// ErrNoUsers is returned by Backup while the index has no users: a copy of
// it could bring no restore point back, so none is made yet.
var ErrNoUsers = errors.New("db: no users yet, no copy made")

// Backup writes a consistent copy of the index to
// dir/syncer-server-<yyyymmdd>.db (the UTC date of now) and keeps only the
// newest BackupsKept copies. It returns the copy's path and whether this call
// made it.
//
// A copy that is there already is never replaced: the first copy of a day
// stays, so a restart after damage on the same day cannot overwrite the good
// copy with a damaged one. The copy is written with VACUUM INTO to a hidden
// temp file, fsynced and then linked into place, which fails rather than
// replaces, so a crash leaves no partial copy under a copy's name.
func (d *DB) Backup(ctx context.Context, dir string, now time.Time) (string, bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, err
	}
	name := backupPrefix + now.UTC().Format("20060102") + backupSuffix
	final := filepath.Join(dir, name)
	if _, err := os.Lstat(final); err == nil {
		return final, false, pruneBackups(dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	var users bool
	if err := d.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users)`).Scan(&users); err != nil {
		return "", false, err
	}
	if !users {
		return "", false, ErrNoUsers
	}
	tmp := filepath.Join(dir, "."+name+tmpSuffix)
	// VACUUM INTO refuses an existing file; a leftover from a crash goes first.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	made, err := d.writeBackup(ctx, tmp, final)
	if rerr := os.Remove(tmp); err == nil && rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		err = rerr
	}
	if err != nil {
		return "", false, err
	}
	if err := syncDir(dir); err != nil {
		return "", false, err
	}
	return final, made, pruneBackups(dir)
}

// writeBackup copies the index to tmp and puts it at final unless final
// exists by then. The caller removes tmp.
func (d *DB) writeBackup(ctx context.Context, tmp, final string) (bool, error) {
	if _, err := d.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return false, err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return false, err
	}
	if err := syncFile(tmp); err != nil {
		return false, err
	}
	if d.beforeBackupLink != nil {
		d.beforeBackupLink()
	}
	err := os.Link(tmp, final)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrExist):
		return false, nil
	}
	// A file system without hard links: only the maintainer makes copies and
	// final was not there above, so a rename does not replace one.
	switch _, serr := os.Lstat(final); {
	case serr == nil:
		return false, nil
	case !errors.Is(serr, fs.ErrNotExist):
		return false, err
	}
	return true, os.Rename(tmp, final)
}

func pruneBackups(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		// Temp files of copies cut short (and of versions that kept them
		// next to the copies without the dot); Backup removed its own.
		if e.Type().IsRegular() && strings.HasPrefix(strings.TrimPrefix(n, "."), backupPrefix) && strings.HasSuffix(n, backupSuffix+tmpSuffix) {
			if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		if e.Type().IsRegular() && strings.HasPrefix(n, backupPrefix) && strings.HasSuffix(n, backupSuffix) {
			if _, err := time.Parse("20060102", strings.TrimSuffix(strings.TrimPrefix(n, backupPrefix), backupSuffix)); err == nil {
				names = append(names, n)
			}
		}
	}
	if len(names) <= BackupsKept {
		return nil
	}
	sort.Strings(names) // yyyymmdd sorts by date
	for _, n := range names[:len(names)-BackupsKept] {
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			return err
		}
	}
	return syncDir(dir)
}

func syncFile(p string) error {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
