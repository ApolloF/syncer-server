// Package client is the Go client of the Syncer Server's PC API (/api/v1).
// Syncer imports it, so it uses only the standard library and package
// protocol (a test in package protocol enforces this).
//
// It is transport only: it never walks folders, hashes a save folder or
// decides what to back up. The caller hands it hashes, openers for file
// content and manifests, and gets protocol types and *protocol.Error back.
//
// Every call is retried with a backoff when the network fails or the server
// answers 408, 429, 500, 502, 503 or 504; an answer with another error status
// is final. A resumable upload continues from the offset the server holds and
// a download continues from its ".part" file. Redirects are never followed, so
// the token cannot be sent to another host.
package client
