//go:build integration

package testcluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	"github.com/hyperspike/gitdb/internal/store"
)

func needSSH(t *testing.T) {
	if !sshAvailable() {
		t.Skip("no ssh client on PATH")
	}
}

// sshAvailable says whether there is an ssh client on PATH.
func sshAvailable() bool {
	_, err := exec.LookPath("ssh")
	return err == nil
}

// sshGit runs git with core.sshCommand logging in with a key (plus extra ssh options).
type sshGit struct {
	g   *gitClient
	cmd string
}

func (g *gitClient) ssh(keyFile string, extra ...string) sshGit {
	return sshGit{g: g, cmd: SSHCommand(keyFile, extra...)}
}

func (s sshGit) try(dir string, args ...string) (string, error) {
	s.g.t.Helper()
	return s.g.try(dir, append([]string{"-c", "core.sshCommand=" + s.cmd}, args...)...)
}

func (s sshGit) run(dir string, args ...string) string {
	s.g.t.Helper()
	return s.g.run(dir, append([]string{"-c", "core.sshCommand=" + s.cmd}, args...)...)
}

// M3.S1: push, clone and fetch over SSH with registered keys, under protocol v0 (one stateful
// upload-pack) and v2 (stateless exchanges pinned to one replica), and the refusals.
func TestSSHPushFetch(t *testing.T) {
	needSSH(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	c.Seed("acme/api", false)
	c.Seed("acme/secret", false)
	alice := c.SSHKey("alice", "acme", "write", "")
	rita := c.SSHKey("rita", "acme", "read", "")
	g := newGitClient(t)
	asAlice, asRita := g.ssh(alice), g.ssh(rita)
	url := c.SSHURL(0, "acme/api")

	src := t.TempDir()
	g.run(src, "init", "-q")
	first := g.commit(src, "a", "1")
	asAlice.run(src, "push", "-q", url, "main", "main:refs/heads/dev")

	for _, v := range []string{"0", "1", "2"} {
		dst := t.TempDir()
		asRita.run(dst, "-c", "protocol.version="+v, "clone", "-q", url, ".")
		if got := g.run(dst, "rev-parse", "HEAD"); got != first {
			t.Fatalf("v%s clone HEAD = %s, want %s", v, got, first)
		}
	}

	dst := t.TempDir()
	asRita.run(dst, "clone", "-q", url, ".")
	second := g.commit(src, "a", "2")
	asAlice.run(src, "push", "-q", url, "main")
	for _, v := range []string{"0", "2"} {
		asRita.run(dst, "-c", "protocol.version="+v, "fetch", "-q", "origin")
		if got := g.run(dst, "rev-parse", "origin/main"); got != second {
			t.Fatalf("v%s fetch origin/main = %s, want %s", v, got, second)
		}
	}

	// Pushes with v1 asked for, deletes only, and a stale push.
	g.commit(src, "a", "3")
	asAlice.run(src, "-c", "protocol.version=1", "push", "-q", url, "main")
	asAlice.run(src, "push", "-q", url, ":refs/heads/dev")
	behind := t.TempDir()
	g.run(behind, "init", "-q")
	g.commit(behind, "b", "x")
	if out, err := asAlice.try(behind, "push", url, "main"); err == nil || !strings.Contains(out, "fetch first") {
		t.Fatalf("stale push: err=%v\n%s", err, out)
	}
	refs := asRita.run(t.TempDir(), "ls-remote", url)
	if strings.Contains(refs, "refs/heads/dev") || !strings.Contains(refs, g.run(src, "rev-parse", "HEAD")) {
		t.Fatalf("refs after pushes:\n%s", refs)
	}

	// Refusals: a reader can't push; a repo the user can't see and one that doesn't exist look
	// the same; an unregistered key and a user other than git are refused at login.
	if out, err := asRita.try(src, "push", url, "main:refs/heads/r"); err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("reader push: err=%v\n%s", err, out)
	}
	outsider := c.SSHKey("mallory", "", "", "")
	asMallory := g.ssh(outsider)
	o1, err1 := asMallory.try(t.TempDir(), "ls-remote", url)
	o2, err2 := asMallory.try(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/nope"))
	if err1 == nil || err2 == nil || !strings.Contains(o1, "repository not found") || !strings.Contains(o2, "repository not found") {
		t.Fatalf("outsider: %v %q / %v %q", err1, o1, err2, o2)
	}
	stranger, _ := c.NewSSHKey()
	if out, err := g.ssh(stranger).try(t.TempDir(), "ls-remote", url); err == nil || !strings.Contains(out, "Permission denied") {
		t.Fatalf("unregistered key: err=%v\n%s", err, out)
	}
	notGit := strings.Replace(url, "git@", "root@", 1)
	if out, err := asAlice.try(t.TempDir(), "ls-remote", notGit); err == nil || !strings.Contains(out, "Permission denied") {
		t.Fatalf("user root: err=%v\n%s", err, out)
	}

	// Only git commands run: a shell gets a message, other commands are refused.
	for _, cmd := range []string{"", "ls /", "git-upload-archive 'acme/api.git'"} {
		args := strings.Fields(SSHCommand(alice, "-p", portOf(c.SSHAddr(0)), "-T", "git@127.0.0.1"))
		if cmd != "" {
			args = append(args, cmd)
		}
		out, err := exec.CommandContext(tctx(t), args[0], args[1:]...).CombinedOutput() // #nosec G204 -- test
		if err == nil || !strings.Contains(string(out), "gitdb:") {
			t.Fatalf("ssh %q: err=%v\n%s", cmd, err, out)
		}
	}
}

func portOf(addr string) string {
	_, p, _ := strings.Cut(addr, ":")
	return p
}

// M3.S2: a deploy key is an SSH key whose scope names one repo and caps the role.
func TestSSHDeployKey(t *testing.T) {
	needSSH(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	api := c.Seed("acme/api", false)
	c.Seed("acme/web", false)
	g := newGitClient(t)
	asAlice := g.ssh(c.SSHKey("alice", "acme", "write", ""))
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	asAlice.run(src, "push", "-q", c.SSHURL(0, "acme/api"), "main")
	asAlice.run(src, "push", "-q", c.SSHURL(0, "acme/web"), "main")

	deploy := g.ssh(c.SSHKey("ci", "acme", "admin", fmt.Sprintf(`{"repos":[%d],"max_role":"read"}`, api)))
	deploy.run(t.TempDir(), "clone", "-q", c.SSHURL(0, "acme/api"), ".")
	if out, err := deploy.try(src, "push", c.SSHURL(0, "acme/api"), "main:refs/heads/x"); err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("deploy key push: err=%v\n%s", err, out)
	}
	if out, err := deploy.try(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/web")); err == nil || !strings.Contains(out, "repository not found") {
		t.Fatalf("deploy key, other repo: err=%v\n%s", err, out)
	}
}

// sshCA is a test certificate authority.
type sshCA struct {
	t      *testing.T
	signer ssh.Signer
}

func newSSHCA(t *testing.T) *sshCA {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return &sshCA{t: t, signer: s}
}

// trust registers the CA, owned by org ("" for site-wide), and returns its issuer id.
func (ca *sshCA) trust(c *Cluster, pattern, org string) int64 {
	var id int64
	if err := c.DB.Super.QueryRow(context.Background(), `INSERT INTO trusted_issuers (kind, issuer, ca_public_key, principal_pattern, owner_org_id)
		VALUES ('ssh_ca', $1, $2, NULLIF($3, ''), (SELECT id FROM orgs WHERE name = $4)) RETURNING id`,
		ssh.FingerprintSHA256(ca.signer.PublicKey()), ca.signer.PublicKey().Marshal(), pattern, org).Scan(&id); err != nil {
		ca.t.Fatal(err)
	}
	return id
}

// issue writes a certificate for keyFile's key next to it and returns the ssh options that
// present it.
func (ca *sshCA) issue(keyFile string, cert ssh.Certificate) []string {
	b, err := os.ReadFile(keyFile)
	if err != nil {
		ca.t.Fatal(err)
	}
	s, err := ssh.ParsePrivateKey(b)
	if err != nil {
		ca.t.Fatal(err)
	}
	cert.Key = s.PublicKey()
	cert.CertType = ssh.UserCert
	if err := cert.SignCert(rand.Reader, ca.signer); err != nil {
		ca.t.Fatal(err)
	}
	f := keyFile + fmt.Sprintf("-%d-cert.pub", cert.Serial)
	if err := os.WriteFile(f, ssh.MarshalAuthorizedKey(&cert), 0o600); err != nil {
		ca.t.Fatal(err)
	}
	return []string{"-o", "CertificateFile=" + f}
}

// M3.S2: certificates from a trusted CA, with every check that can refuse one.
func TestSSHCertificates(t *testing.T) {
	needSSH(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	c.Seed("acme/api", false)
	c.Seed("other/lib", false)
	c.User("acme-bob", "acme", "read")
	c.User("acme-bob", "other", "read")
	c.User("eve", "acme", "read")
	ca := newSSHCA(t)
	issuer := ca.trust(c, "acme-*", "acme")
	g := newGitClient(t)
	key, _ := c.NewSSHKey()
	now := c.Clock().Now()
	valid := func(serial uint64, principals ...string) ssh.Certificate {
		return ssh.Certificate{Serial: serial, KeyId: fmt.Sprintf("bob-%d", serial), ValidPrincipals: principals,
			ValidAfter: unix(now.Add(-time.Minute)), ValidBefore: unix(now.Add(time.Hour)),
			Permissions: ssh.Permissions{Extensions: map[string]string{"permit-pty": ""}}}
	}
	url := c.SSHURL(0, "acme/api")
	ok := func(name string, cert ssh.Certificate) {
		t.Helper()
		if out, err := g.ssh(key, ca.issue(key, cert)...).try(t.TempDir(), "ls-remote", url); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
	}
	denied := func(name, target string, cert ssh.Certificate) {
		t.Helper()
		if out, err := g.ssh(key, ca.issue(key, cert)...).try(t.TempDir(), "ls-remote", target); err == nil ||
			!strings.Contains(out, "Permission denied") && !strings.Contains(out, "repository not found") {
			t.Fatalf("%s: err=%v\n%s", name, err, out)
		}
	}

	ok("valid", valid(1, "acme-bob"))
	ok("second principal matches", valid(2, "nobody", "acme-bob"))
	skewed := valid(3, "acme-bob")
	skewed.ValidAfter = unix(now.Add(30 * time.Second)) // within clock_skew (60s)
	ok("not yet valid, within skew", skewed)

	denied("pattern refuses the name", url, valid(10, "eve"))
	denied("no such user", url, valid(11, "acme-nobody"))
	expired := valid(12, "acme-bob")
	expired.ValidBefore = unix(now.Add(-2 * time.Minute))
	denied("expired", url, expired)
	force := valid(13, "acme-bob")
	force.CriticalOptions = map[string]string{"force-command": "/bin/true"}
	denied("force-command", url, force)
	src := valid(14, "acme-bob")
	src.CriticalOptions = map[string]string{"source-address": "10.9.9.0/24"}
	denied("source-address elsewhere", url, src)
	src.Serial, src.KeyId = 15, "bob-15"
	src.CriticalOptions = map[string]string{"source-address": "10.9.9.0/24,127.0.0.1/32"}
	ok("source-address here", src)
	denied("org CA outside its org", c.SSHURL(0, "other/lib"), valid(16, "acme-bob"))
	// An org's CA certifies only the org's members: a repo grant alone (an outside
	// collaborator) isn't enough.
	carl := c.User("acme-carl", "", "")
	if _, err := c.DB.Super.Exec(context.Background(), `INSERT INTO grants (principal_id, repo_id, role)
		SELECT $1, id, 'read' FROM repos WHERE path = 'acme/api'`, carl); err != nil {
		t.Fatal(err)
	}
	denied("non-member", url, valid(18, "acme-carl"))
	if _, err := c.DB.Super.Exec(context.Background(), `INSERT INTO org_members (org_id, principal_id, source)
		SELECT id, $1, 'manual' FROM orgs WHERE name = 'acme'`, carl); err != nil {
		t.Fatal(err)
	}
	c.Clock().Advance(2 * time.Minute)
	now = c.Clock().Now()
	ok("member", valid(19, "acme-carl"))
	other := newSSHCA(t)
	if out, err := g.ssh(key, other.issue(key, valid(17, "acme-bob"))...).try(t.TempDir(), "ls-remote", url); err == nil {
		t.Fatalf("untrusted CA accepted:\n%s", out)
	}

	// Revocation by key ID and by serial, effective once the authz cache entry expires.
	ok("before revocation", valid(20, "acme-bob"))
	ok("before revocation", valid(21, "acme-bob"))
	if _, err := c.DB.Super.Exec(context.Background(), `INSERT INTO ssh_revocations (issuer_id, key_id) VALUES ($1, 'bob-20')`, issuer); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Super.Exec(context.Background(), `INSERT INTO ssh_revocations (issuer_id, serial) VALUES ($1, 21)`, issuer); err != nil {
		t.Fatal(err)
	}
	c.Clock().Advance(2 * time.Minute)
	now = c.Clock().Now()
	denied("revoked key id", url, valid(20, "acme-bob"))
	denied("revoked serial", url, valid(21, "acme-bob"))
	ok("another certificate", valid(22, "acme-bob"))
}

// M3.S2 administration: keys, deploy keys, CAs and revocations through the CLI and admin API,
// with authority checked and audited by PostgreSQL.
func TestSSHAdmin(t *testing.T) {
	needSSH(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("user", "create", "alice")
	admin.ok("grant", "add", "acme", "--principal", "alice", "--role", "write")
	admin.ok("repo", "create", "acme/api")
	alice, _ := admin.token("--for", "alice", "--expires", "7d")
	ac := newCLI(t, c.GitURL(0), alice)

	keyFile, signer := c.NewSSHKey()
	pubFile := keyFile + ".pub"
	if err := os.WriteFile(pubFile, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o600); err != nil {
		t.Fatal(err)
	}
	var added struct {
		ID          int64  `json:"id"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal([]byte(ac.ok("ssh-key", "add", pubFile, "--description", "laptop")), &added); err != nil ||
		added.Fingerprint != ssh.FingerprintSHA256(signer.PublicKey()) {
		t.Fatalf("ssh-key add: %+v %v", added, err)
	}
	ac.fails("409", "ssh-key", "add", pubFile)
	if out := ac.ok("ssh-key", "list"); !strings.Contains(out, added.Fingerprint) || !strings.Contains(out, "laptop") {
		t.Fatalf("ssh-key list:\n%s", out)
	}
	ac.fails("403", "ssh-key", "list", "--for", "root")

	g := newGitClient(t)
	asAlice := g.ssh(keyFile)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	asAlice.run(src, "push", "-q", c.SSHURL(0, "acme/api"), "main")

	// Removing the key ends access once the cache entry expires.
	ac.ok("ssh-key", "remove", fmt.Sprint(added.ID))
	c.Clock().Advance(2 * time.Minute)
	if out, err := asAlice.try(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/api")); err == nil {
		t.Fatalf("removed key still works:\n%s", out)
	}

	// Over gRPC, as a forge does it: a site admin adds alice's removed key back (0043 lets a
	// revoked fingerprint be registered again), read-only, then revokes it.
	adm := adminv1.NewAdminServiceClient(c.APIConn(0))
	rootCtx := bearer(tctx(t), root)
	pub := string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	again := &adminv1.AddSSHKeyRequest{Principal: "alice", PublicKey: pub, Description: "again",
		Scope: &adminv1.CredentialScope{MaxRole: "read"}}
	readd, err := adm.AddSSHKey(rootCtx, again)
	if err != nil || readd.GetKey().GetFingerprint() != added.Fingerprint || readd.GetKey().GetId() == added.ID {
		t.Fatalf("AddSSHKey again: %v %v", readd, err)
	}
	if _, err := adm.AddSSHKey(rootCtx, again); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("AddSSHKey a live key twice: %v", err)
	}
	if _, err := adm.AddSSHKey(bearer(tctx(t), alice), &adminv1.AddSSHKeyRequest{Principal: "root", PublicKey: pub}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("alice adds a key for root: %v", err)
	}
	list, err := adm.ListSSHKeys(rootCtx, &adminv1.ListSSHKeysRequest{Principal: "alice"})
	if err != nil || len(list.GetKeys()) != 1 || list.GetKeys()[0].GetScope().GetMaxRole() != "read" || list.GetKeys()[0].GetDescription() != "again" {
		t.Fatalf("ListSSHKeys: %v %v", list, err)
	}
	c.Clock().Advance(2 * time.Minute) // the miss above is cached
	asAlice.run(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/api"))
	g.commit(src, "b", "2")
	if out, err := asAlice.try(src, "push", "-q", c.SSHURL(0, "acme/api"), "main"); err == nil {
		t.Fatalf("a read-only key pushed:\n%s", out)
	}
	if _, err := adm.RevokeSSHKey(rootCtx, &adminv1.RevokeSSHKeyRequest{Id: readd.GetKey().GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := adm.RevokeSSHKey(rootCtx, &adminv1.RevokeSSHKeyRequest{Id: readd.GetKey().GetId()}); status.Code(err) != codes.NotFound {
		t.Fatalf("RevokeSSHKey twice: %v", err)
	}
	c.Clock().Advance(2 * time.Minute)
	if out, err := asAlice.try(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/api")); err == nil {
		t.Fatalf("revoked key still works:\n%s", out)
	}

	// A CA, trusted by an org admin for their org only; alice may not trust one.
	ca := newSSHCA(t)
	caFile := filepath.Join(t.TempDir(), "ca.pub")
	if err := os.WriteFile(caFile, ssh.MarshalAuthorizedKey(ca.signer.PublicKey()), 0o600); err != nil {
		t.Fatal(err)
	}
	ac.fails("403", "issuer", "add", "--ssh-ca", caFile, "--org", "acme")
	var issuer struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(admin.ok("issuer", "add", "--ssh-ca", caFile, "--org", "acme", "--principal-pattern", "ali*")), &issuer); err != nil {
		t.Fatal(err)
	}
	now := c.Clock().Now()
	cert := ssh.Certificate{Serial: 9, KeyId: "alice-ci", ValidPrincipals: []string{"alice"},
		ValidAfter: unix(now.Add(-time.Minute)), ValidBefore: unix(now.Add(time.Hour))}
	withCert := g.ssh(keyFile, ca.issue(keyFile, cert)...)
	withCert.run(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/api"))
	admin.ok("ssh-cert", "revoke", "--issuer", fmt.Sprint(issuer.ID), "--serial", "9")
	c.Clock().Advance(2 * time.Minute)
	cert.ValidAfter, cert.ValidBefore = unix(c.Clock().Now().Add(-time.Minute)), unix(c.Clock().Now().Add(time.Hour))
	if out, err := g.ssh(keyFile, ca.issue(keyFile, cert)...).try(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/api")); err == nil {
		t.Fatalf("revoked certificate works:\n%s", out)
	}

	// The same over gRPC, as a forge trusts a CA: site-wide, then no longer.
	site := newSSHCA(t)
	sitePub := string(ssh.MarshalAuthorizedKey(site.signer.PublicKey()))
	if _, err := adm.AddSSHCA(bearer(tctx(t), alice), &adminv1.AddSSHCARequest{PublicKey: sitePub}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("AddSSHCA as alice: %v", err)
	}
	if _, err := adm.AddSSHCA(rootCtx, &adminv1.AddSSHCARequest{PublicKey: "not a key"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("AddSSHCA of no key: %v", err)
	}
	siteCA, err := adm.AddSSHCA(rootCtx, &adminv1.AddSSHCARequest{PublicKey: sitePub})
	if err != nil || siteCA.GetFingerprint() != ssh.FingerprintSHA256(site.signer.PublicKey()) || siteCA.GetId() == 0 {
		t.Fatalf("AddSSHCA: %v %v", siteCA, err)
	}
	if _, err := adm.AddSSHCA(rootCtx, &adminv1.AddSSHCARequest{PublicKey: sitePub}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("AddSSHCA twice: %v", err)
	}
	now = c.Clock().Now()
	cert = ssh.Certificate{Serial: 30, KeyId: "alice-site", ValidPrincipals: []string{"alice"},
		ValidAfter: unix(now.Add(-time.Minute)), ValidBefore: unix(now.Add(time.Hour))}
	g.ssh(keyFile, site.issue(keyFile, cert)...).run(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/api"))
	if _, err := adm.DisableSSHCA(rootCtx, &adminv1.DisableSSHCARequest{Id: siteCA.GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := adm.DisableSSHCA(rootCtx, &adminv1.DisableSSHCARequest{Id: siteCA.GetId()}); status.Code(err) != codes.NotFound {
		t.Fatalf("DisableSSHCA twice: %v", err)
	}
	if _, err := adm.DisableSSHCA(rootCtx, &adminv1.DisableSSHCARequest{Id: 999999}); status.Code(err) != codes.NotFound {
		t.Fatalf("DisableSSHCA of none: %v", err)
	}
	c.Clock().Advance(2 * time.Minute)
	now = c.Clock().Now()
	cert.Serial, cert.ValidAfter, cert.ValidBefore = 31, unix(now.Add(-time.Minute)), unix(now.Add(time.Hour))
	if out, err := g.ssh(keyFile, site.issue(keyFile, cert)...).try(t.TempDir(), "ls-remote", c.SSHURL(0, "acme/api")); err == nil {
		t.Fatalf("a disabled CA's certificate works:\n%s", out)
	}

	for action, want := range map[string]int{"issuer.create": 2, "ssh_cert.revoke": 1, "ssh_key.create": 2} {
		var n int
		q := `SELECT count(*) FROM audit_log WHERE action = $1`
		if action == "ssh_key.create" {
			action, q = "credential.create", q+` AND target->>'kind' = 'ssh_key'`
		}
		if err := c.DB.Super.QueryRow(tctx(t), q, action).Scan(&n); err != nil || n != want {
			t.Errorf("audit %s: %d rows, %v", action, n, err)
		}
	}
}

// unix is a certificate timestamp.
func unix(t time.Time) uint64 { return uint64(max(t.Unix(), 0)) } // #nosec G115 -- clamped
