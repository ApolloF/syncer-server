// Package blobstore owns the data folder's file layout: the VERSION file,
// the per-library blobs and manifests, and the tmp folder for writes in
// progress. Every file is written once: temp file, fsync, rename (or link),
// fsync the folder. Nothing edits a blob or a manifest afterwards; healing a
// corrupt blob rewrites the same bytes.
package blobstore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LayoutVersion is the data folder layout this server reads and writes.
const LayoutVersion = 1

// Names in the data folder that other packages write.
const (
	DBFile          = "syncer-server.db" // the index
	DBBackupsDir    = "db-backups"       // nightly copies of the index
	SecurityLogFile = "security.log"     // replayed onto the index at every start
)

const (
	versionFile  = "VERSION"
	librariesDir = "libraries"
	tmpDir       = "tmp"
	putPrefix    = "put-"
)

var (
	// ErrHashMismatch means the bytes did not hash to the name they were sent under.
	ErrHashMismatch = errors.New("blobstore: content does not match its hash")
	// ErrSizeMismatch means the bytes were not as long as announced.
	ErrSizeMismatch = errors.New("blobstore: content is not the announced size")
	// ErrExists means a manifest with that id is already stored.
	ErrExists = errors.New("blobstore: already stored")
	// ErrInvalid means an id or hash is malformed; it never reaches the disk.
	ErrInvalid = errors.New("blobstore: invalid name")
)

// Store is an opened data folder.
type Store struct {
	dir string
	// hook, when set (tests only), is called at the named points of a write.
	hook func(point string)
}

// Hook points, in the order a write passes them.
const (
	HookTempWritten = "temp-written" // temp file complete and fsynced, not yet renamed
	HookRenamed     = "renamed"      // final name in place, folder not yet fsynced
)

// Open checks the data folder's layout version and prepares its folders.
// An empty folder gets VERSION "1"; a folder with data but no VERSION, or a
// VERSION newer than this server, is refused before anything is written.
// Temp files of writes that never finished are removed, so Open is for the
// one process that serves the folder (or an offline command run while the
// server is stopped).
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := checkVersion(dir); err != nil {
		return nil, err
	}
	s := &Store{dir: dir}
	for _, d := range []string{librariesDir, tmpDir} {
		if err := s.ensureDir(d); err != nil {
			return nil, err
		}
	}
	if err := s.removeStaleTemps(); err != nil {
		return nil, err
	}
	return s, nil
}

// Dir is the data folder.
func (s *Store) Dir() string { return s.dir }

// TmpDir is where uploads in progress live; it is on the same filesystem as
// the libraries, so a finished upload can be renamed into place.
func (s *Store) TmpDir() string { return filepath.Join(s.dir, tmpDir) }

func checkVersion(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, versionFile))
	if errors.Is(err, fs.ErrNotExist) {
		for _, name := range []string{DBFile, librariesDir} {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				return fmt.Errorf("data folder %s has %s but no VERSION file: is this the right folder?", dir, name)
			}
		}
		return writeFileSynced(dir, versionFile, []byte(strconv.Itoa(LayoutVersion)+"\n"))
	}
	if err != nil {
		return err
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || v < 1 {
		return fmt.Errorf("data folder %s: VERSION %q is not a layout version", dir, strings.TrimSpace(string(b)))
	}
	if v > LayoutVersion {
		return fmt.Errorf("data folder %s has layout VERSION %d, newer than this server understands (%d): run a newer syncer-server", dir, v, LayoutVersion)
	}
	return nil
}

// writeFileSynced creates dir/name with data through a temp file; it is only
// used for VERSION, before tmp/ exists.
func writeFileSynced(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDir(dir)
}

func (s *Store) removeStaleTemps() error {
	entries, err := os.ReadDir(s.TmpDir())
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), putPrefix) {
			if err := os.Remove(filepath.Join(s.TmpDir(), e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureDir creates each missing segment of rel under the data folder and
// fsyncs the parent of every folder it creates, so a new folder survives a
// crash together with the file renamed into it.
func (s *Store) ensureDir(rel string) error {
	cur := s.dir
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		next := filepath.Join(cur, seg)
		err := os.Mkdir(next, 0o700)
		switch {
		case err == nil:
			if err := syncDir(cur); err != nil {
				return err
			}
		case errors.Is(err, fs.ErrExist):
		default:
			return err
		}
		cur = next
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

func (s *Store) at(point string) {
	if s.hook != nil {
		s.hook(point)
	}
}

var (
	hashRe       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	idRe         = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	gameKeyRe    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	prefixRe     = regexp.MustCompile(`^[0-9a-f]{2}$`)
	snapshotIDRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$`)
)

// ValidHash reports whether h is a lowercase hex SHA-256.
func ValidHash(h string) bool { return hashRe.MatchString(h) }

// ValidSnapshotID reports whether id has the form yyyymmddThhmmssZ-<8 hex>.
func ValidSnapshotID(id string) bool { return snapshotIDRe.MatchString(id) }

// GameKey is the folder name of a game's manifests: the first 32 hex
// characters of the SHA-256 of its id, so a client's game id never becomes a
// path on disk.
func GameKey(gameID string) string {
	sum := sha256.Sum256([]byte(gameID))
	return hex.EncodeToString(sum[:16])
}

// NewSnapshotID makes a snapshot id for a commit at t.
func NewSnapshotID(t time.Time) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return t.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:])
}

func (s *Store) blobRel(user, hash string) (string, error) {
	if !idRe.MatchString(user) || !ValidHash(hash) {
		return "", ErrInvalid
	}
	return filepath.Join(librariesDir, user, "blobs", hash[:2], hash), nil
}

func (s *Store) manifestRel(user, gameKey, snapshotID string) (string, error) {
	if !idRe.MatchString(user) || !gameKeyRe.MatchString(gameKey) || !ValidSnapshotID(snapshotID) {
		return "", ErrInvalid
	}
	return filepath.Join(librariesDir, user, "manifests", gameKey, snapshotID+".json"), nil
}

// Put stores r as the blob hash of user's library. size is the announced
// length, or -1 when unknown. The content becomes visible only after it
// hashed to hash; on any error nothing is visible and no temp file is left.
// Putting a blob that exists rewrites the same bytes, which heals a copy the
// scrub found corrupt.
func (s *Store) Put(user, hash string, size int64, r io.Reader) (int64, error) {
	rel, err := s.blobRel(user, hash)
	if err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(s.TmpDir(), putPrefix+"*")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	n, err := writeHashed(f, r, hash, size)
	if err != nil {
		_ = os.Remove(tmp)
		return n, err
	}
	return n, s.place(tmp, rel, false)
}

// Import moves a finished upload at path (inside TmpDir) into user's
// library as the blob hash, after re-hashing it as a whole. On a mismatch the
// file is removed and nothing becomes visible.
func (s *Store) Import(user, hash, path string) (int64, error) {
	rel, err := s.blobRel(user, hash)
	if err != nil {
		return 0, err
	}
	if filepath.Dir(filepath.Clean(path)) != filepath.Clean(s.TmpDir()) {
		return 0, fmt.Errorf("blobstore: %s is not in the tmp folder", path)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err == nil && hex.EncodeToString(h.Sum(nil)) != hash {
		err = ErrHashMismatch
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return n, err
	}
	return n, s.place(path, rel, false)
}

// writeHashed copies r into f, checks length and hash, fsyncs and closes f.
func writeHashed(f *os.File, r io.Reader, hash string, size int64) (int64, error) {
	h := sha256.New()
	src := r
	if size >= 0 {
		src = io.LimitReader(r, size+1)
	}
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if err == nil && size >= 0 && n != size {
		err = ErrSizeMismatch
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != hash {
		err = ErrHashMismatch
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// place moves a complete, fsynced temp file to rel and fsyncs the folder.
// With exclusive set it links instead of renaming, so an existing file is
// never replaced.
func (s *Store) place(tmp, rel string, exclusive bool) error {
	defer func() { _ = os.Remove(tmp) }() // a no-op once renamed
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	s.at(HookTempWritten)
	if err := s.ensureDir(filepath.Dir(rel)); err != nil {
		return err
	}
	dst := filepath.Join(s.dir, rel)
	if exclusive {
		if err := os.Link(tmp, dst); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return ErrExists
			}
			return err
		}
	} else if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	s.at(HookRenamed)
	return syncDir(filepath.Dir(dst))
}

// Open opens a blob for reading (and seeking, for Range requests).
func (s *Store) Open(user, hash string) (*os.File, error) {
	rel, err := s.blobRel(user, hash)
	if err != nil {
		return nil, err
	}
	return os.Open(filepath.Join(s.dir, rel))
}

// HasBlob reports whether the blob's file exists.
func (s *Store) HasBlob(user, hash string) (bool, error) {
	rel, err := s.blobRel(user, hash)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(filepath.Join(s.dir, rel))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// RemoveBlob deletes a blob for good. Only cleanup calls it, after its last
// reference has been gone for a day.
func (s *Store) RemoveBlob(user, hash string) error {
	rel, err := s.blobRel(user, hash)
	if err != nil {
		return err
	}
	return s.remove(rel)
}

// WriteManifest stores a snapshot's manifest. It is written once: a second
// write of the same id answers ErrExists and leaves the first untouched.
// A commit writes the manifest before it commits the snapshot's row.
func (s *Store) WriteManifest(user, gameKey, snapshotID string, data []byte) error {
	rel, err := s.manifestRel(user, gameKey, snapshotID)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.TmpDir(), putPrefix+"*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return s.place(tmp, rel, true)
}

// ReadManifest returns a stored manifest.
func (s *Store) ReadManifest(user, gameKey, snapshotID string) ([]byte, error) {
	rel, err := s.manifestRel(user, gameKey, snapshotID)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(s.dir, rel))
}

// RemoveManifest deletes a manifest for good, after its row is gone.
func (s *Store) RemoveManifest(user, gameKey, snapshotID string) error {
	rel, err := s.manifestRel(user, gameKey, snapshotID)
	if err != nil {
		return err
	}
	return s.remove(rel)
}

func (s *Store) remove(rel string) error {
	p := filepath.Join(s.dir, rel)
	if err := os.Remove(p); err != nil {
		return err
	}
	return syncDir(filepath.Dir(p))
}

// Manifests calls fn for every stored manifest with its user, game key and
// snapshot id, in name order. Names that have no place in the layout are
// skipped; VerifyFiles reports them.
func (s *Store) Manifests(fn func(user, gameKey, snapshotID string) error) error {
	users, err := os.ReadDir(filepath.Join(s.dir, librariesDir))
	if err != nil {
		return err
	}
	for _, u := range users {
		if !u.IsDir() || !idRe.MatchString(u.Name()) {
			continue
		}
		mdir := filepath.Join(s.dir, librariesDir, u.Name(), "manifests")
		games, err := os.ReadDir(mdir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, g := range games {
			if !g.IsDir() || !gameKeyRe.MatchString(g.Name()) {
				continue
			}
			files, err := os.ReadDir(filepath.Join(mdir, g.Name()))
			if err != nil {
				return err
			}
			for _, f := range files {
				id, ok := strings.CutSuffix(f.Name(), ".json")
				if !ok || !f.Type().IsRegular() || !ValidSnapshotID(id) {
					continue
				}
				if err := fn(u.Name(), g.Name(), id); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
