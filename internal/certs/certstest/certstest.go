// Package certstest issues throwaway CAs and service certificates for tests and the
// in-process cluster, so nothing needs openssl.
package certstest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/hyperspike/gitdb/internal/certs"
)

// CA is a self-signed test CA.
type CA struct {
	Cert *x509.Certificate
	Key  *ecdsa.PrivateKey
	PEM  []byte
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	return n
}

// NewCA returns a CA valid for a day.
func NewCA(name string) (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, Key: key, PEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
}

// Cert describes a certificate to issue.
type Cert struct {
	// ID becomes the spiffe:// URI SAN in TrustDomain (empty: certs.DefaultTrustDomain). A
	// zero ID issues a certificate without one.
	ID          certs.Identity
	TrustDomain string
	// DNSNames are added beside localhost and 127.0.0.1.
	DNSNames []string
	// NotAfter defaults to a day from now.
	NotAfter time.Time
	// ClientOnly leaves out serverAuth.
	ClientOnly bool
}

// Issue returns PEM certificate and key.
func (ca *CA) Issue(c Cert) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if c.NotAfter.IsZero() {
		c.NotAfter = time.Now().Add(24 * time.Hour)
	}
	usage := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	if c.ClientOnly {
		usage = usage[1:]
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: c.ID.Name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: c.NotAfter,
		DNSNames: append([]string{"localhost"}, c.DNSNames...), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: usage,
	}
	if c.ID != (certs.Identity{}) {
		td := c.TrustDomain
		if td == "" {
			td = certs.DefaultTrustDomain
		}
		tmpl.URIs = append(tmpl.URIs, c.ID.URI(td))
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Key)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), nil
}

// WriteCA writes the CA bundle to dir/ca.pem, unless it already holds it, and returns its
// path. Leaving an unchanged file alone keeps services that watch it from reloading.
func (ca *CA) WriteCA(dir string) (string, error) {
	p := filepath.Join(dir, "ca.pem")
	if b, err := os.ReadFile(p); err == nil && bytes.Equal(b, ca.PEM) { // #nosec G304 -- the test's own directory
		return p, nil
	}
	return p, os.WriteFile(p, ca.PEM, 0o600)
}

// Write issues c and writes it to dir as <role>-<name>.pem and -key.pem (mode 0600), with the
// CA bundle in dir/ca.pem.
func (ca *CA) Write(dir string, c Cert) (certs.Files, error) {
	caFile, err := ca.WriteCA(dir)
	if err != nil {
		return certs.Files{}, err
	}
	cp, kp, err := ca.Issue(c)
	if err != nil {
		return certs.Files{}, err
	}
	base := filepath.Join(dir, fmt.Sprintf("%s-%s", c.ID.Role, c.ID.Name))
	f := certs.Files{CAFile: caFile, CertFile: base + ".pem", KeyFile: base + "-key.pem"}
	if err := os.WriteFile(f.CertFile, cp, 0o600); err != nil {
		return f, err
	}
	return f, os.WriteFile(f.KeyFile, kp, 0o600)
}
