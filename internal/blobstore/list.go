package blobstore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ManifestFile is one manifest file of a library.
type ManifestFile struct {
	GameKey    string
	SnapshotID string
	ModTime    time.Time
}

// ManifestFiles calls fn for every manifest file of user's library, with
// its modification time. Files and folders that have no place in the
// layout are skipped (verify reports them).
func (s *Store) ManifestFiles(user string, fn func(ManifestFile) error) error {
	if !idRe.MatchString(user) {
		return ErrInvalid
	}
	root := filepath.Join(s.dir, librariesDir, user, "manifests")
	games, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, g := range games {
		if !g.IsDir() || !gameKeyRe.MatchString(g.Name()) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, g.Name()))
		if err != nil {
			return err
		}
		for _, f := range files {
			id, ok := strings.CutSuffix(f.Name(), ".json")
			if !ok || !ValidSnapshotID(id) || !f.Type().IsRegular() {
				continue
			}
			info, err := f.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if err := fn(ManifestFile{GameKey: g.Name(), SnapshotID: id, ModTime: info.ModTime()}); err != nil {
				return err
			}
		}
	}
	return nil
}
