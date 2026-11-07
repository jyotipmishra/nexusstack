// Package kernel holds the provider-neutral contracts and primitives.
//
// Nothing in kernel may import a provider. TestKernelImportsNoProviders enforces this.
package kernel

import (
	"context"
	"net/http"

	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/events"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

// Kernel is the set of primitives a service receives when it starts.
type Kernel struct {
	Store     *store.Manager
	Clock     clock.Clock
	Events    *events.Bus
	Scheduler *scheduler.Scheduler
	Blobs     *blob.Store
	// Draining closes when shutdown begins, so requests that wait, such as long polls,
	// can return early instead of holding up the shutdown.
	Draining <-chan struct{}
}

// ScopeSegment is one level of a provider's resource hierarchy.
type ScopeSegment struct {
	Key   string
	Value string
}

// Scope locates a resource: account and region on AWS, project and location on GCP,
// subscription, resource group and location on Azure.
type Scope struct {
	Provider string
	Path     []ScopeSegment
}

// Get returns the value of one segment, or an empty string if it's absent.
func (s Scope) Get(key string) string {
	for _, seg := range s.Path {
		if seg.Key == key {
			return seg.Value
		}
	}
	return ""
}

// ResourceRef is a neutral identity for a resource. Native holds its ARN or URI.
type ResourceRef struct {
	Scope   Scope
	Service string
	Type    string
	ID      string
	Native  string
}

// Principal is the authenticated caller of a request.
type Principal struct {
	ID    string
	Scope Scope
}

// Level states how closely an operation matches the real cloud.
type Level string

// Conformance levels. An operation at LevelNone returns a clear error.
const (
	LevelFull    Level = "full"
	LevelPartial Level = "partial"
	LevelStub    Level = "stub"
	LevelNone    Level = "none"
)

// ServiceDescriptor describes a service and how much of its API is supported.
type ServiceDescriptor struct {
	Name       string
	Operations map[string]Level
}

// Service is one emulated service, in any provider.
type Service interface {
	http.Handler
	Descriptor() ServiceDescriptor
	Start(ctx context.Context, k Kernel) error
	Stop(ctx context.Context) error
	Health(ctx context.Context) error
}

// Provider holds everything specific to one cloud.
type Provider interface {
	Name() string
	// Match reports which of this provider's services a request belongs to.
	Match(r *http.Request) (Service, bool)
	// Authenticate identifies the caller using the provider's own scheme.
	Authenticate(r *http.Request) (Principal, error)
	// WriteError writes err in the shape the request's client expects.
	WriteError(w http.ResponseWriter, r *http.Request, err error)
	Services() []Service
}

type principalKey struct{}

// WithPrincipal returns a context carrying the authenticated caller.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the caller stored in ctx, or a zero Principal.
func PrincipalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(principalKey{}).(Principal)
	return p
}
