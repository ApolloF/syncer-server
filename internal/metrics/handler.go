package metrics

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/internal/retention"
	"github.com/ApolloF/syncer-server/internal/scrub"
)

// Source is where the facts come from at a scrape.
type Source struct {
	DB        *db.DB
	Library   *library.Service
	Retention *retention.Job
	Version   string
	Logger    *slog.Logger // nil discards
}

// Handler serves the metrics at GET /metrics. It belongs on a listener of
// its own, never the public one. A scrape that cannot read a fact answers
// 500, so the scraper's "up" turns 0 instead of a gap passing as a number.
func Handler(c *Counters, s Source) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		facts, err := s.facts(ctx)
		if err != nil {
			if s.Logger != nil {
				s.Logger.Error("metrics scrape failed", "err", err)
			}
			http.Error(w, "a metric could not be read", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = write(w, append(c.families(), facts...)) // the scraper went away; nothing to do
	})
	return mux
}

func gauge(name, help string, samples ...sample) family {
	return family{name: name, help: help, typ: "gauge", samples: samples}
}

// facts reads everything that is not a counter.
func (s Source) facts(ctx context.Context) ([]family, error) {
	users, err := s.users(ctx)
	if err != nil {
		return nil, err
	}
	snaps, err := s.snapshots(ctx)
	if err != nil {
		return nil, err
	}
	var bytes, quota, count []sample
	for _, u := range users {
		used, limit, err := s.Library.Usage(ctx, u.id)
		if err != nil {
			return nil, fmt.Errorf("usage of %s: %w", u.id, err)
		}
		l := []label{{"user", u.name}}
		bytes = append(bytes, sample{l, used})
		quota = append(quota, sample{l, limit})
		count = append(count, sample{l, snaps[u.id]})
	}
	lastBackup, err := s.lastBackups(ctx)
	if err != nil {
		return nil, err
	}
	var corrupt int64
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE corrupt = 1`).Scan(&corrupt); err != nil {
		return nil, err
	}
	scrubbed, err := scrub.LastRun(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	retained, err := s.Retention.LastRun(ctx)
	if err != nil {
		return nil, err
	}
	var disk []sample
	if free, ok, err := s.Library.DiskFree(); err != nil {
		return nil, err
	} else if ok {
		disk = append(disk, sample{nil, free})
	}
	return []family{
		gauge("syncer_library_bytes", "Bytes a library uses against its quota: blobs, manifests and pending uploads, trash included.", bytes...),
		gauge("syncer_library_quota_bytes", "A library's quota in bytes.", quota...),
		gauge("syncer_snapshots", "Restore points a library holds, expired ones not counted.", count...),
		gauge("syncer_pc_last_backup_timestamp_seconds", "Unix time of a PC's last commit; PCs that never backed up have no sample.", lastBackup...),
		gauge("syncer_scrub_last_success_timestamp_seconds", "Unix time the last scrub finished; 0 when none has.", sample{nil, unixOrZero(scrubbed)}),
		gauge("syncer_corrupt_blobs", "Blobs the scrub marked corrupt and no PC has uploaded again.", sample{nil, corrupt}),
		gauge("syncer_retention_last_run_timestamp_seconds", "Unix time the last retention run finished; 0 when none has.", sample{nil, unixOrZero(retained)}),
		gauge("syncer_disk_free_bytes", "Free bytes on the data folder's disk.", disk...),
		gauge("syncer_build_info", "The running version; the value is always 1.", sample{[]label{{"version", s.Version}}, 1}),
	}, nil
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

type user struct{ id, name string }

func (s Source) users(ctx context.Context) ([]user, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name FROM users ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []user
	for rows.Next() {
		var u user
		if err := rows.Scan(&u.id, &u.name); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s Source) snapshots(ctx context.Context) (map[string]int64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT user, count(*) FROM snapshots WHERE expired = 0 GROUP BY user`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// lastBackups is the newest commit of every PC that is still paired. A copy
// of a game keeps its source's time and is not a backup by the copier, so
// copies do not count. Two PCs of one user may share a name; they get one
// sample, the newer, since a repeated series would fail the whole scrape.
func (s Source) lastBackups(ctx context.Context) ([]sample, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT u.name, p.name, max(s.committed_at)
		FROM snapshots s JOIN pcs p ON p.id = s.pc JOIN users u ON u.id = p.user
		WHERE p.removed = 0 AND s.copied = 0
		GROUP BY p.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	newest := map[[2]string]int64{}
	for rows.Next() {
		var u, pc string
		var at sql.NullInt64
		if err := rows.Scan(&u, &pc, &at); err != nil {
			return nil, err
		}
		k := [2]string{u, pc}
		if at.Int64 > newest[k] {
			newest[k] = at.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]sample, 0, len(newest))
	for k, at := range newest {
		out = append(out, sample{[]label{{"user", k[0]}, {"pc", k[1]}}, at})
	}
	sort.Slice(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out, rows.Err()
}
