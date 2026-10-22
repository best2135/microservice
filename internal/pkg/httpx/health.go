package httpx

import (
	"context"
	"net/http"
	"time"
)

// Checker reports whether a dependency is usable. Adapters (DB pools, gRPC
// clients, ...) implement it so readiness reflects real dependencies.
type Checker interface {
	Name() string
	Check(ctx context.Context) error
}

// RegisterHealth mounts GET /healthz (liveness: the process is up) and
// GET /readyz (readiness: dependencies are reachable) on mux.
func RegisterHealth(mux *http.ServeMux, checkers ...Checker) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		status, results := http.StatusOK, make(map[string]string, len(checkers))
		for _, c := range checkers {
			if err := c.Check(ctx); err != nil {
				status = http.StatusServiceUnavailable
				results[c.Name()] = err.Error()
				continue
			}
			results[c.Name()] = "ok"
		}
		WriteJSON(w, status, map[string]any{"checks": results})
	})
}
