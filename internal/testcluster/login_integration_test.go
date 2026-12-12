//go:build integration

package testcluster

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/hyperspike/gitdb/internal/cli"
	"github.com/hyperspike/gitdb/internal/oidctest"
	"github.com/hyperspike/gitdb/internal/store"
)

var userCodeRE = regexp.MustCompile(`USER-\d+`)

// deviceLogin runs gitdb login with args in the background, approves the code it prints with
// claims (or denies it when claims is nil), and returns the CLI's output and error.
func deviceLogin(t *testing.T, idp *oidctest.Provider, cfgPath string, claims map[string]any, args ...string) (string, error) {
	t.Helper()
	var out, errb syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- cli.Run(tctx(t), append([]string{"login"}, args...),
			cli.Env{Stdout: &out, Stderr: &errb, ConfigPath: cfgPath, Getenv: func(string) string { return "" }})
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case err := <-done:
			return out.String() + errb.String(), err // failed before a code was shown
		default:
		}
		if code := userCodeRE.FindString(errb.String()); code != "" {
			if claims == nil {
				idp.Deny(code)
			} else {
				idp.Approve(code, claims)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gitdb login showed no code:\n%s", errb.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	err := <-done
	return out.String() + errb.String(), err
}

// M3.O1: gitdb login runs the device flow against the login issuer and saves a session; the
// first login provisions the user when the issuer allows it, otherwise an admin links the
// identity first; IdP groups set team places on each login; git-credential-gitdb hands the
// session to git; sessions end after session_ttl.
func TestLogin(t *testing.T) {
	idp := oidctest.New(t)
	idp2 := oidctest.New(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	idp.Now, idp2.Now = c.Clock().Now, c.Clock().Now
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	server := c.GitURL(0)
	admin := newCLI(t, server, root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.fails("400", "issuer", "add", "--oidc", idp.Issuer(), "--audience", "gitdb-cli", "--org", "acme", "--login")
	admin.ok("issuer", "add", "--oidc", idp.Issuer(), "--audience", "gitdb-cli", "--login", "--auto-provision")
	admin.ok("team", "create", "acme", "eng", "--idp-group", "engineering")
	admin.ok("team", "create", "acme", "ops")
	admin.ok("grant", "add", "acme", "--team", "eng", "--role", "write")
	admin.fails("400", "grant", "add", "acme", "--team", "eng", "--principal", "root", "--role", "read")
	admin.fails("400", "team", "member", "add", "acme", "eng", "root") // IdP-managed

	// First login provisions alice and puts her on eng from her groups.
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	alice := map[string]any{"sub": "u-alice", "preferred_username": "Alice", "groups": []string{"engineering", "other"}}
	if out, err := deviceLogin(t, idp, cfg, alice, "--server", server); err != nil || !strings.Contains(out, "logged in as alice") {
		t.Fatalf("login: %v\n%s", err, out)
	}
	user := &gitdbCLI{t: t, cfg: cfg}
	if out := user.ok("whoami"); !strings.Contains(out, `"user"`) {
		t.Fatalf("whoami: %s", out)
	}
	saved, err := os.ReadFile(cfg)
	if err != nil || !strings.Contains(string(saved), "gdb_ses_") || !strings.Contains(string(saved), "expires_at") {
		t.Fatalf("saved config: %v\n%s", err, saved)
	}
	if out := admin.ok("team", "list", "acme"); !strings.Contains(out, `"alice"`) {
		t.Fatalf("team list: %s", out)
	}
	var conf cli.Config
	if err := yaml.Unmarshal(saved, &conf); err != nil {
		t.Fatal(err)
	}
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", conf.Token), "main")
	var pushedBy string
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT auth_method FROM ref_log ORDER BY generation DESC LIMIT 1`).Scan(&pushedBy); err != nil || pushedBy != "oidc_session" {
		t.Fatalf("ref_log auth_method = %q, %v", pushedBy, err)
	}

	// git-credential-gitdb answers for the server's host only.
	u, _ := url.Parse(server)
	helper := func(op, in string, interactive bool) (string, int) {
		var out, errb bytes.Buffer
		code := cli.CredentialMain(tctx(t), []string{op}, cli.Env{Stdin: strings.NewReader(in), Stdout: &out, Stderr: &errb,
			ConfigPath: cfg, Getenv: func(string) string { return "" }, Interactive: func() bool { return interactive }})
		return out.String() + errb.String(), code
	}
	if out, code := helper("get", "protocol="+u.Scheme+"\nhost="+u.Host+"\n", false); code != 0 || !strings.Contains(out, "password="+conf.Token) {
		t.Fatalf("helper get: %d\n%s", code, out)
	}
	if out, code := helper("get", "protocol=https\nhost=github.com\n", false); code != 0 || out != "" {
		t.Fatalf("helper get for another host: %d %q", code, out)
	}

	// The real binary, through git.
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", //nolint:gosec // test: builds the helper from this repo
		"-o", filepath.Join(bin, "git-credential-gitdb"), "../../cmd/git-credential-gitdb").CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, out)
	}
	gitcfg := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", gitcfg)
	user.ok("credential", "install")
	b, _ := os.ReadFile(gitcfg)
	if !strings.Contains(string(b), "helper = gitdb") {
		t.Fatalf("gitconfig:\n%s", b)
	}
	clone := exec.Command("git", //nolint:gosec // test: git with the built helper on PATH
		"-c", "core.askPass=false", "clone", "-q", c.RepoURL(0, "acme/api", ""), filepath.Join(t.TempDir(), "w"))
	clone.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GITDB_CONFIG="+cfg,
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("clone through the helper: %v\n%s", err, out)
	}

	// Leaving the IdP group takes the team place, and with it the grant, at the next login.
	delete(alice, "groups")
	if out, err := deviceLogin(t, idp, cfg, alice); err != nil {
		t.Fatalf("second login: %v\n%s", err, out)
	}
	if out := admin.ok("team", "list", "acme"); strings.Contains(out, `"alice"`) {
		t.Fatalf("alice still on eng: %s", out)
	}
	_ = yaml.Unmarshal(mustRead(t, cfg), &conf)
	eventually(t, "alice to lose write", func() bool {
		_, err := g.try(src, "push", "-q", c.RepoURL(0, "acme/api", conf.Token), "main:refs/heads/x")
		return err != nil
	})

	// A denied login saves nothing new.
	if out, err := deviceLogin(t, idp, cfg, nil); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("denied login: %v\n%s", err, out)
	}

	// Without auto-provisioning, an unknown identity is refused until an admin links it.
	var iss2 struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(admin.ok("issuer", "add", "--oidc", idp2.Issuer(), "--audience", "gitdb-cli", "--login")), &iss2); err != nil {
		t.Fatal(err)
	}
	bobCfg := filepath.Join(t.TempDir(), "config.yaml")
	bob := map[string]any{"sub": "u-bob", "preferred_username": "bob"}
	if _, err := deviceLogin(t, idp2, bobCfg, bob, "--server", server); err == nil || !strings.Contains(err.Error(), "several login issuers") {
		t.Fatalf("ambiguous issuer: %v", err)
	}
	if out, err := deviceLogin(t, idp2, bobCfg, bob, "--server", server, "--issuer", jsonID(iss2.ID)); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("unlinked login: %v\n%s", err, out)
	}
	admin.ok("user", "create", "bob")
	user.fails("403", "identity", "link", "bob", "--issuer", jsonID(iss2.ID), "--subject", "u-bob") // not a site admin
	admin.ok("identity", "link", "bob", "--issuer", jsonID(iss2.ID), "--subject", "u-bob")
	if out, err := deviceLogin(t, idp2, bobCfg, bob, "--server", server, "--issuer", jsonID(iss2.ID)); err != nil || !strings.Contains(out, "logged in as bob") {
		t.Fatalf("linked login: %v\n%s", err, out)
	}

	// A token for another audience, or a non-login issuer, gets no session.
	for name, tok := range map[string]string{
		"wrong audience": idp.Token(map[string]any{"sub": "u-alice", "aud": "other"}),
		"unknown issuer": oidctest.New(t).Token(map[string]any{"sub": "u-alice", "aud": "gitdb-cli"}),
	} {
		body, _ := json.Marshal(map[string]string{"id_token": tok})
		resp, err := http.Post(server+"/api/v1/sessions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}

	// session_ttl: after 12h the session is refused, and the helper asks for a new login.
	c.Clock().Advance(13 * time.Hour)
	user.fails("401", "whoami")
	// The helper reads the expiry from the saved config against the client's own clock.
	_ = yaml.Unmarshal(mustRead(t, cfg), &conf)
	conf.ExpiresAt = time.Now().Add(-time.Minute)
	aged, _ := yaml.Marshal(conf)
	if err := os.WriteFile(cfg, aged, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := helper("get", "protocol="+u.Scheme+"\nhost="+u.Host+"\n", false); code == 0 || !strings.Contains(out, "gitdb login") {
		t.Fatalf("helper with an expired session: %d\n%s", code, out)
	}
	alice["groups"] = []string{"engineering"}
	out, code := func() (string, int) {
		var res struct {
			out  string
			code int
		}
		done := make(chan struct{})
		var errb syncBuffer
		go func() {
			var o bytes.Buffer
			res.code = cli.CredentialMain(tctx(t), []string{"get"}, cli.Env{Stdin: strings.NewReader("protocol=" + u.Scheme + "\nhost=" + u.Host + "\n"),
				Stdout: &o, Stderr: &errb, ConfigPath: cfg, Getenv: func(string) string { return "" }, Interactive: func() bool { return true }})
			res.out = o.String()
			close(done)
		}()
		for deadline := time.Now().Add(20 * time.Second); userCodeRE.FindString(errb.String()) == ""; {
			if time.Now().After(deadline) {
				t.Fatalf("the helper showed no code:\n%s", errb.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
		idp.Approve(userCodeRE.FindString(errb.String()), alice)
		<-done
		return res.out, res.code
	}()
	if code != 0 || !strings.Contains(out, "password=gdb_ses_") || strings.Contains(out, "password="+conf.Token) {
		t.Fatalf("helper re-login: %d\n%s", code, out)
	}
	user.ok("whoami")
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
