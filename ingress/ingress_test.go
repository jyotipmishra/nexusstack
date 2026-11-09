package ingress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/kernel"
)

type fakeService struct {
	serve func(http.ResponseWriter, *http.Request)
}

func (f *fakeService) ServeHTTP(w http.ResponseWriter, r *http.Request) { f.serve(w, r) }
func (f *fakeService) Descriptor() kernel.ServiceDescriptor {
	return kernel.ServiceDescriptor{Name: "fake"}
}
func (f *fakeService) Start(context.Context, kernel.Kernel) error { return nil }
func (f *fakeService) Stop(context.Context) error                 { return nil }
func (f *fakeService) Health(context.Context) error               { return nil }

type fakeProvider struct {
	svc     kernel.Service
	authErr error
}

func (p *fakeProvider) Name() string { return "fake" }
func (p *fakeProvider) Match(r *http.Request) (kernel.Service, bool) {
	return p.svc, r.Header.Get("X-Fake") != ""
}
func (p *fakeProvider) Authenticate(*http.Request) (kernel.Principal, error) {
	return kernel.Principal{ID: "caller"}, p.authErr
}
func (p *fakeProvider) WriteError(w http.ResponseWriter, _ *http.Request, err error) {
	http.Error(w, "provider error: "+err.Error(), http.StatusTeapot)
}
func (p *fakeProvider) Services() []kernel.Service { return []kernel.Service{p.svc} }

func request(host, origin string, fake bool, body string) *http.Request {
	r := httptest.NewRequest("POST", "http://"+host+"/", strings.NewReader(body))
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if fake {
		r.Header.Set("X-Fake", "1")
	}
	return r
}

func TestHostAllowed(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":                    true,
		"localhost:4750":               true,
		"localhost:.evil":              false,
		"localhost:":                   false,
		"localhost:99999":              false,
		"LOCALHOST:4750":               true,
		"127.0.0.1:4750":               true,
		"[::1]:4750":                   true,
		"nexus:4750":                   true,
		"demo.s3.nexus.localhost:4750": true,
		"evil.example":                 false,
		"evil.example:4750":            false,
		"localhost.evil.example":       false,
		"nexus.localhost.evil.example": false,
		"evilnexus.localhost":          false,
		"169.254.169.254":              false,
		"":                             false,
	} {
		if got := HostAllowed(host); got != want {
			t.Errorf("HostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

func FuzzHostAllowed(f *testing.F) {
	f.Add("localhost:4750")
	f.Add("evil.example.nexus.localhost.evil")
	f.Fuzz(func(t *testing.T, host string) {
		if HostAllowed(host) && strings.HasSuffix(strings.ToLower(host), ".evil") {
			t.Fatalf("allowed %q", host)
		}
	})
}

func TestRejectsDisallowedRequestsBeforeTheService(t *testing.T) {
	called := false
	svc := &fakeService{serve: func(http.ResponseWriter, *http.Request) { called = true }}
	h := New([]kernel.Provider{&fakeProvider{svc: svc}}, 1024)
	for name, r := range map[string]*http.Request{
		"rebinding host": request("evil.example", "", true, ""),
		"other website":  request("localhost", "https://evil.example", true, ""),
		"invalid origin": request("localhost", "http://[::1", true, ""),
		"null origin":    request("localhost", "null", true, ""),
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d", name, w.Code)
		}
	}
	if called {
		t.Fatal("a refused request reached the service")
	}
}

func TestAllowsLocalOrigin(t *testing.T) {
	svc := &fakeService{serve: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }}
	h := New([]kernel.Provider{&fakeProvider{svc: svc}}, 1024)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request("localhost:4750", "http://localhost:4751", true, ""))
	if w.Code != 204 {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestDispatchPassesThePrincipal(t *testing.T) {
	var got kernel.Principal
	svc := &fakeService{serve: func(_ http.ResponseWriter, r *http.Request) { got = kernel.PrincipalFrom(r.Context()) }}
	New([]kernel.Provider{&fakeProvider{svc: svc}}, 1024).ServeHTTP(httptest.NewRecorder(), request("localhost", "", true, ""))
	if got.ID != "caller" {
		t.Fatalf("principal = %+v", got)
	}
}

func TestUnknownRequestIsNotFound(t *testing.T) {
	h := New([]kernel.Provider{&fakeProvider{}}, 1024)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request("localhost", "", false, ""))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestAuthenticationFailureStopsTheRequest(t *testing.T) {
	svc := &fakeService{serve: func(http.ResponseWriter, *http.Request) { t.Error("service was called") }}
	h := New([]kernel.Provider{&fakeProvider{svc: svc, authErr: errors.New("denied")}}, 1024)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request("localhost", "", true, ""))
	if w.Code != http.StatusTeapot || !strings.Contains(w.Body.String(), "denied") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestPanicIsContained(t *testing.T) {
	svc := &fakeService{serve: func(http.ResponseWriter, *http.Request) { panic("boom") }}
	h := New([]kernel.Provider{&fakeProvider{svc: svc}}, 1024)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request("localhost", "", true, ""))
	if w.Code != http.StatusTeapot {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestBodyLimitIsEnforced(t *testing.T) {
	var readErr error
	svc := &fakeService{serve: func(_ http.ResponseWriter, r *http.Request) { _, readErr = io.ReadAll(r.Body) }}
	h := New([]kernel.Provider{&fakeProvider{svc: svc}}, 4)
	h.ServeHTTP(httptest.NewRecorder(), request("localhost", "", true, "too long"))
	if readErr == nil {
		t.Fatal("expected the oversized body to fail")
	}
}

// largeBodies accepts bodies up to its own limit, as S3 does for uploads.
type largeBodies struct {
	*fakeService
	limit int64
}

func (l largeBodies) MaxBodyBytes() int64 { return l.limit }

func TestServiceCanRaiseTheBodyLimit(t *testing.T) {
	var body []byte
	var readErr error
	svc := largeBodies{fakeService: &fakeService{serve: func(_ http.ResponseWriter, r *http.Request) { body, readErr = io.ReadAll(r.Body) }}, limit: 8}
	h := New([]kernel.Provider{&fakeProvider{svc: svc}}, 4)
	h.ServeHTTP(httptest.NewRecorder(), request("localhost", "", true, "12345678"))
	if readErr != nil || string(body) != "12345678" {
		t.Fatalf("%q %v", body, readErr)
	}
	h.ServeHTTP(httptest.NewRecorder(), request("localhost", "", true, "123456789"))
	if readErr == nil {
		t.Fatal("the service's own limit wasn't enforced")
	}
}
