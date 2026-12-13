package store

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/certs/certstest"
)

// sslrootcert reloads (M4.X1): a verify-full connection checks the server against the bundle
// as it is now, so PostgreSQL's CA rotates without restarting the services.
func TestReloadRootCA(t *testing.T) {
	old := rootCACheckEvery
	rootCACheckEvery = time.Millisecond
	t.Cleanup(func() { rootCACheckEvery = old })

	caA, err := certstest.NewCA("pg A")
	if err != nil {
		t.Fatal(err)
	}
	caB, err := certstest.NewCA("pg B")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "root.pem")
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(root+".tmp", b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(root+".tmp", root); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	write(caA.PEM)

	dsn := "postgres://u@pg1:5432,pg2:5433/db?sslmode=verify-full&sslrootcert=" + root
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := reloadRootCA(dsn, cfg); err != nil {
		t.Fatal(err)
	}
	tcs := []*tls.Config{cfg.ConnConfig.TLSConfig}
	for _, fb := range cfg.ConnConfig.Fallbacks {
		if fb.TLSConfig != nil {
			tcs = append(tcs, fb.TLSConfig)
		}
	}
	if len(tcs) < 2 {
		t.Fatalf("want a TLS config per host, got %d", len(tcs))
	}
	server := func(ca *certstest.CA, host string) tls.ConnectionState {
		t.Helper()
		cp, _, err := ca.Issue(certstest.Cert{DNSNames: []string{host}})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := pem.Decode(cp)
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return tls.ConnectionState{PeerCertificates: []*x509.Certificate{c}}
	}
	for _, tc := range tcs {
		host := tc.ServerName
		if !tc.InsecureSkipVerify || tc.VerifyConnection == nil || tc.RootCAs != nil {
			t.Fatalf("%s: config not switched to VerifyConnection", host)
		}
		if err := tc.VerifyConnection(server(caA, host)); err != nil {
			t.Fatalf("%s: CA A refused: %v", host, err)
		}
		if err := tc.VerifyConnection(server(caB, host)); err == nil {
			t.Fatalf("%s: CA B accepted before rotation", host)
		}
		if err := tc.VerifyConnection(server(caA, "elsewhere")); err == nil {
			t.Fatalf("%s: a certificate for another host accepted", host)
		}
	}
	write(caB.PEM)
	for _, tc := range tcs {
		if err := tc.VerifyConnection(server(caB, tc.ServerName)); err != nil {
			t.Fatalf("%s: CA B refused after rotation: %v", tc.ServerName, err)
		}
		if err := tc.VerifyConnection(server(caA, tc.ServerName)); err == nil {
			t.Fatalf("%s: CA A still accepted after it left the bundle", tc.ServerName)
		}
	}
}
