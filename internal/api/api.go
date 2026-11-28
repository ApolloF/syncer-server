// Package api is the JSON API under /api/v1 that Syncer talks to.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/ApolloF/syncer-server/internal/auth"
)

// API serves /api/v1.
type API struct {
	auth *auth.Service
	log  *slog.Logger
}

// New returns the API on top of the auth service.
func New(svc *auth.Service, log *slog.Logger) *API {
	return &API{auth: svc, log: orDiscard(log)}
}

// route is one entry of the route table. Every route runs inside the
// library middleware unless public is set, which only GET /server and
// POST /pair may be (api_test.go walks the table and checks).
type route struct {
	pattern string
	public  bool
	handler http.HandlerFunc
}

func (a *API) routes() []route {
	return []route{
		{pattern: "POST /api/v1/pair", public: true, handler: a.pair},
		{pattern: "DELETE /api/v1/device", handler: a.unpair},
	}
}

// Handler serves the route table; any other path under /api/v1 is 404.
func (a *API) Handler() http.Handler { return a.mux(a.routes()) }

func (a *API) mux(routes []route) http.Handler {
	mux := http.NewServeMux()
	for _, rt := range routes {
		var h http.Handler = rt.handler
		if !rt.public {
			h = library(a.auth, a.log, h)
		}
		mux.Handle(rt.pattern, h)
	}
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, codeNotFound, "no such call")
	})
	return mux
}

// pairRequest and pairResponse are the body and answer of POST /pair.
// Until the protocol package has them they are defined here.
type pairRequest struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	SyncthingID string `json:"syncthingId"`
}

type pairResponse struct {
	Token string `json:"token"`
	PC    string `json:"pc"`
	User  string `json:"user"`
}

const maxPairBody = 4 << 10

func (a *API) pair(w http.ResponseWriter, r *http.Request) {
	var req pairRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, codeInvalid, "the body is not a pairing request")
		return
	}
	p, err := a.auth.Pair(r.Context(), clientAddr(r), req.Code, auth.Device{Name: req.Name, SyncthingID: req.SyncthingID})
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, pairResponse{Token: p.Token, PC: p.PCID, User: p.UserName})
	case errors.Is(err, auth.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, codeRateLimited, "too many tries: wait a minute")
	case errors.Is(err, auth.ErrBadCode):
		writeError(w, http.StatusUnauthorized, codeUnauthorized, "the pairing link is wrong, used or expired: make a new one on the server's PCs page")
	case errors.Is(err, auth.ErrInvalid):
		writeError(w, http.StatusBadRequest, codeInvalid, err.Error())
	default:
		a.internal(w, err)
	}
}

// unpair is DELETE /device: the PC removes itself.
func (a *API) unpair(w http.ResponseWriter, r *http.Request) {
	pc, ok := LibraryOf(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, codeUnauthorized, "this needs a PC token")
		return
	}
	err := a.auth.RemovePC(r.Context(), clientAddr(r), pc.UserID, pc.ID, "self")
	if err != nil && !errors.Is(err, auth.ErrNotFound) {
		a.internal(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) internal(w http.ResponseWriter, err error) {
	a.log.Error("request failed", "err", err)
	writeError(w, http.StatusInternalServerError, codeInternal, "server error")
}
