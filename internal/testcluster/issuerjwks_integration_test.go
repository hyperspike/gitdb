//go:build integration

package testcluster

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/oidctest"
	"github.com/hyperspike/gitdb/internal/store"
)

// 0047: an issuer whose public URL the router can't reach has its keys fetched from an
// in-cluster JWKS URL, over TLS from a CA of its own. Tokens still carry the public issuer.
// issuer set clears the URL and CA (the router falls back to the unreachable discovery, so new
// tokens are unavailable) and sets them again.
func TestIssuerInternalJWKS(t *testing.T) {
	idp := oidctest.New(t)
	idp.SetDown(true) // the public issuer: not reachable from the cluster
	internal, caPEM := jwksServer(t, idp)
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, []byte(caPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	junk := filepath.Join(t.TempDir(), "junk.pem")
	if err := os.WriteFile(junk, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	c := New(t, Options{Nodes: 3, Routers: 1})
	idp.Now = c.Clock().Now
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("service-account", "create", "acme", "ci")
	admin.ok("grant", "add", "acme", "--principal", "acme/ci", "--role", "write")

	add := func(extra ...string) []string {
		return append([]string{"issuer", "add", "--oidc", idp.Issuer(), "--audience", "gitdb", "--org", "acme"}, extra...)
	}
	admin.fails("400", add("--jwks-url", "http://jwks.example/keys")...)
	admin.fails("400", add("--jwks-url", "https://jwks.example/keys", "--ca-file", junk)...)
	admin.fails("for an --oidc issuer", "issuer", "add", "--ssh-ca", caFile, "--jwks-url", internal.URL)
	var iss struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(admin.ok(add("--jwks-url", internal.URL+"/keys", "--ca-file", caFile)...)), &iss); err != nil {
		t.Fatal(err)
	}
	id := jsonID(iss.ID)
	var list []struct {
		ID      int64  `json:"id"`
		JWKSURL string `json:"jwks_url"`
		CAPEM   string `json:"ca_pem"`
	}
	if err := json.Unmarshal([]byte(admin.ok("issuer", "list")), &list); err != nil || len(list) != 1 ||
		list[0].JWKSURL != internal.URL+"/keys" || list[0].CAPEM != strings.TrimSpace(caPEM) {
		t.Fatalf("issuer list: %+v %v", list, err)
	}
	admin.ok("trust-policy", "add", "acme", "--issuer", id, "--service-account", "ci", "--claim", "sub=ci:*")

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	tok := func(sub string) string { return idp.Token(map[string]any{"aud": "gitdb", "sub": sub}) }
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", tok("ci:1")), "main")
	if idp.JWKSFetches.Load() == 0 {
		t.Fatal("the keys weren't fetched from the internal JWKS")
	}
	// A token naming the internal host as its issuer is no token of this issuer's.
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api",
		idp.Token(map[string]any{"aud": "gitdb", "sub": "ci:2", "iss": internal.URL}))); err == nil {
		t.Fatalf("a token issued as the JWKS host was accepted\n%s", out)
	}

	// Cleared: the router goes back to the public issuer's discovery, which is down.
	admin.ok("issuer", "set", id)
	out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", tok("ci:3")))
	if err == nil || !strings.Contains(out, "503") {
		t.Fatalf("with the internal JWKS cleared: %v\n%s", err, out)
	}
	// The URL without its CA: the router's system roots don't have it.
	admin.ok("issuer", "set", id, "--jwks-url", internal.URL+"/keys")
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", tok("ci:4"))); err == nil || !strings.Contains(out, "503") {
		t.Fatalf("the internal JWKS without its CA: %v\n%s", err, out)
	}
	admin.fails("400", "issuer", "set", id, "--jwks-url", "ftp://x")
	admin.fails("404", "issuer", "set", "999", "--jwks-url", internal.URL+"/keys")
	admin.ok("issuer", "set", id, "--jwks-url", internal.URL+"/keys", "--ca-file", caFile)
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", tok("ci:5")))

	var updates int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM audit_log WHERE action = 'issuer.update'`).Scan(&updates); err != nil || updates != 3 {
		t.Fatalf("issuer.update audited %d times, %v", updates, err)
	}
}

// jwksServer serves idp's JWKS at /keys over TLS, with a certificate of its own for 127.0.0.1
// (httptest's is shared by every server), returning it as PEM.
func jwksServer(t *testing.T, idp *oidctest.Provider) (*httptest.Server, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "jwks"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(idp.JWKSHandler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
