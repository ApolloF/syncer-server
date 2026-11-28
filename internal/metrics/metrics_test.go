package metrics

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/internal/retention"
	"github.com/ApolloF/syncer-server/internal/scrub"
)

var ctx = context.Background()

// promtoolImage is the promtool the format check runs in: pinned by digest,
// so CI cannot change under us.
const promtoolImage = "prom/prometheus:v3.5.0@sha256:63805ebb8d2b3920190daf1cb14a60871b16fd38bed42b857a3182bc621f4996"

var now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

type fixture struct {
	t        *testing.T
	db       *db.DB
	store    *blobstore.Store
	counters *Counters
	src      Source
	free     func() (int64, bool, error)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	store, err := blobstore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(ctx, filepath.Join(dir, blobstore.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	f := &fixture{t: t, db: d, store: store, counters: NewCounters()}
	f.free = func() (int64, bool, error) { return 5 << 30, true, nil }
	lib := library.New(d, store, library.Options{
		Now:       func() time.Time { return now },
		FreeBytes: func() (int64, bool, error) { return f.free() },
	})
	job := retention.New(retention.Options{DB: d, Store: store, Library: lib, Now: func() time.Time { return now }})
	f.src = Source{DB: d, Library: lib, Retention: job, Version: "1.2.3"}
	return f
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(ctx, q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *fixture) user(id, name string, quota int64) {
	f.exec(`INSERT INTO users (id, name, role, quota_bytes, created) VALUES (?, ?, 'user', ?, 1)`, id, name, quota)
}

func (f *fixture) pc(id, user, name string, removed int) {
	f.exec(`INSERT INTO pcs (id, user, name, token_hash, created, removed) VALUES (?, ?, ?, ?, 1, ?)`, id, user, name, "hash-"+id, removed)
}

// sid is a snapshot id in the form the data folder accepts.
func sid(n int) string { return fmt.Sprintf("20261101T0000%02dZ-%08x", n, n) }

func (f *fixture) snapshot(id, user, pc string, committed int64, manifestBytes int64, expired, copied int) {
	f.exec(`INSERT INTO snapshots (id, user, game, pc, kind, saved_at, committed_at, tree, files, bytes, manifest_bytes, expired, copied)
		VALUES (?, ?, 'g', ?, 'auto', ?, ?, 't', 1, 1, ?, ?, ?)`, id, user, pc, committed, committed, manifestBytes, expired, copied)
}

func (f *fixture) blob(user, hash string, size int64, corrupt int) {
	f.exec(`INSERT INTO blobs (user, sha256, size, created, corrupt) VALUES (?, ?, ?, 1, ?)`, user, hash, size, corrupt)
}

func (f *fixture) scrape() string {
	f.t.Helper()
	rec := httptest.NewRecorder()
	Handler(f.counters, f.src).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		f.t.Fatalf("scrape: %d %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func (f *fixture) populate() {
	f.user("u1", "florian", 10<<30)
	f.user("u2", `the "quoted"\one`+"\nline", 1<<30)
	f.pc("p1", "u1", "Desk", 0)
	f.pc("p2", "u1", "Laptop", 0)
	f.pc("p3", "u1", "Gone", 1)
	f.pc("p4", "u1", "Laptop", 0) // a second PC with the same name
	f.pc("p5", "u2", "Quiet", 0)
	f.snapshot(sid(1), "u1", "p1", 1000, 10, 0, 0)
	f.snapshot(sid(2), "u1", "p1", 2000, 10, 0, 0)
	f.snapshot(sid(3), "u1", "p2", 1500, 10, 0, 0)
	f.snapshot(sid(4), "u1", "p3", 3000, 10, 0, 0)
	f.snapshot(sid(5), "u1", "p4", 1700, 10, 0, 0)
	f.snapshot(sid(6), "u1", "p1", 9000, 10, 0, 1) // a copy: not a backup by p1
	f.snapshot(sid(7), "u1", "p1", 500, 10, 1, 0)  // expired: no restore point, still counts for the quota
	f.blob("u1", strings.Repeat("a", 64), 1000, 0)
	f.blob("u1", strings.Repeat("b", 64), 2000, 1)
	f.blob("u2", strings.Repeat("c", 64), 300, 1)
}

func TestFactsFromTheIndex(t *testing.T) {
	f := newFixture(t)
	// the real jobs record their last runs; run them on the empty index so
	// they do not touch the rows below
	if _, err := scrub.Run(ctx, f.db, f.store, scrub.Options{Now: func() time.Time { return now.Add(-time.Hour) }}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.src.Retention.Run(ctx); err != nil {
		t.Fatal(err)
	}
	f.populate()
	f.counters.Request("GET /api/v1/games", 200)
	f.counters.Request("GET /api/v1/games", 200)
	f.counters.Request("PUT /api/v1/blobs/{sha256}", 507)
	f.counters.AuthFailure("login")
	got := f.scrape()
	for _, want := range []string{
		`syncer_http_requests_total{route="GET /api/v1/games",code="200"} 2`,
		`syncer_http_requests_total{route="PUT /api/v1/blobs/{sha256}",code="507"} 1`,
		`syncer_auth_failures_total{kind="login"} 1`,
		`syncer_library_bytes{user="florian"} 3070`, // 3000 blobs + 7 manifests of 10
		`syncer_library_quota_bytes{user="florian"} 10737418240`,
		`syncer_snapshots{user="florian"} 6`,
		`syncer_library_bytes{user="the \"quoted\"\\one\nline"} 300`,
		`syncer_snapshots{user="the \"quoted\"\\one\nline"} 0`,
		`syncer_pc_last_backup_timestamp_seconds{user="florian",pc="Desk"} 2000`,
		`syncer_pc_last_backup_timestamp_seconds{user="florian",pc="Laptop"} 1700`,
		`syncer_scrub_last_success_timestamp_seconds ` + itoa(now.Add(-time.Hour).Unix()),
		`syncer_corrupt_blobs 2`,
		`syncer_retention_last_run_timestamp_seconds ` + itoa(now.Unix()),
		`syncer_disk_free_bytes 5368709120`,
		`syncer_build_info{version="1.2.3"} 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, not := range []string{`pc="Gone"`, `pc="Quiet"`} {
		if strings.Contains(got, not) {
			t.Errorf("%s must not have a sample", not)
		}
	}
	if n := strings.Count(got, `pc="Laptop"`); n != 1 {
		t.Errorf("two PCs named Laptop gave %d samples, want one (a repeated series fails the scrape)", n)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestNothingRunYetReadsZero(t *testing.T) {
	f := newFixture(t)
	f.free = func() (int64, bool, error) { return 0, false, nil }
	got := f.scrape()
	for _, want := range []string{
		"syncer_scrub_last_success_timestamp_seconds 0\n",
		"syncer_retention_last_run_timestamp_seconds 0\n",
		"syncer_corrupt_blobs 0\n",
		`syncer_build_info{version="1.2.3"} 1` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(got, "\nsyncer_disk_free_bytes ") {
		t.Error("an unknown disk size must not be reported as a number")
	}
}

func TestEveryNamedMetricIsListed(t *testing.T) {
	f := newFixture(t)
	f.populate()
	f.counters.Request("GET /healthz", 200)
	f.counters.AuthFailure("token")
	got := f.scrape()
	for _, name := range []string{
		"syncer_http_requests_total", "syncer_auth_failures_total", "syncer_library_bytes", "syncer_library_quota_bytes",
		"syncer_snapshots", "syncer_pc_last_backup_timestamp_seconds", "syncer_scrub_last_success_timestamp_seconds",
		"syncer_corrupt_blobs", "syncer_retention_last_run_timestamp_seconds", "syncer_disk_free_bytes", "syncer_build_info",
	} {
		if !strings.Contains(got, "# TYPE "+name+" ") || !strings.Contains(got, "\n"+name) {
			t.Errorf("%s is not listed", name)
		}
	}
}

func TestOnlyMetricsIsServed(t *testing.T) {
	f := newFixture(t)
	h := Handler(f.counters, f.src)
	for _, c := range []struct{ method, path string }{{"GET", "/"}, {"GET", "/healthz"}, {"GET", "/api/v1/server"}, {"POST", "/metrics"}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s answered %d", c.method, c.path, rec.Code)
		}
	}
}

func TestAScrapeThatCannotReadFails(t *testing.T) {
	f := newFixture(t)
	f.free = func() (int64, bool, error) { return 0, false, io.ErrUnexpectedEOF }
	rec := httptest.NewRecorder()
	Handler(f.counters, f.src).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 so the scraper's up turns 0", rec.Code)
	}
}

func TestLogHandlerCountsAuthFailedLines(t *testing.T) {
	c := NewCounters()
	var buf bytes.Buffer
	log := slog.New(c.LogHandler(slog.NewJSONHandler(&buf, nil))).With("component", "x")
	log.Warn("auth_failed", "kind", "login", "addr", "192.0.2.1", "user", "a", "reason", "bad_password")
	log.Warn("auth_failed", "kind", "login", "addr", "192.0.2.1", "user", "a", "reason", "locked")
	log.Warn("auth_failed", "kind", "token", "addr", "192.0.2.1", "user", "", "reason", "bad_token")
	log.Info("request", "kind", "login")
	if n := strings.Count(buf.String(), "auth_failed"); n != 3 {
		t.Fatalf("%d lines written, want 3", n)
	}
	var out strings.Builder
	if err := write(&out, c.families()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`syncer_auth_failures_total{kind="login"} 2`, `syncer_auth_failures_total{kind="token"} 1`} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}

// TestPromtoolAccepts runs the scrape through promtool, in a pinned
// prom/prometheus image. It needs docker and is skipped without it; CI's
// runners have it.
func TestPromtoolAccepts(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	f := newFixture(t)
	f.populate()
	f.counters.Request("GET /api/v1/games", 200)
	f.counters.AuthFailure("login")
	body := f.scrape()
	cmd := exec.Command("docker", "run", "--rm", "-i", "--entrypoint", "promtool", promtoolImage, "check", "metrics")
	cmd.Stdin = strings.NewReader(body)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if os.Getenv("CI") == "" && strings.Contains(string(out), "Cannot connect") {
			t.Skip("docker is not running")
		}
		t.Fatalf("promtool check metrics: %v\n%s\nfor:\n%s", err, out, body)
	}
}
