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
// Requirements: PostgreSQL 16 or later (gitdb tests on 16, 17 and 18), reached as a superuser,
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
	"strconv"
	"strings"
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
	// PostgresDSN is a superuser DSN, for example a testcontainers postgres:18-alpine
	// connection string. Required. gitdb migrates a template database into the server once
	// per process (left until the server goes away) and clones a fresh database for each Start.
	PostgresDSN string
	// ForgeOrg and ForgeAccount name the forge's service account (default forge/hagane).
	ForgeOrg, ForgeAccount string
	// AuthzProvider is the gitdb.authz.v1 AuthzProviderService the router asks for every
	// repo decision (M5.A1), as "unix:///path": plaintext is allowed only over a unix socket.
	// SocketPath gives a path short enough for one. The router dials it lazily and fails
	// closed while it's unreachable. Empty keeps gitdb's own grants.
	AuthzProvider string
	// AuthzMaxTTL caps how long the router caches a provider answer (default 5m). Answers are
	// also dropped by the provider's Watch invalidations, and on every Watch reconnect.
	AuthzMaxTTL time.Duration
	// PolicyHook is the gitdb.hook.v1 PolicyHookService every push and API write runs
	// against before it commits (M3.H2), as "unix:///path" (dialled in plaintext). It sees
	// each ref's old and new ids, so a forge can tell a create from an update. Empty runs
	// none.
	PolicyHook string
	// Reconciler runs gitdb's reconciler too, on the wall clock: it moves accepted transfers
	// between orgs (within about 10s) and runs maintenance and healing. Off by default, since
	// a forge's tests rarely need it.
	Reconciler bool
	// SigningKeyDir turns on server-side signing (M6.G1): the commits and tags API writes make
	// are signed in the SSH format with ed25519 keys kept in this directory, the instance key
	// made on first use. AdminService.ListSigningKeys lists the public keys. Empty leaves
	// them unsigned.
	SigningKeyDir string
	// ControlRPCTimeout bounds each control RPC between the router and the node (default
	// 30s). Production's 2s is meant for a dedicated node: on a laptop running a forge's
	// whole suite, a node's repo create can take longer, and the router then rolls it back
	// and answers 503.
	ControlRPCTimeout time.Duration
	// MirrorPorts lets MirrorService fetch from and push to plain-HTTP servers on 127.0.0.1
	// at these ports, such as an httptest.Server's. Empty keeps production's egress policy,
	// which refuses the loopback.
	MirrorPorts []int
	// MirrorSecretDir is where a mirror's credential references are read from: secret_ref
	// "mirrors/x#token" is field token of the JSON object in mirrors/x under it. Empty
	// refuses mirrors with credentials.
	MirrorSecretDir string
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
	// ForgeID is the forge service account's principal id, as a CheckRequest names it.
	ForgeID int64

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
	if o.ControlRPCTimeout <= 0 {
		o.ControlRPCTimeout = 30 * time.Second
	}
	env := []string{"GITDB_PROFILE=single-node", "GITDB_CONTROL_RPC_TIMEOUT=" + o.ControlRPCTimeout.String()}
	if o.AuthzProvider != "" {
		env = append(env, "GITDB_AUTHZ_PROVIDER_ADDR="+o.AuthzProvider)
	}
	if o.AuthzMaxTTL > 0 {
		env = append(env, "GITDB_AUTHZ_PROVIDER_MAX_TTL="+o.AuthzMaxTTL.String())
	}
	if o.PolicyHook != "" {
		env = append(env, "GITDB_POLICY_HOOK_ADDR="+o.PolicyHook)
	}
	if o.SigningKeyDir != "" {
		env = append(env, "GITDB_SIGNING_KEYS=file:"+o.SigningKeyDir)
	}
	if len(o.MirrorPorts) > 0 {
		ports := make([]string, len(o.MirrorPorts))
		for i, p := range o.MirrorPorts {
			ports[i] = strconv.Itoa(p)
		}
		env = append(env, "GITDB_MIRROR_ALLOW=127.0.0.1", "GITDB_MIRROR_ALLOW_HTTP=true", "GITDB_MIRROR_PORTS="+strings.Join(ports, ","))
	}
	if o.MirrorSecretDir != "" {
		env = append(env, "GITDB_MIRROR_SECRETS=file:"+o.MirrorSecretDir, "GITDB_MIRROR_SECRET_PREFIX=mirrors")
	}
	c := testcluster.New(t, testcluster.Options{Nodes: 1, Routers: 1, Postgres: server(t, o.PostgresDSN), RealTime: true, Reconciler: o.Reconciler, Env: env})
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
	g.admin.run(t, "service-account", "site-admin", o.ForgeOrg, o.ForgeAccount, "on")
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(g.admin.run(t, "token", "create", "--for", g.Forge)), &tok); err != nil || tok.Token == "" {
		t.Fatalf("gitdbtest: forge token: %v", err)
	}
	g.ForgeToken = tok.Token
	g.ForgeID = g.PrincipalID(t, g.Forge)
	return g
}

// PrincipalID is the id of the user or service account (org/name) called name: the
// principal_id and acting_for_principal_id a CheckRequest carries.
func (g *GitDB) PrincipalID(t testing.TB, name string) int64 {
	t.Helper()
	var id int64
	if err := g.c.DB.Super.QueryRow(context.Background(), `SELECT id FROM principals WHERE name = $1`, name).Scan(&id); err != nil {
		t.Fatalf("gitdbtest: principal %s: %v", name, err)
	}
	return id
}

// Advance moves gitdb's clock forward by d, for a test that wants a cached answer's TTL (or a
// token) to run out without waiting. The clock then holds until the wall clock catches up.
func (g *GitDB) Advance(d time.Duration) { g.c.Clock().Advance(d) }

// SocketPath returns a unix socket path in a fresh directory removed when the test ends,
// short enough for the platform's limit (t.TempDir paths often aren't, on macOS).
func SocketPath(t testing.TB, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gdb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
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

// SSHURL is the router's SSH door, ssh://git@host:port: a repo is at SSHURL() + "/" +
// org/name + ".git". It logs in with a key registered for a principal (AdminService.AddSSHKey).
func (g *GitDB) SSHURL() string { return "ssh://git@" + g.c.SSHAddr(0) }

// SSHCommand is a core.sshCommand (GIT_SSH_COMMAND) that logs in to SSHURL with the private
// key in keyFile and nothing else, trusting whatever host key the router has.
func SSHCommand(keyFile string) string { return testcluster.SSHCommand(keyFile) }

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
// content. It returns the new commit id. With an AuthzProvider, the provider must let the
// forge (ForgeID) write.
func (g *GitDB) Push(t testing.TB, repo, branch string, files map[string]string) string {
	t.Helper()
	id, err := g.PushAs(t, g.ForgeToken, repo, branch, files)
	if err != nil {
		t.Fatalf("gitdbtest: push: %v", err)
	}
	return id
}

// PushAs is Push over git with token (a CreateUser token, or a forge-issued JWT), returning
// git's error, with its output, when the push is refused.
func (g *GitDB) PushAs(t testing.TB, token, repo, branch string, files map[string]string) (string, error) {
	t.Helper()
	url := g.RemoteURL(repo, token)
	dir := t.TempDir()
	git := g.git(t, dir)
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
	if out, err := git("push", "-q", url, "HEAD:refs/heads/"+branch); err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return must("rev-parse", "HEAD"), nil
}

// LsRemote lists repo's refs over git with token ("" for anonymous): git ls-remote's output,
// or its error when the read is refused.
func (g *GitDB) LsRemote(t testing.TB, token, repo string) (string, error) {
	t.Helper()
	out, err := g.git(t, t.TempDir())("ls-remote", g.RemoteURL(repo, token))
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return out, nil
}

// git returns a runner for git in dir, with no user or system config and no credential
// prompts.
func (g *GitDB) git(t testing.TB, dir string) func(args ...string) (string, error) {
	t.Helper()
	ctx := context.Background()
	runner, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Fatalf("gitdbtest: git: %v", err)
	}
	return func(args ...string) (string, error) {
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
