package certs_test

import (
	"context"
	"crypto/x509"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/certs"
	"github.com/hyperspike/gitdb/internal/certs/certstest"
)

func TestIdentityOf(t *testing.T) {
	uri := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	for _, tc := range []struct {
		uris []string
		want certs.Identity
		ok   bool
	}{
		{[]string{"spiffe://gitdb/node/n1"}, certs.Identity{Role: certs.RoleNode, Name: "n1"}, true},
		{[]string{"spiffe://gitdb/router/r1", "https://example.com/x"}, certs.Identity{Role: certs.RoleRouter, Name: "r1"}, true},
		{[]string{"spiffe://other/node/n1", "spiffe://gitdb/admin/ops"}, certs.Identity{Role: certs.RoleAdmin, Name: "ops"}, true},
		{nil, certs.Identity{}, false},
		{[]string{"spiffe://other/node/n1"}, certs.Identity{}, false},                             // another trust domain
		{[]string{"spiffe://gitdb/postgres/pg1"}, certs.Identity{}, false},                        // unknown role
		{[]string{"spiffe://gitdb/node/"}, certs.Identity{}, false},                               // no name
		{[]string{"spiffe://gitdb/node/a/b"}, certs.Identity{}, false},                            // extra segment
		{[]string{"spiffe://gitdb/node/n1?x=1"}, certs.Identity{}, false},                         // query
		{[]string{"spiffe://gitdb/node/n1", "spiffe://gitdb/router/r1"}, certs.Identity{}, false}, // two identities
	} {
		c := &x509.Certificate{}
		for _, s := range tc.uris {
			c.URIs = append(c.URIs, uri(s))
		}
		got, err := certs.IdentityOf(c, "gitdb")
		if tc.ok != (err == nil) || got != tc.want {
			t.Errorf("%v: got %v, %v; want %v, ok=%v", tc.uris, got, err, tc.want, tc.ok)
		}
		if err != nil && !errors.Is(err, certs.ErrNoIdentity) {
			t.Errorf("%v: err %v is not ErrNoIdentity", tc.uris, err)
		}
	}
}

func TestIdentityURIRoundTrip(t *testing.T) {
	id := certs.Identity{Role: certs.RoleReconciler, Name: "rc1"}
	got, err := certs.IdentityOf(&x509.Certificate{URIs: []*url.URL{id.URI("prod.example")}}, "prod.example")
	if err != nil || got != id {
		t.Fatalf("got %v, %v", got, err)
	}
}

// A Source picks up rewritten files, keeps the old pair when the new one doesn't load, and
// reports each failure once.
func TestSourceReload(t *testing.T) {
	ca, err := certstest.NewCA("ca")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	id := certs.Identity{Role: certs.RoleNode, Name: "n1"}
	f, err := ca.Write(dir, certstest.Cert{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	var errs, reloads int
	src, err := certs.Load(f, certs.Options{CheckEvery: time.Second, Now: func() time.Time { return now },
		OnError: func(error) { errs++ }, OnReload: func() { reloads++ }})
	if err != nil {
		t.Fatal(err)
	}
	first := src.Certificate()

	write := func(path string, b []byte) {
		t.Helper()
		if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	cp, kp, err := ca.Issue(certstest.Cert{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	write(f.CertFile, cp)
	write(f.KeyFile, kp)
	if src.Certificate() != first {
		t.Fatal("reloaded before CheckEvery")
	}
	now = now.Add(2 * time.Second)
	second := src.Certificate()
	if second == first || reloads != 1 {
		t.Fatalf("not reloaded after CheckEvery (reloads=%d)", reloads)
	}

	// A new certificate without its key: the pair doesn't match, the old one stays.
	cp2, _, err := ca.Issue(certstest.Cert{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	write(f.CertFile, cp2)
	now = now.Add(2 * time.Second)
	if src.Certificate() != second || errs != 1 {
		t.Fatalf("mismatched pair: errs=%d, kept old=%v", errs, src.Certificate() == second)
	}
	now = now.Add(2 * time.Second)
	_ = src.Certificate()
	if errs != 1 {
		t.Fatalf("the same failure was reported %d times", errs)
	}
	// Restoring the matching cert recovers.
	write(f.CertFile, cp)
	src.Reload()
	if src.Certificate() == second || reloads != 2 {
		t.Fatalf("not recovered (reloads=%d)", reloads)
	}
}

func TestLoadRequiresFiles(t *testing.T) {
	if _, err := certs.Load(certs.Files{}, certs.Options{}); err == nil {
		t.Fatal("loaded nothing")
	}
	if _, err := certs.Load(certs.Files{CertFile: "x"}, certs.Options{}); err == nil {
		t.Fatal("loaded a cert without a key")
	}
	if _, err := certs.Load(certs.Files{CAFile: filepath.Join(t.TempDir(), "missing")}, certs.Options{}); err == nil {
		t.Fatal("loaded a missing CA file")
	}
}

// With Watch, a renewal is picked up (and reported) without any handshake asking for it.
func TestSourceWatch(t *testing.T) {
	ca, err := certstest.NewCA("ca")
	if err != nil {
		t.Fatal(err)
	}
	id := certs.Identity{Role: certs.RoleRouter, Name: "r1"}
	f, err := ca.Write(t.TempDir(), certstest.Cert{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reloaded := make(chan struct{}, 1)
	if _, err := certs.Load(f, certs.Options{CheckEvery: 5 * time.Millisecond, Watch: ctx,
		OnReload: func() { reloaded <- struct{}{} }}); err != nil {
		t.Fatal(err)
	}
	cp, kp, err := ca.Issue(certstest.Cert{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	pair := append(cp, kp...)
	if err := os.WriteFile(f.CertFile+".tmp", pair, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.CertFile+".tmp", f.CertFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.KeyFile+".tmp", kp, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.KeyFile+".tmp", f.KeyFile); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("no reload without a handshake")
	}
}
