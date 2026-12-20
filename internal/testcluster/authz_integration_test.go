//go:build integration && failpoints

package testcluster

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	"github.com/hyperspike/gitdb/internal/authzprovider"
	authzv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/authz/v1"
	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
)

// forge is a fake AuthzProvider: a level per principal, main and release protected against
// delete and force. Answers live an hour, so only invalidation or the fresh commit-time check changes
// them.
type forge struct {
	mu     sync.Mutex
	levels map[int64]authzprovider.Op // the highest op allowed: Read, Write or Admin
}

func (f *forge) set(pid int64, level authzprovider.Op) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.levels[pid] = level
}

func (f *forge) Check(_ context.Context, r authzprovider.Request) (authzprovider.Decision, time.Duration, error) {
	f.mu.Lock()
	level := f.levels[r.Principal]
	f.mu.Unlock()
	const ttl = time.Hour
	if r.Ref == "refs/heads/main" || r.Ref == "refs/heads/release" {
		switch r.Op {
		case authzprovider.DeleteRef:
			return authzprovider.Decision{Reason: "protected branch"}, ttl, nil
		case authzprovider.ForcePush:
			return authzprovider.Decision{}, ttl, nil
		}
	}
	need := r.Op
	if need == authzprovider.DeleteRef || need == authzprovider.ForcePush {
		need = authzprovider.Write
	}
	return authzprovider.Decision{Allow: level != 0 && level >= need}, ttl, nil
}

// M5.A1: with an AuthzProvider configured, the forge decides authorization on git and the
// public API, gitdb's grants count for nothing, invalidations apply at once, writes are
// re-checked afresh at commit, and an unreachable provider fails closed once the cache ends.
func TestAuthzProvider(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "authz.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &forge{levels: map[int64]authzprovider.Op{}}
	srv := grpc.NewServer()
	prov := authzprovider.Register(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_AUTHZ_PROVIDER_ADDR=unix://" + sock, "GITDB_AUTHZ_PROVIDER_MAX_TTL=1m"}})
	repo := c.Seed("acme/api", false)
	fredTok := c.Token("fred", "acme", "") // no gitdb grant at all
	wandaTok := c.Token("wanda", "acme", "admin")
	fred, wanda := c.User("fred", "acme", ""), c.User("wanda", "acme", "")
	f.set(fred, authzprovider.Write)
	eventually(t, "router watching the provider", func() bool { return prov.Watchers() > 0 })

	g := newGitClient(t)
	fredURL, wandaURL := c.RepoURL(0, "acme/api", fredTok), c.RepoURL(0, "acme/api", wandaTok)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	g.run(src, "branch", "feature")
	g.run(src, "branch", "release")
	g.run(src, "push", "-q", fredURL, "main", "feature", "release") // write from the forge alone
	if out, err := g.try(t.TempDir(), "clone", "-q", wandaURL, "."); err == nil {
		t.Fatalf("wanda cloned on a gitdb admin grant the forge doesn't give:\n%s", out)
	}

	// Ref decisions: delete refused with the forge's reason; force left to the hook runner.
	wantIn(t, g.pushFails(src, fredURL, ":release"), "protected branch")
	g.run(src, "push", "-q", fredURL, ":feature")
	g.run(src, "commit", "-q", "--amend", "-m", "rewritten")
	wantIn(t, g.pushFails(src, "-f", fredURL, "main"), "protected ref, non-fast-forward update prohibited")
	g.run(src, "reset", "-q", "--hard", first)

	// The public API: UpdateRefs with write; SetHead needs admin until the forge says so.
	conn := c.APIConn(0)
	ctx := bearer(tctx(t), fredTok)
	if _, err := gitv1.NewRefServiceClient(conn).UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
		Changes: []*gitv1.RefChange{{Name: "refs/heads/api", NewTarget: first}}}); err != nil {
		t.Fatal(err)
	}
	repos := gitv1.NewRepositoryServiceClient(conn)
	_, err = repos.SetHead(ctx, &gitv1.SetHeadRequest{Header: wh("acme/api", ""), Branch: "api"})
	code(t, err, codes.PermissionDenied)
	f.set(fred, authzprovider.Admin)
	prov.Invalidate(&authzv1.Invalidation{PrincipalIds: []int64{fred}})
	var head *gitv1.SetHeadResponse
	eventually(t, "fred made admin", func() bool {
		head, err = repos.SetHead(ctx, &gitv1.SetHeadRequest{Header: wh("acme/api", ""), Branch: "api"})
		return err == nil
	})
	if head.GetHead() != "refs/heads/api" {
		t.Fatalf("SetHead = %v", head)
	}

	// Revocation without an invalidation: reads and admission ride the cached answers, but a
	// write is re-checked afresh at commit and refused.
	writeFile(t, filepath.Join(src, "b.txt"), "b\n")
	g.run(src, "add", "-A")
	g.commit(src, "second", "2")
	g.run(src, "push", "-q", fredURL, "main")
	f.set(fred, 0)
	g.run(t.TempDir(), "clone", "-q", fredURL, ".")
	writeFile(t, filepath.Join(src, "c.txt"), "c\n")
	g.run(src, "add", "-A")
	g.commit(src, "third", "3")
	wantIn(t, g.pushFails(src, fredURL, "main"), "permission denied")
	// With the forge's invalidation, reads stop at once.
	prov.Invalidate(&authzv1.Invalidation{PrincipalIds: []int64{fred}})
	eventually(t, "fred's read revoked", func() bool {
		_, err := g.try(t.TempDir(), "clone", "-q", fredURL, ".")
		return err != nil
	})

	// The provider goes away: cached reads hold until the (capped) TTL, writes fail closed
	// and retryable at once, and after the TTL reads do too.
	f.set(wanda, authzprovider.Write) // her refusal is cached until the forge says otherwise
	prov.Invalidate(&authzv1.Invalidation{RepositoryIds: []int64{int64(repo)}})
	eventually(t, "wanda's grant seen", func() bool {
		_, err := g.try(t.TempDir(), "clone", "-q", wandaURL, ".")
		return err == nil
	})
	srv.Stop()
	g.run(t.TempDir(), "clone", "-q", wandaURL, ".")
	wantIn(t, g.pushFails(src, wandaURL, "main"), "authorization is unavailable, retry")
	_, err = gitv1.NewRefServiceClient(conn).UpdateRefs(bearer(tctx(t), wandaTok), &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
		Changes: []*gitv1.RefChange{{Name: "refs/heads/w", NewTarget: first}}})
	code(t, err, codes.Unavailable)
	c.Clock().Advance(2 * time.Minute)
	out, err := g.try(t.TempDir(), "clone", "-q", wandaURL, ".")
	if err == nil || !strings.Contains(out, "503") {
		t.Fatalf("clone past the TTL with the provider down = %v:\n%s", err, out)
	}
}
