//go:build integration

package testcluster

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/store"
)

// M6.P1 fork heads: a pull request from a fork sets refs/pull/N/head in the base to a commit
// pushed only to the fork. UpdateRefs takes the target from the fork, which must be in the
// base's fork network, and the write copies the objects in, so the base serves them before
// any pool sync.
func TestForkPullHead(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("repo", "create", "acme/other")
	// The forge: refs/pull/ is its namespace (M5.M1).
	admin.ok("service-account", "create", "acme", "forge")
	admin.ok("grant", "add", "acme", "--principal", "acme/forge", "--role", "write")
	admin.ok("service-account", "act-as", "acme", "forge", "on")
	forge, _ := admin.token("--for", "acme/forge")
	dev := c.Token("dev", "acme", "admin")
	devCLI := newCLI(t, c.GitURL(0), dev)
	g := newGitClient(t)

	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, src+"/README.md", "hello\n")
	g.run(src, "add", "-A")
	base := g.commit(src, "first", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", dev), "main")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/other", dev), "main")
	devCLI.ok("repo", "fork", "acme/api", "--name", "api-fork")
	forkID := int64(c.pathID(t, "acme/api-fork"))
	otherID := int64(c.pathID(t, "acme/other"))

	// A commit with new content, pushed to the fork only.
	clone := t.TempDir()
	g.run(clone, "clone", "-q", c.RepoURL(0, "acme/api-fork", dev), ".")
	writeFile(t, clone+"/feature.txt", "only in the fork\n")
	g.run(clone, "add", "-A")
	g.run(clone, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "feature")
	head := g.run(clone, "rev-parse", "HEAD")
	g.run(clone, "push", "-q", "origin", "main")

	refs := gitv1.NewRefServiceClient(c.APIConn(0))
	ctx := bearer(tctx(t), forge)
	set := func(name, target string, source int64) error {
		_, err := refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
			Changes: []*gitv1.RefChange{{Name: name, NewTarget: target, SourceRepositoryId: source}}})
		return err
	}

	// The base alone doesn't reach the fork's commit; a repo outside the network can't be
	// a source; nor can a commit the source doesn't reach.
	code(t, set("refs/pull/1/head", head, 0), codes.NotFound)
	code(t, set("refs/pull/1/head", head, otherID), codes.FailedPrecondition)
	code(t, set("refs/pull/1/head", strings.Repeat("ab", 20), forkID), codes.NotFound)
	code(t, set("refs/pull/1/head", head, -1), codes.InvalidArgument)
	_, err = refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/pull/1/head", NewTarget: head, SourceRepositoryId: forkID},
		{Name: "refs/pull/2/head", NewTarget: base, SourceRepositoryId: otherID}}})
	code(t, err, codes.InvalidArgument)

	if err := set("refs/pull/1/head", head, forkID); err != nil {
		t.Fatal(err)
	}
	// The base serves the commit and its new blob from its own replicas.
	fetch := t.TempDir()
	g.run(fetch, "init", "-q")
	g.run(fetch, "fetch", "-q", c.RepoURL(0, "acme/api", dev), "refs/pull/1/head:refs/remotes/pr/1")
	if got := g.run(fetch, "rev-parse", "refs/remotes/pr/1"); got != head {
		t.Fatalf("refs/pull/1/head = %s, want %s", got, head)
	}
	if got := g.run(fetch, "show", "refs/remotes/pr/1:feature.txt"); got != "only in the fork" {
		t.Fatalf("feature.txt = %q", got)
	}
	c.Check(t) // every replica of the base has what its refs reach

	// Moving it again, with an expected old target, after another push to the fork.
	g.run(clone, "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "more")
	next := g.run(clone, "rev-parse", "HEAD")
	g.run(clone, "push", "-q", "origin", "main")
	if _, err := refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
		Changes: []*gitv1.RefChange{{Name: "refs/pull/1/head", OldTarget: head, NewTarget: next, SourceRepositoryId: forkID}}}); err != nil {
		t.Fatal(err)
	}
	g.run(fetch, "fetch", "-q", c.RepoURL(0, "acme/api", dev), "refs/pull/1/head:refs/remotes/pr/1")
	if got := g.run(fetch, "rev-parse", "refs/remotes/pr/1"); got != next {
		t.Fatalf("refs/pull/1/head = %s, want %s", got, next)
	}
	c.Check(t)
}
