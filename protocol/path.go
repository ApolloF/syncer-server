package protocol

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits for names. The server advertises the other limits in GET /server.
const (
	MaxPathBytes   = 1024
	MaxGameIDBytes = 200
)

// forbiddenInSegment are the characters Windows does not allow in a name,
// plus the backslash, which would be a separator there.
const forbiddenInSegment = `\:<>"|?*`

// ValidPath reports why p is not a safe relative path inside a save folder,
// or nil when it is. Paths use "/" separators and must be:
//
//   - valid UTF-8, 1 to 1024 bytes, relative (no leading "/")
//   - made of non-empty segments, none of them "." or ".."
//   - free of \ : < > " | ? *, NUL and other control characters
//   - free of segments ending in a dot or a space
//   - free of Windows device names (CON, NUL, COM1, ...), with or without an
//     extension, in any segment
//
// An accepted path is already clean: path.Clean("/r/"+p) == "/r/"+p.
// Two paths that fold to the same string (see FoldPath) must not appear in
// one manifest; ValidPath looks at one path only, Manifest.Validate checks
// the set.
func ValidPath(p string) error {
	if p == "" {
		return fmt.Errorf("path is empty")
	}
	if len(p) > MaxPathBytes {
		return fmt.Errorf("path is longer than %d bytes", MaxPathBytes)
	}
	if !utf8.ValidString(p) {
		return fmt.Errorf("path is not valid UTF-8")
	}
	for seg := range strings.SplitSeq(p, "/") {
		if err := validSegment(seg); err != nil {
			return err
		}
	}
	return nil
}

func validSegment(seg string) error {
	switch seg {
	case "":
		return fmt.Errorf("path has an empty segment")
	case ".", "..":
		return fmt.Errorf("path has a %q segment", seg)
	}
	for _, r := range seg {
		if unicode.IsControl(r) {
			return fmt.Errorf("path has a control character (U+%04X)", r)
		}
		if strings.ContainsRune(forbiddenInSegment, r) {
			return fmt.Errorf("path has the character %q", r)
		}
	}
	if last := seg[len(seg)-1]; last == '.' || last == ' ' {
		return fmt.Errorf("path segment %q ends in a dot or a space", seg)
	}
	if isDeviceName(seg) {
		return fmt.Errorf("path segment %q is a Windows device name", seg)
	}
	return nil
}

// isDeviceName reports whether seg names a Windows device: the part before
// the first dot, without trailing spaces, compared without case.
func isDeviceName(seg string) bool {
	stem, _, _ := strings.Cut(seg, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) {
		return stem[3] >= '1' && stem[3] <= '9'
	}
	// COM and LPT followed by a superscript 1, 2 or 3 are devices too.
	if rest, ok := strings.CutPrefix(stem, "COM"); ok {
		return isSuperscriptDigit(rest)
	}
	if rest, ok := strings.CutPrefix(stem, "LPT"); ok {
		return isSuperscriptDigit(rest)
	}
	return false
}

func isSuperscriptDigit(s string) bool {
	return s == "¹" || s == "²" || s == "³"
}

// FoldPath maps every rune of p to the smallest rune in its
// unicode.SimpleFold orbit. Two paths that differ only in case (on any
// case-insensitive file system) have the same fold.
func FoldPath(p string) string {
	return strings.Map(foldRune, p)
}

func foldRune(r rune) rune {
	smallest := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		smallest = min(smallest, f)
	}
	return smallest
}

// ValidGameID reports why id is not a usable game id (a Syncer folder id), or
// nil. A game id is valid UTF-8 of 1 to 200 bytes with no control characters,
// "/" or "\".
func ValidGameID(id string) error {
	if id == "" {
		return fmt.Errorf("game id is empty")
	}
	if len(id) > MaxGameIDBytes {
		return fmt.Errorf("game id is longer than %d bytes", MaxGameIDBytes)
	}
	if !utf8.ValidString(id) {
		return fmt.Errorf("game id is not valid UTF-8")
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return fmt.Errorf("game id has a control character (U+%04X)", r)
		}
		if r == '/' || r == '\\' {
			return fmt.Errorf("game id has the character %q", r)
		}
	}
	return nil
}
