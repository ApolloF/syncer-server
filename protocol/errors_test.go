package protocol_test

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/ApolloF/syncer-server/protocol"
)

func TestErrorCodeVectors(t *testing.T) {
	for _, c := range loadVectors(t).Errors.Codes {
		code, status := c[0].(string), int(c[1].(float64))
		if got := protocol.StatusFor(code); got != status {
			t.Errorf("StatusFor(%q) = %d, want %d", code, got, status)
		}
		if e := protocol.NewError(code, "m"); e.Status != status || e.Code != code {
			t.Errorf("NewError(%q) = %+v", code, e)
		}
	}
	if protocol.StatusFor("brand_new") != 0 {
		t.Error("an unknown code has a status")
	}
}

func TestDecodeErrorVectors(t *testing.T) {
	for _, c := range loadVectors(t).Errors.Decode {
		t.Run(c.Name, func(t *testing.T) {
			e := protocol.DecodeError(c.Status, []byte(c.Body))
			if e.Status != c.Status || e.Code != c.Code || e.Message != c.Message || e.MinClient != c.MinClient ||
				!slices.Equal(e.Missing, c.Missing) {
				t.Errorf("got %+v", e)
			}
		})
	}
}

func TestErrorEnvelope(t *testing.T) {
	e := &protocol.Error{Status: 409, Code: protocol.CodeMissingBlobs, Message: "two files are missing", Missing: []string{"aa", "bb"}}
	body := protocol.EncodeError(e)
	var raw map[string]map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if _, has := raw["error"]["Status"]; has || raw["error"]["status"] != nil {
		t.Errorf("the HTTP status is in the body: %s", body)
	}
	if raw["error"]["code"] != "missing_blobs" || raw["error"]["message"] != "two files are missing" {
		t.Errorf("body = %s", body)
	}
	if _, has := raw["error"]["minClient"]; has {
		t.Errorf("an empty minClient is written: %s", body)
	}
	got := protocol.DecodeError(409, body)
	if got.Code != e.Code || !slices.Equal(got.Missing, e.Missing) {
		t.Errorf("round trip: %+v", got)
	}
}

func TestErrorIsAnError(t *testing.T) {
	var err error = protocol.NewError(protocol.CodeNotFound, "no such game")
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Status != 404 {
		t.Errorf("errors.As failed: %v", err)
	}
	if err.Error() != "not_found: no such game" {
		t.Errorf("Error() = %q", err.Error())
	}
}
