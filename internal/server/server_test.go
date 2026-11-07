package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/blob"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

type fakeService struct {
	http.Handler
	startErr, stopErr error
	stopped           *int
}

func (f *fakeService) Descriptor() kernel.ServiceDescriptor {
	return kernel.ServiceDescriptor{Name: "fake"}
}
func (f *fakeService) Start(context.Context, kernel.Kernel) error { return f.startErr }
func (f *fakeService) Stop(context.Context) error {
	if f.stopped != nil {
		*f.stopped++
	}
	return f.stopErr
}
func (f *fakeService) Health(context.Context) error { return nil }

type fakeProvider struct{ services []kernel.Service }

func (p *fakeProvider) Name() string { return "fake" }
func (p *fakeProvider) Match(*http.Request) (kernel.Service, bool) {
	return nil, false
}
func (p *fakeProvider) Authenticate(*http.Request) (kernel.Principal, error) {
	return kernel.Principal{}, nil
}
func (p *fakeProvider) WriteError(http.ResponseWriter, *http.Request, error) {}
func (p *fakeProvider) Services() []kernel.Service                           { return p.services }

func config(t *testing.T, services ...kernel.Service) Config {
	t.Helper()
	return Config{
		DataDir:    t.TempDir(),
		Durability: store.Normal,
		DataAddr:   "127.0.0.1:0",
		AdminAddr:  "127.0.0.1:0",
		Providers:  []kernel.Provider{&fakeProvider{services: services}},
		Clock:      clock.Real{},
		Listen:     net.Listen,
		Ready:      func(string, string) {},
	}
}

func TestRunServesUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := 0
	cfg := config(t, &fakeService{stopped: &stopped})
	cfg.Ready = func(_, adminAddr string) {
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + adminAddr + "/health")
		if err != nil {
			t.Error(err)
		} else if resp.StatusCode != 200 {
			t.Errorf("status = %d", resp.StatusCode)
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		cancel()
	}
	if err := Run(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if stopped != 1 {
		t.Fatalf("service stopped %d times", stopped)
	}
}

func TestStartFailureStopsOnlyStartedServices(t *testing.T) {
	stopped, never := 0, 0
	boom := errors.New("boom")
	err := Run(context.Background(), config(t,
		&fakeService{stopped: &stopped},
		&fakeService{startErr: boom, stopped: &never},
	))
	if !errors.Is(err, boom) || stopped != 1 || never != 0 {
		t.Fatalf("err = %v, stopped = %d, never = %d", err, stopped, never)
	}
}

func TestStopFailureIsReported(t *testing.T) {
	boom := errors.New("stop failed")
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config(t, &fakeService{stopErr: boom})
	cfg.Ready = func(string, string) { cancel() }
	if err := Run(ctx, cfg); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestListenFailures(t *testing.T) {
	boom := errors.New("in use")
	first := true
	for name, listen := range map[string]func(string, string) (net.Listener, error){
		"data": func(string, string) (net.Listener, error) { return nil, boom },
		"admin": func(n, a string) (net.Listener, error) {
			if first {
				first = false
				return net.Listen(n, a)
			}
			return nil, boom
		},
	} {
		cfg := config(t)
		cfg.Listen = listen
		first = true
		if err := Run(context.Background(), cfg); !errors.Is(err, boom) || !strings.Contains(err.Error(), "listen") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

type failingListener struct {
	net.Listener
	err error
}

func (l *failingListener) Accept() (net.Conn, error) { return nil, l.err }

func TestListenerFailureEndsRun(t *testing.T) {
	boom := errors.New("network gone")
	cfg := config(t)
	cfg.Listen = func(n, a string) (net.Listener, error) {
		l, err := net.Listen(n, a)
		if err != nil {
			return nil, err
		}
		return &failingListener{Listener: l, err: boom}, nil
	}
	if err := Run(context.Background(), cfg); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestUnusableDataDirectoryFailsAtStartup(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config(t)
	cfg.DataDir = filepath.Join(file, "sub")
	if err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "blob store") {
		t.Fatalf("err = %v", err)
	}
}

// kernelService captures the kernel the server provides and uses each primitive.
type kernelService struct {
	fakeService
	started func(context.Context, kernel.Kernel) error
}

func (s *kernelService) Start(ctx context.Context, k kernel.Kernel) error { return s.started(ctx, k) }

// TestServerProvidesWorkingPrimitives checks the wiring: services get a blob store, a running
// scheduler and a drain signal that closes at shutdown.
func TestServerProvidesWorkingPrimitives(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fired := make(chan struct{})
	var draining <-chan struct{}
	var hash string
	var blobs *blob.Store
	svc := &kernelService{started: func(ctx context.Context, k kernel.Kernel) error {
		draining, blobs = k.Draining, k.Blobs
		ref, err := k.Blobs.Put(strings.NewReader("content"))
		if err != nil {
			return err
		}
		hash = ref.SHA256
		db, err := k.Store.Open("wiring")
		if err != nil {
			return err
		}
		if err := store.Migrate(ctx, db, []string{scheduler.Migration}); err != nil {
			return err
		}
		k.Scheduler.Register(db)
		k.Scheduler.Handle("k", func(context.Context, scheduler.Timer) error { close(fired); return nil })
		return store.InTx(ctx, db, func(tx *sql.Tx) error {
			return scheduler.Schedule(ctx, tx, scheduler.Timer{Kind: "k", Key: "a", At: k.Clock.Now()})
		})
	}}
	cfg := config(t, svc)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	select {
	case <-fired:
	case err := <-done:
		t.Fatalf("server stopped early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the scheduler never fired the timer")
	}
	select {
	case <-draining:
		t.Fatal("draining closed before shutdown")
	default:
	}
	r, err := blobs.Open(hash)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-draining:
	default:
		t.Fatal("draining should close at shutdown")
	}
}

func TestUnusableSecretsFailAtStartup(t *testing.T) {
	cfg := config(t)
	if err := os.WriteFile(TokenPath(cfg.DataDir), []byte("exposed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "admin token") {
		t.Errorf("token: %v", err)
	}

	cfg = config(t)
	cfg.TLS = true
	if err := os.WriteFile(TLSDir(cfg.DataDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "local CA") {
		t.Errorf("CA: %v", err)
	}
}

func TestServesOverTLSWithHTTP2(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config(t)
	cfg.TLS = true
	var proto string
	var requestErr error
	cfg.Ready = func(data, _ string) {
		defer cancel()
		pem, err := os.ReadFile(filepath.Join(TLSDir(cfg.DataDir), "ca.pem"))
		if err != nil {
			requestErr = err
			return
		}
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(pem)
		client := &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
			DisableKeepAlives: true,
		}}
		resp, err := client.Get("https://" + data + "/")
		if err != nil {
			requestErr = err
			return
		}
		defer resp.Body.Close()
		proto = resp.Proto
	}
	if err := Run(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	if !strings.HasPrefix(proto, "HTTP/2") {
		t.Fatalf("protocol = %q", proto)
	}
}

func TestAdminTokenProtectsStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config(t)
	var without, with int
	var requestErr error
	cfg.Ready = func(_, adminAddr string) {
		defer cancel()
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		call := func(token string) int {
			req, err := http.NewRequest("GET", "http://"+adminAddr+"/api/v1/status", nil)
			if err != nil {
				requestErr = err
				return 0
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := client.Do(req)
			if err != nil {
				requestErr = err
				return 0
			}
			defer resp.Body.Close()
			return resp.StatusCode
		}
		token, err := os.ReadFile(TokenPath(cfg.DataDir))
		if err != nil {
			requestErr = err
			return
		}
		without, with = call(""), call(string(token))
	}
	if err := Run(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if requestErr != nil || without != http.StatusUnauthorized || with != http.StatusOK {
		t.Fatalf("without %d, with %d, %v", without, with, requestErr)
	}
}
