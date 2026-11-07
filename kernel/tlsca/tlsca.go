// Package tlsca runs a small certificate authority for one NexusStack install.
//
// The CA is name-constrained: even if its key were stolen, it couldn't issue a certificate
// that clients accept for any real website, only for local names. That's why it's safe for
// a developer to trust it. Server keys stay in memory and are never written to disk.
package tlsca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"path/filepath"
	"sync"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/secret"
)

const (
	caFile      = "ca.pem"
	caKeyFile   = "ca-key.pem"
	caValidity  = 10 * 365 * 24 * time.Hour
	leafValid   = 90 * 24 * time.Hour
	renewBefore = 7 * 24 * time.Hour
	backdate    = time.Hour // Tolerates clocks that differ slightly.
)

// Names a server certificate covers. A TLS wildcard matches one label, so S3-style
// bucket.s3.nexus.localhost needs its own entry.
var (
	serverDNSNames = []string{"localhost", "nexus", "*.nexus.localhost", "*.s3.nexus.localhost"}
	serverIPs      = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
)

// CertPath returns where the CA certificate for a directory is kept.
func CertPath(dir string) string { return filepath.Join(dir, caFile) }

// CA issues server certificates for local names.
type CA struct {
	clock clock.Clock
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	mu    sync.Mutex
	leaf  *tls.Certificate
}

// Load returns the CA stored in dir, creating one on first use.
func Load(dir string, c clock.Clock) (*CA, error) {
	ca := &CA{clock: c}
	keyPEM, err := secret.Read(filepath.Join(dir, caKeyFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := ca.create(dir); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if err := ca.parse(dir, keyPEM); err != nil {
			return nil, err
		}
	}
	if !c.Now().Before(ca.cert.NotAfter) {
		return nil, fmt.Errorf("the local CA in %s has expired: delete that directory to create a new one, then trust the new %s", dir, caFile)
	}
	return ca, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)) // crypto/rand doesn't fail.
	return n
}

func newKey() *ecdsa.PrivateKey {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader) // crypto/rand doesn't fail.
	return key
}

func (ca *CA) create(dir string) error {
	now := ca.clock.Now()
	key := newKey()
	template := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "NexusStack local CA", Organization: []string{"NexusStack"}},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.Add(caValidity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		// The limits that make this CA safe to trust.
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{"localhost", "nexus.localhost", "nexus"},
		PermittedIPRanges: []*net.IPNet{
			{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)},
			{IP: net.IPv6loopback, Mask: net.CIDRMask(128, 128)},
		},
	}
	der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key) // The template is valid.
	cert, _ := x509.ParseCertificate(der)                                                  // Just produced above.
	keyDER, _ := x509.MarshalECPrivateKey(key)                                             // A P-256 key always marshals.
	// The key goes first, so a crash between the writes can't leave a certificate with no key.
	err := secret.Write(filepath.Join(dir, caKeyFile), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		return fmt.Errorf("save the CA key: %w", err)
	}
	err = secret.Write(CertPath(dir), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	if err != nil {
		return fmt.Errorf("save the CA certificate: %w", err)
	}
	ca.cert, ca.key = cert, key
	return nil
}

func (ca *CA) parse(dir string, keyPEM []byte) error {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return fmt.Errorf("%s isn't a valid key: delete %s to create a new CA", caKeyFile, dir)
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("%s isn't a valid key: delete %s to create a new CA: %w", caKeyFile, dir, err)
	}
	certPEM, err := secret.Read(CertPath(dir))
	if err != nil {
		return fmt.Errorf("read the CA certificate: delete %s to create a new CA: %w", dir, err)
	}
	block, _ = pem.Decode(certPEM)
	if block == nil {
		return fmt.Errorf("%s isn't a valid certificate: delete %s to create a new CA", caFile, dir)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("%s isn't a valid certificate: delete %s to create a new CA: %w", caFile, dir, err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return fmt.Errorf("%s and %s don't match: delete %s to create a new CA", caKeyFile, caFile, dir)
	}
	ca.cert, ca.key = cert, key
	return nil
}

// issue creates a server certificate for the given names.
func (ca *CA) issue(dnsNames []string, ips []net.IP) *tls.Certificate {
	now := ca.clock.Now()
	key := newKey()
	template := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: "NexusStack local server"},
		NotBefore:    now.Add(-backdate),
		NotAfter:     now.Add(leafValid),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, _ := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key) // The template is valid.
	leaf, _ := x509.ParseCertificate(der)                                                    // Just produced above.
	return &tls.Certificate{Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: key, Leaf: leaf}
}

// certificate returns the current server certificate, renewing it before it expires, so a
// long-running instance never serves an expired one.
func (ca *CA) certificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if ca.leaf == nil || ca.leaf.Leaf.NotAfter.Sub(ca.clock.Now()) <= renewBefore {
		ca.leaf = ca.issue(serverDNSNames, serverIPs)
	}
	return ca.leaf, nil
}

// ServerConfig returns TLS settings for serving with this CA's certificates.
func (ca *CA) ServerConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: ca.certificate}
}
