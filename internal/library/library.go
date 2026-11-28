// Package library is what a PC can do with its library: commit restore
// points, upload and fetch blobs, list games and restore points, label,
// pin, copy and move a game to the trash. A caller's library comes from its
// credential (Caller); every query is scoped to it, so an id of another
// library answers not_found.
//
// Errors a client caused are *protocol.Error with a stable code; any other
// error is a server fault.
package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/protocol"
)

// Rules from docs/design.md ("API", "Commit rules on the server").
const (
	// HeadFresh is how recently another PC must have checked its head for
	// a trash to keep the game.
	HeadFresh = 60 * 24 * time.Hour
	// UploadTTL is how long a resumable upload may stay pending.
	UploadTTL = 48 * time.Hour
	// minProtectReserve is the least a protect upload or commit may go over
	// the quota; otherwise 10 % of it.
	minProtectReserve = 256 << 20

	maxLabelBytes = 200
	maxNoteBytes  = 1000
	// MaxCheckinGames bounds one checkin.
	MaxCheckinGames = 10_000
)

// Caller is the PC a request came from and its library, as the library
// middleware derived them from the token.
type Caller struct {
	User string
	PC   string
}

// Options configures a Service.
type Options struct {
	// MinFreeBytes is SYNCER_MIN_FREE_GIB: under it every upload and
	// commit answers server_full.
	MinFreeBytes int64
	// FreeBytes reports the free space of the data folder's filesystem;
	// nil asks the operating system. ok false means unknown, and the floor
	// is not applied.
	FreeBytes func() (free int64, ok bool, err error)
	Logger    *slog.Logger     // nil discards
	Now       func() time.Time // nil is time.Now
}

// Service serves the libraries of one data folder. It is safe for
// concurrent use; it must be the only one serving that folder.
type Service struct {
	db      *db.DB
	store   *blobstore.Store
	log     *slog.Logger
	now     func() time.Time
	minFree int64
	free    func() (int64, bool, error)

	users   keyedMutex // one commit, copy, trash or cleanup per library at a time
	uploads keyedMutex // one part per upload at a time
	blobs   keyedMutex // a blob's file and row change together: store or delete

	mu       sync.Mutex       // guards inflight and every quota check
	inflight map[string]int64 // bytes reserved by writes not yet in the index, per user
}

// New returns a Service on the index d and the data folder store.
func New(d *db.DB, store *blobstore.Store, o Options) *Service {
	s := &Service{
		db: d, store: store, log: o.Logger, now: o.Now, minFree: o.MinFreeBytes, free: o.FreeBytes,
		inflight: map[string]int64{},
	}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.free == nil {
		dir := store.Dir()
		s.free = func() (int64, bool, error) { return diskFree(dir) }
	}
	return s
}

func invalid(format string, a ...any) *protocol.Error {
	return protocol.NewError(protocol.CodeInvalid, fmt.Sprintf(format, a...))
}

func notFound(what string) *protocol.Error {
	return protocol.NewError(protocol.CodeNotFound, "no such "+what)
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// usage is a library's used bytes (blobs, manifests and pending uploads,
// the trash and expired points included) and its quota.
func usage(ctx context.Context, q querier, user string) (used, limit int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT
		(SELECT coalesce(sum(size), 0) FROM blobs WHERE user = ?)
		+ (SELECT coalesce(sum(manifest_bytes), 0) FROM snapshots WHERE user = ?)
		+ (SELECT coalesce(sum(size), 0) FROM uploads WHERE user = ?),
		quota_bytes FROM users WHERE id = ?`, user, user, user, user).Scan(&used, &limit)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, protocol.NewError(protocol.CodeUnauthorized, "this library is gone")
	}
	return used, limit, err
}

// Usage is a library's used bytes and its quota, counted as the quota check
// counts them.
func (s *Service) Usage(ctx context.Context, user string) (used, limit int64, err error) {
	return usage(ctx, s.db, user)
}

// DiskFree is the free space on the data folder's disk; ok is false where the
// system cannot tell.
func (s *Service) DiskFree() (free int64, ok bool, err error) { return s.free() }

// protectReserve is how far a protect write may go over limit.
func protectReserve(limit int64) int64 {
	return max(limit/10, minProtectReserve)
}

// reserve checks that extra more bytes fit the disk floor and the quota
// (with the protect reserve when protect is set) and holds them for the
// caller until release, so concurrent writes cannot pass the check
// together. While held, call release after the bytes are in the index.
func (s *Service) reserve(ctx context.Context, user string, extra int64, protect bool) (release func(), err error) {
	if err := s.checkDisk(extra); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	used, limit, err := usage(ctx, s.db, user)
	if err != nil {
		return nil, err
	}
	allowed := limit
	if protect {
		allowed += protectReserve(limit)
	}
	if used+s.inflight[user]+extra > allowed {
		return nil, protocol.NewError(protocol.CodeQuotaExceeded, fmt.Sprintf(
			"the library is full: %d of %d bytes used; free space on the server's Trash page or ask for a larger quota", used, limit))
	}
	s.inflight[user] += extra
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.inflight[user] -= extra; s.inflight[user] <= 0 {
			delete(s.inflight, user)
		}
	}, nil
}

// checkDisk refuses a write of extra bytes that would leave less than the
// floor free on the data folder's disk.
func (s *Service) checkDisk(extra int64) error {
	if s.minFree <= 0 {
		return nil
	}
	free, ok, err := s.free()
	if err != nil {
		return err
	}
	if ok && free-extra < s.minFree {
		return protocol.NewError(protocol.CodeServerFull, "the server's disk is nearly full: ask its admin to free space")
	}
	return nil
}

// keyedMutex is a mutex per key.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

// checkText is the rule for labels and notes: valid UTF-8, no control
// characters, at most maxBytes.
func checkText(what, s string, maxBytes int) error {
	if len(s) > maxBytes {
		return invalid("the %s is longer than %d bytes", what, maxBytes)
	}
	if !utf8.ValidString(s) {
		return invalid("the %s is not valid UTF-8", what)
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return invalid("the %s has a control character", what)
	}
	return nil
}

func checkGameID(id string) error {
	if err := protocol.ValidGameID(id); err != nil {
		return invalid("%v", err)
	}
	return nil
}

func unix(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// setMeta records a fact in meta, like the last commit time rebuild-index
// starts from.
func setMeta(ctx context.Context, tx querier, key string, v int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		key, strconv.FormatInt(v, 10))
	return err
}

// audit records a PC's action on its library.
func (s *Service) audit(ctx context.Context, tx querier, c Caller, at int64, event, detail string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit (at, user, pc, event, detail) VALUES (?, ?, ?, ?, ?)`,
		at, c.User, c.PC, event, detail); err != nil {
		return fmt.Errorf("audit %s: %w", event, err)
	}
	s.log.Info("library", "event", event, "user", c.User, "pc", c.PC, "detail", detail)
	return nil
}
