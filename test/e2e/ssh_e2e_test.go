//go:build e2e

package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestSSH covers what only SSH has (M3.T1), under each client container's OpenSSH: an org
// CA's certificate logs in, a revoked certificate doesn't, a deploy key is held to its scope,
// and OpenSSH with UpdateHostKeys learns the router's other host key.
func TestSSH(t *testing.T) {
	e := setup(t)
	if e.SSH == nil || !e.Clients["git"] {
		t.Skip("needs ssh in GITDB_E2E_TRANSPORTS and git in GITDB_E2E_CLIENTS")
	}
	g := newGit(t, e)
	o := e.newOrg(t, "ssh")
	api, web := e.repo(t, o, "api", false), e.repo(t, o, "web", false)
	src := t.TempDir()
	g.run(src, "init", "-q")
	head := g.commit(src, map[string]string{"f": "1\n"}, "one")
	g.run(src, "push", "-q", e.url("ssh", o, api, "writer"), "main")
	g.run(src, "push", "-q", e.url("ssh", o, web, "writer"), "main")

	t.Run("certificate login and revocation", func(t *testing.T) {
		g := *g
		g.t = t
		user := "cert-" + o.name
		e.api(t, e.admin, "POST", "/users", map[string]any{"name": user}, nil)
		e.api(t, e.admin, "POST", "/orgs/"+o.name+"/grants", map[string]any{"principal": user, "role": "write"}, nil)
		_, caKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ca, err := ssh.NewSignerFromKey(caKey)
		if err != nil {
			t.Fatal(err)
		}
		var issuer struct{ ID int64 }
		e.api(t, e.admin, "POST", "/issuers", map[string]any{"kind": "ssh_ca", "org": o.name, "principal_pattern": "cert-*",
			"public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ca.PublicKey())))}, &issuer)
		certAlias := func(serial uint64) string {
			key, signer := e.SSH.newKey(t, fmt.Sprintf("%s-%d", user, serial))
			cert := &ssh.Certificate{Key: signer.PublicKey(), Serial: serial, CertType: ssh.UserCert,
				KeyId: fmt.Sprintf("%s-%d", user, serial), ValidPrincipals: []string{user},
				ValidAfter: uint64(time.Now().Add(-5 * time.Minute).Unix()), ValidBefore: uint64(time.Now().Add(time.Hour).Unix()), // #nosec G115 -- now is after 1970
				Permissions: ssh.Permissions{Extensions: map[string]string{"permit-pty": ""}}}
			if err := cert.SignCert(rand.Reader, ca); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(key+"-cert.pub", ssh.MarshalAuthorizedKey(cert), 0o600); err != nil {
				t.Fatal(err)
			}
			alias := fmt.Sprintf("%s-cert%d", user, serial)
			e.SSH.alias(t, alias, key, key+"-cert.pub")
			return alias
		}
		one := certAlias(1)
		if refs := g.lsRemote(e.SSH.url(one, api)); refs["refs/heads/main"] != head {
			t.Fatalf("ls-remote with a certificate: %v", refs)
		}
		dst := t.TempDir()
		g.run(dst, "clone", "-q", e.SSH.url(one, api), ".")
		g.commit(dst, map[string]string{"g": "cert\n"}, "by cert")
		g.run(dst, "push", "-q", "origin", "main")

		e.api(t, e.admin, "POST", fmt.Sprintf("/issuers/%d/revocations", issuer.ID), map[string]any{"serial": 1}, nil)
		if out, err := g.try(t.TempDir(), "ls-remote", e.SSH.url(one, api)); err == nil {
			t.Fatalf("a revoked certificate still works:\n%s", out)
		}
		two := certAlias(2)
		g.run(t.TempDir(), "ls-remote", e.SSH.url(two, api))
	})

	t.Run("deploy key scope", func(t *testing.T) {
		g := *g
		g.t = t
		var repos []struct {
			ID   int64
			Path string
		}
		e.api(t, e.admin, "GET", "/orgs/"+o.name+"/repos", nil, &repos)
		var id int64
		for _, r := range repos {
			if r.Path == api {
				id = r.ID
			}
		}
		user := "deploy-" + o.name
		e.api(t, e.admin, "POST", "/users", map[string]any{"name": user}, nil)
		e.api(t, e.admin, "POST", "/orgs/"+o.name+"/grants", map[string]any{"principal": user, "role": "admin"}, nil)
		key, signer := e.SSH.newKey(t, user)
		e.api(t, e.admin, "POST", "/ssh-keys", map[string]any{"principal": user, "description": "deploy",
			"public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
			"scope":      map[string]any{"repos": []int64{id}, "max_role": "read"}}, nil)
		e.SSH.alias(t, user, key, "")
		dst := t.TempDir()
		g.run(dst, "clone", "-q", e.SSH.url(user, api), ".")
		if out := g.fail(dst, "push", "origin", "main:refs/heads/x"); !strings.Contains(out, "permission denied") {
			t.Fatalf("deploy key push:\n%s", out)
		}
		if out := g.fail(t.TempDir(), "ls-remote", e.SSH.url(user, web)); !strings.Contains(out, "repository not found") {
			t.Fatalf("deploy key on another repo:\n%s", out)
		}
	})

	t.Run("host key rotation seen by OpenSSH", func(t *testing.T) {
		// known_hosts with the ed25519 key only; the router announces the ECDSA key too
		// (hostkeys-00) and proves it, and OpenSSH with UpdateHostKeys adds it.
		b, err := os.ReadFile(e.SSH.KnownHosts)
		if err != nil {
			t.Fatal(err)
		}
		var ed, ecdsa string
		for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
			if strings.Contains(line, " ssh-ed25519 ") {
				ed = line
			} else {
				ecdsa = strings.Join(strings.Fields(line)[1:], " ")
			}
		}
		kh := filepath.Join(t.TempDir(), "known_hosts")
		a := e.SSH.aliases[o.sshReader]
		for attempt := range 3 {
			if err := os.WriteFile(kh, []byte(ed+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			// The session stays open for a moment (a flush after a pause) so the proof, which
			// OpenSSH handles asynchronously, arrives before it exits.
			pr, pw := io.Pipe()
			go func() { time.Sleep(2 * time.Second); _, _ = pw.Write([]byte("0000")); _ = pw.Close() }()
			cmd := exec.CommandContext(ctx, "ssh", "-F", "/dev/null", "-i", a.Key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", // #nosec G204 -- test
				"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+kh, "-o", "UpdateHostKeys=yes",
				"-o", "HashKnownHosts=no", "-p", a.Port, "git@"+a.Host, "git-upload-pack '"+api+".git'")
			cmd.Stdin = pr
			out, err := cmd.CombinedOutput()
			cancel()
			if err != nil {
				t.Fatalf("ssh: %v\n%s", err, out)
			}
			got, _ := os.ReadFile(kh) // #nosec G304 -- test file
			if strings.Contains(string(got), ecdsa) {
				return
			}
			t.Logf("attempt %d: known_hosts without the ECDSA key:\n%s\nssh said:\n%s", attempt+1, got, out)
		}
		t.Fatal("OpenSSH never learned the announced host key")
	})
}
