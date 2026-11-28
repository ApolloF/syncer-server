package protocol_test

import (
	"path"
	"testing"
	"unicode/utf8"

	"github.com/ApolloF/syncer-server/protocol"
)

func short(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

func TestValidPathVectors(t *testing.T) {
	v := loadVectors(t)
	for _, p := range v.Paths.Valid {
		if err := protocol.ValidPath(string(p)); err != nil {
			t.Errorf("ValidPath(%q) = %v, want nil", short(string(p)), err)
		}
	}
	for _, c := range v.Paths.Invalid {
		if protocol.ValidPath(string(c.P)) == nil {
			t.Errorf("ValidPath(%q) accepted a path that is invalid (%s)", short(string(c.P)), c.Why)
		}
	}
}

func TestValidPathLengthBoundary(t *testing.T) {
	long := make([]byte, 1025)
	for i := range long {
		long[i] = 'a'
	}
	if err := protocol.ValidPath(string(long[:1024])); err != nil {
		t.Errorf("1024 bytes: %v", err)
	}
	if protocol.ValidPath(string(long)) == nil {
		t.Error("1025 bytes accepted")
	}
}

func TestValidPathRejectsInvalidUTF8(t *testing.T) {
	for _, p := range []string{"a\xffb", "\xc3", "dir/\xed\xa0\x80"} {
		if protocol.ValidPath(p) == nil {
			t.Errorf("ValidPath(%q) accepted invalid UTF-8", p)
		}
	}
}

func TestValidGameIDVectors(t *testing.T) {
	v := loadVectors(t)
	for _, id := range v.GameIDs.Valid {
		if err := protocol.ValidGameID(string(id)); err != nil {
			t.Errorf("ValidGameID(%q) = %v, want nil", short(string(id)), err)
		}
	}
	for _, c := range v.GameIDs.Invalid {
		if protocol.ValidGameID(string(c.ID)) == nil {
			t.Errorf("ValidGameID(%q) accepted an id that is invalid (%s)", short(string(c.ID)), c.Why)
		}
	}
	if protocol.ValidGameID("a\xff") == nil {
		t.Error("invalid UTF-8 accepted")
	}
}

func TestFoldPathVectors(t *testing.T) {
	v := loadVectors(t)
	for _, group := range v.Fold.Equal {
		want := protocol.FoldPath(group[0])
		for _, p := range group[1:] {
			if got := protocol.FoldPath(p); got != want {
				t.Errorf("FoldPath(%q) = %q, FoldPath(%q) = %q, want equal", p, got, group[0], want)
			}
		}
	}
	for _, pair := range v.Fold.Different {
		if protocol.FoldPath(pair[0]) == protocol.FoldPath(pair[1]) {
			t.Errorf("FoldPath(%q) == FoldPath(%q), want different", pair[0], pair[1])
		}
	}
}

func FuzzValidPath(f *testing.F) {
	v := loadVectors(f)
	for _, p := range v.Paths.Valid {
		f.Add(string(p))
	}
	for _, c := range v.Paths.Invalid {
		f.Add(string(c.P))
	}
	f.Add("a/b/../c")
	f.Add("a/./b")
	f.Add("a//b")
	f.Fuzz(func(t *testing.T, p string) {
		if protocol.ValidPath(p) != nil {
			return
		}
		if got, want := path.Clean("/r/"+p), "/r/"+p; got != want {
			t.Fatalf("accepted %q but path.Clean gives %q", p, got)
		}
		if !utf8.ValidString(p) || len(p) > protocol.MaxPathBytes {
			t.Fatalf("accepted %q, which breaks the encoding or length rule", p)
		}
		if folded := protocol.FoldPath(p); folded != protocol.FoldPath(folded) {
			t.Fatalf("FoldPath is not idempotent for %q", p)
		}
	})
}
