// Package protocol holds what the Syncer Server and its clients must agree
// on: the manifest and its tree hash, the path and game id rules, and the
// error codes of the HTTP API.
//
// It is public and Syncer imports it, so it uses only the standard library
// (a test enforces this) and changes only additively within /api/v1.
//
// The shared test vectors in testdata/vectors.json are the specification in
// executable form; a client written elsewhere can run the same file.
package protocol
