//go:build integration

package testcluster

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/keys"
)

// M6.G1 end to end: API writes on every node are signed with the shared keys, by the
// repo's org's key once it has one; clients verify them with git against the listed keys,
// and pushed commits stay as they were.
func TestServerSigningCluster(t *testing.T) {
	dir := t.TempDir() // git verifies SSH signatures with ssh-keygen, which must be on PATH
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_SIGNING_KEYS=file:" + dir}})
	c.Seed("acme/api", false)
	alice := c.Token("alice", "acme", "write")
	url := c.RepoURL(0, "acme/api", alice)
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	g.run(src, "push", "-q", url, "main")

	ops := gitv1.NewOperationServiceClient(c.APIConn(0))
	ctx := bearer(tctx(t), alice)
	edit := func(expected, path string) string {
		t.Helper()
		st, err := ops.CommitFiles(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Header{Header: &gitv1.CommitFilesHeader{
			Header: wh("acme/api", ""), Branch: "main", ExpectedTarget: expected, Committer: bot, Message: []byte("web edit"),
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte(path)}}}}}); err != nil {
			t.Fatal(err)
		}
		if err := st.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Content{Content: &gitv1.FileContent{Data: []byte("x\n"), Last: true}}}); err != nil {
			t.Fatal(err)
		}
		r, err := st.CloseAndRecv()
		if err != nil {
			t.Fatal(err)
		}
		return r.GetCommitId()
	}
	signer := &keys.FileSigner{Dir: dir}
	org := int64(c.count(t, `SELECT id FROM orgs WHERE name = 'acme'`))
	verify := func(clone, id string, orgs ...int64) error {
		t.Helper()
		var b strings.Builder
		for _, o := range orgs {
			ks, err := signer.Keys(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range ks {
				ak, _ := keys.SSHAuthorizedKey(k)
				b.WriteString(`gitdb namespaces="git" ` + ak + "\n")
			}
		}
		allowed := filepath.Join(t.TempDir(), "allowed")
		if err := os.WriteFile(allowed, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := g.try(clone, "-c", "gpg.ssh.allowedSignersFile="+allowed, "verify-commit", id)
		if err != nil {
			t.Logf("git verify-commit: %s", out)
		}
		return err
	}

	one := edit(first, "one.txt")
	// acme gets a key of its own through AdminService: its admins may, its writers and the
	// instance key's non-site-admins may not.
	admin := adminv1.NewAdminServiceClient(c.APIConn(0))
	olga := bearer(tctx(t), c.Token("olga", "acme", "admin"))
	_, err := admin.RotateSigningKey(ctx, &adminv1.RotateSigningKeyRequest{Org: "acme"})
	code(t, err, codes.PermissionDenied)
	_, err = admin.RotateSigningKey(olga, &adminv1.RotateSigningKeyRequest{})
	code(t, err, codes.PermissionDenied)
	rk, err := admin.RotateSigningKey(olga, &adminv1.RotateSigningKeyRequest{Org: "acme"})
	if err != nil || rk.GetKey().GetOrgId() != org || rk.GetKey().GetVersion() != 1 {
		t.Fatalf("RotateSigningKey(acme) = %v, %v", rk, err)
	}
	two := edit(one, "two.txt")
	clone := t.TempDir()
	g.run(clone, "clone", "-q", url, ".")
	if err := verify(clone, one, 0); err != nil {
		t.Fatalf("the first edit doesn't verify with the instance key: %v", err)
	}
	if err := verify(clone, two, org); err != nil {
		t.Fatalf("the second edit doesn't verify with acme's key: %v", err)
	}
	if err := verify(clone, two, 0); err == nil {
		t.Fatal("acme's commit verifies with the instance key")
	}
	if out := g.run(clone, "cat-file", "-p", first); strings.Contains(out, "gpgsig") {
		t.Fatal("the pushed commit gained a signature")
	}

	// What a forge sees: the keys over AdminService, which verify both commits.
	lk, err := admin.ListSigningKeys(ctx, &adminv1.ListSigningKeysRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !lk.GetSigning() || len(lk.GetKeys()) != 2 || lk.GetKeys()[0].GetOrgId() != 0 || lk.GetKeys()[1].GetOrg() != "acme" ||
		!strings.HasPrefix(lk.GetKeys()[1].GetFingerprint(), "SHA256:") {
		t.Fatalf("ListSigningKeys = %v", lk)
	}
	var allowed strings.Builder
	for _, k := range lk.GetKeys() {
		allowed.WriteString(`gitdb namespaces="git" ` + k.GetPublicKey() + "\n")
	}
	af := filepath.Join(t.TempDir(), "allowed")
	if err := os.WriteFile(af, []byte(allowed.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{one, two} {
		if out, err := g.try(clone, "-c", "gpg.ssh.allowedSignersFile="+af, "verify-commit", id); err != nil {
			t.Fatalf("%s doesn't verify with the listed keys: %v\n%s", id, err, out)
		}
	}
	only, err := admin.ListSigningKeys(ctx, &adminv1.ListSigningKeysRequest{Org: "acme"})
	if err != nil || len(only.GetKeys()) != 2 {
		t.Fatalf("ListSigningKeys(acme) = %v, %v", only, err)
	}

	// The org's signing_mode: off writes unsigned; empty goes back to the nodes' (required).
	_, err = admin.SetOrgSigningMode(ctx, &adminv1.SetOrgSigningModeRequest{Org: "acme", Mode: "off"})
	code(t, err, codes.PermissionDenied)
	_, err = admin.SetOrgSigningMode(olga, &adminv1.SetOrgSigningModeRequest{Org: "acme", Mode: "sometimes"})
	code(t, err, codes.InvalidArgument)
	if _, err := admin.SetOrgSigningMode(olga, &adminv1.SetOrgSigningModeRequest{Org: "acme", Mode: "off"}); err != nil {
		t.Fatal(err)
	}
	three := edit(two, "three.txt")
	if _, err := admin.SetOrgSigningMode(olga, &adminv1.SetOrgSigningModeRequest{Org: "acme"}); err != nil {
		t.Fatal(err)
	}
	four := edit(three, "four.txt")
	g.run(clone, "fetch", "-q", "origin")
	if out := g.run(clone, "cat-file", "-p", three); strings.Contains(out, "gpgsig") {
		t.Fatal("a commit under signing_mode off is signed")
	}
	if err := verify(clone, four, org); err != nil {
		t.Fatalf("signing didn't come back: %v", err)
	}

	// The org's signing_format: openpgp on these ssh nodes, verified with gpg against the
	// listed key; empty goes back to ssh.
	_, err = admin.SetOrgSigningFormat(ctx, &adminv1.SetOrgSigningFormatRequest{Org: "acme", Format: "openpgp"})
	code(t, err, codes.PermissionDenied)
	_, err = admin.SetOrgSigningFormat(olga, &adminv1.SetOrgSigningFormatRequest{Org: "acme", Format: "x509"})
	code(t, err, codes.InvalidArgument)
	if _, err := admin.SetOrgSigningFormat(olga, &adminv1.SetOrgSigningFormatRequest{Org: "acme", Format: "openpgp"}); err != nil {
		t.Fatal(err)
	}
	five := edit(four, "five.txt")
	if _, err := admin.SetOrgSigningFormat(olga, &adminv1.SetOrgSigningFormatRequest{Org: "acme"}); err != nil {
		t.Fatal(err)
	}
	six := edit(five, "six.txt")
	g.run(clone, "fetch", "-q", "origin")
	if out := g.run(clone, "cat-file", "-p", five); !strings.Contains(out, "gpgsig -----BEGIN PGP SIGNATURE-----") {
		t.Fatalf("acme's commit under openpgp:\n%s", out)
	}
	ak, err := admin.ListSigningKeys(ctx, &adminv1.ListSigningKeysRequest{Org: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	var acmeKey *adminv1.SigningKey
	for _, k := range ak.GetKeys() {
		if k.GetOrgId() == org {
			acmeKey = k
		}
	}
	if acmeKey == nil || acmeKey.GetOpenpgpPublicKey() == "" {
		t.Fatalf("acme's listed key: %v", ak)
	}
	if out, err := g.try(clone, "-c", "gpg.program="+gpgWrapper(t, acmeKey.GetOpenpgpPublicKey()), "verify-commit", "--raw", five); err != nil ||
		!strings.Contains(out, acmeKey.GetOpenpgpFingerprint()) {
		t.Fatalf("gpg verify of acme's openpgp commit: %v\n%s", err, out)
	}
	if err := verify(clone, six, org); err != nil {
		t.Fatalf("ssh signing didn't come back: %v", err)
	}
	c.Check(t)
}

// M6.G1 OpenPGP across the cluster: nodes sign with signing_format openpgp, and the router
// publishes certified keys with which git and gpg verify the commits.
func TestOpenPGPSigningCluster(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_SIGNING_KEYS=file:" + t.TempDir(), "GITDB_SIGNING_FORMAT=openpgp"}})
	c.Seed("acme/api", false)
	alice := c.Token("alice", "acme", "write")
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	url := c.RepoURL(0, "acme/api", alice)
	g.run(src, "push", "-q", url, "main")
	ctx := bearer(tctx(t), alice)
	cf, err := gitv1.NewOperationServiceClient(c.APIConn(0)).CommitFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := cf.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Header{Header: &gitv1.CommitFilesHeader{
		Header: wh("acme/api", ""), Branch: "main", ExpectedTarget: first, Committer: bot, Message: []byte("web edit"),
		Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("b.txt")}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := cf.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Content{Content: &gitv1.FileContent{Data: []byte("b\n"), Last: true}}}); err != nil {
		t.Fatal(err)
	}
	r, err := cf.CloseAndRecv()
	if err != nil {
		t.Fatal(err)
	}
	lk, err := adminv1.NewAdminServiceClient(c.APIConn(0)).ListSigningKeys(ctx, &adminv1.ListSigningKeysRequest{})
	if err != nil || len(lk.GetKeys()) != 1 || lk.GetKeys()[0].GetOpenpgpPublicKey() == "" || len(lk.GetKeys()[0].GetOpenpgpFingerprint()) != 40 {
		t.Fatalf("ListSigningKeys = %v, %v", lk, err)
	}
	wrapper := gpgWrapper(t, lk.GetKeys()[0].GetOpenpgpPublicKey())
	clone := t.TempDir()
	g.run(clone, "clone", "-q", url, ".")
	out, err := g.try(clone, "-c", "gpg.program="+wrapper, "verify-commit", "--raw", r.GetCommitId())
	if err != nil || !strings.Contains(out, "GOODSIG") || !strings.Contains(out, lk.GetKeys()[0].GetOpenpgpFingerprint()) {
		t.Fatalf("git verify-commit: %v\n%s", err, out)
	}
	// And the other way: acme on ssh, on these openpgp nodes.
	olga := bearer(tctx(t), c.Token("olga", "acme", "admin"))
	if _, err := adminv1.NewAdminServiceClient(c.APIConn(0)).SetOrgSigningFormat(olga, &adminv1.SetOrgSigningFormatRequest{Org: "acme", Format: "ssh"}); err != nil {
		t.Fatal(err)
	}
	cf, err = gitv1.NewOperationServiceClient(c.APIConn(0)).CommitFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := cf.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Header{Header: &gitv1.CommitFilesHeader{
		Header: wh("acme/api", ""), Branch: "main", ExpectedTarget: r.GetCommitId(), Committer: bot, Message: []byte("ssh edit"),
		Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("c.txt")}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := cf.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Content{Content: &gitv1.FileContent{Data: []byte("c\n"), Last: true}}}); err != nil {
		t.Fatal(err)
	}
	r2, err := cf.CloseAndRecv()
	if err != nil {
		t.Fatal(err)
	}
	g.run(clone, "fetch", "-q", "origin")
	if obj := g.run(clone, "cat-file", "-p", r2.GetCommitId()); !strings.Contains(obj, "gpgsig -----BEGIN SSH SIGNATURE-----") {
		t.Fatalf("acme's commit under ssh on openpgp nodes:\n%s", obj)
	}
	c.Check(t)
}

// gpgWrapper is a gpg for git's gpg.program that verifies against pub only: its own keyring,
// filled before each call.
func gpgWrapper(t *testing.T, pub string) string {
	t.Helper()
	home, err := os.MkdirTemp("", "gpg") // short: gpg's socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	asc := filepath.Join(home, "keys.asc")
	if err := os.WriteFile(asc, []byte(pub), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(home, "gpg.sh")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\ngpg --homedir '"+home+"' --batch --quiet --import '"+asc+"' >/dev/null 2>&1\nexec gpg --homedir '"+home+"' \"$@\"\n"), 0o700); err != nil { // #nosec G306 -- a script git runs
		t.Fatal(err)
	}
	return wrapper
}
