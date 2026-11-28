package protocol_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/ApolloF/syncer-server/protocol"
)

// FuzzUnmarshalManifest: the decoder never panics, and whatever it accepts
// is valid, encodes again, and decodes back to the same encoding.
func FuzzUnmarshalManifest(f *testing.F) {
	for _, c := range loadVectors(f).Manifests {
		if c.Raw != nil {
			f.Add([]byte(*c.Raw))
		} else {
			f.Add([]byte(c.Manifest))
		}
	}
	f.Add([]byte(`{"format":1,"game":"g","kind":"auto","savedAt":"0000-01-01T00:30:00+01:00","tree":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","files":[]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := protocol.UnmarshalManifest(data)
		if err != nil {
			return
		}
		if err := m.Validate(); err != nil {
			t.Fatalf("accepted a manifest that does not validate: %v", err)
		}
		enc, err := protocol.MarshalManifest(m)
		if err != nil {
			t.Fatalf("accepted a manifest that does not encode: %v", err)
		}
		m2, err := protocol.UnmarshalManifest(enc)
		if err != nil {
			t.Fatalf("its own encoding does not decode: %v\n%s", err, enc)
		}
		enc2, err := protocol.MarshalManifest(m2)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(enc, enc2) {
			t.Fatalf("round trip changed the manifest:\n%s\n%s", enc, enc2)
		}
		if !json.Valid(enc) {
			t.Fatalf("encoded invalid JSON: %s", enc)
		}
	})
}
