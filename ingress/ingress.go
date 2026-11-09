// Package ingress is the front door for all cloud API traffic.
package ingress

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel"
)

// HostAllowed reports whether a Host value is one NexusStack answers to. Rejecting
// other names blocks DNS rebinding, where a malicious site points its own name at
// 127.0.0.1 to reach local services from a developer's browser.
func HostAllowed(host string) bool {
	if h, port, err := net.SplitHostPort(host); err == nil {
		// A port must be a number. Anything else isn't a host a client could have used.
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	switch host {
	case "localhost", "127.0.0.1", "::1", "nexus":
		return true
	}
	return strings.HasSuffix(host, ".nexus.localhost")
}

// OriginAllowed rejects browser requests started by other websites. SDKs and CLIs
// don't send an Origin header.
func OriginAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && HostAllowed(u.Host)
}

// BodyLimiter is implemented by a service that accepts larger request bodies than the
// default, such as S3, whose single uploads go up to 5 GiB.
type BodyLimiter interface {
	MaxBodyBytes() int64
}

// Handler routes requests to the provider and service they belong to.
type Handler struct {
	providers []kernel.Provider
	maxBody   int64
}

// New returns a Handler that accepts request bodies up to maxBody bytes.
func New(providers []kernel.Provider, maxBody int64) *Handler {
	return &Handler{providers: providers, maxBody: maxBody}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !HostAllowed(r.Host) || !OriginAllowed(r.Header.Get("Origin")) {
		http.Error(w, "NexusStack refused this request: the Host or Origin isn't allowed.", http.StatusForbidden)
		return
	}
	for _, p := range h.providers {
		if svc, ok := p.Match(r); ok {
			limit := h.maxBody
			if l, ok := svc.(BodyLimiter); ok {
				limit = l.MaxBodyBytes()
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			dispatch(p, svc, w, r)
			return
		}
	}
	http.Error(w, "NexusStack doesn't recognize this request as any supported service.", http.StatusNotFound)
}

// dispatch authenticates and runs a request. A panic in a service is contained here,
// so one bad request can't take the other services down.
func dispatch(p kernel.Provider, svc kernel.Service, w http.ResponseWriter, r *http.Request) {
	defer func() {
		if v := recover(); v != nil {
			slog.Error("service panicked", "provider", p.Name(), "service", svc.Descriptor().Name, "panic", v, "stack", string(debug.Stack()))
			p.WriteError(w, r, fmt.Errorf("panic: %v", v))
		}
	}()
	principal, err := p.Authenticate(r)
	if err != nil {
		p.WriteError(w, r, err)
		return
	}
	svc.ServeHTTP(w, r.WithContext(kernel.WithPrincipal(r.Context(), principal)))
}
