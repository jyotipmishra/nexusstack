package testcloud

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jyotipmishra/nexusstack/internal/server"
	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

// startInstance runs the real server and ingress with this fake provider, proving the
// kernel works with a cloud that has different auth, scopes and errors from AWS.
func startInstance(t *testing.T) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addr := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Config{
			DataDir: t.TempDir(), Durability: store.Normal,
			DataAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:0",
			Providers: []kernel.Provider{New()}, Clock: clock.Real{}, Listen: net.Listen,
			Ready: func(data, _ string) { addr <- data },
		})
	}()
	return "http://" + <-addr, func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func do(t *testing.T, method, url, token, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return resp, b.String()
}

func TestWorksThroughTheRealServer(t *testing.T) {
	base, stop := startInstance(t)
	defer stop()
	http.DefaultClient.CloseIdleConnections()
	defer http.DefaultClient.CloseIdleConnections()

	if resp, _ := do(t, "PUT", base+pathPrefix+"a", "proj.zone1", "one"); resp.StatusCode != 204 {
		t.Fatalf("put: %d", resp.StatusCode)
	}
	if resp, body := do(t, "GET", base+pathPrefix+"a", "proj.zone1", ""); resp.StatusCode != 200 || body != "one" {
		t.Fatalf("get: %d %q", resp.StatusCode, body)
	}
	// Scopes isolate data, using this cloud's own project and zone rather than account and region.
	if resp, _ := do(t, "GET", base+pathPrefix+"a", "proj.zone2", ""); resp.StatusCode != 404 {
		t.Fatalf("other zone: %d", resp.StatusCode)
	}
	if resp, body := do(t, "GET", base+pathPrefix+"a", "", ""); resp.StatusCode != 400 || !strings.Contains(body, `"reason"`) {
		t.Fatalf("no token: %d %q", resp.StatusCode, body)
	}
	if resp, _ := do(t, "GET", base+"/other", "proj.zone1", ""); resp.StatusCode != 404 {
		t.Fatalf("unmatched path: %d", resp.StatusCode)
	}
}

func TestProviderBasics(t *testing.T) {
	p := New()
	if p.Name() != "testcloud" || len(p.Services()) != 1 {
		t.Fatalf("%s %d", p.Name(), len(p.Services()))
	}
	if d := p.kv.Descriptor(); d.Name != "kv" {
		t.Fatalf("%+v", d)
	}
}

func TestAuthenticateRequiresBothParts(t *testing.T) {
	p := New()
	for _, header := range []string{"", "Bearer onlyproject", "Basic a.b"} {
		r, _ := http.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", header)
		if _, err := p.Authenticate(r); err == nil {
			t.Errorf("%q was accepted", header)
		}
	}
}

func TestStartAndWriteFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	kv := &KV{}
	if err := kv.Start(context.Background(), kernel.Kernel{Store: store.New(filepath.Join(file, "x"), store.Normal)}); err == nil {
		t.Fatal("expected a start failure")
	}

	m := store.New(t.TempDir(), store.Normal)
	defer m.Close()
	if err := kv.Start(context.Background(), kernel.Kernel{Store: m}); err != nil {
		t.Fatal(err)
	}
	if err := kv.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := kv.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.db.Exec("DROP TABLE kv"); err != nil {
		t.Fatal(err)
	}
	w := &recorder{header: http.Header{}}
	r, _ := http.NewRequest("PUT", pathPrefix+"a", strings.NewReader("x"))
	kv.ServeHTTP(w, r)
	if w.code != http.StatusInternalServerError {
		t.Fatalf("status = %d", w.code)
	}
}

type recorder struct {
	header http.Header
	code   int
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(code int)        { r.code = code }
