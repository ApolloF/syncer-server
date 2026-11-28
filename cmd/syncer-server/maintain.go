package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/config"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/scrub"
)

// maintainEvery is how often the server looks for due background work.
const maintainEvery = time.Hour

// maintain runs at start and every hour until ctx ends: the nightly copy of
// the database (once per UTC day, never replacing that day's copy, and only
// once there is a user) and the weekly scrub when it is due.
func maintain(ctx context.Context, idx *db.DB, store *blobstore.Store, cfg config.Config, log *slog.Logger) {
	m := maintainer{idx: idx, store: store, cfg: cfg, log: log, now: time.Now}
	t := time.NewTicker(maintainEvery)
	defer t.Stop()
	for {
		m.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type maintainer struct {
	idx      *db.DB
	store    *blobstore.Store
	cfg      config.Config
	log      *slog.Logger
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error // nil sleeps for real
	copiedOn string                                     // UTC date of the last database copy
}

func (m *maintainer) tick(ctx context.Context) {
	now := m.now()
	if day := now.UTC().Format("20060102"); day != m.copiedOn {
		p, made, err := m.idx.Backup(ctx, filepath.Join(m.cfg.DataDir, blobstore.DBBackupsDir), now)
		switch {
		case errors.Is(err, db.ErrNoUsers):
			// Tried again every hour until the admin is set up.
		case err != nil:
			m.log.Error("database copy failed", "err", err)
		case made:
			m.copiedOn = day
			m.log.Info("database copied", "path", p)
		default:
			m.copiedOn = day
			m.log.Info("database copy of today kept", "path", p)
		}
	}
	due, err := scrub.Due(ctx, m.idx, now)
	if err != nil {
		m.log.Error("scrub: reading the last run failed", "err", err)
		return
	}
	if !due {
		return
	}
	if _, err := scrub.Run(ctx, m.idx, m.store, scrub.Options{MBPS: m.cfg.ScrubMBPS, Logger: m.log, Now: m.now, Sleep: m.sleep}); err != nil && ctx.Err() == nil {
		m.log.Error("scrub failed", "err", err)
	}
}
