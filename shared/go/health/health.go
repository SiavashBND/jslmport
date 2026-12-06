// Package health implements /healthz (liveness) and /readyz (readiness).
package health

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/httpx"
)

// Checker reports whether a dependency (DB, broker, cache) is usable.
type Checker func(ctx context.Context) error

// Liveness always answers 200 while the process can serve HTTP.
func Liveness(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Readiness runs all checks concurrently (2s budget) and answers 503 if any fail.
func Readiness(checks map[string]Checker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		results := make(map[string]string, len(checks))
		var mu sync.Mutex
		var wg sync.WaitGroup
		ok := true
		for name, check := range checks {
			wg.Add(1)
			go func(name string, check Checker) {
				defer wg.Done()
				res := "ok"
				if err := check(ctx); err != nil {
					res = "fail: " + err.Error()
				}
				mu.Lock()
				defer mu.Unlock()
				results[name] = res
				if res != "ok" {
					ok = false
				}
			}(name, check)
		}
		wg.Wait()
		status, code := "ok", http.StatusOK
		if !ok {
			status, code = "unavailable", http.StatusServiceUnavailable
		}
		httpx.WriteJSON(w, code, map[string]any{"status": status, "checks": results})
	}
}
