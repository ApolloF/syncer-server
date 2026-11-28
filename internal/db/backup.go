package db

import (
	"context"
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
)

// Backup writes a consistent copy of the index to
// dir/syncer-server-<yyyymmdd>.db (the UTC date of now) with VACUUM INTO,
// fsyncs it, and keeps only the newest BackupsKept copies. A second copy on
// the same day replaces the first. It returns the copy's path.
func (d *DB) Backup(ctx context.Context, dir string, now time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	final := filepath.Join(dir, backupPrefix+now.UTC().Format("20060102")+backupSuffix)
	tmp := final + ".tmp"
	// VACUUM INTO refuses an existing file; a leftover from a crash goes first.
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if _, err := d.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := syncFile(tmp); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := syncDir(dir); err != nil {
		return "", err
	}
	return final, pruneBackups(dir)
}

func pruneBackups(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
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
