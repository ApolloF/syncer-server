package main

import (
	"net/http"
	"time"

	"github.com/ApolloF/syncer-server/internal/api"
)

// limits are the public listener's timeouts.
type limits struct {
	header    time.Duration // all request headers must be in by then
	idle      time.Duration // a kept-alive connection with no request is closed
	bodyGrace time.Duration // a body may be slow for this long...
	bodyRate  int64         // ...then it must average at least this many bytes a second
}

// publicLimits are the design's: 10 s for headers, 120 s idle, a body slower
// than 16 KiB/s after 30 s is cut. A 16 MiB part at 100 KiB/s still fits.
var publicLimits = limits{header: 10 * time.Second, idle: 120 * time.Second, bodyGrace: 30 * time.Second, bodyRate: 16 << 10}

// publicServer is the listener people and PCs reach, through the proxy.
func publicServer(addr string, h http.Handler, l limits) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           api.MinBodyRate(l.bodyGrace, l.bodyRate)(h),
		ReadHeaderTimeout: l.header,
		IdleTimeout:       l.idle,
	}
}
