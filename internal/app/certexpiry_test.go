package app

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCertExpiry(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, notAfter ...time.Time) string {
		var out []byte
		for i, na := range notAfter {
			k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			tmpl := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 1)), Subject: pkix.Name{CommonName: name},
				NotBefore: time.Now().Add(-time.Hour), NotAfter: na}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, out, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	soon, later := time.Unix(2000000000, 0), time.Unix(2100000000, 0)
	reg := prometheus.NewRegistry()
	registerCertExpiry(reg, map[string]string{"mtls": write("chain.pem", later, soon), "ca": filepath.Join(dir, "missing.pem"), "unset": ""})
	registerCertExpiry(reg, map[string]string{"https": write("https.pem", later)})
	want := `
# HELP gitdb_tls_cert_expiry_timestamp_seconds When the earliest-expiring certificate in each file stops being valid, by role (mtls, ca, https).
# TYPE gitdb_tls_cert_expiry_timestamp_seconds gauge
gitdb_tls_cert_expiry_timestamp_seconds{cert="ca"} 0
gitdb_tls_cert_expiry_timestamp_seconds{cert="https"} 2.1e+09
gitdb_tls_cert_expiry_timestamp_seconds{cert="mtls"} 2e+09
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "gitdb_tls_cert_expiry_timestamp_seconds"); err != nil {
		t.Fatal(err)
	}
}
