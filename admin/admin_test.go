package admin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/kernel"
)

type fakeService struct {
	http.Handler
	name string
	err  error
}

func (f *fakeService) Descriptor() kernel.ServiceDescriptor {
	return kernel.ServiceDescriptor{Name: f.name}
}
func (f *fakeService) Start(context.Context, kernel.Kernel) error { return nil }
func (f *fakeService) Stop(context.Context) error                 { return nil }
func (f *fakeService) Health(context.Context) error               { return f.err }

func get(h http.Handler, host, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+path, nil))
	return w
}

func noTasks() []string { return nil }

func TestHealthAndReady(t *testing.T) {
	h := New([]kernel.Service{&fakeService{name: "a"}}, noTasks)
	for _, path := range []string{"/health", "/ready"} {
		if w := get(h, "localhost:4751", path); w.Code != 200 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestReadyNamesFailingServicesWithoutDetails(t *testing.T) {
	h := New([]kernel.Service{&fakeService{name: "good"}, &fakeService{name: "bad", err: errors.New("secret path")}}, noTasks)
	w := get(h, "localhost", "/ready")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "bad") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "good") {
		t.Fatalf("leaked details: %s", w.Body)
	}
}

func TestRefusesOtherHosts(t *testing.T) {
	if w := get(New(nil, noTasks), "evil.example", "/health"); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestUnknownPathIsNotFound(t *testing.T) {
	if w := get(New(nil, noTasks), "localhost", "/nope"); w.Code != http.StatusNotFound {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestReadyReportsDegradedBackgroundTasks(t *testing.T) {
	h := New(nil, func() []string { return []string{"event-dispatcher"} })
	w := get(h, "localhost", "/ready")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "event-dispatcher") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
