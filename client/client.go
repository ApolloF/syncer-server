package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ApolloF/syncer-server/protocol"
)

const (
	// DefaultUserAgent is sent when Options.UserAgent is empty. Syncer sets
	// "Syncer/<version>", which the server checks against its minimum.
	DefaultUserAgent = "syncer-server-client"
	// DefaultMaxAttempts is how often a call is tried when Options.MaxAttempts is 0.
	DefaultMaxAttempts = 5

	apiPrefix    = "/api/v1"
	maxJSONBody  = 64 << 20 // the largest answer read into memory
	maxErrorBody = 64 << 10
)

// Options configures a Client. The zero value is usable.
type Options struct {
	// HTTP is the HTTP client, for its transport, proxy settings, TLS
	// configuration and timeouts. It is copied, and the copy never follows
	// redirects. Nil makes a client with sensible dial and header timeouts
	// and no overall timeout (uploads can be large; use the context).
	HTTP *http.Client
	// UserAgent is sent with every call; "" is DefaultUserAgent.
	UserAgent string

	// The fields below are additions to the design's Options (additive).

	// MaxAttempts is how often a call is tried before its last error is
	// returned; 0 is DefaultMaxAttempts and 1 turns retrying off.
	MaxAttempts int
	// Backoff is the wait before attempt n+1 (n counts from 1); nil is
	// 500 ms doubling up to 15 s. A zero wait does not sleep.
	Backoff func(attempt int) time.Duration
	// PartBytes lowers the size of one upload request below the protocol's
	// 16 MiB, for a proxy with a smaller body limit; 0 or more than the
	// protocol's keeps 16 MiB.
	PartBytes int64
}

// Client talks to one server as one PC. It is safe for concurrent use.
type Client struct {
	base      string // scheme://host[/path], no trailing slash
	token     string
	hc        *http.Client
	userAgent string
	attempts  int
	backoff   func(int) time.Duration
	partBytes int64
}

// New returns a Client for the server at baseURL with a PC token.
func New(baseURL, token string, o Options) (*Client, error) {
	if token == "" {
		return nil, errors.New("client: no token")
	}
	c, err := newClient(baseURL, o)
	if err != nil {
		return nil, err
	}
	c.token = token
	return c, nil
}

func newClient(baseURL string, o Options) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("client: %q is not an http(s) address", baseURL)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("client: %q holds more than an address", baseURL)
	}
	c := &Client{
		base:      strings.TrimSuffix(u.Scheme+"://"+u.Host+u.EscapedPath(), "/"),
		userAgent: o.UserAgent,
		attempts:  o.MaxAttempts,
		backoff:   o.Backoff,
		partBytes: protocol.PartBytes,
	}
	if o.PartBytes > 0 && o.PartBytes < protocol.PartBytes {
		c.partBytes = o.PartBytes
	}
	if c.userAgent == "" {
		c.userAgent = DefaultUserAgent
	}
	if c.attempts <= 0 {
		c.attempts = DefaultMaxAttempts
	}
	if c.backoff == nil {
		c.backoff = defaultBackoff
	}
	hc := &http.Client{Transport: defaultTransport()}
	if o.HTTP != nil {
		copied := *o.HTTP
		hc = &copied
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.hc = hc
	return c, nil
}

func defaultTransport() *http.Transport {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{}
	}
	t = t.Clone()
	t.ResponseHeaderTimeout = 2 * time.Minute
	return t
}

func defaultBackoff(attempt int) time.Duration {
	return min(500*time.Millisecond<<min(attempt-1, 5), 15*time.Second)
}

// Pair exchanges a pairing link (<server>/#pair=<code>, as the server's web
// page shows it) for a PC token and returns a Client that uses it. A pairing
// code works once, so Pair is tried once: when the answer is lost the code is
// spent and the PC shows up unused on the server's PCs page.
func Pair(ctx context.Context, link, pcName, syncthingID string, o Options) (*Client, protocol.Paired, error) {
	var paired protocol.Paired
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return nil, paired, fmt.Errorf("client: %q is not a pairing link", link)
	}
	code, ok := strings.CutPrefix(u.Fragment, "pair=")
	if !ok || code == "" {
		return nil, paired, fmt.Errorf("client: %q is not a pairing link: it has no #pair=<code>", link)
	}
	u.Fragment = ""
	c, err := newClient(u.String(), o)
	if err != nil {
		return nil, paired, err
	}
	body, err := json.Marshal(protocol.PairRequest{Code: code, Name: pcName, SyncthingID: syncthingID})
	if err != nil {
		return nil, paired, err
	}
	err = c.exchange(ctx, request{method: http.MethodPost, path: "/pair", body: bytesBody(body), length: int64(len(body)),
		json: true, anonymous: true, once: true}, &paired)
	if err != nil {
		return nil, protocol.Paired{}, err
	}
	if paired.Token == "" {
		return nil, protocol.Paired{}, errors.New("client: the server's answer to the pairing holds no token")
	}
	c.token = paired.Token
	return c, paired, nil
}

// request is one call. body is called once per attempt.
type request struct {
	method string
	path   string // under /api/v1, already escaped
	query  url.Values
	header map[string]string
	body   func() (io.ReadCloser, error)
	length int64
	json   bool // the body is JSON
	// anonymous leaves the token out; once turns retrying off.
	anonymous, once bool
}

func bytesBody(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// permanent marks an error that trying again cannot fix.
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// transient marks an error that is worth trying again.
type transient struct{ error }

func (t transient) Unwrap() error { return t.error }

// retryable decides whether err, from one try of a call, is worth another.
func retryable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var perm permanent
	var trans transient
	var pe *protocol.Error
	var cert *tls.CertificateVerificationError
	switch {
	case errors.As(err, &trans):
		return true
	case errors.As(err, &perm), errors.Is(err, ErrFileChanged), errors.As(err, &cert):
		return false
	case errors.As(err, &pe):
		switch pe.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	return true // the network, or a body cut short
}

// retry runs try until it succeeds, fails for good, or c.attempts tries
// went by.
func (c *Client) retry(ctx context.Context, once bool, try func() error) error {
	attempts := c.attempts
	if once {
		attempts = 1
	}
	for attempt := 1; ; attempt++ {
		err := try()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt >= attempts || !retryable(ctx, err) {
			return err
		}
		if err := sleep(ctx, c.backoff(attempt)); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// send makes one try of r. A 2xx answer is returned open; any other is
// read into a *protocol.Error.
func (c *Client) send(ctx context.Context, r request) (*http.Response, error) {
	var body io.ReadCloser
	if r.body != nil {
		var err error
		if body, err = r.body(); err != nil {
			return nil, permanent{fmt.Errorf("client: opening the content: %w", err)}
		}
	}
	u := c.base + apiPrefix + r.path
	if len(r.query) > 0 {
		u += "?" + r.query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = body
	}
	req, err := http.NewRequestWithContext(ctx, r.method, u, rd)
	if err != nil {
		if body != nil {
			_ = body.Close()
		}
		return nil, permanent{err}
	}
	if body != nil {
		req.ContentLength = r.length
		if r.length == 0 {
			req.Body = http.NoBody
			_ = body.Close()
		}
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")
	if r.json {
		req.Header.Set("Content-Type", "application/json")
	}
	if !r.anonymous {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, v := range r.header {
		req.Header.Set(k, v)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return nil, protocol.DecodeError(resp.StatusCode, data)
}

// exchange makes the call, with retries, and decodes a JSON answer into out
// (nil: ignore the body).
func (c *Client) exchange(ctx context.Context, r request, out any) error {
	return c.retry(ctx, r.once, func() error {
		resp, err := c.send(ctx, r)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if out == nil {
			_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, maxJSONBody))
			return err
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBody)).Decode(out); err != nil {
			return fmt.Errorf("client: the server's answer is not the expected JSON: %w", err)
		}
		return nil
	})
}

// call is exchange with a JSON body built from in (nil: no body).
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	return c.callWith(ctx, request{method: method, path: path}, in, out)
}

// callWith is call with more request fields set.
func (c *Client) callWith(ctx context.Context, r request, in, out any) error {
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		r.body, r.length, r.json = bytesBody(b), int64(len(b)), true
	}
	return c.exchange(ctx, r, out)
}
