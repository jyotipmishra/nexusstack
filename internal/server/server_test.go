package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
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
func (p *fakeProvider) WriteError(http.ResponseWriter, error) {}
func (p *fakeProvider) Services() []kernel.Service            { return p.services }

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

func TestUnusableDataDirectoryIsNotFatalUntilUsed(t *testing.T) {
	// The store opens lazily, so a service that needs it reports the failure from Start.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config(t)
	cfg.DataDir = filepath.Join(file, "sub")
	cfg.Ready = func(string, string) { cancel() }
	if err := Run(ctx, cfg); err != nil {
		t.Fatal(err)
	}
}
