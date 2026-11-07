package cli

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
)

func envOf(m map[string]string) Env {
	return func(k string) string { return m[k] }
}

func run(ctx context.Context, m map[string]string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(ctx, args, envOf(m), &out, &errb)
	return code, out.String(), errb.String()
}

func TestSimpleCommands(t *testing.T) {
	ctx := context.Background()
	if code, _, errs := run(ctx, nil); code != 2 || !strings.Contains(errs, "Usage") {
		t.Errorf("no args: %d %q", code, errs)
	}
	if code, _, errs := run(ctx, nil, "bogus"); code != 2 || !strings.Contains(errs, "unknown command") {
		t.Errorf("bogus: %d %q", code, errs)
	}
	if code, out, _ := run(ctx, nil, "version"); code != 0 || !strings.Contains(out, Version) {
		t.Errorf("version: %d %q", code, out)
	}
	if code, out, _ := run(ctx, nil, "help"); code != 0 || !strings.Contains(out, "Usage") {
		t.Errorf("help: %d %q", code, out)
	}
}

func TestConfigDefaultsAreLoopback(t *testing.T) {
	cfg, cleanup, err := config(envOf(map[string]string{"HOME": "/home/me"}), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if cfg.DataAddr != "127.0.0.1:4750" || cfg.AdminAddr != "127.0.0.1:4751" {
		t.Fatalf("addresses: %s %s", cfg.DataAddr, cfg.AdminAddr)
	}
	if cfg.DataDir != filepath.Join("/home/me", ".nexusstack", "data") || cfg.Durability != store.Normal {
		t.Fatalf("%+v", cfg)
	}
}

func TestConfigVariants(t *testing.T) {
	cfg, _, err := config(envOf(map[string]string{"NEXUS_BIND_MODE": "container", "NEXUS_PROFILE": "durable"}), &bytes.Buffer{})
	if err != nil || cfg.DataAddr != "0.0.0.0:4750" || cfg.DataDir != "/var/lib/nexus" || cfg.Durability != store.Full {
		t.Fatalf("container: %+v, %v", cfg, err)
	}
	cfg, _, err = config(envOf(map[string]string{"NEXUS_BIND_MODE": "loopback", "NEXUS_DATA_DIR": "/d", "NEXUS_PROFILE": "dev", "NEXUS_DATA_PORT": "1"}), &bytes.Buffer{})
	if err != nil || cfg.DataDir != "/d" || cfg.DataAddr != "127.0.0.1:1" {
		t.Fatalf("explicit: %+v, %v", cfg, err)
	}
}

func TestCIProfileUsesTemporaryState(t *testing.T) {
	cfg, cleanup, err := config(envOf(map[string]string{"NEXUS_PROFILE": "ci"}), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cfg.DataDir); !os.IsNotExist(err) {
		t.Fatalf("temporary state wasn't removed: %v", err)
	}
}

func TestCIProfileReportsUnusableTempDir(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if _, _, err := config(envOf(map[string]string{"NEXUS_PROFILE": "ci"}), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "temporary state") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfigErrors(t *testing.T) {
	for name, m := range map[string]map[string]string{
		"bind mode":  {"NEXUS_BIND_MODE": "public"},
		"data port":  {"NEXUS_DATA_PORT": "abc"},
		"admin port": {"NEXUS_ADMIN_PORT": "70000"},
		"profile":    {"NEXUS_PROFILE": "turbo"},
		"no home":    {},
	} {
		if code, _, errs := run(context.Background(), m, "up"); code != 1 || !strings.Contains(errs, "nexus:") {
			t.Errorf("%s: %d %q", name, code, errs)
		}
	}
}

func TestUpStartsAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"up"}, envOf(map[string]string{"NEXUS_DATA_DIR": t.TempDir(), "NEXUS_DATA_PORT": "0", "NEXUS_ADMIN_PORT": "0"}), &out, &bytes.Buffer{})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "NexusStack is running") {
		if time.Now().After(deadline) {
			t.Fatalf("didn't start: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit code %d", code)
	}
}

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	_, p, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{"NEXUS_ADMIN_PORT": p}
	if code, _, errs := run(context.Background(), m, "healthcheck"); code != 0 {
		t.Fatalf("healthy: %d %q", code, errs)
	}
	status = http.StatusServiceUnavailable
	if code, _, errs := run(context.Background(), m, "healthcheck"); code != 1 || !strings.Contains(errs, "isn't ready") {
		t.Fatalf("unready: %d %q", code, errs)
	}
	srv.Close()
	if code, _, _ := run(context.Background(), m, "healthcheck"); code != 1 {
		t.Fatal("expected a failure once the server is gone")
	}
	if code, _, _ := run(context.Background(), map[string]string{"NEXUS_ADMIN_PORT": "x"}, "healthcheck"); code != 1 {
		t.Fatal("expected a failure for a bad port")
	}
}
