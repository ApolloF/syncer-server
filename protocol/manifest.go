package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Limits of a manifest and of the files in it (advertised by GET /server).
const (
	MaxManifestFiles = 50_000
	MaxManifestBytes = 16 << 20
	MaxFileBytes     = 8 << 30
	PartBytes        = 16 << 20 // largest request body
)

// FormatVersion is the manifest format this package reads and writes.
const FormatVersion = 1

// Snapshot kinds.
const (
	KindAuto    = "auto"
	KindProtect = "protect"
)

// Manifest describes one restore point of one game: every file with its size,
// modification time and content hash. It is also the body of a commit; the
// server fills PC and CommittedAt.
type Manifest struct {
	Format      int       `json:"format"`
	Game        string    `json:"game"`
	Label       string    `json:"label"`
	Root        string    `json:"root"` // portable path of the save folder, informational
	PC          string    `json:"pc"`
	Kind        string    `json:"kind"` // KindAuto or KindProtect
	Note        string    `json:"note"`
	SavedAt     time.Time `json:"savedAt,omitzero"`     // newest file mtime
	CommittedAt time.Time `json:"committedAt,omitzero"` // server time
	Tree        string    `json:"tree"`                 // TreeHash(Files)
	Files       []File    `json:"files"`
	// ClientRef identifies the commit that stored the manifest: random per
	// commit, kept by the client until the commit is acknowledged, unique
	// per PC. A retried commit with the same ClientRef returns the first
	// result. Free text to Validate; the server checks it.
	ClientRef string `json:"clientRef,omitempty"`
}

// File is one file of a manifest.
type File struct {
	Path  string `json:"p"` // see ValidPath
	Size  int64  `json:"s"`
	MTime int64  `json:"m"` // unix milliseconds
	Hash  string `json:"h"` // SHA-256 of the content, lowercase hex
}

// TreeHash returns the tree hash of files: SHA-256, as lowercase hex, over
// the files sorted bytewise by path, each as path + "\x00" + hash + "\n".
// Sizes and mtimes are left out, so identical saves on two PCs have one tree.
// files is not modified.
func TreeHash(files []File) string {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b File) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Hash, b.Hash)
	})
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		h.Write([]byte(f.Hash))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ValidHash reports whether h is a SHA-256 as 64 lowercase hex digits.
func ValidHash(h string) bool {
	if len(h) != sha256.Size*2 {
		return false
	}
	for i := range len(h) {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Validate checks everything a server must check before it stores m and a
// client before it trusts one: the format, game id, kind, the file limits,
// every path (ValidPath), no two paths that fold alike (FoldPath), sizes,
// hashes, and that Tree equals TreeHash(Files). It does not look at the
// fields the server sets (PC, CommittedAt) or at the free text.
func (m *Manifest) Validate() error {
	if m.Format != FormatVersion {
		return fmt.Errorf("unsupported manifest format %d", m.Format)
	}
	if err := ValidGameID(m.Game); err != nil {
		return err
	}
	if !encodableTime(m.SavedAt) || !encodableTime(m.CommittedAt) {
		return errors.New("savedAt and committedAt must be in the years 0 to 9999 UTC")
	}
	if m.Kind != KindAuto && m.Kind != KindProtect {
		return fmt.Errorf("kind %q is not %q or %q", m.Kind, KindAuto, KindProtect)
	}
	if len(m.Files) > MaxManifestFiles {
		return fmt.Errorf("manifest has more than %d files", MaxManifestFiles)
	}
	seen := make(map[string]string, len(m.Files))
	for i, f := range m.Files {
		if err := ValidPath(f.Path); err != nil {
			return fmt.Errorf("files[%d]: %w", i, err)
		}
		key := FoldPath(f.Path)
		if other, dup := seen[key]; dup {
			if other == f.Path {
				return fmt.Errorf("files[%d]: path %q appears twice", i, f.Path)
			}
			return fmt.Errorf("files[%d]: path %q is the same as %q on a case-insensitive file system", i, f.Path, other)
		}
		seen[key] = f.Path
		if f.Size < 0 || f.Size > MaxFileBytes {
			return fmt.Errorf("files[%d]: size %d is outside 0 to %d", i, f.Size, int64(MaxFileBytes))
		}
		if f.MTime < 0 {
			return fmt.Errorf("files[%d]: mtime %d is negative", i, f.MTime)
		}
		if !ValidHash(f.Hash) {
			return fmt.Errorf("files[%d]: hash is not 64 lowercase hex digits", i)
		}
	}
	if want := TreeHash(m.Files); m.Tree != want {
		return fmt.Errorf("tree is %q, the files hash to %q", m.Tree, want)
	}
	return nil
}

// encodableTime: JSON holds years 0 to 9999 only, and a manifest is stored
// in UTC, so "0000-01-01T00:30:00+01:00" parses but could not be written.
func encodableTime(t time.Time) bool {
	y := t.UTC().Year()
	return t.IsZero() || (y >= 0 && y <= 9999)
}

// ErrManifestTooLarge is returned by DecodeManifest for a body over
// MaxManifestBytes.
var ErrManifestTooLarge = errors.New("manifest is larger than the limit")

// DecodeManifest reads one manifest from r and validates it. It reads at most
// MaxManifestBytes, ignores unknown fields (so newer servers can add some) and
// rejects anything after the JSON value.
func DecodeManifest(r io.Reader) (*Manifest, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxManifestBytes {
		return nil, ErrManifestTooLarge
	}
	return UnmarshalManifest(data)
}

// UnmarshalManifest is DecodeManifest for bytes already in memory.
func UnmarshalManifest(data []byte) (*Manifest, error) {
	if len(data) > MaxManifestBytes {
		return nil, ErrManifestTooLarge
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("manifest has data after the JSON value")
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// MarshalManifest validates m and returns its JSON, with times in UTC and an
// empty file list as [] rather than null. m is not modified.
func MarshalManifest(m *Manifest) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	out := *m
	out.SavedAt = out.SavedAt.UTC()
	out.CommittedAt = out.CommittedAt.UTC()
	if out.Files == nil {
		out.Files = []File{}
	}
	data, err := json.Marshal(&out)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxManifestBytes {
		return nil, ErrManifestTooLarge
	}
	return data, nil
}
