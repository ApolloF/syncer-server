// Package api is the JSON API under /api/v1 that Syncer talks to.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// DefaultMinClient is the oldest Syncer version the API serves.
const DefaultMinClient = "1.0.0"

// Options configures the API.
type Options struct {
	Auth    *auth.Service
	Library *library.Service
	Logger  *slog.Logger // nil discards
	// Version is the server's version, shown by GET /server.
	Version string
	// MinClient is the oldest Syncer version served; "" is DefaultMinClient.
	MinClient string
	Now       func() time.Time // nil is time.Now
}

// API serves /api/v1.
type API struct {
	auth      *auth.Service
	lib       *library.Service
	log       *slog.Logger
	version   string
	minClient version
	now       func() time.Time
}

// New returns the API.
func New(o Options) *API {
	a := &API{auth: o.Auth, lib: o.Library, log: orDiscard(o.Logger), version: o.Version, now: o.Now}
	minClient := o.MinClient
	if minClient == "" {
		minClient = DefaultMinClient
	}
	v, ok := parseVersion(minClient)
	if !ok {
		panic("api: MinClient " + minClient + " is not a version")
	}
	a.minClient = v
	if a.version == "" {
		a.version = "dev"
	}
	if a.now == nil {
		a.now = time.Now
	}
	return a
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
		{pattern: "GET /api/v1/server", public: true, handler: a.server},
		{pattern: "POST /api/v1/pair", public: true, handler: a.pair},
		{pattern: "GET /api/v1/library", handler: a.library},
		{pattern: "PATCH /api/v1/device", handler: a.updateDevice},
		{pattern: "DELETE /api/v1/device", handler: a.unpair},
		{pattern: "GET /api/v1/games", handler: a.games},
		{pattern: "POST /api/v1/checkin", handler: a.checkin},
		{pattern: "POST /api/v1/blobs/check", handler: a.checkBlobs},
		{pattern: "PUT /api/v1/blobs/{sha256}", handler: a.putBlob},
		{pattern: "GET /api/v1/blobs/{sha256}", handler: a.getBlob},
		{pattern: "POST /api/v1/uploads", handler: a.startUpload},
		{pattern: "HEAD /api/v1/uploads/{id}", handler: a.uploadStatus},
		{pattern: "PATCH /api/v1/uploads/{id}", handler: a.appendUpload},
		{pattern: "POST /api/v1/games/{id}/snapshots", handler: a.commit},
		{pattern: "GET /api/v1/games/{id}/snapshots", handler: a.snapshots},
		{pattern: "GET /api/v1/snapshots/{sid}", handler: a.manifest},
		{pattern: "PATCH /api/v1/games/{id}", handler: a.setLabel},
		{pattern: "POST /api/v1/games/{id}/trash", handler: a.trash},
		{pattern: "POST /api/v1/games/{id}/copy", handler: a.copyGame},
		{pattern: "POST /api/v1/snapshots/{sid}/pin", handler: a.pin},
	}
}

// Handler serves the route table; any other path under /api/v1 is 404.
func (a *API) Handler() http.Handler { return a.mux(a.routes()) }

func (a *API) mux(routes []route) http.Handler {
	mux := http.NewServeMux()
	for _, rt := range routes {
		var h http.Handler = rt.handler
		if !rt.public {
			h = requireLibrary(a.auth, a.log, h)
		}
		if rt.pattern != "GET /api/v1/server" {
			h = a.clientCheck(h)
		}
		mux.Handle(rt.pattern, h)
	}
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, protocol.CodeNotFound, "no such call")
	})
	return mux
}

// server is GET /server: what the server is and accepts, and its clock.
func (a *API) server(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, protocol.ServerInfo{
		Product:   "syncer-server",
		Version:   a.version,
		API:       []int{protocol.APIVersion},
		Time:      a.now().UTC().Truncate(time.Second),
		MinClient: a.minClient.String(),
		Limits:    protocol.DefaultLimits(),
	})
}

const maxPairBody = 4 << 10

func (a *API) pair(w http.ResponseWriter, r *http.Request) {
	var req protocol.PairRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairBody)).Decode(&req); err != nil {
		writeError(w, protocol.CodeInvalid, "the body is not a pairing request")
		return
	}
	p, err := a.auth.Pair(r.Context(), clientAddr(r), req.Code, auth.Device{Name: req.Name, SyncthingID: req.SyncthingID})
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, protocol.Paired{Token: p.Token, PC: p.PCID, User: p.UserName})
	case errors.Is(err, auth.ErrRateLimited):
		writeError(w, protocol.CodeRateLimited, "too many tries: wait a minute")
	case errors.Is(err, auth.ErrBadCode):
		writeError(w, protocol.CodeUnauthorized, "the pairing link is wrong, used or expired: make a new one on the server's PCs page")
	case errors.Is(err, auth.ErrInvalid):
		writeError(w, protocol.CodeInvalid, err.Error())
	default:
		a.internal(w, err)
	}
}
