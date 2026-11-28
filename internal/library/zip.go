package library

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// ErrDamaged is a restore point that cannot be downloaded whole: a file's
// content is marked corrupt or gone. It stays so until a PC that still has
// the file uploads it again.
var ErrDamaged = errors.New("a file of this restore point is damaged")

// ZipPoint is a restore point checked for download as a zip.
type ZipPoint struct {
	Snapshot protocol.Snapshot
	Label    string
	user     string
	files    []protocol.File
	s        *Service
}

// OpenZip checks that every file of restore point id is in the library and
// that every path is one a client may write, before anything is sent.
func (s *Service) OpenZip(ctx context.Context, c Caller, id string) (*ZipPoint, error) {
	if !blobstore.ValidSnapshotID(id) {
		return nil, notFound("restore point")
	}
	snap, err := s.snapshot(ctx, s.db, c.User, id)
	if err != nil {
		return nil, err
	}
	var label string
	var expired int64
	err = s.db.QueryRowContext(ctx, `SELECT g.label, s.expired FROM snapshots s JOIN games g ON g.user = s.user AND g.id = s.game
		WHERE s.user = ? AND s.id = ?`, c.User, id).Scan(&label, &expired)
	if errors.Is(err, sql.ErrNoRows) || expired != 0 {
		return nil, notFound("restore point")
	}
	if err != nil {
		return nil, err
	}
	data, err := s.store.ReadManifest(c.User, blobstore.GameKey(snap.Game), id)
	if err != nil {
		return nil, fmt.Errorf("%w: manifest: %w", ErrDamaged, err)
	}
	m, err := protocol.UnmarshalManifest(data)
	if err != nil {
		return nil, fmt.Errorf("%w: manifest: %w", ErrDamaged, err)
	}
	for _, f := range m.Files {
		if err := protocol.ValidPath(f.Path); err != nil {
			return nil, fmt.Errorf("%w: path %q: %w", ErrDamaged, f.Path, err)
		}
		_, ok, err := present(ctx, s.db, c.User, f.Hash)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrDamaged, f.Path)
		}
	}
	return &ZipPoint{Snapshot: snap, Label: label, user: c.User, files: m.Files, s: s}, nil
}

// WriteTo streams the zip: one entry per file, named by its path, with its
// mtime. Each file is hashed while it is sent; on a mismatch the zip is
// left without its central directory, so no tool unpacks a wrong file.
func (z *ZipPoint) WriteTo(w io.Writer) (int64, error) {
	cw := &countWriter{w: w}
	zw := zip.NewWriter(cw)
	for _, f := range z.files {
		if err := z.entry(zw, f); err != nil {
			return cw.n, err // no Close: the archive stays unreadable
		}
	}
	err := zw.Close()
	return cw.n, err
}

func (z *ZipPoint) entry(zw *zip.Writer, f protocol.File) error {
	src, err := z.s.store.Open(z.user, f.Hash)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrDamaged, f.Path, err)
	}
	defer func() { _ = src.Close() }()
	hdr := &zip.FileHeader{Name: f.Path, Method: zip.Deflate, Modified: time.UnixMilli(f.MTime).UTC()}
	hdr.SetMode(0o644)
	dst, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), src)
	if err != nil {
		return err
	}
	if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.Hash {
		z.s.log.Error("zip: a blob does not match its hash", "user", z.user, "sha256", f.Hash)
		return fmt.Errorf("%w: %s", ErrDamaged, f.Path)
	}
	return nil
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
