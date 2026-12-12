//go:build e2e

package e2e

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
)

// TestGoGit drives go-git (the library automation tools embed) through the same basic
// scenarios over HTTPS and SSH: push, clone, fetch, ls-remote, branch+tag (atomic with a stale
// lease, then not), push options, delete; and over HTTPS an anonymous clone of a public repo.
func TestGoGit(t *testing.T) {
	e := setup(t)
	if !e.Clients["go-git"] {
		t.Skip("go-git not in GITDB_E2E_CLIENTS")
	}
	o := e.newOrg(t, "gogit")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sig := &object.Signature{Name: "e2e", Email: "e2e@example.com", When: time.Now()}
	commit := func(t *testing.T, r *git.Repository, dir, file, body string) plumbing.Hash {
		t.Helper()
		wt, err := r.Worktree()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(file); err != nil {
			t.Fatal(err)
		}
		h, err := wt.Commit(body, &git.CommitOptions{Author: sig})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	push := func(r *git.Repository, at endpoint, opts git.PushOptions, specs ...string) error {
		// go-git looks up the named remote even when RemoteURL overrides its address.
		if _, err := r.Remote("origin"); errors.Is(err, git.ErrRemoteNotFound) {
			if _, err := r.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{at.url}}); err != nil {
				return err
			}
		}
		opts.RemoteURL, opts.Auth, opts.CABundle = at.url, at.auth, e.caPEM
		for _, s := range specs {
			opts.RefSpecs = append(opts.RefSpecs, config.RefSpec(s))
		}
		return r.PushContext(ctx, &opts)
	}
	lsRemote := func(t *testing.T, at endpoint) map[string]string {
		t.Helper()
		rem := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{at.url}})
		refs, err := rem.ListContext(ctx, &git.ListOptions{Auth: at.auth, CABundle: e.caPEM})
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, r := range refs {
			m[r.Name().String()] = r.Hash().String()
		}
		return m
	}

	for _, tr := range e.Transports {
		t.Run(tr+"/push clone fetch", func(t *testing.T) {
			path := e.repo(t, o, tr+"-basic", false)
			w, rd := e.goGit(t, tr, o, path, "writer"), e.goGit(t, tr, o, path, "reader")
			dir := t.TempDir()
			r, err := git.PlainInit(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			_ = r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
			first := commit(t, r, dir, "README", "hello\n")
			if err := push(r, w, git.PushOptions{}, "refs/heads/main:refs/heads/main"); err != nil {
				t.Fatal(err)
			}
			cdir := t.TempDir()
			c, err := git.PlainCloneContext(ctx, cdir, false, &git.CloneOptions{URL: rd.url, Auth: rd.auth, CABundle: e.caPEM})
			if err != nil {
				t.Fatal(err)
			}
			if h, _ := c.Head(); h == nil || h.Hash() != first {
				t.Fatalf("clone HEAD %v, want %s", h, first)
			}
			second := commit(t, r, dir, "README", "hello again\n")
			if err := push(r, w, git.PushOptions{}, "refs/heads/main:refs/heads/main"); err != nil {
				t.Fatal(err)
			}
			if err := c.FetchContext(ctx, &git.FetchOptions{Auth: rd.auth, CABundle: e.caPEM}); err != nil {
				t.Fatal(err)
			}
			if ref, err := c.Reference("refs/remotes/origin/main", true); err != nil || ref.Hash() != second {
				t.Fatalf("fetched %v (%v), want %s", ref, err, second)
			}
			if refs := lsRemote(t, rd); refs["refs/heads/main"] != second.String() {
				t.Fatalf("ls-remote %v", refs)
			}
		})

		t.Run(tr+"/atomic stale lease, then non-atomic, options, delete", func(t *testing.T) {
			path := e.repo(t, o, tr+"-multi", false)
			w := e.goGit(t, tr, o, path, "writer")
			dir := t.TempDir()
			r, err := git.PlainInit(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			_ = r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
			base := commit(t, r, dir, "f", "1\n")
			if err := push(r, w, git.PushOptions{}, "refs/heads/main:refs/heads/main", "refs/heads/main:refs/heads/dev"); err != nil {
				t.Fatal(err)
			}
			next := commit(t, r, dir, "f", "2\n")
			if _, err := r.CreateTag("v1", next, &git.CreateTagOptions{Tagger: sig, Message: "v1"}); err != nil {
				t.Fatal(err)
			}
			stale := &git.ForceWithLease{RefName: "refs/heads/dev", Hash: plumbing.NewHash(strings.Repeat("1", 40))}
			err = push(r, w, git.PushOptions{Atomic: true, ForceWithLease: stale},
				"refs/heads/main:refs/heads/feature", "refs/tags/v1:refs/tags/v1", "refs/heads/main:refs/heads/dev")
			if err == nil {
				t.Fatal("atomic push with a stale lease succeeded")
			}
			if refs := lsRemote(t, w); refs["refs/heads/dev"] != base.String() || refs["refs/heads/feature"] != "" {
				t.Fatalf("atomic push changed refs: %v", refs)
			}
			if err := push(r, w, git.PushOptions{Options: map[string]string{"ci.skip": ""}},
				"refs/heads/main:refs/heads/feature", "refs/tags/v1:refs/tags/v1"); err != nil {
				t.Fatal(err)
			}
			if err := push(r, w, git.PushOptions{}, ":refs/heads/dev"); err != nil {
				t.Fatal(err)
			}
			refs := lsRemote(t, w)
			if refs["refs/heads/feature"] != next.String() || refs["refs/tags/v1"] == "" || refs["refs/heads/dev"] != "" {
				t.Fatalf("refs %v", refs)
			}
		})
	}

	t.Run("public_read", func(t *testing.T) {
		path := e.repo(t, o, "public", true)
		w, anon := e.goGit(t, "https", o, path, "writer"), e.goGit(t, "https", o, path, "")
		dir := t.TempDir()
		r, err := git.PlainInit(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
		head := commit(t, r, dir, "f", "public\n")
		if err := push(r, w, git.PushOptions{}, "refs/heads/main:refs/heads/main"); err != nil {
			t.Fatal(err)
		}
		c, err := git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{URL: anon.url, CABundle: e.caPEM})
		if err != nil {
			t.Fatal(err)
		}
		if h, _ := c.Head(); h == nil || h.Hash() != head {
			t.Fatalf("anonymous clone HEAD %v", h)
		}
		commit(t, r, dir, "f", "anon\n")
		err = push(r, anon, git.PushOptions{}, "refs/heads/main:refs/heads/main")
		if !errors.Is(err, transport.ErrAuthenticationRequired) {
			t.Fatalf("anonymous push: %v, want authentication required", err)
		}
	})
}

// endpoint is a URL and how go-git authenticates to it.
type endpoint struct {
	url  string
	auth transport.AuthMethod
}

// goGit is path's endpoint for go-git on transport tr as who. go-git doesn't read ssh_config,
// so an SSH endpoint carries the alias's key and known_hosts itself.
func (e *env) goGit(t *testing.T, tr string, o org, path, who string) endpoint {
	t.Helper()
	if tr != "ssh" {
		var auth transport.AuthMethod
		switch who {
		case "writer":
			auth = &githttp.BasicAuth{Username: "git", Password: o.writer}
		case "reader":
			auth = &githttp.BasicAuth{Username: "git", Password: o.reader}
		}
		return endpoint{url: e.gitURL(path, ""), auth: auth}
	}
	alias := map[string]string{"writer": o.sshWriter, "reader": o.sshReader}[who]
	a := e.SSH.aliases[alias]
	keys, err := gitssh.NewPublicKeysFromFile("git", a.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	if keys.HostKeyCallback, err = gitssh.NewKnownHostsCallback(a.KnownHosts); err != nil {
		t.Fatal(err)
	}
	return endpoint{url: "ssh://git@" + net.JoinHostPort(a.Host, a.Port) + "/" + path + ".git", auth: keys}
}
