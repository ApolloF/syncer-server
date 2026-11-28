// Command syncer-server is the Syncer backup server.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/auth"
	"github.com/ApolloF/syncer-server/internal/blobstore"
	"github.com/ApolloF/syncer-server/internal/config"
	"github.com/ApolloF/syncer-server/internal/db"
	"github.com/ApolloF/syncer-server/internal/library"
	"github.com/ApolloF/syncer-server/internal/metrics"
	"github.com/ApolloF/syncer-server/internal/retention"
	"github.com/ApolloF/syncer-server/internal/web"
)

var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, lookup func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "version":
		fmt.Fprintln(stdout, version)
		return 0
	case "serve":
		cfg, err := config.Load(lookup)
		if err != nil {
			fmt.Fprintln(stderr, "syncer-server:", err)
			return 1
		}
		if err := serve(cfg); err != nil {
			fmt.Fprintln(stderr, "syncer-server:", err)
			return 1
		}
		return 0
	case "verify":
		repair := false
		for _, a := range args[1:] {
			if a != "--repair" {
				fmt.Fprintf(stderr, "syncer-server: verify takes only --repair, not %q\n", a)
				return 2
			}
			repair = true
		}
		return verify(context.Background(), dataDir(lookup), repair, stdout, stderr)
	case "rebuild-index":
		if len(args) > 1 {
			fmt.Fprintln(stderr, "syncer-server: rebuild-index takes no arguments")
			return 2
		}
		return rebuildIndex(context.Background(), dataDir(lookup), stdout, stderr)
	case "user":
		if len(args) != 3 || args[1] != "reset-password" {
			fmt.Fprintln(stderr, "syncer-server: usage: user reset-password <name> (the password comes on stdin)")
			return 2
		}
		return resetPassword(context.Background(), dataDir(lookup), args[2], stdin, stdout, stderr)
	case "healthcheck":
		listen, _ := lookup("SYNCER_LISTEN")
		if err := healthcheck(listen); err != nil {
			fmt.Fprintln(stderr, "unhealthy:", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "syncer-server: unknown command %q\n", cmd)
		return 2
	}
}

func newHandler(apiHandler, webHandler http.Handler, ready ...readyCheck) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", apiHandler)
	mux.Handle("/", webHandler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	mux.Handle("GET /readyz", readyz(ready...))
	return mux
}

func serve(cfg config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	idx, store, err := openStorage(ctx, cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = idx.Close() }()
	counters := metrics.NewCounters()
	log := slog.New(counters.LogHandler(slog.NewJSONHandler(os.Stdout, nil)))
	svc, err := auth.New(idx, auth.Options{
		PublicURL:   cfg.PublicURL,
		SecurityLog: db.NewSecurityLog(filepath.Join(cfg.DataDir, blobstore.SecurityLogFile)),
		SetupToken:  cfg.SetupToken,
		Logger:      log,
	})
	if err != nil {
		return err
	}
	if err := announceSetup(ctx, os.Stdout, svc, cfg); err != nil {
		return err
	}
	if strings.HasPrefix(cfg.PublicURL, "http://") {
		log.Warn("SYNCER_PUBLIC_URL is http://: the session cookie is sent without Secure; put the server behind an HTTPS proxy")
	}
	lib := library.New(idx, store, library.Options{MinFreeBytes: cfg.MinFreeBytes, Logger: log})
	cleanup := retention.New(retention.Options{DB: idx, Store: store, Library: lib, Logger: log})
	cleanupDone := make(chan struct{})
	go func() { defer close(cleanupDone); cleanup.Loop(ctx) }()
	defer func() { stop(); <-cleanupDone }() // before the index closes
	go maintain(ctx, idx, store, cfg, log)
	pages, err := web.New(web.Options{Auth: svc, Library: lib, DB: idx, Retention: cleanup, Logger: log, Version: version})
	if err != nil {
		return err
	}
	srv := publicServer(cfg.Listen, observe(newHandler(api.New(api.Options{
		Auth:    svc,
		Library: lib,
		Logger:  log,
		Version: version,
	}).Handler(), pages.Handler(),
		readyCheck{"database", idx.PingContext},
		readyCheck{"retention", cleanup.Check},
	), cfg, log, counters), publicLimits)
	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	if cfg.MetricsListen != "" {
		msrv := metricsServer(cfg.MetricsListen, metrics.Handler(counters, metrics.Source{
			DB: idx, Library: lib, Retention: cleanup, Version: version, Logger: log,
		}))
		go func() { errc <- msrv.ListenAndServe() }()
		defer func() { _ = msrv.Close() }()
		fmt.Fprintf(os.Stdout, "metrics on %s\n", cfg.MetricsListen)
	}
	fmt.Fprintf(os.Stdout, "syncer-server %s listening on %s for %s\n", version, cfg.Listen, cfg.PublicURL)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// announceSetup prints where to set up the server while no user exists,
// with the setup token unless it came from SYNCER_SETUP_TOKEN.
func announceSetup(ctx context.Context, w io.Writer, svc *auth.Service, cfg config.Config) error {
	token, open, err := svc.SetupToken(ctx)
	if err != nil || !open {
		return err
	}
	if cfg.SetupToken != "" {
		fmt.Fprintf(w, "no users yet: open %s/setup and use SYNCER_SETUP_TOKEN\n", cfg.PublicURL)
		return nil
	}
	fmt.Fprintf(w, "no users yet: open %s/setup and use this setup token: %s\n", cfg.PublicURL, token)
	return nil
}

// healthcheck asks the local server for /healthz; distroless has no curl.
func healthcheck(listen string) error {
	if listen == "" {
		listen = ":8080"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if host == "" || strings.HasPrefix(host, "0.0.0.0") || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/healthz answered %d", resp.StatusCode)
	}
	return nil
}
