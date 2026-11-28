package e2e

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ApolloF/syncer-server/protocol"
)

// tally counts what a client sent.
type tally struct {
	requests     atomic.Int64
	blobRequests atomic.Int64 // calls that carry file content
	blobBytes    atomic.Int64 // and the bytes they carried
}

// counting counts the requests and the file content that go through it.
type counting struct {
	base http.RoundTripper
	*tally
}

func (c counting) RoundTrip(req *http.Request) (*http.Response, error) {
	c.requests.Add(1)
	if isContent(req) {
		c.blobRequests.Add(1)
		req = req.Clone(req.Context())
		if req.Body != nil {
			req.Body = &countedBody{ReadCloser: req.Body, n: &c.blobBytes}
		}
	}
	return c.base.RoundTrip(req)
}

// isContent tells the calls that carry file content: a blob PUT and the
// parts of a resumable upload.
func isContent(req *http.Request) bool {
	switch req.Method {
	case http.MethodPut:
		return strings.HasPrefix(req.URL.Path, "/api/v1/blobs/")
	case http.MethodPatch:
		return strings.HasPrefix(req.URL.Path, "/api/v1/uploads/")
	}
	return false
}

type countedBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// How a flaky transport fails every third request.
type failure int

const (
	// lostRequest: the request never reaches the server.
	lostRequest failure = iota
	// lostAnswer: the server handles the request, the answer is lost.
	lostAnswer
	// cutAnswer: long answers (downloads) are cut after cutAfter bytes,
	// two of every three times.
	cutAnswer
)

func (f failure) String() string {
	return [...]string{"lost request", "lost answer", "cut answer"}[f]
}

const cutAfter = 1 << 20

var errDropped = errors.New("test: connection dropped")

// flaky fails every third request that goes through it (or, for cutAnswer,
// cuts the long answers). The files go several at a time, so the requests
// of one call are not next to each other in the count; a request that
// failed once is not failed again, which keeps the tests from depending on
// how the calls interleave.
type flaky struct {
	base   http.RoundTripper
	mode   failure
	seen   atomic.Int64
	long   atomic.Int64 // answers longer than cutAfter
	hit    atomic.Int64 // requests that really failed
	failed sync.Map     // requests that failed once
}

// again tells whether req is one that failed before.
func (f *flaky) again(req *http.Request) bool {
	key := req.Method + " " + req.URL.RequestURI() + " " + req.Header.Get(protocol.HeaderUploadOffset)
	_, was := f.failed.LoadOrStore(key, true)
	return was
}

func (f *flaky) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.mode == cutAnswer {
		resp, err := f.base.RoundTrip(req)
		f.seen.Add(1)
		if err == nil && resp.ContentLength > cutAfter && f.long.Add(1)%3 != 0 {
			resp.Body = &cutBody{ReadCloser: resp.Body, left: cutAfter, hit: &f.hit}
		}
		return resp, err
	}
	if f.seen.Add(1)%3 != 0 || f.again(req) {
		return f.base.RoundTrip(req)
	}
	switch f.mode {
	case lostRequest:
		if req.Body != nil {
			_ = req.Body.Close()
		}
		f.hit.Add(1)
		return nil, errDropped
	case lostAnswer:
		resp, err := f.base.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		f.hit.Add(1)
		return nil, errDropped
	default:
		return f.base.RoundTrip(req)
	}
}

// cutBody fails after left bytes, when the body goes on.
type cutBody struct {
	io.ReadCloser
	left int64
	hit  *atomic.Int64
}

func (b *cutBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		b.hit.Add(1)
		return 0, errDropped
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

// dyingAfterParts lets parts upload parts through and fails every request
// after that, like a PC that lost power in the middle of an upload.
type dyingAfterParts struct {
	base  http.RoundTripper
	parts int
	done  atomic.Int64
}

func (d *dyingAfterParts) RoundTrip(req *http.Request) (*http.Response, error) {
	if d.done.Load() >= int64(d.parts) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errDropped
	}
	resp, err := d.base.RoundTrip(req)
	if err == nil && req.Method == http.MethodPatch && resp.StatusCode == http.StatusOK {
		d.done.Add(1)
	}
	return resp, err
}
