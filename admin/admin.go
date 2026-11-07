// Package admin serves the management API on its own port.
//
// The liveness and readiness endpoints need no token, because container health checks call
// them and they reveal nothing beyond service names. Everything else requires the token.
package admin

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	"github.com/jyotipmishra/nexusstack/ingress"
	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/secret"
)

const tokenBytes = 32

// LoadOrCreateToken returns the admin token stored at path, creating one on first use.
func LoadOrCreateToken(path string) (string, error) {
	data, err := secret.Read(path)
	if errors.Is(err, fs.ErrNotExist) {
		raw := make([]byte, tokenBytes)
		_, _ = rand.Read(raw) // crypto/rand doesn't fail.
		token := hex.EncodeToString(raw)
		return token, secret.Write(path, []byte(token))
	}
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(token) < tokenBytes {
		return "", fmt.Errorf("%s doesn't hold a valid token: delete it to create a new one", path)
	}
	return token, nil
}

// Options configures the admin API.
type Options struct {
	Services []kernel.Service
	Degraded func() []string // Names the background tasks that keep failing.
	Token    string
}

type serviceStatus struct {
	Name       string               `json:"name"`
	Operations map[kernel.Level]int `json:"operations"`
}

// New returns the admin API.
func New(o Options) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		failing := append([]string{}, o.Degraded()...)
		for _, s := range o.Services {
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
	mux.Handle("GET /api/v1/status", requireToken(o.Token, func(w http.ResponseWriter, _ *http.Request) {
		services := make([]serviceStatus, 0, len(o.Services))
		for _, s := range o.Services {
			d := s.Descriptor()
			counts := map[kernel.Level]int{}
			for _, level := range d.Operations {
				counts[level]++
			}
			services = append(services, serviceStatus{Name: d.Name, Operations: counts})
		}
		write(w, http.StatusOK, map[string]any{"services": services, "degraded": append([]string{}, o.Degraded()...)})
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ingress.HostAllowed(r.Host) || !ingress.OriginAllowed(r.Header.Get("Origin")) {
			http.Error(w, "NexusStack refused this request: the Host or Origin isn't allowed.", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// requireToken allows a request only with the right bearer token. The comparison takes
// constant time, so response timing can't reveal the token.
func requireToken(token string, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		given, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			write(w, http.StatusUnauthorized, map[string]any{"message": "A valid admin token is required."})
			return
		}
		next(w, r)
	})
}

func write(w http.ResponseWriter, status int, body map[string]any) {
	b, _ := json.Marshal(body) // Built only from strings, numbers and slices.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b) // A failed write means the client has gone away.
}
