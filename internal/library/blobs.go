package library

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/protocol"
)

// uploadPrefix names a resumable upload's file in the tmp folder. It is not
// blobstore's put- prefix, so a restart keeps pending uploads.
const uploadPrefix = "upload-"

var uploadIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// present reports whether user's library has the blob in a usable state:
// a row that is not marked corrupt.
func present(ctx context.Context, q querier, user, hash string) (size int64, ok bool, err error) {
	var corrupt int
	err = q.QueryRowContext(ctx, `SELECT size, corrupt FROM blobs WHERE user = ? AND sha256 = ?`, user, hash).Scan(&size, &corrupt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return size, corrupt == 0, nil
}

// storedSize is the size the index records for a blob of user's library,
// whether it is marked corrupt or not; ok is false when it has no row.
func storedSize(ctx context.Context, q querier, user, hash string) (size int64, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT size FROM blobs WHERE user = ? AND sha256 = ?`, user, hash).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return size, err == nil, err
}

// Missing returns the hashes of hashes that the library lacks, each once,
// in the order given. A blob marked corrupt, or whose file is gone, counts
// as missing, so a PC that still has the file sends it again.
func (s *Service) Missing(ctx context.Context, c Caller, hashes []string) ([]string, error) {
	if len(hashes) > protocol.MaxCheckHashes {
		return nil, invalid("at most %d hashes per check", protocol.MaxCheckHashes)
	}
	for _, h := range hashes {
		if !protocol.ValidHash(h) {
			return nil, invalid("%q is not a SHA-256 in lowercase hex", h)
		}
	}
	missing := []string{}
	seen := map[string]bool{}
	for _, h := range hashes {
		if seen[h] {
			continue
		}
		seen[h] = true
		_, ok, err := present(ctx, s.db, c.User, h)
		if err != nil {
			return nil, err
		}
		if ok {
			ok, err = s.store.HasBlob(c.User, h)
			if err != nil {
				return nil, err
			}
		}
		if !ok {
			missing = append(missing, h)
		}
	}
	return missing, nil
}

// PutBlob stores one file of size bytes (at most protocol.PartBytes; -1 when
// the request did not say) read from r. The quota is checked against size
// before anything is read; the content becomes visible only after it hashed
// to hash. Sending a blob the library has rewrites the same bytes, which
// heals one the scrub marked corrupt or whose file is gone. Such a blob
// costs no quota: its row counts already, so a nearly full library can
// heal it too.
func (s *Service) PutBlob(ctx context.Context, c Caller, hash string, size int64, protect bool, r io.Reader) error {
	if !protocol.ValidHash(hash) {
		return invalid("%q is not a SHA-256 in lowercase hex", hash)
	}
	if size < 0 {
		return invalid("the upload needs a Content-Length")
	}
	if size > protocol.PartBytes {
		return protocol.NewError(protocol.CodeTooLarge, fmt.Sprintf("a file over %d bytes goes through POST /uploads", protocol.PartBytes))
	}
	counted, known, err := storedSize(ctx, s.db, c.User, hash)
	if err != nil {
		return err
	}
	extra := size
	if known && counted == size {
		extra = 0
	}
	release, err := s.reserve(ctx, c.User, extra, protect)
	if err != nil {
		return err
	}
	defer release()
	unlock := s.LockBlob(c.User, hash)
	defer unlock()
	if _, err := s.store.Put(c.User, hash, size, r); err != nil {
		return putError(err)
	}
	return s.addBlob(ctx, s.db, c.User, hash, size)
}

func putError(err error) error {
	switch {
	case errors.Is(err, blobstore.ErrHashMismatch):
		return protocol.NewError(protocol.CodeHashMismatch, "the content does not match its hash: the file changed while it was sent")
	case errors.Is(err, blobstore.ErrSizeMismatch):
		return invalid("the content is not as long as announced")
	}
	return err
}

// addBlob records a stored blob; a corrupt mark goes, since the bytes were
// just written and checked, and so does a mark that the blob is unused, so
// cleanup gives it a day again before it may go.
func (s *Service) addBlob(ctx context.Context, q querier, user, hash string, size int64) error {
	_, err := q.ExecContext(ctx, `INSERT INTO blobs (user, sha256, size, created) VALUES (?, ?, ?, ?)
		ON CONFLICT (user, sha256) DO UPDATE SET corrupt = 0, unreferenced_since = 0`, user, hash, size, s.now().Unix())
	return err
}

// LockBlob holds off every store and delete of one blob of user's library
// until unlock: cleanup holds it from the check that a blob is unused until
// its file is gone, so an upload of the same content in between cannot
// leave a row without a file.
func (s *Service) LockBlob(user, hash string) (unlock func()) {
	return s.blobs.lock(user + "/" + hash)
}

// LockLibrary holds off commits, copies and trash requests of user's
// library until unlock. Retention holds it while it changes the library's
// restore points.
func (s *Service) LockLibrary(user string) (unlock func()) {
	return s.users.lock(user)
}

// OpenBlob opens a blob of the library for reading.
func (s *Service) OpenBlob(ctx context.Context, c Caller, hash string) (*os.File, error) {
	if !protocol.ValidHash(hash) {
		return nil, notFound("blob")
	}
	_, ok, err := present(ctx, s.db, c.User, hash)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound("blob")
	}
	f, err := s.store.Open(c.User, hash)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, notFound("blob")
	}
	return f, err
}

func (s *Service) uploadPath(id string) string {
	return filepath.Join(s.store.TmpDir(), uploadPrefix+id)
}

func newUploadID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	return hex.EncodeToString(b[:])
}

// StartUpload begins a resumable upload of a file of size bytes, or returns
// the one this PC has pending for the same hash (created false). The full
// size is held against the quota from here on.
func (s *Service) StartUpload(ctx context.Context, c Caller, hash string, size int64, protect bool) (u protocol.Upload, created bool, err error) {
	if !protocol.ValidHash(hash) {
		return u, false, invalid("%q is not a SHA-256 in lowercase hex", hash)
	}
	if size <= 0 {
		return u, false, invalid("the size must be more than 0")
	}
	if size > protocol.MaxFileBytes {
		return u, false, protocol.NewError(protocol.CodeTooLarge, fmt.Sprintf("a file may be at most %d bytes", int64(protocol.MaxFileBytes)))
	}
	if err := s.ExpireUploads(ctx, c.User); err != nil {
		return u, false, err
	}
	var id string
	var pendingSize, offset int64
	err = s.db.QueryRowContext(ctx, `SELECT id, size, offset FROM uploads WHERE user = ? AND pc = ? AND sha256 = ?`,
		c.User, c.PC, hash).Scan(&id, &pendingSize, &offset)
	switch {
	case err == nil:
		if pendingSize != size {
			return u, false, invalid("an upload of this hash with %d bytes is pending", pendingSize)
		}
		return protocol.Upload{ID: id, SHA256: hash, Size: size, Offset: offset}, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return u, false, err
	}
	release, err := s.reserve(ctx, c.User, size, protect)
	if err != nil {
		return u, false, err
	}
	defer release()
	id = newUploadID()
	f, err := os.OpenFile(s.uploadPath(id), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return u, false, err
	}
	if err := f.Close(); err != nil {
		return u, false, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO uploads (id, user, pc, sha256, size, protect, created) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, c.User, c.PC, hash, size, boolInt(protect), s.now().Unix())
	if err != nil {
		_ = os.Remove(s.uploadPath(id))
		return u, false, err
	}
	return protocol.Upload{ID: id, SHA256: hash, Size: size}, true, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

type pending struct {
	hash         string
	size, offset int64
	created      int64
}

// pendingUpload finds this PC's upload id; one of another PC or library,
// an expired one or a malformed id is not_found.
func (s *Service) pendingUpload(ctx context.Context, c Caller, id string) (pending, error) {
	var p pending
	if !uploadIDRe.MatchString(id) {
		return p, notFound("upload")
	}
	err := s.db.QueryRowContext(ctx, `SELECT sha256, size, offset, created FROM uploads WHERE id = ? AND user = ? AND pc = ?`,
		id, c.User, c.PC).Scan(&p.hash, &p.size, &p.offset, &p.created)
	if errors.Is(err, sql.ErrNoRows) {
		return p, notFound("upload")
	}
	if err != nil {
		return p, err
	}
	if s.now().Sub(unix(p.created)) >= UploadTTL {
		if err := s.dropUpload(ctx, id); err != nil {
			return p, err
		}
		return p, notFound("upload")
	}
	return p, nil
}

// Upload returns the state of a pending upload; Offset is where the next
// part starts.
func (s *Service) Upload(ctx context.Context, c Caller, id string) (protocol.Upload, error) {
	p, err := s.pendingUpload(ctx, c, id)
	if err != nil {
		return protocol.Upload{}, err
	}
	return protocol.Upload{ID: id, SHA256: p.hash, Size: p.size, Offset: p.offset}, nil
}

// AppendUpload writes one part of length bytes from r at offset, which
// must be the upload's offset. The offset moves only once the whole part is
// on disk, so a part cut short is sent again from the same offset. The last
// part re-hashes the whole file and turns it into a blob; a mismatch drops
// the upload.
func (s *Service) AppendUpload(ctx context.Context, c Caller, id string, offset, length int64, r io.Reader) (protocol.Upload, error) {
	var u protocol.Upload
	if !uploadIDRe.MatchString(id) {
		return u, notFound("upload")
	}
	unlock := s.uploads.lock(id)
	defer unlock()
	p, err := s.pendingUpload(ctx, c, id)
	if err != nil {
		return u, err
	}
	u = protocol.Upload{ID: id, SHA256: p.hash, Size: p.size, Offset: p.offset}
	if offset != p.offset {
		return u, protocol.NewError(protocol.CodeOffsetMismatch, fmt.Sprintf("the upload is at offset %d", p.offset))
	}
	if length < 0 {
		return u, invalid("a part needs a Content-Length")
	}
	if length > protocol.PartBytes {
		return u, protocol.NewError(protocol.CodeTooLarge, fmt.Sprintf("a part may be at most %d bytes", protocol.PartBytes))
	}
	if length == 0 || offset+length > p.size {
		return u, invalid("a part must hold 1 to %d bytes", p.size-offset)
	}
	if err := s.checkDisk(length); err != nil {
		return u, err
	}
	if err := s.writePart(id, offset, length, r); err != nil {
		return u, err
	}
	end := offset + length
	if end < p.size {
		res, err := s.db.ExecContext(ctx, `UPDATE uploads SET offset = ? WHERE id = ? AND offset = ?`, end, id, offset)
		if err != nil {
			return u, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return u, fmt.Errorf("upload %s moved meanwhile (%d rows): %w", id, n, err)
		}
		u.Offset = end
		return u, nil
	}
	unlockBlob := s.LockBlob(c.User, p.hash)
	defer unlockBlob()
	if _, err := s.store.Import(c.User, p.hash, s.uploadPath(id)); err != nil {
		// Import removed the file: the upload cannot go on.
		if derr := s.dropUpload(ctx, id); derr != nil {
			return u, derr
		}
		return u, putError(err)
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := s.addBlob(ctx, tx, c.User, p.hash, p.size); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, id)
		return err
	})
	if err != nil {
		return u, err
	}
	u.Offset = p.size
	return u, nil
}

// writePart puts length bytes of r at offset of the upload's file, cutting
// off whatever an earlier, interrupted part left after offset.
func (s *Service) writePart(id string, offset, length int64, r io.Reader) error {
	f, err := os.OpenFile(s.uploadPath(id), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(offset)
	if err == nil {
		_, err = f.Seek(offset, io.SeekStart)
	}
	if err == nil {
		src := &bodyReader{r: r}
		var n int64
		n, err = io.CopyN(f, src, length)
		if src.err != nil || (err == nil && n < length) {
			// The client's fault: the part arrived incomplete.
			err = invalid("the part was cut short after %d of %d bytes: send it again from the upload's offset", n, length)
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// bodyReader remembers a read error, which is the client's, apart from a
// write error, which is the server's.
type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	if errors.Is(err, io.EOF) && n == 0 {
		b.err = io.ErrUnexpectedEOF
	}
	return n, err
}

// dropUpload removes an upload's row, then its file.
func (s *Service) dropUpload(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, id); err != nil {
		return err
	}
	if err := os.Remove(s.uploadPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ExpireUploads drops the uploads of user (every user when empty) that are
// older than UploadTTL, which frees their quota.
func (s *Service) ExpireUploads(ctx context.Context, user string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM uploads WHERE (? = '' OR user = ?) AND created <= ?`,
		user, user, s.now().Add(-UploadTTL).Unix())
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		unlock := s.uploads.lock(id)
		err := s.dropUpload(ctx, id)
		unlock()
		if err != nil {
			return err
		}
	}
	return nil
}
