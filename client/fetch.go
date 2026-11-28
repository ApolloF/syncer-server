package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ApolloF/syncer-server/protocol"
)

// ErrHashMismatch is returned by Fetch when the downloaded content is not
// the blob it asked for: the server's copy is damaged, or something on the
// way changed it. Nothing was written to dst.
var ErrHashMismatch = errors.New("the downloaded file does not match its hash")

// Fetch downloads the blob hash, size bytes long, to dst. It writes
// dst+".part" first, continues one an earlier call left (a Range request),
// checks the whole file against hash and only then renames it to dst, so dst
// is either complete and verified or untouched. A download that does not
// match its hash fails with ErrHashMismatch and removes the part file; the
// part file of a download the network cut stays for the next call. Missing
// folders of dst are made.
func (c *Client) Fetch(ctx context.Context, hash string, size int64, dst string) error {
	if !protocol.ValidHash(hash) {
		return fmt.Errorf("client: %q is not a SHA-256 in lowercase hex", hash)
	}
	if size < 0 || size > protocol.MaxFileBytes {
		return fmt.Errorf("client: a file of %d bytes is outside 0 to %d", size, int64(protocol.MaxFileBytes))
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	part := dst + ".part"
	for scratch := false; ; scratch = true {
		resumed, err := c.download(ctx, hash, size, part)
		if err == nil {
			err = verifyFile(part, hash, size)
		}
		if errors.Is(err, ErrHashMismatch) {
			if rmErr := os.Remove(part); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return errors.Join(err, rmErr)
			}
			if resumed && !scratch {
				continue // the old part file may be what was wrong
			}
		}
		if err != nil {
			return err
		}
		return os.Rename(part, dst)
	}
}

// download fills part up to size bytes, continuing what is in it. resumed
// tells that it started from bytes an earlier try or call wrote.
func (c *Client) download(ctx context.Context, hash string, size int64, part string) (resumed bool, err error) {
	err = c.retry(ctx, false, func() error {
		have, err := partSize(part, size)
		if err != nil {
			return err
		}
		if have > 0 {
			resumed = true
		}
		if have == size {
			return nil
		}
		return c.fetchRange(ctx, hash, size, part, have)
	})
	return resumed, err
}

// partSize is the size of a usable part file; a part file longer than the
// blob is cut to nothing.
func partSize(part string, size int64) (int64, error) {
	fi, err := os.Stat(part)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if size == 0 {
			return 0, os.WriteFile(part, nil, 0o600)
		}
		return 0, nil
	case err != nil:
		return 0, permanent{err}
	case fi.Size() > size:
		if err := os.Truncate(part, 0); err != nil {
			return 0, permanent{err}
		}
		return 0, nil
	}
	return fi.Size(), nil
}

func (c *Client) fetchRange(ctx context.Context, hash string, size int64, part string, have int64) error {
	r := request{method: http.MethodGet, path: "/blobs/" + hash}
	if have > 0 {
		r.header = map[string]string{"Range": "bytes=" + strconv.FormatInt(have, 10) + "-"}
	}
	resp, err := c.send(ctx, r)
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.Status == http.StatusRequestedRangeNotSatisfiable {
		// The part file does not fit the blob: start over.
		if err := os.Truncate(part, 0); err != nil {
			return permanent{err}
		}
		return transient{err}
	}
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	flags := os.O_WRONLY | os.O_CREATE
	switch {
	case resp.StatusCode == http.StatusPartialContent && strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(have, 10)+"-"):
	case resp.StatusCode == http.StatusOK:
		// The whole blob, whatever was asked for.
		have = 0
		flags |= os.O_TRUNC
	default:
		return permanent{fmt.Errorf("client: the server answered %d with range %q to a request from byte %d",
			resp.StatusCode, resp.Header.Get("Content-Range"), have)}
	}
	if resp.ContentLength >= 0 && resp.ContentLength != size-have {
		// A complete answer of the wrong length: the server's copy is
		// damaged. A body the network cut is not this; it is shorter than
		// the length announced.
		return permanent{fmt.Errorf("%w: the server sends %d bytes, not %d", ErrHashMismatch, resp.ContentLength, size-have)}
	}
	f, err := os.OpenFile(part, flags, 0o600)
	if err != nil {
		return permanent{err}
	}
	if _, err := f.Seek(have, io.SeekStart); err != nil {
		_ = f.Close()
		return permanent{err}
	}
	want := size - have
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, want+1))
	if copyErr == nil && n > want {
		copyErr = permanent{fmt.Errorf("%w: it is longer than %d bytes", ErrHashMismatch, size)}
	} else if copyErr == nil && n < want {
		copyErr = io.ErrUnexpectedEOF // the answer ended early: continue from here
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	if err := f.Close(); copyErr == nil {
		copyErr = err
	}
	return copyErr
}

// verifyFile checks path's size and SHA-256.
func verifyFile(path, hash string, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != hash {
		return fmt.Errorf("%w (blob %.12s)", ErrHashMismatch, hash)
	}
	return nil
}
