//go:build integration

package testcluster

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/oidctest"
	"github.com/hyperspike/gitdb/internal/store"
)

// M3.O2 and F30: a CI job pushes with only its platform's OIDC token, and a Kubernetes pod
// clones with only its projected service-account token. Trust policies pick the service
// account and its scope; disabling one cuts access; an unreachable IdP stops only new keys.
func TestFederatedJWTs(t *testing.T) {
	idp := oidctest.New(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("service-account", "create", "acme", "ci")
	admin.ok("service-account", "create", "acme", "reader")
	admin.ok("grant", "add", "acme", "--principal", "acme/ci", "--role", "write")
	admin.ok("grant", "add", "acme", "--principal", "acme/reader", "--role", "read")
	var iss struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(admin.ok("issuer", "add", "--oidc", idp.Issuer(), "--audience", "gitdb", "--org", "acme")), &iss); err != nil {
		t.Fatal(err)
	}
	admin.fails("400", "issuer", "add", "--oidc", "ftp://x", "--audience", "gitdb")
	admin.fails("400", "issuer", "add", "--oidc", idp.Issuer()+"/other", "--audience", "gitdb", "--org", "acme", "--login")
	id := jsonID(iss.ID)
	// GitHub Actions: repository and ref claims, pushes to main only.
	admin.ok("trust-policy", "add", "acme", "--issuer", id, "--service-account", "ci",
		"--claim", "repository=acme/api", "--claim", "ref=refs/heads/*", "--ref-pattern", "refs/heads/main")
	// Kubernetes: the projected token's sub names the pod's service account; read only.
	admin.ok("trust-policy", "add", "acme", "--issuer", id, "--service-account", "acme/reader",
		"--claim", "sub=system:serviceaccount:build:*", "--max-role", "read")
	admin.fails("400", "trust-policy", "add", "acme", "--issuer", id, "--service-account", "ci")
	admin.fails("404", "trust-policy", "add", "acme", "--issuer", "999", "--service-account", "ci", "--claim", "a=b")

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	gha := idp.Token(map[string]any{"aud": "gitdb", "repository": "acme/api", "ref": "refs/heads/main", "sub": "repo:acme/api:ref:refs/heads/main"})
	ghaURL := c.RepoURL(0, "acme/api", gha)
	g.run(src, "push", "-q", ghaURL, "main")
	wantIn(t, g.pushFails(src, ghaURL, "main:refs/heads/dev"), "may not push to this ref")
	// The same token as a Bearer header.
	g.run(t.TempDir(), "-c", "http.extraHeader=Authorization: Bearer "+gha, "ls-remote", c.RepoURL(0, "acme/api", ""))

	k8s := idp.Token(map[string]any{"aud": []string{"gitdb"}, "sub": "system:serviceaccount:build:runner"})
	clone := t.TempDir()
	g.run(clone, "clone", "-q", c.RepoURL(0, "acme/api", k8s), "w")
	wantIn(t, g.pushFails(clone+"/w", "origin", "main:refs/heads/k8s"), "403")

	for name, tok := range map[string]string{
		"wrong repo":     idp.Token(map[string]any{"aud": "gitdb", "repository": "acme/other", "ref": "refs/heads/main"}),
		"wrong audience": idp.Token(map[string]any{"aud": "other", "repository": "acme/api", "ref": "refs/heads/main"}),
		"rogue key":      idp.Unpublished(map[string]any{"aud": "gitdb", "repository": "acme/api", "ref": "refs/heads/main"}),
	} {
		if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", tok)); err == nil {
			t.Errorf("%s: accepted\n%s", name, out)
		}
	}

	// F30: with the IdP unreachable, tokens signed by a key already fetched keep working; a
	// rotated key can't be fetched, so its tokens fail as unavailable, not unauthorized.
	idp.SetDown(true)
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", idp.Token(map[string]any{"aud": "gitdb", "sub": "system:serviceaccount:build:x"})))
	idp.Rotate()
	c.Clock().Advance(2 * time.Minute) // past the once-a-minute refetch limit
	out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", idp.Token(map[string]any{"aud": "gitdb", "sub": "system:serviceaccount:build:y"})))
	if err == nil || !strings.Contains(out, "503") {
		t.Fatalf("new key with the IdP down: %v\n%s", err, out)
	}
	idp.SetDown(false)
	c.Clock().Advance(2 * time.Minute)
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", idp.Token(map[string]any{"aud": "gitdb", "sub": "system:serviceaccount:build:z"})))

	// Disabling the policy cuts access through NOTIFY, without waiting for the cache TTL.
	var pols []struct {
		ID             int64  `json:"id"`
		ServiceAccount string `json:"service_account"`
	}
	if err := json.Unmarshal([]byte(admin.ok("trust-policy", "list", "acme")), &pols); err != nil || len(pols) != 2 {
		t.Fatalf("policies: %v %+v", err, pols)
	}
	admin.ok("trust-policy", "disable", "acme", jsonID(pols[1].ID))
	eventually(t, "the disabled policy to cut access", func() bool {
		_, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", k8s))
		return err != nil
	})
	if out := admin.ok("issuer", "list"); !strings.Contains(out, idp.Issuer()) {
		t.Fatalf("issuer list:\n%s", out)
	}
	admin.ok("issuer", "remove", id)
	eventually(t, "the disabled issuer to cut access", func() bool {
		_, err := g.try(t.TempDir(), "ls-remote", ghaURL)
		return err != nil
	})
}
