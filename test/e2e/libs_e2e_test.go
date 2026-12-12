//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lib is a git implementation other than git and go-git, driven through a command (M3.T1,
// plan §4.7): JGit through its pgm CLI, libgit2 through test/e2e/lg2 (pygit2). Each runs the
// M1.T1 basics on every transport: push, clone, fetch, ls-remote, branch and tag, an atomic
// push with a stale ref (where the library has atomic pushes), a refused stale ref, push
// options, delete.
type lib interface {
	name() string
	atomic() bool
	init(t *testing.T, dir string)
	commit(t *testing.T, dir, file, body string) string
	tag(t *testing.T, dir, name string)
	// push returns the output and an error when the push or any ref was refused.
	push(t *testing.T, dir string, at libURL, atomic bool, opts []string, specs ...string) (string, error)
	clone(t *testing.T, at libURL, dir string)
	fetch(t *testing.T, dir string, at libURL)
	revParse(t *testing.T, dir, ref string) string
	lsRemote(t *testing.T, at libURL) map[string]string
}

// libURL is a URL and the credentials a library needs for it: a token for HTTPS, a key file
// (with .pub beside it) for SSH.
type libURL struct {
	url, token, key string
}

func (e *env) libURL(tr string, o org, path, who string) libURL {
	if tr == "ssh" {
		a := e.SSH.aliases[map[string]string{"writer": o.sshWriter, "reader": o.sshReader}[who]]
		return libURL{url: fmt.Sprintf("ssh://git@%s:%s/%s.git", a.Host, a.Port, path), key: a.Key}
	}
	return libURL{url: e.gitURL(path, ""), token: map[string]string{"writer": o.writer, "reader": o.reader}[who]}
}

func TestJGit(t *testing.T) {
	e := setup(t)
	if !e.Clients["jgit"] {
		t.Skip("jgit not in GITDB_E2E_CLIENTS")
	}
	testLib(t, e, newJGit(t, e))
}

func TestLibgit2(t *testing.T) {
	e := setup(t)
	if !e.Clients["libgit2"] {
		t.Skip("libgit2 not in GITDB_E2E_CLIENTS")
	}
	testLib(t, e, &lg2{e: e, bin: getenv("GITDB_E2E_LG2", "lg2"), home: libHome(t, e)})
}

func testLib(t *testing.T, e *env, l lib) {
	o := e.newOrg(t, l.name())
	for _, tr := range e.Transports {
		t.Run(tr+"/push clone fetch", func(t *testing.T) {
			path := e.repo(t, o, tr+"-basic", false)
			w, rd := e.libURL(tr, o, path, "writer"), e.libURL(tr, o, path, "reader")
			a := t.TempDir()
			l.init(t, a)
			first := l.commit(t, a, "README", "hello\n")
			if out, err := l.push(t, a, w, false, nil, "refs/heads/main:refs/heads/main"); err != nil {
				t.Fatalf("push: %v\n%s", err, out)
			}
			b := filepath.Join(t.TempDir(), "clone")
			l.clone(t, rd, b)
			if got := l.revParse(t, b, "HEAD"); got != first {
				t.Fatalf("clone HEAD %s, want %s", got, first)
			}
			second := l.commit(t, a, "README", "hello again\n")
			if out, err := l.push(t, a, w, false, nil, "refs/heads/main:refs/heads/main"); err != nil {
				t.Fatalf("push: %v\n%s", err, out)
			}
			l.fetch(t, b, rd)
			if got := l.revParse(t, b, "refs/remotes/origin/main"); got != second {
				t.Fatalf("fetched %s, want %s", got, second)
			}
			if refs := l.lsRemote(t, rd); refs["refs/heads/main"] != second {
				t.Fatalf("ls-remote %v", refs)
			}
		})

		t.Run(tr+"/branch and tag, stale ref, options, delete", func(t *testing.T) {
			path := e.repo(t, o, tr+"-multi", false)
			w := e.libURL(tr, o, path, "writer")
			a := t.TempDir()
			l.init(t, a)
			base := l.commit(t, a, "f", "1\n")
			if out, err := l.push(t, a, w, false, nil, "refs/heads/main:refs/heads/main", "refs/heads/main:refs/heads/dev"); err != nil {
				t.Fatalf("push: %v\n%s", err, out)
			}
			// Someone else moves dev, so ours is stale.
			b := filepath.Join(t.TempDir(), "other")
			l.clone(t, w, b)
			other := l.commit(t, b, "g", "theirs\n")
			if out, err := l.push(t, b, w, false, nil, "refs/heads/main:refs/heads/dev"); err != nil {
				t.Fatalf("push: %v\n%s", err, out)
			}
			next := l.commit(t, a, "f", "2\n")
			l.tag(t, a, "v1")
			specs := []string{"refs/heads/main:refs/heads/feature", "refs/tags/v1:refs/tags/v1", "refs/heads/main:refs/heads/dev"}
			if l.atomic() {
				if out, err := l.push(t, a, w, true, nil, specs...); err == nil {
					t.Fatalf("atomic push with a stale ref succeeded:\n%s", out)
				}
				if refs := l.lsRemote(t, w); refs["refs/heads/dev"] != other || refs["refs/heads/feature"] != "" {
					t.Fatalf("atomic push changed refs: %v", refs)
				}
			}
			// A stale ref is refused, by the server or by a library that checks first.
			if out, err := l.push(t, a, w, false, nil, "refs/heads/main:refs/heads/dev"); err == nil {
				t.Fatalf("push of a stale ref reported success:\n%s", out)
			}
			if out, err := l.push(t, a, w, false, []string{"ci.skip"}, specs[:2]...); err != nil {
				t.Fatalf("push with an option: %v\n%s", err, out)
			}
			refs := l.lsRemote(t, w)
			if refs["refs/heads/feature"] != next || refs["refs/tags/v1"] != next || refs["refs/heads/dev"] != other {
				t.Fatalf("refs %v (base %s, next %s, other %s)", refs, base, next, other)
			}
			if out, err := l.push(t, a, w, false, nil, ":refs/heads/dev"); err != nil {
				t.Fatalf("delete: %v\n%s", err, out)
			}
			if refs := l.lsRemote(t, w); refs["refs/heads/dev"] != "" {
				t.Fatalf("dev not deleted: %v", refs)
			}
		})
	}
}

// libHome is a HOME for a library: a git config with an identity, and ~/.ssh holding the
// suite's ssh_config and known_hosts.
func libHome(t *testing.T, e *env) string {
	t.Helper()
	home := t.TempDir()
	cfg := "[user]\n\tname = e2e\n\temail = e2e@example.com\n[init]\n\tdefaultBranch = main\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if e.SSH != nil {
		if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, src := range map[string]string{"config": e.SSH.Config, "known_hosts": e.SSH.KnownHosts} {
			if err := os.Symlink(src, filepath.Join(home, ".ssh", name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return home
}

// runLib runs a library's command with a clean environment. It returns stdout, and stderr
// too when the command fails: the JVM notes JAVA_TOOL_OPTIONS on stderr, which mustn't end
// up in a commit id.
func runLib(t *testing.T, dir string, env []string, bin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- test
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

// mustLib(t)(out, err) fails t on err and returns the trimmed output.
func mustLib(t *testing.T) func(string, error) string {
	return func(out string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return strings.TrimSpace(out)
	}
}

func parseLsRemote(out string) map[string]string {
	refs := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 && len(f[0]) == 40 {
			refs[f[1]] = f[0]
		}
	}
	return refs
}

// lg2 is libgit2 through pygit2 (test/e2e/lg2/lg2.py).
type lg2 struct {
	e         *env
	bin, home string
}

func (l *lg2) name() string { return "libgit2" }

// atomic: libgit2 doesn't send the atomic capability.
func (l *lg2) atomic() bool { return false }

func (l *lg2) run(t *testing.T, at *libURL, args ...string) (string, error) {
	t.Helper()
	env := []string{"HOME=" + l.home, "LG2_CA=" + l.e.CA}
	if at != nil {
		env = append(env, "LG2_TOKEN="+at.token, "LG2_KEY="+at.key)
	}
	return runLib(t, "", env, l.bin, args...)
}

func (l *lg2) init(t *testing.T, dir string) { mustLib(t)(l.run(t, nil, "init", dir)) }
func (l *lg2) commit(t *testing.T, dir, file, body string) string {
	return mustLib(t)(l.run(t, nil, "commit", dir, file, body, body))
}
func (l *lg2) tag(t *testing.T, dir, name string) { mustLib(t)(l.run(t, nil, "tag", dir, name)) }
func (l *lg2) push(t *testing.T, dir string, at libURL, atomic bool, opts []string, specs ...string) (string, error) {
	if atomic {
		return "", errors.New("libgit2 has no atomic push")
	}
	args := []string{"push", dir, at.url}
	for _, o := range opts {
		args = append(args, "--push-option="+o)
	}
	return l.run(t, &at, append(args, specs...)...)
}
func (l *lg2) clone(t *testing.T, at libURL, dir string) {
	mustLib(t)(l.run(t, &at, "clone", at.url, dir))
}
func (l *lg2) fetch(t *testing.T, dir string, at libURL) { mustLib(t)(l.run(t, &at, "fetch", dir)) }
func (l *lg2) revParse(t *testing.T, dir, ref string) string {
	return mustLib(t)(l.run(t, nil, "rev-parse", dir, ref))
}
func (l *lg2) lsRemote(t *testing.T, at libURL) map[string]string {
	return parseLsRemote(mustLib(t)(l.run(t, &at, "ls-remote", at.url)))
}

// jgit is JGit's command line (org.eclipse.jgit.pgm), on a JVM that trusts the suite's CA and
// whose user.home is a libHome, so JGit's SSH (Apache MINA) reads the suite's ssh_config.
type jgit struct {
	e         *env
	bin, home string
	javaOpts  string
}

func newJGit(t *testing.T, e *env) *jgit {
	t.Helper()
	home := libHome(t, e)
	store := filepath.Join(home, "trust.p12")
	mustLib(t)(runLib(t, "", nil, getenv("GITDB_E2E_KEYTOOL", "keytool"), "-importcert", "-noprompt", "-alias", "gitdb-ca",
		"-file", e.CA, "-keystore", store, "-storetype", "PKCS12", "-storepass", "changeit"))
	return &jgit{e: e, bin: getenv("GITDB_E2E_JGIT", "jgit"), home: home,
		javaOpts: fmt.Sprintf("-Duser.home=%s -Djavax.net.ssl.trustStore=%s -Djavax.net.ssl.trustStorePassword=changeit", home, store)}
}

func (j *jgit) name() string { return "jgit" }
func (j *jgit) atomic() bool { return true }

func (j *jgit) run(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	return runLib(t, dir, []string{"HOME=" + j.home, "JAVA_TOOL_OPTIONS=" + j.javaOpts}, j.bin, args...)
}

// url puts an HTTPS token in the URL, which JGit uses for basic auth; SSH keys come from the
// ssh_config alias, so an SSH URL is rewritten to the alias.
func (j *jgit) url(at libURL) string {
	if at.token != "" {
		return strings.Replace(at.url, "://", "://git:"+at.token+"@", 1)
	}
	if at.key != "" {
		alias := filepath.Base(at.key)
		_, rest, _ := strings.Cut(strings.TrimPrefix(at.url, "ssh://"), "/")
		return "ssh://" + alias + "/" + rest
	}
	return at.url
}

func (j *jgit) init(t *testing.T, dir string) { mustLib(t)(j.run(t, dir, "init")) }
func (j *jgit) commit(t *testing.T, dir, file, body string) string {
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	mustLib(t)(j.run(t, dir, "add", file))
	mustLib(t)(j.run(t, dir, "commit", "-m", body))
	return j.revParse(t, dir, "HEAD")
}
func (j *jgit) tag(t *testing.T, dir, name string) { mustLib(t)(j.run(t, dir, "tag", name)) }
func (j *jgit) push(t *testing.T, dir string, at libURL, atomic bool, opts []string, specs ...string) (string, error) {
	args := []string{"push"}
	if atomic {
		args = append(args, "--atomic")
	}
	for _, o := range opts {
		args = append(args, "--push-option", o)
	}
	out, err := j.run(t, dir, append(append(args, j.url(at)), specs...)...)
	// JGit's CLI exits 0 when refs are rejected; the status lines say so.
	if err == nil && (strings.Contains(out, "[rejected]") || strings.Contains(out, "[remote rejected]")) {
		err = errors.New("refs rejected")
	}
	return out, err
}
func (j *jgit) clone(t *testing.T, at libURL, dir string) {
	mustLib(t)(j.run(t, "", "clone", j.url(at), dir))
}
func (j *jgit) fetch(t *testing.T, dir string, _ libURL) { mustLib(t)(j.run(t, dir, "fetch")) }
func (j *jgit) revParse(t *testing.T, dir, ref string) string {
	return mustLib(t)(j.run(t, dir, "rev-parse", ref))
}
func (j *jgit) lsRemote(t *testing.T, at libURL) map[string]string {
	return parseLsRemote(mustLib(t)(j.run(t, "", "ls-remote", j.url(at))))
}
