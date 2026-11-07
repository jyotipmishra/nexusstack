package tlsca

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
)

func load(t *testing.T, dir string) *CA {
	t.Helper()
	ca, err := Load(dir, clock.Real{})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func roots(ca *CA) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return pool
}

func verify(ca *CA, leaf *tls.Certificate, name string) error {
	_, err := leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots(ca), DNSName: name, CurrentTime: ca.clock.Now()})
	return err
}

func TestServerCertificateCoversLocalNames(t *testing.T) {
	ca := load(t, t.TempDir())
	leaf, err := ca.certificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"localhost", "nexus", "api.nexus.localhost", "bucket.s3.nexus.localhost", "127.0.0.1", "::1"} {
		if err := verify(ca, leaf, name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"example.com", "localhost.example.com", "nexus.localhost.example.com", "10.0.0.1", "a.b.c.nexus.localhost"} {
		if err := verify(ca, leaf, name); err == nil {
			t.Errorf("%s should not be covered", name)
		}
	}
}

// TestStolenKeyCannotImpersonateRealSites is the reason this CA is safe to trust. It issues
// certificates with the CA's own key, as an attacker holding it would.
func TestStolenKeyCannotImpersonateRealSites(t *testing.T) {
	ca := load(t, t.TempDir())
	for _, tc := range []struct {
		dns []string
		ips []net.IP
		use string
	}{
		{[]string{"example.com"}, nil, "example.com"},
		{[]string{"amazonaws.com"}, nil, "amazonaws.com"},
		{[]string{"sqs.us-east-1.amazonaws.com"}, nil, "sqs.us-east-1.amazonaws.com"},
		{[]string{"localhost.example.com"}, nil, "localhost.example.com"},
		{[]string{"nexus.example"}, nil, "nexus.example"},
		{nil, []net.IP{net.IPv4(8, 8, 8, 8)}, "8.8.8.8"},
		{nil, []net.IP{net.IPv4(127, 0, 0, 2)}, "127.0.0.2"},
	} {
		if err := verify(ca, ca.issue(tc.dns, tc.ips), tc.use); err == nil {
			t.Errorf("a stolen key could impersonate %s", tc.use)
		}
	}
	if err := verify(ca, ca.issue([]string{"evil.nexus.localhost"}, nil), "evil.nexus.localhost"); err != nil {
		t.Errorf("a local name should still work: %v", err)
	}
}

func TestCAIsConstrainedAndCannotCreateSubCAs(t *testing.T) {
	ca := load(t, t.TempDir())
	c := ca.cert
	if !c.IsCA || !c.PermittedDNSDomainsCritical || c.MaxPathLen != 0 || !c.MaxPathLenZero {
		t.Fatalf("%+v", c)
	}
	if len(c.PermittedDNSDomains) != 3 || len(c.PermittedIPRanges) != 2 {
		t.Fatalf("constraints: %v, %v", c.PermittedDNSDomains, c.PermittedIPRanges)
	}
}

func TestKeysArePrivateAndCertificateIsReadable(t *testing.T) {
	dir := t.TempDir()
	load(t, dir)
	info, err := os.Stat(filepath.Join(dir, caKeyFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v, %v", info.Mode().Perm(), err)
	}
	data, err := os.ReadFile(CertPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("not a certificate: %s", data)
	}
	if strings.Contains(string(data), "PRIVATE KEY") {
		t.Fatal("the shareable certificate file contains a private key")
	}
}

func TestLoadKeepsTheSameCA(t *testing.T) {
	dir := t.TempDir()
	first, second := load(t, dir), load(t, dir)
	if first.cert.SerialNumber.Cmp(second.cert.SerialNumber) != 0 || !first.key.Equal(second.key) {
		t.Fatal("reloading created a different CA, which would break anyone who trusted it")
	}
	leaf, err := first.certificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(second, leaf, "localhost"); err != nil {
		t.Fatal(err)
	}
}

func TestLoadReportsDamagedFiles(t *testing.T) {
	garbageDER := pem.EncodeToMemory(&pem.Block{Type: "X", Bytes: []byte("garbage")})
	other := t.TempDir()
	load(t, other)
	otherKey, err := os.ReadFile(filepath.Join(other, caKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		file    string
		content []byte
		want    string
	}{
		"key isn't PEM":       {caKeyFile, []byte("garbage"), "isn't a valid key"},
		"key is garbage":      {caKeyFile, garbageDER, "isn't a valid key"},
		"cert isn't PEM":      {caFile, []byte("garbage"), "isn't a valid certificate"},
		"cert is garbage":     {caFile, garbageDER, "isn't a valid certificate"},
		"key from another CA": {caKeyFile, otherKey, "don't match"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			load(t, dir)
			if err := os.WriteFile(filepath.Join(dir, tc.file), tc.content, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(dir, clock.Real{}); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "delete") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestLoadReportsMissingCertificate(t *testing.T) {
	dir := t.TempDir()
	load(t, dir)
	if err := os.Remove(CertPath(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, clock.Real{}); err == nil || !strings.Contains(err.Error(), "read the CA certificate") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadRefusesAnExposedKey(t *testing.T) {
	dir := t.TempDir()
	load(t, dir)
	if err := os.Chmod(filepath.Join(dir, caKeyFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, clock.Real{}); err == nil || !strings.Contains(err.Error(), "other users") {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateReportsWriteFailures(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(file, "sub"), clock.Real{}); err == nil {
		t.Fatal("expected a failure reading the key")
	}
	blocked := t.TempDir()
	if err := os.Mkdir(filepath.Join(blocked, caKeyFile+".tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(blocked, clock.Real{}); err == nil || !strings.Contains(err.Error(), "save the CA key") {
		t.Fatalf("err = %v", err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, caFile, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, clock.Real{}); err == nil || !strings.Contains(err.Error(), "save the CA certificate") {
		t.Fatalf("err = %v", err)
	}
}

func TestExpiredCAIsRefusedWithInstructions(t *testing.T) {
	dir := t.TempDir()
	fake := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if _, err := Load(dir, fake); err != nil {
		t.Fatal(err)
	}
	fake.Advance(caValidity - time.Second)
	if _, err := Load(dir, fake); err != nil {
		t.Fatalf("still valid: %v", err)
	}
	fake.Advance(time.Second)
	if _, err := Load(dir, fake); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("err = %v", err)
	}
}

func TestLeafIsReusedThenRenewedBeforeExpiry(t *testing.T) {
	fake := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ca, err := Load(t.TempDir(), fake)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := ca.certificate(nil)
	again, _ := ca.certificate(nil)
	if first != again {
		t.Fatal("should reuse a certificate that's still fresh")
	}
	fake.Advance(leafValid - renewBefore - time.Second)
	if same, _ := ca.certificate(nil); same != first {
		t.Fatal("renewed too early")
	}
	fake.Advance(time.Second)
	renewed, _ := ca.certificate(nil)
	if renewed == first {
		t.Fatal("should renew before expiry")
	}
	if err := verify(ca, renewed, "localhost"); err != nil {
		t.Fatal(err)
	}
	if !renewed.Leaf.NotBefore.Before(fake.Now()) {
		t.Fatal("a certificate should allow for slightly different clocks")
	}
}

func TestRealTLSConnection(t *testing.T) {
	ca := load(t, t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// A plain server, because httptest swaps in its own certificate.
	srv := &http.Server{ // nolint:gosec // A short-lived test server.
		Handler:           http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		TLSConfig:         ca.ServerConfig(),
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	defer func() {
		_ = srv.Close()
		<-done
	}()
	url := "https://" + ln.Addr().String()

	trusting := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots(ca), MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}}
	defer trusting.CloseIdleConnections()
	resp, err := trusting.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("protocol = %s; gRPC APIs on other clouds will need HTTP/2", resp.Proto)
	}

	untrusting := &http.Client{Transport: &http.Transport{}}
	defer untrusting.CloseIdleConnections()
	if _, err := untrusting.Get(url); err == nil {
		t.Fatal("a client that doesn't trust the CA should refuse")
	}

	old := &tls.Config{RootCAs: roots(ca), MaxVersion: tls.VersionTLS11, MinVersion: tls.VersionTLS10} //nolint:gosec // Testing that this is refused.
	conn, err := tls.Dial("tcp", ln.Addr().String(), old)
	if err == nil {
		_ = conn.Close()
		t.Fatal("TLS 1.1 should be refused")
	}
}
