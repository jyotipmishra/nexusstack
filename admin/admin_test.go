package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	return kernel.ServiceDescriptor{Name: f.name, Operations: map[string]kernel.Level{"A": kernel.LevelPartial, "B": kernel.LevelPartial, "C": kernel.LevelNone}}
}
func (f *fakeService) Start(context.Context, kernel.Kernel) error { return nil }
func (f *fakeService) Stop(context.Context) error                 { return nil }
func (f *fakeService) Health(context.Context) error               { return f.err }

func get(h http.Handler, host, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+path, nil))
	return w
}

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func noTasks() []string { return nil }

func build(services ...kernel.Service) http.Handler {
	return New(Options{Services: services, Degraded: noTasks, Token: testToken})
}

func TestHealthAndReady(t *testing.T) {
	h := build(&fakeService{name: "a"})
	for _, path := range []string{"/health", "/ready"} {
		if w := get(h, "localhost:4751", path); w.Code != 200 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestReadyNamesFailingServicesWithoutDetails(t *testing.T) {
	h := build(&fakeService{name: "good"}, &fakeService{name: "bad", err: errors.New("secret path")})
	w := get(h, "localhost", "/ready")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "bad") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "good") {
		t.Fatalf("leaked details: %s", w.Body)
	}
}

func TestRefusesOtherHosts(t *testing.T) {
	if w := get(build(), "evil.example", "/health"); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestUnknownPathIsNotFound(t *testing.T) {
	if w := get(build(), "localhost", "/nope"); w.Code != http.StatusNotFound {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestReadyReportsDegradedBackgroundTasks(t *testing.T) {
	h := New(Options{Degraded: func() []string { return []string{"event-dispatcher"} }, Token: testToken})
	w := get(h, "localhost", "/ready")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "event-dispatcher") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func status(h http.Handler, authorization string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "http://localhost:4751/api/v1/status", nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	h.ServeHTTP(w, r)
	return w
}

func TestStatusRequiresTheToken(t *testing.T) {
	h := build(&fakeService{name: "a"})
	for name, header := range map[string]string{
		"no header":       "",
		"wrong token":     "Bearer wrong",
		"token too short": "Bearer " + testToken[:len(testToken)-1],
		"token too long":  "Bearer " + testToken + "0",
		"empty bearer":    "Bearer ",
	} {
		w := status(h, header)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d", name, w.Code)
		}
		if strings.Contains(w.Body.String(), "operations") {
			t.Errorf("%s: leaked status: %s", name, w.Body)
		}
	}
}

func TestEmptyConfiguredTokenAllowsNobody(t *testing.T) {
	h := New(Options{Degraded: noTasks})
	for _, header := range []string{"", "Bearer ", "Bearer x"} {
		if w := status(h, header); w.Code != http.StatusUnauthorized {
			t.Errorf("%q: %d", header, w.Code)
		}
	}
}

func TestStatusReportsCoverageAndDegradedTasks(t *testing.T) {
	h := New(Options{Services: []kernel.Service{&fakeService{name: "a"}}, Degraded: func() []string { return []string{"scheduler"} }, Token: testToken})
	w := status(h, "Bearer "+testToken)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var got struct {
		Services []struct {
			Name       string         `json:"name"`
			Operations map[string]int `json:"operations"`
		} `json:"services"`
		Degraded []string `json:"degraded"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Services) != 1 || got.Services[0].Name != "a" || got.Services[0].Operations["partial"] != 2 || got.Services[0].Operations["none"] != 1 {
		t.Fatalf("%+v", got)
	}
	if len(got.Degraded) != 1 || got.Degraded[0] != "scheduler" {
		t.Fatalf("%+v", got)
	}
}

func TestRefusesOtherWebsitesEvenWithoutAToken(t *testing.T) {
	r := httptest.NewRequest("GET", "http://localhost:4751/health", nil)
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	build().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestLoadOrCreateToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "admin-token")
	first, err := LoadOrCreateToken(path)
	if err != nil || len(first) != tokenBytes*2 {
		t.Fatalf("%q, %v", first, err)
	}
	second, err := LoadOrCreateToken(path)
	if err != nil || second != first {
		t.Fatalf("second load: %q, %v", second, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode().Perm(), err)
	}
	other, err := LoadOrCreateToken(filepath.Join(t.TempDir(), "admin-token"))
	if err != nil || other == first {
		t.Fatalf("tokens must be unique: %v", err)
	}
}

func TestLoadTokenRejectsBadFiles(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short")
	if err := os.WriteFile(short, []byte(strings.Repeat("a", tokenBytes-1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateToken(short); err == nil || !strings.Contains(err.Error(), "valid token") {
		t.Errorf("short: %v", err)
	}
	exact := filepath.Join(dir, "exact")
	if err := os.WriteFile(exact, []byte(strings.Repeat("a", tokenBytes)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadOrCreateToken(exact); err != nil || got != strings.Repeat("a", tokenBytes) {
		t.Errorf("exact: %q, %v", got, err)
	}
	exposed := filepath.Join(dir, "exposed")
	if err := os.WriteFile(exposed, []byte(testToken), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateToken(exposed); err == nil || !strings.Contains(err.Error(), "other users") {
		t.Errorf("exposed: %v", err)
	}
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateToken(filepath.Join(blocker, "sub", "token")); err == nil {
		t.Error("expected a failure creating the token")
	}
}
