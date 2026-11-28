package protocol_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/protocol"
)

func TestTreeHashVectors(t *testing.T) {
	for _, c := range loadVectors(t).Tree {
		files := make([]protocol.File, len(c.Files))
		for i, f := range c.Files {
			files[i] = protocol.File{Path: f.P, Size: f.S, MTime: f.M, Hash: f.H}
		}
		before := append([]protocol.File(nil), files...)
		if got := protocol.TreeHash(files); got != c.Tree {
			t.Errorf("%s: TreeHash = %s, want %s", c.Name, got, c.Tree)
		}
		for i := range files {
			if files[i] != before[i] {
				t.Fatalf("%s: TreeHash changed its input", c.Name)
			}
		}
	}
}

func TestTreeHashIgnoresMTimeAndSize(t *testing.T) {
	h := strings.Repeat("ab", 32)
	a := []protocol.File{{Path: "x", Size: 1, MTime: 1, Hash: h}}
	b := []protocol.File{{Path: "x", Size: 99, MTime: 12345, Hash: h}}
	if protocol.TreeHash(a) != protocol.TreeHash(b) {
		t.Error("an mtime or size change changed the tree")
	}
	b[0].Hash = strings.Repeat("cd", 32)
	if protocol.TreeHash(a) == protocol.TreeHash(b) {
		t.Error("a content change left the tree unchanged")
	}
}

func TestManifestVectors(t *testing.T) {
	for _, c := range loadVectors(t).Manifests {
		t.Run(c.Name, func(t *testing.T) {
			var data []byte
			if c.Raw != nil {
				data = []byte(*c.Raw)
			} else {
				data = c.Manifest
			}
			m, err := protocol.DecodeManifest(bytes.NewReader(data))
			m2, err2 := protocol.UnmarshalManifest(data)
			if (err == nil) != (err2 == nil) {
				t.Fatalf("DecodeManifest err = %v, UnmarshalManifest err = %v", err, err2)
			}
			if c.OK {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				if len(m.Files) != c.Files || len(m2.Files) != c.Files {
					t.Errorf("got %d files, want %d", len(m.Files), c.Files)
				}
				return
			}
			if err == nil {
				t.Fatal("want an error, got none")
			}
			if !strings.Contains(err.Error(), c.Error) {
				t.Errorf("error %q does not mention %q", err, c.Error)
			}
		})
	}
}

func TestManifestRoundTrip(t *testing.T) {
	files := []protocol.File{
		{Path: "b/two", Size: 2, MTime: 20, Hash: strings.Repeat("11", 32)},
		{Path: "a/one", Size: 1, MTime: 10, Hash: strings.Repeat("22", 32)},
	}
	saved := time.Date(2026, 11, 28, 12, 0, 0, 0, time.FixedZone("CET", 3600))
	in := &protocol.Manifest{
		Format: protocol.FormatVersion, Game: "farm", Label: "Farm", Root: "%APPDATA%/Farm", PC: "pc1",
		Kind: protocol.KindProtect, Note: "before restore", SavedAt: saved,
		Tree: protocol.TreeHash(files), Files: files,
	}
	data, err := protocol.MarshalManifest(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"savedAt":"2026-11-28T11:00:00Z"`) {
		t.Errorf("savedAt is not UTC: %s", data)
	}
	if strings.Contains(string(data), "committedAt") {
		t.Errorf("an unset committedAt is written: %s", data)
	}
	out, err := protocol.UnmarshalManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if !out.SavedAt.Equal(saved) || out.Tree != in.Tree || len(out.Files) != 2 || out.Files[0] != files[0] ||
		out.Note != in.Note || out.Kind != in.Kind || out.PC != in.PC || out.Root != in.Root {
		t.Errorf("round trip changed the manifest: %+v", out)
	}
}

func TestMarshalManifestEmptyFilesIsArray(t *testing.T) {
	m := &protocol.Manifest{Format: 1, Game: "g", Kind: protocol.KindAuto, Tree: protocol.TreeHash(nil)}
	data, err := protocol.MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["files"]) != "[]" {
		t.Errorf("files = %s, want []", raw["files"])
	}
}

func TestMarshalManifestRefusesInvalid(t *testing.T) {
	m := &protocol.Manifest{Format: 1, Game: "g", Kind: "x"}
	if _, err := protocol.MarshalManifest(m); err == nil {
		t.Error("an invalid manifest was written")
	}
}

func TestManifestLimits(t *testing.T) {
	h := strings.Repeat("ab", 32)
	files := make([]protocol.File, protocol.MaxManifestFiles+1)
	for i := range files {
		files[i] = protocol.File{Path: fmt.Sprintf("dir/f%d", i), Size: 1, Hash: h}
	}
	m := &protocol.Manifest{Format: 1, Game: "g", Kind: protocol.KindAuto, Files: files, Tree: protocol.TreeHash(files)}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("50,001 files: %v", err)
	}
	m.Files = files[:protocol.MaxManifestFiles]
	m.Tree = protocol.TreeHash(m.Files)
	if err := m.Validate(); err != nil {
		t.Errorf("50,000 files: %v", err)
	}

	big := bytes.Repeat([]byte(" "), protocol.MaxManifestBytes+1)
	if _, err := protocol.DecodeManifest(bytes.NewReader(big)); !errors.Is(err, protocol.ErrManifestTooLarge) {
		t.Errorf("DecodeManifest over the limit: %v", err)
	}
	if _, err := protocol.UnmarshalManifest(big); !errors.Is(err, protocol.ErrManifestTooLarge) {
		t.Errorf("UnmarshalManifest over the limit: %v", err)
	}
}

func TestValidHash(t *testing.T) {
	ok := strings.Repeat("0f", 32)
	for h, want := range map[string]bool{
		ok: true, strings.ToUpper(ok): false, ok[:63]: false, ok + "0": false, "": false, strings.Repeat("g", 64): false,
	} {
		if got := protocol.ValidHash(h); got != want {
			t.Errorf("ValidHash(%q) = %v, want %v", h, got, want)
		}
	}
}
