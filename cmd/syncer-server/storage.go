package main

import (
	"context"
	"path/filepath"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
)

// openStorage checks the data folder's layout, opens the index (creating it
// on an empty folder) and replays security.log onto it. Nothing is served
// until this succeeded.
func openStorage(ctx context.Context, dir string) (*db.DB, error) {
	if _, err := blobstore.Open(dir); err != nil {
		return nil, err
	}
	idx, err := db.Open(ctx, filepath.Join(dir, blobstore.DBFile))
	if err != nil {
		return nil, err
	}
	if err := idx.ReplaySecurityLog(ctx, filepath.Join(dir, blobstore.SecurityLogFile)); err != nil {
		_ = idx.Close()
		return nil, err
	}
	return idx, nil
}
