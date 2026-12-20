//go:build integration && failpoints

package testcluster

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/store"
)

// M5.M1: refs/pull/* and refs/merge-queue/* are the forge's alone, over git and the API;
// wikis are ordinary sibling repos; a rename keeps the repo's id and its old name working for
// the grace period, until a repo takes the name over.
func TestRepoModel(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("repo", "create", "acme/api.wiki")
	admin.ok("service-account", "create", "acme", "forge")
	admin.ok("grant", "add", "acme", "--principal", "acme/forge", "--role", "write")
	admin.ok("service-account", "act-as", "acme", "forge", "on")
	forge, _ := admin.token("--for", "acme/forge")
	alice := c.Token("alice", "acme", "write")

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	aliceURL := c.RepoURL(0, "acme/api", alice)
	g.run(src, "push", "-q", aliceURL, "main")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api.wiki", alice), "main") // a wiki is just a repo

	// Reserved namespaces: refused to alice on both paths, written by the forge on both.
	wantIn(t, g.pushFails(src, aliceURL, "main:refs/pull/1/head"), "written by the forge")
	conn := c.APIConn(0)
	refs := gitv1.NewRefServiceClient(conn)
	_, err = refs.UpdateRefs(bearer(tctx(t), alice), &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
		Changes: []*gitv1.RefChange{{Name: "refs/merge-queue/main/1", NewTarget: first}}})
	code(t, err, codes.PermissionDenied)
	if !strings.Contains(status.Convert(err).Message(), "written by the forge") {
		t.Fatalf("UpdateRefs by alice = %v", err)
	}
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", forge), "main:refs/pull/1/head")
	if _, err := refs.UpdateRefs(bearer(tctx(t), forge), &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
		Changes: []*gitv1.RefChange{{Name: "refs/merge-queue/main/1", NewTarget: first}}}); err != nil {
		t.Fatal(err)
	}

	// Rename: same id, and the old name still serves git and the API.
	find := func(path, tok string) (*gitv1.FindBranchResponse, error) {
		return refs.FindBranch(bearer(tctx(t), tok), &gitv1.FindBranchRequest{Header: byPath(path, 0), Name: "main"})
	}
	before, err := find("acme/api", alice)
	if err != nil {
		t.Fatal(err)
	}
	admin.ok("repo", "rename", "acme/api", "core", "--redirect", "1d")
	for _, path := range []string{"acme/core", "acme/api"} {
		got, err := find(path, alice)
		if err != nil || got.GetHeader().GetRepositoryId() != before.GetHeader().GetRepositoryId() {
			t.Fatalf("FindBranch(%s) = %v, %v; want repo %d", path, got, err, before.GetHeader().GetRepositoryId())
		}
	}
	if out := g.run(t.TempDir(), "ls-remote", aliceURL, "refs/pull/1/head"); !strings.Contains(out, first) {
		t.Fatalf("ls-remote through the old name = %q", out)
	}
	g.commit(src, "second", "2")
	g.run(src, "push", "-q", aliceURL, "main") // pushes through the redirect too
	admin.fails("not found", "repo", "rename", "acme/api", "other")

	// A new repo at the old name takes it over; the renamed repo answers only to its new name.
	admin.ok("repo", "create", "acme/api")
	if out := g.run(t.TempDir(), "ls-remote", aliceURL); out != "" {
		t.Fatalf("the new acme/api isn't empty: %q", out)
	}
	if _, err := find("acme/core", alice); err != nil {
		t.Fatal(err)
	}

	// No grace period: the old name is gone at once.
	admin.ok("repo", "rename", "acme/core", "kernel", "--redirect", "0")
	_, err = find("acme/core", alice)
	code(t, err, codes.NotFound)
	if _, err := find("acme/kernel", alice); err != nil {
		t.Fatal(err)
	}
}
