// Package gitdbtest runs single-node gitdb in-process for another project's tests, such as
// the forge's: one node, one router and the single-node profile (M5.S1), on a PostgreSQL
// server the caller runs. It is for _test files only.
//
//	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: superDSN})
//	g.CreateOrg(t, "acme")
//	id := g.CreateRepo(t, "acme/api")
//	g.Push(t, "acme/api", "main", map[string]string{"README.md": "hi\n"})
//	c := g.Client(t, g.ForgeToken)
//
// Everything runs on loopback without TLS. The services keep a fake clock in step with the
// wall clock, so tokens minted with the real time are accepted. The cluster stops when the
// test ends, and gitdb's invariant checks run then too. gitdb's failpoints are process-wide,
// so don't run Starts in parallel tests.
//
// Requirements: PostgreSQL 16 or later (17 is what gitdb tests on), reached as a superuser,
// on a server the tests own, since gitdb creates cluster-wide roles (gitdb_*); and a git
// binary on PATH, which the node runs (and Push).
package gitdbtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/api/client"
	"github.com/hyperspike/gitdb/internal/cli"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/store/pgtest"
	"github.com/hyperspike/gitdb/internal/testcluster"
)

// Options shape Start.
type Options struct {
	// PostgresDSN is a superuser DSN, for example a testcontainers postgres:17-alpine
	// connection string. Required. gitdb migrates a template database into the server once
	// per process (left until the server goes away) and clones a fresh database for each Start.
	PostgresDSN string
	// ForgeOrg and ForgeAccount name the forge's service account (default forge/hagane).
	ForgeOrg, ForgeAccount string
}

// GitDB is a running single-node gitdb.
type GitDB struct {
	// APIAddr is the router's public gRPC API, plaintext: dial it with
	// client.New(APIAddr, client.WithInsecure(), ...), or use Client.
	APIAddr string
	// AdminURL is the admin REST API's base URL, serving /api/v1/... It is also the git
	// smart-HTTP base: a repo is at AdminURL + "/" + org/name + ".git".
	AdminURL string
	// ForgeToken authenticates the forge's service account (Forge). It holds act_as, is a site
	// admin (so it may create orgs and grant itself on them through the admin API), and gets
	// an admin grant on every org CreateOrg makes.
	ForgeToken string
	// Forge is the service account's principal name, org/account.
	Forge string
	// RootToken is the bootstrap site admin's, a user.
	RootToken string

	c     *testcluster.Cluster
	admin *runner
}

var (
	mu      sync.Mutex
	servers = map[string]*pgtest.Server{}
)

func server(t testing.TB, dsn string) *pgtest.Server {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if s, ok := servers[dsn]; ok {
		return s
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s, err := pgtest.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("gitdbtest: prepare PostgreSQL: %v", err)
	}
	servers[dsn] = s
	return s
}

// Start runs single-node gitdb for the test, with the forge's service account set up. It
// stops when the test ends.
func Start(t testing.TB, o Options) *GitDB {
	t.Helper()
	if o.PostgresDSN == "" {
		t.Fatal("gitdbtest: Options.PostgresDSN is required")
	}
	if o.ForgeOrg == "" {
		o.ForgeOrg = "forge"
	}
	if o.ForgeAccount == "" {
		o.ForgeAccount = "hagane"
	}
	c := testcluster.New(t, testcluster.Options{Nodes: 1, Routers: 1, Postgres: server(t, o.PostgresDSN), RealTime: true,
		Env: []string{"GITDB_PROFILE=single-node"}})
	ctx := context.Background()
	root, err := store.Bootstrap(ctx, c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatalf("gitdbtest: bootstrap: %v", err)
	}
	g := &GitDB{APIAddr: c.APIAddr(0), AdminURL: c.GitURL(0), RootToken: root, Forge: o.ForgeOrg + "/" + o.ForgeAccount, c: c}
	g.admin = newRunner(t, g.AdminURL, root)
	g.admin.run(t, "org", "create", o.ForgeOrg)
	g.admin.run(t, "service-account", "create", o.ForgeOrg, o.ForgeAccount)
	g.admin.run(t, "service-account", "act-as", o.ForgeOrg, o.ForgeAccount, "on")
	if _, err := c.DB.Super.Exec(ctx, `UPDATE principals SET is_site_admin = true WHERE name = $1 AND kind = 'service'`, g.Forge); err != nil {
		t.Fatalf("gitdbtest: make the forge a site admin: %v", err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(g.admin.run(t, "token", "create", "--for", g.Forge)), &tok); err != nil || tok.Token == "" {
		t.Fatalf("gitdbtest: forge token: %v", err)
	}
	g.ForgeToken = tok.Token
	return g
}

// CreateOrg creates an org and grants the forge admin on it.
func (g *GitDB) CreateOrg(t testing.TB, name string) {
	t.Helper()
	g.admin.run(t, "org", "create", name)
	g.admin.run(t, "grant", "add", name, "--principal", g.Forge, "--role", "admin")
}

// CreateRepo creates org/name (the org must exist) and returns its id.
func (g *GitDB) CreateRepo(t testing.TB, path string) int64 {
	t.Helper()
	var r struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(g.admin.run(t, "repo", "create", path)), &r); err != nil || r.ID == 0 {
		t.Fatalf("gitdbtest: repo create %s: %v", path, err)
	}
	return r.ID
}

// CreateUser creates a user, a member of org with role there ("read", "write", "admin", or
// "" for membership alone), and returns a token for them.
func (g *GitDB) CreateUser(t testing.TB, name, org, role string) string {
	t.Helper()
	return g.c.Token(name, org, role)
}

// Admin runs a gitdb CLI command as the root site admin and returns its output (JSON for
// most commands), for setup the helpers don't cover: `g.Admin(t, "issuer", "add", ...)`.
func (g *GitDB) Admin(t testing.TB, args ...string) string {
	t.Helper()
	return g.admin.run(t, args...)
}

// RemoteURL is the repo's smart-HTTP URL with token as the password.
func (g *GitDB) RemoteURL(repo, token string) string { return g.c.RepoURL(0, repo, token) }

// Client dials the public API with token (empty for anonymous). It is closed when the test
// ends.
func (g *GitDB) Client(t testing.TB, token string) *client.Client {
	t.Helper()
	opts := []client.Option{client.WithInsecure()}
	if token != "" {
		opts = append(opts, client.WithToken(token))
	}
	c, err := client.New(g.APIAddr, opts...)
	if err != nil {
		t.Fatalf("gitdbtest: dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// Push commits files (path → content) onto branch with git and pushes it as the forge,
// creating the branch, as a root commit, if it doesn't exist. Files not named keep their
// content. It returns the new commit id.
func (g *GitDB) Push(t testing.TB, repo, branch string, files map[string]string) string {
	t.Helper()
	url := g.RemoteURL(repo, g.ForgeToken)
	dir := t.TempDir()
	ctx := context.Background()
	runner, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Fatalf("gitdbtest: git: %v", err)
	}
	git := func(args ...string) (string, error) {
		// Separate buffers: gitexec tees stderr, so one shared buffer would be written by two
		// copy goroutines at once.
		var out, errb bytes.Buffer
		full := append([]string{"-c", "core.askPass=false", "-c", "credential.helper=",
			"-c", "user.name=gitdbtest", "-c", "user.email=gitdbtest@example.com"}, args...)
		err := runner.Run(ctx, gitexec.Cmd{Dir: dir, Args: full, Stdout: &out, Stderr: &errb})
		if err != nil {
			out.Write(errb.Bytes())
		}
		return string(bytes.TrimSpace(out.Bytes())), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := git(args...)
		if err != nil {
			t.Fatalf("gitdbtest: git %v: %v\n%s", args, err, out)
		}
		return out
	}
	must("init", "-q", "-b", branch)
	if _, err := git("fetch", "-q", url, "refs/heads/"+branch); err == nil {
		must("reset", "-q", "--hard", "FETCH_HEAD")
	}
	for p, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	must("add", "-A")
	must("commit", "-q", "--allow-empty", "-m", fmt.Sprintf("gitdbtest: %d files", len(files)))
	must("push", "-q", url, "HEAD:refs/heads/"+branch)
	return must("rev-parse", "HEAD")
}

// runner runs the gitdb CLI in-process against the admin API with one token.
type runner struct{ cfg string }

func newRunner(t testing.TB, server, token string) *runner {
	t.Helper()
	r := &runner{cfg: filepath.Join(t.TempDir(), "config.yaml")}
	r.run(t, "login", "--server", server, "--token", token)
	return r
}

func (r *runner) run(t testing.TB, args ...string) string {
	t.Helper()
	var out, errb bytes.Buffer
	err := cli.Run(context.Background(), args, cli.Env{Stdout: &out, Stderr: &errb, ConfigPath: r.cfg, Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatalf("gitdbtest: gitdb %v: %v\n%s%s", args, err, out.String(), errb.String())
	}
	return out.String()
}
