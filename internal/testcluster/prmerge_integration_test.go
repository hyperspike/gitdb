//go:build integration && failpoints

package testcluster

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/policyhook"
	"github.com/hyperspike/gitdb/internal/store"
)

// M6.H1: a server-side merge carries the forge's pull request to PolicyHook, with the user
// the forge acted for and the credential it used, and ref_log records it with the commit.
// The hook here lets main change only through a pull request merge: the forge's merge for
// PR 7 lands, while the same change without the context, through the API or a push, is
// refused. Only a service acting for a user may set the context.
func TestPRMergeContext(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "hook.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu   sync.Mutex
		seen []policyhook.Push
	)
	srv := grpc.NewServer()
	policyhook.Register(srv, policyhook.HandlerFunc(func(_ context.Context, req *policyhook.Request) ([]policyhook.Rejection, error) {
		mu.Lock()
		seen = append(seen, req.Push)
		mu.Unlock()
		var rej []policyhook.Rejection
		for _, u := range req.Updates {
			if u.Ref == "refs/heads/main" && u.Old != "" && req.PullRequest == nil {
				rej = append(rej, policyhook.Rejection{Ref: u.Ref, Message: "main changes only through a pull request"})
			}
		}
		return rej, nil
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	last := func() policyhook.Push {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 {
			t.Fatal("the hook saw nothing")
		}
		return seen[len(seen)-1]
	}

	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_POLICY_HOOK_ADDR=unix://" + sock}})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("service-account", "create", "acme", "forge")
	admin.ok("grant", "add", "acme", "--principal", "acme/forge", "--role", "write")
	admin.ok("service-account", "act-as", "acme", "forge", "on")
	forge, forgeCred := admin.token("--for", "acme/forge")
	alice := c.Token("alice", "acme", "write")

	g := newGitClient(t)
	url := c.RepoURL(0, "acme/api", alice)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	g.run(src, "checkout", "-q", "-b", "feature")
	writeFile(t, filepath.Join(src, "b.txt"), "b\n")
	g.run(src, "add", "-A")
	feature := g.commit(src, "feature", "2")
	g.run(src, "checkout", "-q", "main")
	g.run(src, "push", "-q", url, "main", "feature")
	if p := last(); p.PullRequest != nil || p.ActingFor != 0 || p.Via != "git" || p.CredentialID == 0 || p.DeployKey {
		t.Fatalf("a push's hook context: %+v", p)
	}

	conn := c.APIConn(0)
	ops := gitv1.NewOperationServiceClient(conn)
	forgeCtx := actingAs(bearer(tctx(t), forge), "alice")
	merge := func(ctx context.Context, pr *gitv1.PullRequestMerge) (*gitv1.MergeBranchResponse, error) {
		h := wh("acme/api", "")
		h.PullRequest = pr
		return ops.MergeBranch(ctx, &gitv1.MergeBranchRequest{Header: h, TargetBranch: "main", ExpectedTarget: first,
			Source: "feature", Method: gitv1.MergeMethod_MERGE_METHOD_MERGE, Author: bot, Committer: bot})
	}
	pr7 := &gitv1.PullRequestMerge{Number: 7, HeadOid: feature, BaseOid: first}

	// Refused before anything is computed: not acting for anyone, or a bad context.
	code(t, func() error { _, err := merge(bearer(tctx(t), alice), pr7); return err }(), codes.PermissionDenied)
	code(t, func() error { _, err := merge(bearer(tctx(t), forge), pr7); return err }(), codes.PermissionDenied)
	code(t, func() error { _, err := merge(forgeCtx, &gitv1.PullRequestMerge{HeadOid: feature}); return err }(), codes.InvalidArgument)
	code(t, func() error {
		_, err := merge(forgeCtx, &gitv1.PullRequestMerge{Number: 7, HeadOid: "nothex"})
		return err
	}(), codes.InvalidArgument)

	// Without the context the hook refuses the merge, and the message says why.
	_, err = merge(forgeCtx, nil)
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "only through a pull request") {
		t.Fatalf("a merge without the context: %v", err)
	}

	// With it, the merge lands, and the hook saw the forge, alice and PR 7.
	mb, err := merge(forgeCtx, pr7)
	if err != nil {
		t.Fatalf("the merge of PR 7: %v", err)
	}
	var aliceID, forgeID int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT (SELECT id FROM principals WHERE name = 'alice'), (SELECT id FROM principals WHERE name = 'acme/forge')`).
		Scan(&aliceID, &forgeID); err != nil {
		t.Fatal(err)
	}
	p := last()
	if p.Via != "api" || p.PusherID != forgeID || p.ActingFor != aliceID || p.CredentialID != forgeCred || p.DeployKey ||
		p.PullRequest == nil || *p.PullRequest != (policyhook.PullRequest{Number: 7, HeadOID: feature, BaseOID: first}) {
		t.Fatalf("the merge's hook context: %+v (pull request %+v)", p, p.PullRequest)
	}
	var number int64
	var head string
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT (pull_request->>'number')::bigint, pull_request->>'head_oid' FROM ref_log
		 WHERE generation = $1 AND repo_id = (SELECT id FROM repos WHERE path = 'acme/api')`, mb.GetHeader().GetGeneration()).
		Scan(&number, &head); err != nil || number != 7 || head != feature {
		t.Fatalf("ref_log.pull_request: %d %q %v", number, head, err)
	}
	if n := c.count(t, `SELECT count(*) FROM ref_log WHERE pull_request IS NOT NULL`); n != 1 {
		t.Fatalf("%d ref_log rows carry a pull request, want only the merge's", n)
	}

	// A push to main is told apart: no context, refused.
	g.run(src, "pull", "-q", "--ff-only", url, "main")
	g.commit(src, "a", "3")
	if out := g.pushFails(src, url, "main"); !strings.Contains(out, "only through a pull request") {
		t.Fatalf("a push to main: %s", out)
	}

	// Over SSH: a key scoped to the repo is a deploy key; a user's own key isn't.
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Log("no ssh client on PATH: deploy keys not checked")
		return
	}
	var repoID int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM repos WHERE path = 'acme/api'`).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	for _, k := range []struct {
		user, scope string
		deploy      bool
	}{{"ci-deploy", fmt.Sprintf(`{"repos":[%d]}`, repoID), true}, {"carol", "", false}} {
		key := c.SSHKey(k.user, "acme", "write", k.scope)
		g.ssh(key).run(src, "push", "-q", c.SSHURL(0, "acme/api"), "HEAD:refs/heads/"+k.user)
		if p := last(); p.AuthMethod != "ssh_key" || p.CredentialID == 0 || p.DeployKey != k.deploy || p.PullRequest != nil {
			t.Fatalf("%s's SSH push: %+v", k.user, p)
		}
	}
}
