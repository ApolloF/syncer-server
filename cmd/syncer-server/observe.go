package main

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/ApolloF/syncer-server/internal/api"
	"github.com/ApolloF/syncer-server/internal/config"
	"github.com/ApolloF/syncer-server/internal/metrics"
)

// observe puts the request log, the request counter and the trusted-proxy
// rule in front of the public handler.
func observe(h http.Handler, cfg config.Config, log *slog.Logger, counters *metrics.Counters) http.Handler {
	return api.Requests(api.RequestOptions{
		Logger:         log,
		TrustedProxies: cfg.TrustedProxies,
		Observe:        counters.Request,
	})(h)
}

// metricsServer serves handler, which holds /metrics and nothing else, on
// its own address. The public server never gets the handler.
func metricsServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
}
