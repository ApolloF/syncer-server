package protocol

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// Error codes of the API. They are stable: a client may switch on them.
// New codes may be added within /api/v1, so a client must treat an unknown
// code like a failed request of that HTTP status.
const (
	CodeUnauthorized   = "unauthorized"
	CodeNotFound       = "not_found"
	CodeInvalid        = "invalid"
	CodeHashMismatch   = "hash_mismatch"
	CodeMissingBlobs   = "missing_blobs"
	CodeQuotaExceeded  = "quota_exceeded"
	CodeServerFull     = "server_full"
	CodeTooLarge       = "too_large"
	CodeRateLimited    = "rate_limited"
	CodeClientTooOld   = "client_too_old"
	CodeOffsetMismatch = "offset_mismatch"
)

// codeStatus is the HTTP status each code is sent with.
var codeStatus = map[string]int{
	CodeUnauthorized:   http.StatusUnauthorized,
	CodeNotFound:       http.StatusNotFound,
	CodeInvalid:        http.StatusBadRequest,
	CodeHashMismatch:   http.StatusUnprocessableEntity,
	CodeMissingBlobs:   http.StatusConflict,
	CodeQuotaExceeded:  http.StatusInsufficientStorage,
	CodeServerFull:     http.StatusInsufficientStorage,
	CodeTooLarge:       http.StatusRequestEntityTooLarge,
	CodeRateLimited:    http.StatusTooManyRequests,
	CodeClientTooOld:   http.StatusUpgradeRequired,
	CodeOffsetMismatch: http.StatusConflict,
}

// StatusFor returns the HTTP status of code, or 0 for a code this version
// does not know.
func StatusFor(code string) int {
	return codeStatus[code]
}

// Error is an API error. On the wire it is
// {"error":{"code","message","missing","minClient"}}; Status is the HTTP
// status and is not part of the body.
type Error struct {
	Status    int      `json:"-"`
	Code      string   `json:"code"`
	Message   string   `json:"message"`
	Missing   []string `json:"missing,omitempty"`   // missing_blobs: the hashes the server lacks
	MinClient string   `json:"minClient,omitempty"` // client_too_old: the oldest version it accepts
}

// NewError returns an Error for a known code with its HTTP status set. An
// unknown code gets status 0.
func NewError(code, message string) *Error {
	return &Error{Status: StatusFor(code), Code: code, Message: message}
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

type errorBody struct {
	Error *Error `json:"error"`
}

// EncodeError returns the JSON body the server sends for e.
func EncodeError(e *Error) []byte {
	b, err := json.Marshal(errorBody{Error: e})
	if err != nil {
		// Error holds only strings; Marshal cannot fail on it.
		panic(err)
	}
	return b
}

// DecodeError reads an error response. It never fails: a body that is not an
// error envelope (a proxy's error page, say) gives an Error with the HTTP
// status, no code and the body's first 200 bytes as message, so callers can
// always return what they got.
func DecodeError(status int, body []byte) *Error {
	var env errorBody
	if json.Unmarshal(body, &env) == nil && env.Error != nil && env.Error.Code != "" {
		env.Error.Status = status
		return env.Error
	}
	msg := string(body)
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return &Error{Status: status, Message: msg}
}
