package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ApolloF/syncer-server/protocol"
)

// ErrFileChanged is returned by Upload when the content the opener gives is
// not as long as size, or longer: the file changed after it was hashed.
// Trying again cannot help; the caller scans the game again at its next run.
var ErrFileChanged = errors.New("the file changed while it was uploaded")

// maxResyncs is how often in a row an upload asks the server for its offset
// before it gives up.
const maxResyncs = 5

// Upload sends one file's content under its SHA-256. A file of at most one
// part goes in one PUT; a larger one in parts through a resumable upload,
// which continues from the offset the server holds, also after an earlier
// call or process failed halfway. open is called for every try and must
// return the file's content from its start; a returned io.Seeker is used to
// skip to the offset. The server checks the hash, so content that is not the
// hash's (the file changed) fails with a *protocol.Error of code
// hash_mismatch. protect marks an upload made to protect saves before a
// restore, which may use the quota's protect reserve.
func (c *Client) Upload(ctx context.Context, hash string, size int64, open func() (io.ReadCloser, error), protect bool) error {
	if !protocol.ValidHash(hash) {
		return fmt.Errorf("client: %q is not a SHA-256 in lowercase hex", hash)
	}
	if size < 0 || size > protocol.MaxFileBytes {
		return fmt.Errorf("client: a file of %d bytes is outside 0 to %d", size, int64(protocol.MaxFileBytes))
	}
	var purpose map[string]string
	if protect {
		purpose = map[string]string{protocol.HeaderPurpose: protocol.PurposeProtect}
	}
	if size <= c.partBytes {
		return c.exchange(ctx, request{method: http.MethodPut, path: "/blobs/" + hash, header: purpose, length: size,
			body: contentBody(open, 0, size)}, nil)
	}
	return c.uploadParts(ctx, hash, size, open, purpose)
}

func (c *Client) uploadParts(ctx context.Context, hash string, size int64, open func() (io.ReadCloser, error), purpose map[string]string) error {
	up, err := c.startUpload(ctx, hash, size, purpose)
	if err != nil {
		return err
	}
	restarted := false
	for resyncs := 0; up.Offset < size; {
		n := min(c.partBytes, size-up.Offset)
		next, err := c.sendPart(ctx, up, n, size, open)
		var pe *protocol.Error
		switch {
		case err == nil:
			if next.Offset <= up.Offset {
				return fmt.Errorf("client: the server did not take the part at offset %d", up.Offset)
			}
			up.Offset, resyncs = next.Offset, 0
		case errors.As(err, &pe) && pe.Code == protocol.CodeOffsetMismatch && resyncs < maxResyncs:
			// An earlier try of this part reached the server although its
			// answer got lost, or another process uploads the same file.
			resyncs++
			if up, err = c.uploadStatus(ctx, up); err == nil {
				break
			}
			if done, derr := c.settled(ctx, hash, err); derr != nil || done {
				return derr
			}
			if up, err = c.restart(ctx, hash, size, purpose, &restarted, err); err != nil {
				return err
			}
		case errors.As(err, &pe) && pe.Code == protocol.CodeNotFound:
			if done, derr := c.settled(ctx, hash, err); derr != nil || done {
				return derr
			}
			if up, err = c.restart(ctx, hash, size, purpose, &restarted, err); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}

// settled is asked when the server does not know the upload any more. That
// is also what the last part's retry meets when the first try went through
// and only its answer was lost: the blob is there and the upload is done.
func (c *Client) settled(ctx context.Context, hash string, cause error) (done bool, err error) {
	var pe *protocol.Error
	if !errors.As(cause, &pe) || pe.Code != protocol.CodeNotFound {
		return false, cause
	}
	missing, err := c.Missing(ctx, []string{hash})
	if err != nil {
		return false, err
	}
	return len(missing) == 0, nil
}

// restart begins the upload again, once: the server dropped it (it expired,
// or its hash check failed after a part went missing).
func (c *Client) restart(ctx context.Context, hash string, size int64, purpose map[string]string, restarted *bool, cause error) (protocol.Upload, error) {
	if *restarted {
		return protocol.Upload{}, cause
	}
	*restarted = true
	return c.startUpload(ctx, hash, size, purpose)
}

func (c *Client) startUpload(ctx context.Context, hash string, size int64, purpose map[string]string) (protocol.Upload, error) {
	var up protocol.Upload
	err := c.callWith(ctx, request{method: http.MethodPost, path: "/uploads", header: purpose}, protocol.NewUpload{SHA256: hash, Size: size}, &up)
	if err == nil && (up.ID == "" || up.Offset < 0 || up.Offset >= size) {
		err = fmt.Errorf("client: the server's upload %q at offset %d is not usable", up.ID, up.Offset)
	}
	return up, err
}

// uploadStatus is HEAD /uploads/{id}.
func (c *Client) uploadStatus(ctx context.Context, up protocol.Upload) (protocol.Upload, error) {
	err := c.retry(ctx, false, func() error {
		resp, err := c.send(ctx, request{method: http.MethodHead, path: "/uploads/" + url.PathEscape(up.ID)})
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		off, err := strconv.ParseInt(resp.Header.Get(protocol.HeaderUploadOffset), 10, 64)
		if err != nil || off < 0 || off >= up.Size {
			return fmt.Errorf("client: the server's upload offset %q is not usable", resp.Header.Get(protocol.HeaderUploadOffset))
		}
		up.Offset = off
		return nil
	})
	return up, err
}

// sendPart sends the n bytes of the file at up.Offset.
func (c *Client) sendPart(ctx context.Context, up protocol.Upload, n, size int64, open func() (io.ReadCloser, error)) (protocol.Upload, error) {
	var next protocol.Upload
	err := c.exchange(ctx, request{
		method: http.MethodPatch,
		path:   "/uploads/" + url.PathEscape(up.ID),
		header: map[string]string{protocol.HeaderUploadOffset: strconv.FormatInt(up.Offset, 10), "Content-Type": "application/octet-stream"},
		length: n,
		body:   contentBody(open, up.Offset, n),
	}, &next)
	return next, err
}

// contentBody returns the request body of n bytes of the file from offset.
// A file that ends early is ErrFileChanged; one that changed without
// changing its length fails the server's hash check.
func contentBody(open func() (io.ReadCloser, error), offset, n int64) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		rc, err := open()
		if err != nil {
			return nil, err
		}
		if err := skip(rc, offset); err != nil {
			_ = rc.Close()
			return nil, fmt.Errorf("%w: %w", ErrFileChanged, err)
		}
		return &exactBody{rc: rc, left: n}, nil
	}
}

func skip(rc io.Reader, n int64) error {
	if n == 0 {
		return nil
	}
	if s, ok := rc.(io.Seeker); ok {
		_, err := s.Seek(n, io.SeekStart)
		return err
	}
	_, err := io.CopyN(io.Discard, rc, n)
	return err
}

// exactBody reads exactly left bytes of rc and reports ErrFileChanged for a
// file that is shorter.
type exactBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *exactBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	switch {
	case b.left == 0:
		return n, io.EOF
	case errors.Is(err, io.EOF):
		return n, ErrFileChanged
	}
	return n, err
}

func (b *exactBody) Close() error { return b.rc.Close() }
