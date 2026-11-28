package protocol

import "time"

// The bodies and answers of the /api/v1 calls. Decoders ignore unknown
// fields, so both sides may add fields within /api/v1.

// APIVersion is the API version this package describes.
const APIVersion = 1

// Headers of the API.
const (
	// HeaderPurpose marks an upload that protects saves before a restore or
	// a take (PurposeProtect); it may use the quota's protect reserve.
	HeaderPurpose  = "X-Syncer-Purpose"
	PurposeProtect = "protect"
	// HeaderUploadOffset is the byte offset of a resumable upload: sent with
	// each PATCH, answered by HEAD and PATCH.
	HeaderUploadOffset = "Upload-Offset"
	// HeaderUploadLength is the full size of a resumable upload, answered by HEAD.
	HeaderUploadLength = "Upload-Length"
)

// ServerInfo is the answer of GET /server, the one call without a credential
// besides pairing.
type ServerInfo struct {
	Product   string    `json:"product"`
	Version   string    `json:"version"`
	API       []int     `json:"api"`
	Time      time.Time `json:"time"`
	MinClient string    `json:"minClient,omitempty"`
	Limits    Limits    `json:"limits"`
}

// Limits are what the server accepts.
type Limits struct {
	ManifestFiles int   `json:"manifestFiles"`
	ManifestBytes int64 `json:"manifestBytes"`
	FileBytes     int64 `json:"fileBytes"`
	PartBytes     int64 `json:"partBytes"` // largest request body
}

// DefaultLimits are the limits of this package's constants.
func DefaultLimits() Limits {
	return Limits{ManifestFiles: MaxManifestFiles, ManifestBytes: MaxManifestBytes, FileBytes: MaxFileBytes, PartBytes: PartBytes}
}

// PairRequest is the body of POST /pair.
type PairRequest struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	SyncthingID string `json:"syncthingId,omitempty"`
}

// Paired is the answer of POST /pair. The token is shown only here.
type Paired struct {
	Token string `json:"token"`
	PC    string `json:"pc"`
	User  string `json:"user"`
}

// Library is the answer of GET /library.
type Library struct {
	User      string    `json:"user"`
	PC        string    `json:"pc"` // the calling PC's id
	Quota     Quota     `json:"quota"`
	Retention Retention `json:"retention"`
	PCs       []PCInfo  `json:"pcs"`
	Time      time.Time `json:"time"` // the server's clock
}

// Quota is a library's storage in bytes. Used counts every stored blob and
// manifest and every pending upload, the trash and expired restore points
// included; Trash is the part only the trash and expired points hold.
type Quota struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
	Trash int64 `json:"trash"`
}

// Retention is a library's retention policy.
type Retention struct {
	KeepDays int `json:"keepDays"`
}

// PCInfo is one paired PC of a library.
type PCInfo struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	SyncthingID string    `json:"syncthingId,omitempty"`
	LastSeen    time.Time `json:"lastSeen,omitzero"`
}

// DeviceUpdate is the body of PATCH /device; a field left out is unchanged.
type DeviceUpdate struct {
	Name        *string `json:"name,omitempty"`
	SyncthingID *string `json:"syncthingId,omitempty"` // "" clears it
	AppVersion  *string `json:"appVersion,omitempty"`
}

// GameList is the answer of GET /games.
type GameList struct {
	Games []Game `json:"games"`
}

// Game is one game of a library, as GET /games lists it.
type Game struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Bytes   int64  `json:"bytes"` // content of its restore points, each blob once
	Trashed bool   `json:"trashed"`
	Heads   []Head `json:"heads"`
}

// Head is a PC's latest auto snapshot of a game.
type Head struct {
	PC          string    `json:"pc"`
	PCName      string    `json:"pcName"`
	SyncthingID string    `json:"syncthingId,omitempty"`
	Snapshot    string    `json:"snapshot"`
	Tree        string    `json:"tree"`
	SavedAt     time.Time `json:"savedAt"`
	CommittedAt time.Time `json:"committedAt"`
	CheckedAt   time.Time `json:"checkedAt,omitzero"` // the PC's last checkin that matched this head
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
}

// GameTree is a game's current tree on a PC, sent with POST /checkin.
type GameTree struct {
	ID   string `json:"id"`
	Tree string `json:"tree"`
}

// Checkin is the body of POST /checkin.
type Checkin struct {
	Games []GameTree `json:"games"`
}

// CheckinResult is the answer of POST /checkin: the games whose head for
// this PC has another tree, is missing, or that are in the trash.
type CheckinResult struct {
	Stale []string `json:"stale"`
}

// MaxCheckHashes is the most hashes one POST /blobs/check takes.
const MaxCheckHashes = 1000

// BlobCheck is the body of POST /blobs/check.
type BlobCheck struct {
	Hashes []string `json:"hashes"`
}

// BlobCheckResult is its answer: the hashes the library lacks (a blob
// marked corrupt counts as missing).
type BlobCheckResult struct {
	Missing []string `json:"missing"`
}

// NewUpload is the body of POST /uploads.
type NewUpload struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Upload is a resumable upload in progress.
type Upload struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
}

// Snapshot is one restore point as the API lists it, and the answer of a
// commit. Unchanged is set when an auto commit matched the PC's head and
// nothing was stored; the answer then describes that head.
type Snapshot struct {
	ID          string    `json:"id"`
	Game        string    `json:"game"`
	PC          string    `json:"pc"`
	PCName      string    `json:"pcName,omitempty"`
	Kind        string    `json:"kind"`
	Note        string    `json:"note,omitempty"`
	SavedAt     time.Time `json:"savedAt"`
	CommittedAt time.Time `json:"committedAt"`
	Tree        string    `json:"tree"`
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
	Pinned      bool      `json:"pinned,omitempty"`
	Copied      bool      `json:"copied,omitempty"`
	Unchanged   bool      `json:"unchanged,omitempty"`
}

// MaxSnapshotPage is the largest limit of GET /games/{id}/snapshots.
const MaxSnapshotPage = 200

// SnapshotPage is the answer of GET /games/{id}/snapshots, newest first.
// Next, when set, is the before= value of the next page.
type SnapshotPage struct {
	Snapshots []Snapshot `json:"snapshots"`
	Next      string     `json:"next,omitempty"`
}

// GameLabel is the body of PATCH /games/{id}.
type GameLabel struct {
	Label string `json:"label"`
}

// TrashResult is the answer of POST /games/{id}/trash. When another PC
// still backs the game up, Trashed is false, KeptBy names those PCs and
// only this PC's head was dropped.
type TrashResult struct {
	Trashed bool     `json:"trashed"`
	KeptBy  []string `json:"keptBy,omitempty"`
}

// CopyRequest is the body of POST /games/{id}/copy.
type CopyRequest struct {
	To string `json:"to"`
}

// CopyResult is its answer: how many restore points were added to To.
// Points copied by an earlier call are not added again.
type CopyResult struct {
	Copied int `json:"copied"`
}
