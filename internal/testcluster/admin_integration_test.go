//go:build integration

package testcluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/cli"
	"github.com/hyperspike/gitdb/internal/store"
)

// gitdbCLI runs the gitdb CLI in-process with its own config file.
type gitdbCLI struct {
	t   *testing.T
	cfg string
}

func newCLI(t *testing.T, server, token string) *gitdbCLI {
	c := &gitdbCLI{t: t, cfg: filepath.Join(t.TempDir(), "config.yaml")}
	c.ok("login", "--server", server, "--token", token)
	return c
}

func (c *gitdbCLI) try(args ...string) (string, error) {
	var out, errb bytes.Buffer
	err := cli.Run(tctx(c.t), args, cli.Env{Stdout: &out, Stderr: &errb, ConfigPath: c.cfg, Getenv: func(string) string { return "" }})
	return out.String() + errb.String(), err
}

func (c *gitdbCLI) ok(args ...string) string {
	c.t.Helper()
	out, err := c.try(args...)
	if err != nil {
		c.t.Fatalf("gitdb %v: %v\n%s", args, err, out)
	}
	return out
}

func (c *gitdbCLI) fails(want string, args ...string) {
	c.t.Helper()
	out, err := c.try(args...)
	if err == nil || !strings.Contains(err.Error(), want) {
		c.t.Fatalf("gitdb %v: err=%v, want %q\n%s", args, err, want, out)
	}
}

func (c *gitdbCLI) token(args ...string) (string, int64) {
	c.t.Helper()
	var v struct {
		ID    int64  `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(c.ok(append([]string{"token", "create"}, args...)...)), &v); err != nil || v.Token == "" {
		c.t.Fatalf("token create: %v", err)
	}
	return v.Token, v.ID
}

// M1.I3: bootstrap, then everything through the CLI and the admin API, then git with the
// tokens it minted.
func TestAdminAPIAndCLI(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root2", time.Hour); !errors.Is(err, store.ErrBootstrapped) {
		t.Fatalf("second bootstrap: %v", err)
	}
	server := c.GitURL(0)
	admin := newCLI(t, server, root)
	admin.ok("org", "create", "acme")
	admin.ok("org", "create", "other")
	admin.fails("409", "org", "create", "acme")
	admin.fails("400", "org", "create", "Bad..Name")
	admin.ok("user", "create", "alice")
	admin.ok("grant", "add", "acme", "--principal", "alice", "--role", "write")
	alice, _ := admin.token("--for", "alice", "--expires", "7d")
	admin.ok("repo", "create", "acme/api")
	admin.ok("repo", "create", "other/secret")
	if out := admin.ok("repo", "list", "acme"); !strings.Contains(out, "acme/api") {
		t.Fatalf("repo list:\n%s", out)
	}
	var reps int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM replicas r JOIN repos p ON p.id = r.repo_id WHERE p.path = 'acme/api'`).Scan(&reps); err != nil || reps != 3 {
		t.Fatalf("replicas: %d %v", reps, err)
	}

	// git with alice's token.
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	head := g.commit(src, "a", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")
	dst := t.TempDir()
	g.run(dst, "clone", "-q", c.RepoURL(0, "acme/api", alice), ".")
	if got := g.run(dst, "rev-parse", "HEAD"); got != head {
		t.Fatalf("clone HEAD %s, want %s", got, head)
	}
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "other/secret", alice)); err == nil || !strings.Contains(out, "not found") {
		t.Fatalf("alice sees other/secret: err=%v\n%s", err, out)
	}

	// alice is no admin.
	ac := newCLI(t, server, alice)
	ac.fails("403", "org", "create", "mine")
	ac.fails("403", "repo", "create", "acme/x")
	ac.fails("403", "grant", "add", "acme", "--principal", "alice", "--role", "admin")
	if out := ac.ok("org", "list"); !strings.Contains(out, "acme") || strings.Contains(out, "other") {
		t.Fatalf("alice's org list:\n%s", out)
	}
	if out := ac.ok("repo", "list", "other"); strings.Contains(out, "secret") {
		t.Fatalf("alice lists other's repos:\n%s", out)
	}
	// Her own token, scoped read-only: it can clone, not push, and cannot administer.
	ro, _ := ac.token("--max-role", "read")
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", ro))
	if out, err := g.try(src, "push", c.RepoURL(0, "acme/api", ro), "main:refs/heads/ro"); err == nil || !strings.Contains(out, "403") {
		t.Fatalf("read-only token pushed: err=%v\n%s", err, out)
	}
	newCLI(t, server, ro).fails("403", "token", "create")

	// A revoked token, never used before, is refused.
	tmp, tmpID := ac.token()
	ac.ok("token", "revoke", fmt.Sprint(tmpID))
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", tmp)); err == nil {
		t.Fatalf("revoked token works:\n%s", out)
	}

	// Protection: raise, then lowering needs a second admin.
	admin.ok("user", "create", "bob", "--site-admin")
	bob, _ := admin.token("--for", "bob")
	bc := newCLI(t, server, bob)
	if out := admin.ok("repo", "protect", "acme/api", "restricted"); !strings.Contains(out, "applied") {
		t.Fatalf("raise: %s", out)
	}
	if out := admin.ok("repo", "protect", "acme/api", "standard"); !strings.Contains(out, "pending") {
		t.Fatalf("first lower: %s", out)
	}
	if out := admin.ok("repo", "protect", "acme/api", "standard"); !strings.Contains(out, "pending") {
		t.Fatalf("same admin twice: %s", out)
	}
	if out := bc.ok("repo", "protect", "acme/api", "standard"); !strings.Contains(out, "applied") {
		t.Fatalf("second admin: %s", out)
	}

	// Service account with a token, then grant removal.
	admin.ok("service-account", "create", "acme", "ci")
	var gr struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(admin.ok("grant", "add", "acme", "--principal", "acme/ci", "--role", "read", "--repo", "api")), &gr); err != nil {
		t.Fatal(err)
	}
	ci, _ := admin.token("--for", "acme/ci")
	if !strings.HasPrefix(ci, "gdb_svc_") {
		t.Fatalf("service token %q", ci)
	}
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", ci))
	admin.fails("404", "grant", "remove", "other", fmt.Sprint(gr.ID))
	admin.ok("grant", "remove", "acme", fmt.Sprint(gr.ID))

	// Delete frees the path; the repo is gone for git.
	admin.ok("repo", "delete", "acme/api")
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", alice)); err == nil || !strings.Contains(out, "not found") {
		t.Fatalf("deleted repo: err=%v\n%s", err, out)
	}
	admin.ok("repo", "create", "acme/api")

	var audits int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM audit_log`).Scan(&audits); err != nil || audits < 15 {
		t.Fatalf("audit rows: %d %v", audits, err)
	}
}
