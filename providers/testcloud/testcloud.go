// Package testcloud is a tiny fake cloud used only in tests. It deliberately differs from
// AWS in auth, scope and error shape, so a kernel change that only works for AWS fails here.
package testcloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

const pathPrefix = "/testcloud/kv/"

var migrations = []string{`CREATE TABLE kv (project TEXT, zone TEXT, key TEXT, value BLOB, PRIMARY KEY (project, zone, key))`}

// Provider is the fake cloud.
type Provider struct{ kv *KV }

// New returns a Provider.
func New() *Provider { return &Provider{kv: &KV{}} }

// Name returns "testcloud".
func (p *Provider) Name() string { return "testcloud" }

// Services returns the single key-value service.
func (p *Provider) Services() []kernel.Service { return []kernel.Service{p.kv} }

// Match claims requests under this cloud's path.
func (p *Provider) Match(r *http.Request) (kernel.Service, bool) {
	return p.kv, strings.HasPrefix(r.URL.Path, pathPrefix)
}

// Authenticate reads a bearer token in the form "project.zone".
func (p *Provider) Authenticate(r *http.Request) (kernel.Principal, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	project, zone, ok2 := strings.Cut(token, ".")
	if !ok || !ok2 {
		return kernel.Principal{}, errors.New("a bearer token in the form project.zone is required")
	}
	return kernel.Principal{ID: project, Scope: kernel.Scope{Provider: "testcloud", Path: []kernel.ScopeSegment{
		{Key: "project", Value: project}, {Key: "zone", Value: zone},
	}}}, nil
}

// WriteError writes the fake cloud's own error shape.
func (p *Provider) WriteError(w http.ResponseWriter, err error) {
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]map[string]string{"error": {"reason": err.Error()}})
}

// KV is a key-value service built on the shared kernel.
type KV struct{ db *sql.DB }

// Descriptor describes the service.
func (s *KV) Descriptor() kernel.ServiceDescriptor {
	return kernel.ServiceDescriptor{Name: "kv", Operations: map[string]kernel.Level{"Get": kernel.LevelFull, "Put": kernel.LevelFull}}
}

// Start opens the database.
func (s *KV) Start(ctx context.Context, k kernel.Kernel) error {
	db, err := k.Store.Open("testcloud-kv")
	if err != nil {
		return err
	}
	s.db = db
	return store.Migrate(ctx, db, migrations)
}

// Stop has nothing to release.
func (s *KV) Stop(context.Context) error { return nil }

// Health checks the database.
func (s *KV) Health(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *KV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	scope := kernel.PrincipalFrom(r.Context()).Scope
	key := strings.TrimPrefix(r.URL.Path, pathPrefix)
	switch r.Method {
	case http.MethodPut:
		value, _ := io.ReadAll(r.Body)
		_, err := s.db.ExecContext(r.Context(),
			`INSERT INTO kv VALUES (?, ?, ?, ?) ON CONFLICT DO UPDATE SET value = excluded.value`,
			scope.Get("project"), scope.Get("zone"), key, value)
		if err != nil {
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		var value []byte
		err := s.db.QueryRowContext(r.Context(), `SELECT value FROM kv WHERE project = ? AND zone = ? AND key = ?`,
			scope.Get("project"), scope.Get("zone"), key).Scan(&value)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write(value)
	}
}
