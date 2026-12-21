//go:build integration

package testcluster

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if err := keys.RotateFileSigningKey(dir, org); err != nil { // acme gets a key of its own
		t.Fatal(err)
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
	lk, err := adminv1.NewAdminServiceClient(c.APIConn(0)).ListSigningKeys(ctx, &adminv1.ListSigningKeysRequest{})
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
	only, err := adminv1.NewAdminServiceClient(c.APIConn(0)).ListSigningKeys(ctx, &adminv1.ListSigningKeysRequest{Org: "acme"})
	if err != nil || len(only.GetKeys()) != 2 {
		t.Fatalf("ListSigningKeys(acme) = %v, %v", only, err)
	}
	c.Check(t)
}
