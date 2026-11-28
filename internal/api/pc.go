package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/protocol"
)

// The handlers of the calls a PC token may make. Each gets its library
// from caller, which reads what the library middleware derived from the
// token, never from the request.

// maxSmallBody bounds a JSON body that holds a few fields or hashes.
const maxSmallBody = 256 << 10

func caller(w http.ResponseWriter, r *http.Request) (library.Caller, bool) {
	pc, ok := LibraryOf(r)
	if !ok {
		writeError(w, protocol.CodeUnauthorized, "this needs a PC token")
		return library.Caller{}, false
	}
	return library.Caller{User: pc.UserID, PC: pc.ID}, true
}

// decode reads a JSON body of at most limit bytes into v; unknown fields
// are ignored.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
	var tooBig *http.MaxBytesError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &tooBig):
		return protocol.NewError(protocol.CodeTooLarge, "the request body is too large")
	default:
		return protocol.NewError(protocol.CodeInvalid, "the body is not the JSON this call takes")
	}
}

func protectPurpose(r *http.Request) bool {
	return r.Header.Get(protocol.HeaderPurpose) == protocol.PurposeProtect
}

func (a *API) library(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	lib, err := a.lib.Info(r.Context(), c)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lib)
}

func (a *API) updateDevice(w http.ResponseWriter, r *http.Request) {
	pc, ok := LibraryOf(r)
	if !ok {
		writeError(w, protocol.CodeUnauthorized, "this needs a PC token")
		return
	}
	var req protocol.DeviceUpdate
	if err := decode(w, r, maxSmallBody, &req); err != nil {
		a.fail(w, err)
		return
	}
	err := a.auth.UpdatePC(r.Context(), clientAddr(r), pc.UserID, pc.ID,
		auth.DeviceUpdate{Name: req.Name, SyncthingID: req.SyncthingID, AppVersion: req.AppVersion})
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, auth.ErrInvalid):
		writeError(w, protocol.CodeInvalid, err.Error())
	case errors.Is(err, auth.ErrNotFound):
		writeError(w, protocol.CodeUnauthorized, "this PC is not paired with the server")
	default:
		a.internal(w, err)
	}
}

// unpair is DELETE /device: the PC removes itself.
func (a *API) unpair(w http.ResponseWriter, r *http.Request) {
	pc, ok := LibraryOf(r)
	if !ok {
		writeError(w, protocol.CodeUnauthorized, "this needs a PC token")
		return
	}
	err := a.auth.RemovePC(r.Context(), clientAddr(r), pc.UserID, pc.ID, "self")
	if err != nil && !errors.Is(err, auth.ErrNotFound) {
		a.internal(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) games(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	games, err := a.lib.Games(r.Context(), c)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, protocol.GameList{Games: games})
}

func (a *API) checkin(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	var req protocol.Checkin
	if err := decode(w, r, protocol.PartBytes, &req); err != nil {
		a.fail(w, err)
		return
	}
	stale, err := a.lib.Checkin(r.Context(), c, req.Games)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, protocol.CheckinResult{Stale: stale})
}

func (a *API) checkBlobs(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	var req protocol.BlobCheck
	if err := decode(w, r, maxSmallBody, &req); err != nil {
		a.fail(w, err)
		return
	}
	missing, err := a.lib.Missing(r.Context(), c, req.Hashes)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, protocol.BlobCheckResult{Missing: missing})
}

func (a *API) putBlob(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	body := http.MaxBytesReader(w, r.Body, protocol.PartBytes)
	if err := a.lib.PutBlob(r.Context(), c, r.PathValue("sha256"), r.ContentLength, protectPurpose(r), body); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) getBlob(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	hash := r.PathValue("sha256")
	f, err := a.lib.OpenBlob(r.Context(), c, hash)
	if err != nil {
		a.fail(w, err)
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", `"`+hash+`"`)
	http.ServeContent(w, r, "", time.Time{}, f)
}

func writeUpload(w http.ResponseWriter, status int, u protocol.Upload) {
	w.Header().Set(protocol.HeaderUploadOffset, strconv.FormatInt(u.Offset, 10))
	writeJSON(w, status, u)
}

func (a *API) startUpload(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	var req protocol.NewUpload
	if err := decode(w, r, maxSmallBody, &req); err != nil {
		a.fail(w, err)
		return
	}
	u, created, err := a.lib.StartUpload(r.Context(), c, req.SHA256, req.Size, protectPurpose(r))
	if err != nil {
		a.fail(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeUpload(w, status, u)
}

// uploadStatus is HEAD /uploads/{id}: where the next part starts.
func (a *API) uploadStatus(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	u, err := a.lib.Upload(r.Context(), c, r.PathValue("id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set(protocol.HeaderUploadOffset, strconv.FormatInt(u.Offset, 10))
	w.Header().Set(protocol.HeaderUploadLength, strconv.FormatInt(u.Size, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

func (a *API) appendUpload(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	offset, err := strconv.ParseInt(r.Header.Get(protocol.HeaderUploadOffset), 10, 64)
	if err != nil || offset < 0 {
		writeError(w, protocol.CodeInvalid, "a part needs an Upload-Offset header")
		return
	}
	body := http.MaxBytesReader(w, r.Body, protocol.PartBytes)
	u, err := a.lib.AppendUpload(r.Context(), c, r.PathValue("id"), offset, r.ContentLength, body)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeUpload(w, http.StatusOK, u)
}

func (a *API) commit(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	if r.ContentLength > protocol.MaxManifestBytes {
		writeError(w, protocol.CodeTooLarge, "the manifest is larger than the limit")
		return
	}
	m, err := protocol.DecodeManifest(http.MaxBytesReader(w, r.Body, protocol.MaxManifestBytes+1))
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, protocol.ErrManifestTooLarge) || errors.As(err, &tooBig):
		writeError(w, protocol.CodeTooLarge, "the manifest is larger than the limit")
		return
	case err != nil:
		writeError(w, protocol.CodeInvalid, err.Error())
		return
	}
	snap, created, err := a.lib.Commit(r.Context(), c, r.PathValue("id"), m)
	if err != nil {
		a.fail(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, snap)
}

func (a *API) snapshots(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	limit := library.DefaultSnapshotPage
	if s := r.URL.Query().Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			writeError(w, protocol.CodeInvalid, "limit is not a number")
			return
		}
		limit = n
	}
	page, err := a.lib.Snapshots(r.Context(), c, r.PathValue("id"), r.URL.Query().Get("before"), limit)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (a *API) manifest(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	data, err := a.lib.Manifest(r.Context(), c, r.PathValue("sid"))
	if err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data) // the client went away; nothing to do
}

func (a *API) setLabel(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	var req protocol.GameLabel
	if err := decode(w, r, maxSmallBody, &req); err != nil {
		a.fail(w, err)
		return
	}
	if err := a.lib.SetLabel(r.Context(), c, r.PathValue("id"), req.Label); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) trash(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	res, err := a.lib.Trash(r.Context(), c, r.PathValue("id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *API) copyGame(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	var req protocol.CopyRequest
	if err := decode(w, r, maxSmallBody, &req); err != nil {
		a.fail(w, err)
		return
	}
	res, err := a.lib.Copy(r.Context(), c, r.PathValue("id"), req.To)
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *API) pin(w http.ResponseWriter, r *http.Request) {
	c, ok := caller(w, r)
	if !ok {
		return
	}
	if err := a.lib.Pin(r.Context(), c, r.PathValue("sid")); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
