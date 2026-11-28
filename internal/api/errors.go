package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/ApolloF/syncer-server/protocol"
)

// codeInternal is the code of a server fault. It is not a protocol code: a
// client treats it like any failed request with status 500.
const codeInternal = "internal"

// writeError answers {"error":{"code","message"}} with the code's status.
func writeError(w http.ResponseWriter, code, message string) {
	writeProtocolError(w, protocol.NewError(code, message))
}

func writeProtocolError(w http.ResponseWriter, e *protocol.Error) {
	status := e.Status
	if status == 0 {
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(protocol.EncodeError(e)) // the client went away; nothing to do
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client went away; nothing to do
}

// fail answers err: a *protocol.Error as itself, a body over its limit as
// too_large, anything else as a server fault.
func (a *API) fail(w http.ResponseWriter, err error) {
	var pe *protocol.Error
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &pe):
		writeProtocolError(w, pe)
	case errors.As(err, &tooBig):
		writeError(w, protocol.CodeTooLarge, "the request body is too large")
	default:
		a.internal(w, err)
	}
}

func (a *API) internal(w http.ResponseWriter, err error) {
	a.log.Error("request failed", "err", err)
	writeProtocolError(w, &protocol.Error{Status: http.StatusInternalServerError, Code: codeInternal, Message: "server error"})
}
