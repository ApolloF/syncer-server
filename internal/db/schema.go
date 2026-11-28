package db

// SchemaVersion is the schema this server creates and reads; it is kept in
// meta under "schema_version".
const SchemaVersion = 1

// schemaV1 is the index of docs/design.md ("Schema v1"). Ids are random text,
// times are unix seconds, 0 means "not set" for optional times, booleans are
// 0 or 1. A user whose pw_hash is empty cannot sign in.
const schemaV1 = `
CREATE TABLE users (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE COLLATE NOCASE,
	pw_hash     TEXT NOT NULL DEFAULT '',
	role        TEXT NOT NULL CHECK (role IN ('admin', 'user')),
	quota_bytes INTEGER NOT NULL,
	keep_days   INTEGER NOT NULL DEFAULT 30,
	created     INTEGER NOT NULL,
	pw_changed  INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE sessions (
	hash    TEXT PRIMARY KEY,
	user    TEXT NOT NULL,
	csrf    TEXT NOT NULL,
	created INTEGER NOT NULL,
	seen    INTEGER NOT NULL
) STRICT;
CREATE INDEX sessions_user ON sessions (user);

CREATE TABLE invites (
	hash    TEXT PRIMARY KEY,
	user    TEXT NOT NULL,
	expires INTEGER NOT NULL,
	used    INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE pair_codes (
	hash    TEXT PRIMARY KEY,
	user    TEXT NOT NULL,
	expires INTEGER NOT NULL,
	used    INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE pcs (
	id           TEXT PRIMARY KEY,
	user         TEXT NOT NULL,
	name         TEXT NOT NULL,
	syncthing_id TEXT NOT NULL DEFAULT '',
	token_hash   TEXT NOT NULL UNIQUE,
	app_version  TEXT NOT NULL DEFAULT '',
	created      INTEGER NOT NULL,
	seen         INTEGER NOT NULL DEFAULT 0,
	removed      INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX pcs_user ON pcs (user);

CREATE TABLE games (
	user    TEXT NOT NULL,
	id      TEXT NOT NULL,
	key     TEXT NOT NULL,
	label   TEXT NOT NULL DEFAULT '',
	trashed INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (user, id),
	UNIQUE (user, key)
) STRICT;

CREATE TABLE snapshots (
	id           TEXT PRIMARY KEY,
	user         TEXT NOT NULL,
	game         TEXT NOT NULL,
	pc           TEXT NOT NULL,
	kind         TEXT NOT NULL CHECK (kind IN ('auto', 'protect')),
	note         TEXT NOT NULL DEFAULT '',
	saved_at     INTEGER NOT NULL,
	committed_at INTEGER NOT NULL,
	tree         TEXT NOT NULL,
	files        INTEGER NOT NULL,
	bytes        INTEGER NOT NULL,
	client_ref   TEXT,
	pinned       INTEGER NOT NULL DEFAULT 0,
	pin_reason   TEXT NOT NULL DEFAULT '',
	copied       INTEGER NOT NULL DEFAULT 0,
	expired      INTEGER NOT NULL DEFAULT 0,
	manifest_bytes INTEGER NOT NULL DEFAULT 0,
	UNIQUE (pc, client_ref)
) STRICT;
CREATE INDEX snapshots_game ON snapshots (user, game, committed_at);

CREATE TABLE heads (
	user     TEXT NOT NULL,
	game     TEXT NOT NULL,
	pc       TEXT NOT NULL,
	snapshot TEXT NOT NULL,
	checked  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (user, game, pc)
) STRICT;

CREATE TABLE snapshot_blobs (
	snapshot TEXT NOT NULL,
	sha256   TEXT NOT NULL,
	PRIMARY KEY (snapshot, sha256)
) STRICT, WITHOUT ROWID;
CREATE INDEX snapshot_blobs_sha256 ON snapshot_blobs (sha256);

CREATE TABLE blobs (
	user               TEXT NOT NULL,
	sha256             TEXT NOT NULL,
	size               INTEGER NOT NULL,
	created            INTEGER NOT NULL,
	unreferenced_since INTEGER NOT NULL DEFAULT 0,
	corrupt            INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (user, sha256)
) STRICT, WITHOUT ROWID;

CREATE TABLE uploads (
	id      TEXT PRIMARY KEY,
	user    TEXT NOT NULL,
	pc      TEXT NOT NULL,
	sha256  TEXT NOT NULL,
	size    INTEGER NOT NULL,
	offset  INTEGER NOT NULL DEFAULT 0,
	protect INTEGER NOT NULL DEFAULT 0,
	created INTEGER NOT NULL,
	UNIQUE (pc, sha256)
) STRICT;

CREATE TABLE audit (
	at     INTEGER NOT NULL,
	user   TEXT NOT NULL DEFAULT '',
	pc     TEXT NOT NULL DEFAULT '',
	addr   TEXT NOT NULL DEFAULT '',
	event  TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX audit_at ON audit (at);

CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
) STRICT;
`
