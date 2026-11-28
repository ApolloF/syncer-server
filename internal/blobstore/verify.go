package blobstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Problem is one thing wrong with the files in the data folder.
type Problem struct {
	Path   string // relative to the data folder
	Detail string
}

func (p Problem) String() string { return p.Path + ": " + p.Detail }

// VerifyFiles re-hashes every blob and parses every manifest, one file at a
// time. A blob whose content does not match its name, a manifest that is not
// JSON, and any file that has no place in the layout are problems. Files in
// tmp/ are writes in progress and are not looked at.
func (s *Store) VerifyFiles(ctx context.Context) ([]Problem, error) {
	var probs []Problem
	add := func(rel, format string, a ...any) {
		probs = append(probs, Problem{Path: filepath.ToSlash(rel), Detail: fmt.Sprintf(format, a...)})
	}
	root := filepath.Join(s.dir, librariesDir)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(s.dir, p)
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if d.IsDir() {
			if !validDirPath(parts) {
				add(rel, "unexpected folder")
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			add(rel, "not a regular file")
			return nil
		}
		switch {
		case len(parts) == 5 && parts[2] == "blobs" && ValidHash(parts[4]) && parts[4][:2] == parts[3]:
			got, err := hashFile(p)
			if err != nil {
				return err
			}
			if got != parts[4] {
				add(rel, "content hashes to %s", got)
			}
		case len(parts) == 5 && parts[2] == "manifests" && strings.HasSuffix(parts[4], ".json") &&
			ValidSnapshotID(strings.TrimSuffix(parts[4], ".json")):
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if !json.Valid(b) {
				add(rel, "manifest is not valid JSON")
			}
		default:
			add(rel, "unexpected file")
		}
		return nil
	})
	return probs, err
}

// validDirPath accepts the folders of the layout:
// libraries/<user>/{blobs/<aa>,manifests/<gameKey>}.
func validDirPath(parts []string) bool {
	if len(parts) >= 2 && !idRe.MatchString(parts[1]) {
		return false
	}
	switch len(parts) {
	case 1, 2:
		return true
	case 3:
		return parts[2] == "blobs" || parts[2] == "manifests"
	case 4:
		if parts[2] == "blobs" {
			return prefixRe.MatchString(parts[3])
		}
		return gameKeyRe.MatchString(parts[3])
	}
	return false
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
