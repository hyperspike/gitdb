//go:build e2e

package e2e

import (
	"context"
	"errors"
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
	"github.com/go-git/go-git/v5/storage/memory"
)

// TestGoGit drives go-git (the library automation tools embed) through the same basic
// scenarios: push, clone, fetch, ls-remote, branch+tag (atomic with a stale lease, then not),
// push options, delete, and an anonymous clone of a public repo.
func TestGoGit(t *testing.T) {
	e := setup(t)
	if !e.Clients["go-git"] {
		t.Skip("go-git not in GITDB_E2E_CLIENTS")
	}
	o := e.newOrg(t, "gogit")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	auth := func(tok string) transport.AuthMethod {
		if tok == "" {
			return nil
		}
		return &githttp.BasicAuth{Username: "git", Password: tok}
	}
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
	push := func(r *git.Repository, url, tok string, opts git.PushOptions, specs ...string) error {
		// go-git looks up the named remote even when RemoteURL overrides its address.
		if _, err := r.Remote("origin"); errors.Is(err, git.ErrRemoteNotFound) {
			if _, err := r.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{url}}); err != nil {
				return err
			}
		}
		opts.RemoteURL, opts.Auth, opts.CABundle = url, auth(tok), e.caPEM
		for _, s := range specs {
			opts.RefSpecs = append(opts.RefSpecs, config.RefSpec(s))
		}
		return r.PushContext(ctx, &opts)
	}
	lsRemote := func(t *testing.T, url, tok string) map[string]string {
		t.Helper()
		rem := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{url}})
		refs, err := rem.ListContext(ctx, &git.ListOptions{Auth: auth(tok), CABundle: e.caPEM})
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, r := range refs {
			m[r.Name().String()] = r.Hash().String()
		}
		return m
	}

	t.Run("push clone fetch", func(t *testing.T) {
		path := e.repo(t, o, "basic", false)
		w, rd := e.gitURL(path, ""), e.gitURL(path, "")
		dir := t.TempDir()
		r, err := git.PlainInit(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
		first := commit(t, r, dir, "README", "hello\n")
		if err := push(r, w, o.writer, git.PushOptions{}, "refs/heads/main:refs/heads/main"); err != nil {
			t.Fatal(err)
		}
		cdir := t.TempDir()
		c, err := git.PlainCloneContext(ctx, cdir, false, &git.CloneOptions{URL: rd, Auth: auth(o.reader), CABundle: e.caPEM})
		if err != nil {
			t.Fatal(err)
		}
		if h, _ := c.Head(); h == nil || h.Hash() != first {
			t.Fatalf("clone HEAD %v, want %s", h, first)
		}
		second := commit(t, r, dir, "README", "hello again\n")
		if err := push(r, w, o.writer, git.PushOptions{}, "refs/heads/main:refs/heads/main"); err != nil {
			t.Fatal(err)
		}
		if err := c.FetchContext(ctx, &git.FetchOptions{Auth: auth(o.reader), CABundle: e.caPEM}); err != nil {
			t.Fatal(err)
		}
		if ref, err := c.Reference("refs/remotes/origin/main", true); err != nil || ref.Hash() != second {
			t.Fatalf("fetched %v (%v), want %s", ref, err, second)
		}
		if refs := lsRemote(t, rd, o.reader); refs["refs/heads/main"] != second.String() {
			t.Fatalf("ls-remote %v", refs)
		}
	})

	t.Run("atomic stale lease, then non-atomic, options, delete", func(t *testing.T) {
		path := e.repo(t, o, "multi", false)
		w := e.gitURL(path, "")
		dir := t.TempDir()
		r, err := git.PlainInit(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
		base := commit(t, r, dir, "f", "1\n")
		if err := push(r, w, o.writer, git.PushOptions{}, "refs/heads/main:refs/heads/main", "refs/heads/main:refs/heads/dev"); err != nil {
			t.Fatal(err)
		}
		next := commit(t, r, dir, "f", "2\n")
		if _, err := r.CreateTag("v1", next, &git.CreateTagOptions{Tagger: sig, Message: "v1"}); err != nil {
			t.Fatal(err)
		}
		stale := &git.ForceWithLease{RefName: "refs/heads/dev", Hash: plumbing.NewHash(strings.Repeat("1", 40))}
		err = push(r, w, o.writer, git.PushOptions{Atomic: true, ForceWithLease: stale},
			"refs/heads/main:refs/heads/feature", "refs/tags/v1:refs/tags/v1", "refs/heads/main:refs/heads/dev")
		if err == nil {
			t.Fatal("atomic push with a stale lease succeeded")
		}
		if refs := lsRemote(t, w, o.writer); refs["refs/heads/dev"] != base.String() || refs["refs/heads/feature"] != "" {
			t.Fatalf("atomic push changed refs: %v", refs)
		}
		if err := push(r, w, o.writer, git.PushOptions{Options: map[string]string{"ci.skip": ""}},
			"refs/heads/main:refs/heads/feature", "refs/tags/v1:refs/tags/v1"); err != nil {
			t.Fatal(err)
		}
		if err := push(r, w, o.writer, git.PushOptions{}, ":refs/heads/dev"); err != nil {
			t.Fatal(err)
		}
		refs := lsRemote(t, w, o.writer)
		if refs["refs/heads/feature"] != next.String() || refs["refs/tags/v1"] == "" || refs["refs/heads/dev"] != "" {
			t.Fatalf("refs %v", refs)
		}
	})

	t.Run("public_read", func(t *testing.T) {
		path := e.repo(t, o, "public", true)
		url := e.gitURL(path, "")
		dir := t.TempDir()
		r, err := git.PlainInit(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
		head := commit(t, r, dir, "f", "public\n")
		if err := push(r, url, o.writer, git.PushOptions{}, "refs/heads/main:refs/heads/main"); err != nil {
			t.Fatal(err)
		}
		c, err := git.CloneContext(ctx, memory.NewStorage(), nil, &git.CloneOptions{URL: url, CABundle: e.caPEM})
		if err != nil {
			t.Fatal(err)
		}
		if h, _ := c.Head(); h == nil || h.Hash() != head {
			t.Fatalf("anonymous clone HEAD %v", h)
		}
		commit(t, r, dir, "f", "anon\n")
		err = push(r, url, "", git.PushOptions{}, "refs/heads/main:refs/heads/main")
		if !errors.Is(err, transport.ErrAuthenticationRequired) {
			t.Fatalf("anonymous push: %v, want authentication required", err)
		}
	})
}
