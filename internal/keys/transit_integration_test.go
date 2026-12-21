//go:build integration

package keys

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TestTransit runs the OrgKEKs conformance test against an OpenBao dev server's Transit engine
// (GITDB_TEST_BAO_IMAGE overrides the image).
func TestTransit(t *testing.T) {
	ctx := context.Background()
	image := "openbao/openbao:2.4.4"
	if v := os.Getenv("GITDB_TEST_BAO_IMAGE"); v != "" {
		image = v
	}
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			Image: image, Cmd: []string{"server", "-dev", "-dev-root-token-id=root", "-dev-listen-address=0.0.0.0:8200"},
			ExposedPorts: []string{"8200/tcp"},
			WaitingFor:   wait.ForHTTP("/v1/sys/health").WithPort("8200/tcp").WithStartupTimeout(time.Minute),
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctr.Terminate(ctx) }()
	host, _ := ctr.Host(ctx)
	port, _ := ctr.MappedPort(ctx, "8200/tcp")
	addr := "http://" + host + ":" + port.Port()
	tr := NewTransit(addr, "", "root")
	// Mount Transit: a sys call, outside the mount the client is for.
	sys := &Transit{addr: tr.addr, mount: "sys", token: "root", hc: tr.hc}
	if err := sys.call(ctx, http.MethodPost, "mounts/transit", map[string]any{"type": "transit"}, nil); err != nil {
		t.Fatal(err)
	}
	testOrgKEKs(t, tr)
	testTransitSigner(t, tr)
	testKVSecrets(t, tr)
}

// testKVSecrets reads a mirror credential from the dev server's KV v2 mount, "secret".
func testKVSecrets(t *testing.T, tr *Transit) {
	ctx := context.Background()
	kv := &Transit{addr: tr.addr, mount: "secret", token: "root", hc: tr.hc}
	if err := kv.call(ctx, http.MethodPost, "data/gitdb-mirrors/3/github", map[string]any{"data": map[string]string{"token": "s3cret"}}, nil); err != nil {
		t.Fatal(err)
	}
	s := NewKVSecrets(tr.addr, "root")
	if v, err := s.Read(ctx, "secret/gitdb-mirrors/3/github#token"); err != nil || v != "s3cret" {
		t.Fatalf("Read = %q, %v", v, err)
	}
	for _, ref := range []string{"secret/gitdb-mirrors/3/github#nope", "secret/gitdb-mirrors/3/none#token"} {
		if _, err := s.Read(ctx, ref); !errors.Is(err, ErrNoSecret) {
			t.Fatalf("Read(%s) = %v", ref, err)
		}
	}
}

// testTransitSigner checks the M6.G1 signer on Transit: the instance key made on first use,
// an org key, rotation, and signatures ssh-keygen verifies against the listed keys.
func testTransitSigner(t *testing.T, tr *Transit) {
	ctx := context.Background()
	s := NewTransitSigner(tr)
	msg := []byte("a commit\n")
	armored, key, err := SSHSign(ctx, s, 5, msg)
	if err != nil {
		t.Fatal(err)
	}
	if key.Name != "gitdb-signing" || key.Version != 1 {
		t.Fatalf("signed by %+v", key)
	}
	if err := verifySSHSig(t, msg, armored, key); err != nil {
		t.Fatalf("the instance key's signature doesn't verify: %v", err)
	}
	// Org 5 gets a key; the one-minute miss cache is skipped by moving the clock.
	if err := tr.call(ctx, http.MethodPost, "keys/"+SigningKeyName(5), map[string]any{"type": "ed25519"}, nil); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	a1, k1, err := SSHSign(ctx, s, 5, msg)
	if err != nil || k1.Name != "gitdb-signing-org-5" || k1.Version != 1 {
		t.Fatalf("org key: %+v, %v", k1, err)
	}
	if err := tr.call(ctx, http.MethodPost, "keys/"+SigningKeyName(5)+"/rotate", nil, nil); err != nil {
		t.Fatal(err)
	}
	a2, k2, err := SSHSign(ctx, s, 5, msg)
	if err != nil || k2.Version != 2 {
		t.Fatalf("rotated: %+v, %v", k2, err)
	}
	ks, err := s.Keys(ctx, 5)
	if err != nil || len(ks) != 2 {
		t.Fatalf("Keys(5) = %+v, %v", ks, err)
	}
	for _, a := range [][]byte{a1, a2} {
		if err := verifySSHSig(t, msg, a, ks...); err != nil {
			t.Fatalf("an org signature doesn't verify against the listed keys: %v", err)
		}
	}
	// KeyAdmin: org 6 has no key; RotateKey creates it, then rotates it, and signing uses it
	// at once (the miss cache is dropped).
	s.now = time.Now
	if _, k, err := SSHSign(ctx, s, 6, msg); err != nil || k.Org != 0 {
		t.Fatalf("org 6 before a key: %+v, %v", k, err)
	}
	r1, err := s.RotateKey(ctx, 6)
	if err != nil || r1.Name != "gitdb-signing-org-6" || r1.Version != 1 {
		t.Fatalf("RotateKey(6) creating: %+v, %v", r1, err)
	}
	if _, k, err := SSHSign(ctx, s, 6, msg); err != nil || k.Org != 6 || k.Version != 1 {
		t.Fatalf("org 6 after its key: %+v, %v", k, err)
	}
	if r2, err := s.RotateKey(ctx, 6); err != nil || r2.Version != 2 {
		t.Fatalf("RotateKey(6) rotating: %+v, %v", r2, err)
	}
	// OpenPGP on Transit: v2 signs, v1 (older) still certifies through key_version.
	psig, pk, err := PGPSign(ctx, s, 6, msg, time.Now())
	if err != nil || pk.Version != 2 {
		t.Fatalf("PGPSign on transit: %+v, %v", pk, err)
	}
	var pubs [][]byte
	for _, v := range []SigningKey{r1, pk} {
		p, err := PGPPublicKey(ctx, s, v, "gitdb (org 6)")
		if err != nil {
			t.Fatalf("certifying v%d: %v", v.Version, err)
		}
		pubs = append(pubs, p)
	}
	if out, err := gpgVerify(t, msg, psig, pubs...); err != nil || !strings.Contains(out, PGPFingerprint(pk)) {
		t.Fatalf("gpg --verify of a transit signature: %v\n%s", err, out)
	}
}
