//go:build integration

package testcluster

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/hyperspike/gitdb/internal/policyhook"
	"github.com/hyperspike/gitdb/internal/store"
)

// pushOut runs a push expected to be refused at least in part and returns its output.
func (g *gitClient) pushFails(dir string, args ...string) string {
	g.t.Helper()
	out, err := g.try(dir, append([]string{"push"}, args...)...)
	if err == nil {
		g.t.Fatalf("git push %v succeeded:\n%s", args, out)
	}
	return out
}

func wantIn(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("want %q in:\n%s", w, out)
		}
	}
}

// M3.A1: ref rules at admission (min_role, block_delete, a credential's ref patterns) and on
// the hook runner (block_force), admin bypass, atomic pushes, and their administration.
func TestRefRules(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("user", "create", "alice")
	admin.ok("user", "create", "adam")
	admin.ok("grant", "add", "acme", "--principal", "alice", "--role", "write")
	admin.ok("grant", "add", "acme", "--principal", "adam", "--role", "admin", "--repo", "api")
	alice, _ := admin.token("--for", "alice", "--expires", "7d")
	adam, _ := admin.token("--for", "adam", "--expires", "7d")
	aliceURL, adamURL := c.RepoURL(0, "acme/api", alice), c.RepoURL(0, "acme/api", adam)

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	base := g.commit(src, "a", "1")
	g.run(src, "push", "-q", aliceURL, "main", "main:refs/heads/release/1", "main:refs/heads/scratch")

	// Rules: main and release/* are protected (release/* lets admins bypass), tags need admin.
	admin.ok("ref-rule", "add", "acme/api", "--pattern", "refs/heads/main")
	admin.ok("ref-rule", "add", "acme/api", "--pattern", "refs/heads/release/*", "--admin-bypass")
	admin.ok("ref-rule", "add", "acme", "--pattern", "refs/tags/**", "--min-role", "admin", "--allow-force", "--allow-delete")
	c.Clock().Advance(time.Minute)

	// A fast-forward is fine; a force push to main isn't, nor to release/1 for alice.
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", aliceURL, "main", "main:refs/heads/release/1")
	g.run(src, "reset", "-q", "--hard", base)
	g.commit(src, "c", "3")
	wantIn(t, g.pushFails(src, "--force", aliceURL, "main"), "non-fast-forward update prohibited")
	wantIn(t, g.pushFails(src, "--force", aliceURL, "HEAD:refs/heads/release/1"), "non-fast-forward update prohibited")
	g.run(src, "push", "-q", "--force", aliceURL, "HEAD:refs/heads/scratch")  // unprotected
	g.run(src, "push", "-q", "--force", adamURL, "HEAD:refs/heads/release/1") // admin bypass
	wantIn(t, g.pushFails(src, "--force", adamURL, "main"), "non-fast-forward update prohibited")

	// Deletion is refused before any pack is sent; the bypass works for admins.
	wantIn(t, g.pushFails(src, aliceURL, ":refs/heads/release/1"), "deletion prohibited")
	g.run(src, "push", "-q", aliceURL, "HEAD:refs/heads/release/2")
	g.run(src, "push", "-q", adamURL, ":refs/heads/release/2")

	// Tags need admin; admins may move them (block_force off).
	g.run(src, "tag", "v1")
	wantIn(t, g.pushFails(src, aliceURL, "v1"), "pushing needs admin")
	g.run(src, "push", "-q", adamURL, "v1")

	// Atomic: one command refused at admission, or by the hook runner, refuses all.
	g.commit(src, "d", "4")
	wantIn(t, g.pushFails(src, "--atomic", aliceURL, "HEAD:refs/heads/scratch", ":refs/heads/release/1"), "atomic transaction failed")
	g.run(src, "reset", "-q", "--hard", base)
	g.commit(src, "e", "5")
	wantIn(t, g.pushFails(src, "--atomic", "--force", aliceURL, "HEAD:refs/heads/scratch", "HEAD:refs/heads/release/1"),
		"non-fast-forward update prohibited", "atomic transaction failed")
	if refs := pgRefsOf(t, c, "acme/api"); refs["refs/heads/scratch"] == g.run(src, "rev-parse", "HEAD") {
		t.Fatal("atomic push moved scratch")
	}
	// Without --atomic, the allowed command lands and the refused one doesn't.
	out := g.pushFails(src, "--force", aliceURL, "HEAD:refs/heads/scratch", "HEAD:refs/heads/release/1")
	wantIn(t, out, "non-fast-forward update prohibited")
	if refs := pgRefsOf(t, c, "acme/api"); refs["refs/heads/scratch"] != g.run(src, "rev-parse", "HEAD") {
		t.Fatalf("scratch didn't move:\n%s", out)
	}

	// A credential limited to refs/heads/ci/* can push only there, and can't administer.
	ci, _ := newCLI(t, c.GitURL(0), alice).token("--ref-pattern", "refs/heads/ci/*")
	ciURL := c.RepoURL(0, "acme/api", ci)
	g.run(src, "push", "-q", ciURL, "HEAD:refs/heads/ci/build")
	wantIn(t, g.pushFails(src, ciURL, "HEAD:refs/heads/other"), "may not push to this ref")
	newCLI(t, c.GitURL(0), ci).fails("403", "token", "create", "--expires", "1d")

	// Administration: anyone who can read the repo sees its rules; only admins change them.
	ac, dc := newCLI(t, c.GitURL(0), alice), newCLI(t, c.GitURL(0), adam)
	var rules []struct {
		ID      int64  `json:"id"`
		Repo    string `json:"repo"`
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal([]byte(ac.ok("ref-rule", "list", "acme/api")), &rules); err != nil || len(rules) != 3 {
		t.Fatalf("alice's view of the rules: %v %+v", err, rules)
	}
	ac.fails("403", "ref-rule", "list", "acme")
	ac.fails("403", "ref-rule", "add", "acme/api", "--pattern", "refs/heads/x")
	admin.fails("400", "ref-rule", "add", "acme/api", "--pattern", "heads/x")
	admin.fails("400", "ref-rule", "add", "acme/api", "--pattern", "refs/heads/x", "--min-role", "read")
	for _, r := range rules {
		id := jsonID(r.ID)
		switch r.Repo {
		case "": // the org rule: org admins only
			dc.fails("403", "ref-rule", "remove", "acme", id)
		default:
			dc.ok("ref-rule", "remove", "acme", id)
		}
	}
	if out := admin.ok("ref-rule", "list", "acme"); strings.Count(out, `"pattern"`) != 1 {
		t.Fatalf("rules left:\n%s", out)
	}
	c.Clock().Advance(time.Minute)
	g.run(src, "push", "-q", "--force", aliceURL, "main") // unprotected now
	var n int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM audit_log WHERE action LIKE 'ref_rule.%'`).Scan(&n); err != nil || n != 5 {
		t.Fatalf("ref rule audit rows: %d, %v", n, err)
	}
}

func jsonID(id int64) string { b, _ := json.Marshal(id); return string(b) }

// pgRefsOf returns a repo's refs in PostgreSQL, by name.
func pgRefsOf(t *testing.T, c *Cluster, path string) map[string]string {
	t.Helper()
	rows, err := c.DB.Super.Query(tctx(t), `SELECT f.name, encode(f.target, 'hex') FROM refs f JOIN repos r ON r.id = f.repo_id WHERE r.path = $1`, path)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var n, v string
		if err := rows.Scan(&n, &v); err != nil {
			t.Fatal(err)
		}
		out[n] = v
	}
	return out
}

// M3.H1/H2: the operator's custom hook runs on the hook runner against the quarantine, and
// sees the push; a hook that's down makes pushes retryable, never accepted.
func TestCustomHook(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "hook.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan policyhook.Push, 16)
	srv := grpc.NewServer()
	policyhook.Register(srv, policyhook.HandlerFunc(func(ctx context.Context, req *policyhook.Request) ([]policyhook.Rejection, error) {
		seen <- req.Push
		return policyhook.MaxBlobSize{Limit: 1000}.Check(ctx, req)
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_POLICY_HOOK_ADDR=unix://" + sock}})
	c.Seed("acme/api", false)
	tok := c.Token("alice", "acme", "write")
	url := c.RepoURL(0, "acme/api", tok)
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "small.txt"), strings.Repeat("s", 100))
	g.run(src, "add", ".")
	g.commit(src, "small", "1")
	g.run(src, "push", "-q", "-o", "ci.skip", url, "main")
	p := <-seen
	if p.RepoPath != "acme/api" || len(p.Updates) != 1 || p.Updates[0].Ref != "refs/heads/main" || p.Updates[0].Old != "" ||
		len(p.PushOptions) != 1 || p.PushOptions[0] != "ci.skip" || p.PusherID == 0 {
		t.Fatalf("hook saw %+v", p)
	}

	writeFile(t, filepath.Join(src, "big.bin"), strings.Repeat("b", 5000))
	g.run(src, "add", ".")
	g.commit(src, "big", "2")
	wantIn(t, g.pushFails(src, url, "main"), "rejected by policy", "big.bin is 5000 bytes")
	<-seen
	if refs := pgRefsOf(t, c, "acme/api"); refs["refs/heads/main"] == g.run(src, "rev-parse", "HEAD") {
		t.Fatal("a rejected push moved main")
	}

	// With the hook down, the push is refused as retryable on every hook runner.
	srv.Stop()
	wantIn(t, g.pushFails(src, url, "main"), "retry the push")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// shortTempDir is a temp dir with a path short enough for a unix socket (macOS caps them at
// 104 bytes, and t.TempDir's paths can be longer).
func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "gdb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}
