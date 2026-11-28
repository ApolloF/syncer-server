package api

import (
	"encoding/json"
	"net/http"
)

// Error codes of the API (docs/design.md, "API"). They match the codes of
// the protocol package; once that package is on main these move there.
const (
	codeUnauthorized = "unauthorized"
	codeNotFound     = "not_found"
	codeInvalid      = "invalid"
	codeRateLimited  = "rate_limited"
	codeInternal     = "internal"
)

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// writeError answers {"error":{"code","message"}}.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, struct {
		Error apiError `json:"error"`
	}{apiError{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client went away; nothing to do
}
