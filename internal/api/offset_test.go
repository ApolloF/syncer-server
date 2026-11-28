package api

import (
	"strconv"
	"testing"
)

func TestParseOffset(t *testing.T) {
	for s, want := range map[string]int64{"0": 0, "1": 1, "16777216": 16 << 20, "999999999999999999": 999999999999999999} {
		if n, ok := parseOffset(s); !ok || n != want {
			t.Errorf("parseOffset(%q) = %d, %v; want %d", s, n, ok, want)
		}
	}
	for _, s := range []string{"", "+1", "-1", "-0", "01", " 1", "1 ", "1e3", "0x10", "1_000", "１", "1000000000000000000", "9223372036854775808"} {
		if n, ok := parseOffset(s); ok {
			t.Errorf("parseOffset(%q) = %d, want refused", s, n)
		}
	}
}

// FuzzParseOffset: an accepted offset is never negative and is the one
// spelling strconv gives that number back as.
func FuzzParseOffset(f *testing.F) {
	for _, s := range []string{"0", "17", "16777216", "+1", "-0", "01", "999999999999999999", "9223372036854775807", " 5"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, ok := parseOffset(s)
		if !ok {
			if n != 0 {
				t.Fatalf("refused %q but returned %d", s, n)
			}
			return
		}
		if n < 0 {
			t.Fatalf("%q parsed to negative %d", s, n)
		}
		if back := strconv.FormatInt(n, 10); back != s {
			t.Fatalf("%q parsed to %d, which is spelled %q", s, n, back)
		}
	})
}
