// Package admin serves the management API on its own port. So far it only has the
// liveness and readiness endpoints, which reveal nothing beyond service names.
package admin

import (
	"encoding/json"
	"net/http"

	"github.com/jyotipmishra/nexusstack/ingress"
	"github.com/jyotipmishra/nexusstack/kernel"
)

// New returns the admin API. degraded names the background tasks that keep failing.
func New(services []kernel.Service, degraded func() []string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		failing := append([]string{}, degraded()...)
		for _, s := range services {
			if err := s.Health(r.Context()); err != nil {
				failing = append(failing, s.Descriptor().Name)
			}
		}
		if len(failing) > 0 {
			write(w, http.StatusServiceUnavailable, map[string]any{"status": "degraded", "failing": failing})
			return
		}
		write(w, http.StatusOK, map[string]any{"status": "ready"})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ingress.HostAllowed(r.Host) {
			http.Error(w, "NexusStack refused this request: the Host isn't allowed.", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func write(w http.ResponseWriter, status int, body map[string]any) {
	b, _ := json.Marshal(body) // Built only from strings and string slices.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b) // A failed write means the client has gone away.
}
