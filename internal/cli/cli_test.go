package cli

import (
	"bytes"
	"context"
	"errors"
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
		"bind mode":   {"NEXUS_BIND_MODE": "public"},
		"data port":   {"NEXUS_DATA_PORT": "abc"},
		"admin port":  {"NEXUS_ADMIN_PORT": "70000"},
		"profile":     {"NEXUS_PROFILE": "turbo"},
		"tls":         {"NEXUS_TLS": "maybe"},
		"credentials": {"NEXUS_AWS_CREDENTIALS": "no-secret-here"},
		"no home":     {},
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

func TestParseCredentials(t *testing.T) {
	got, err := parseCredentials("a:1,b:2:with-colon")
	if err != nil || len(got) != 2 || got["a"] != "1" || got["b"] != "2:with-colon" {
		t.Fatalf("%v, %v", got, err)
	}
	if got, err := parseCredentials(""); err != nil || got != nil {
		t.Fatalf("empty: %v, %v", got, err)
	}
	for _, bad := range []string{"justkey", ":secret", "key:", "a:1,b"} {
		if _, err := parseCredentials(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestCredentialErrorNeverRepeatsTheValue(t *testing.T) {
	code, _, errs := run(context.Background(), map[string]string{"HOME": "/h", "NEXUS_AWS_CREDENTIALS": "AKIA:hunter2,broken"}, "up")
	if code != 1 || strings.Contains(errs, "hunter2") {
		t.Fatalf("code %d, output %q", code, errs)
	}
}

func TestTLSSetting(t *testing.T) {
	for value, want := range map[string]bool{"": false, "off": false, "on": true} {
		got, err := tlsEnabled(envOf(map[string]string{"NEXUS_TLS": value}))
		if err != nil || got != want {
			t.Errorf("%q: %v, %v", value, got, err)
		}
	}
}

// startUp runs the real command with the given settings, and returns its admin port.
func startUp(t *testing.T, settings map[string]string) (string, *syncBuffer, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	env := map[string]string{"NEXUS_DATA_DIR": t.TempDir(), "NEXUS_DATA_PORT": "0", "NEXUS_ADMIN_PORT": "0"}
	for k, v := range settings {
		env[k] = v
	}
	out := &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- Run(ctx, []string{"up"}, envOf(env), out, &bytes.Buffer{}) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "Admin API:") {
		if time.Now().After(deadline) {
			t.Fatalf("didn't start: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	_, after, _ := strings.Cut(out.String(), "Admin API:")
	_, adminPort, err := net.SplitHostPort(strings.TrimSpace(after))
	if err != nil {
		t.Fatal(err)
	}
	return adminPort, out, func() {
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("exit code %d", code)
		}
		http.DefaultClient.CloseIdleConnections()
	}
}

func TestStatusAndCACommands(t *testing.T) {
	dir := t.TempDir()
	adminPort, out, stop := startUp(t, map[string]string{"NEXUS_DATA_DIR": dir, "NEXUS_TLS": "on", "NEXUS_AWS_CREDENTIALS": "AKIA:hunter2"})
	defer stop()
	if s := out.String(); !strings.Contains(s, "TLS:") || !strings.Contains(s, "Signatures: checked") || strings.Contains(s, "hunter2") {
		t.Fatalf("output: %q", s)
	}
	m := map[string]string{"NEXUS_DATA_DIR": dir, "NEXUS_ADMIN_PORT": adminPort}
	code, stdout, errs := run(context.Background(), m, "status")
	if code != 0 || !strings.Contains(stdout, `"sqs"`) {
		t.Fatalf("status: %d %q %q", code, stdout, errs)
	}
	code, stdout, errs = run(context.Background(), m, "ca")
	if code != 0 || !strings.Contains(stdout, "BEGIN CERTIFICATE") || strings.Contains(stdout, "PRIVATE") {
		t.Fatalf("ca: %d %q %q", code, stdout, errs)
	}
}

func TestDefaultOutputMentionsNeitherTLSNorSignatures(t *testing.T) {
	_, out, stop := startUp(t, nil)
	defer stop()
	if s := out.String(); strings.Contains(s, "TLS:") || strings.Contains(s, "Signatures:") {
		t.Fatalf("output: %q", s)
	}
}

func TestStatusAndCAFailures(t *testing.T) {
	ctx := context.Background()
	empty := map[string]string{"NEXUS_DATA_DIR": t.TempDir(), "NEXUS_ADMIN_PORT": "1"}
	if code, _, errs := run(ctx, empty, "status"); code != 1 || !strings.Contains(errs, "admin token") {
		t.Errorf("no token: %d %q", code, errs)
	}
	if code, _, errs := run(ctx, empty, "ca"); code != 1 || !strings.Contains(errs, "NEXUS_TLS=on") {
		t.Errorf("no CA: %d %q", code, errs)
	}
	for _, cmd := range []string{"status", "ca"} {
		if code, _, errs := run(ctx, map[string]string{}, cmd); code != 1 || !strings.Contains(errs, "NEXUS_DATA_DIR") {
			t.Errorf("%s with no directory: %d %q", cmd, code, errs)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "admin-token"), []byte("the-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer refusing.Close()
	_, p, err := net.SplitHostPort(refusing.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(ctx, map[string]string{"NEXUS_DATA_DIR": dir, "NEXUS_ADMIN_PORT": p}, "status"); code != 1 || !strings.Contains(errs, "refused") {
		t.Errorf("refused: %d %q", code, errs)
	}
	refusing.Close()
	if code, _, _ := run(ctx, map[string]string{"NEXUS_DATA_DIR": dir, "NEXUS_ADMIN_PORT": p}, "status"); code != 1 {
		t.Error("expected a failure once the server is gone")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestStatusAndCAReportOutputFailures(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "tls"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls", "ca.pem"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(context.Background(), []string{"ca"}, envOf(map[string]string{"NEXUS_DATA_DIR": dir}), failingWriter{}, &bytes.Buffer{}); code != 1 {
		t.Fatalf("code = %d", code)
	}
}
