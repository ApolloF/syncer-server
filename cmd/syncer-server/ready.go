package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// readyCheck is one check of /readyz: nil when that part is fine.
type readyCheck struct {
	name  string
	check func(context.Context) error
}

// readyz answers 200 {"status":"ok"} when every check passes, and 503
// {"status":"degraded"} naming what failed otherwise. The server keeps
// serving either way; /healthz, which the container's healthcheck asks,
// stays 200.
func readyz(checks ...readyCheck) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		res := struct {
			Status   string            `json:"status"`
			Problems map[string]string `json:"problems,omitempty"`
		}{Status: "ok"}
		for _, c := range checks {
			if err := c.check(ctx); err != nil {
				if res.Problems == nil {
					res.Problems = map[string]string{}
				}
				res.Problems[c.name] = err.Error()
			}
		}
		code := http.StatusOK
		if len(res.Problems) > 0 {
			res.Status, code = "degraded", http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(res)
	}
}
