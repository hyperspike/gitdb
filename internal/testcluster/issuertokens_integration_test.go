//go:build integration

package testcluster

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/hyperspike/gitdb/api/client"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/oidctest"
	"github.com/hyperspike/gitdb/internal/store"
)

// M5.A2: the forge is a trusted issuer of user tokens. A JWT it signs for gitdb's audience
// authenticates the user its subject is linked to, over git and the public API, narrowed by
// its gitdb_scope claim; ref_log records it as issuer_token. Auto-provisioning creates an
// unlinked subject's user. The forge's own service identity is a JWT-SVID that a trust policy
// maps to a service account, which acts for users through the public client. Unlinking an
// identity cuts its tokens off through NOTIFY.
func TestIssuerTokens(t *testing.T) {
	forge := oidctest.New(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	forge.Now = c.Clock().Now
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("repo", "create", "acme/web")
	admin.ok("service-account", "create", "acme", "forge")
	admin.ok("grant", "add", "acme", "--principal", "acme/forge", "--role", "write")
	admin.ok("service-account", "act-as", "acme", "forge", "on")
	c.Token("alice", "acme", "write")

	admin.fails("400", "issuer", "add", "--oidc", forge.Issuer(), "--audience", "gitdb", "--org", "acme", "--user-tokens")
	var iss struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(admin.ok("issuer", "add", "--oidc", forge.Issuer(), "--audience", "gitdb",
		"--user-tokens", "--auto-provision")), &iss); err != nil {
		t.Fatal(err)
	}
	id := jsonID(iss.ID)
	if out := admin.ok("issuer", "list"); !strings.Contains(out, `"user_tokens": true`) && !strings.Contains(out, `"user_tokens":true`) {
		t.Fatalf("issuer list:\n%s", out)
	}
	admin.ok("identity", "link", "alice", "--issuer", id, "--subject", "u-1")
	// The forge's service identity: a SPIFFE JWT-SVID, mapped by a trust policy.
	admin.ok("trust-policy", "add", "acme", "--issuer", id, "--service-account", "forge",
		"--claim", "sub=spiffe://hagane.example/forge")

	tok := func(claims map[string]any) string {
		claims["aud"] = "gitdb"
		return forge.Token(claims)
	}
	alice := tok(map[string]any{"sub": "u-1", "preferred_username": "alice"})

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	first := g.commit(src, "a", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")
	var method string
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT l.auth_method FROM ref_log l JOIN principals p ON p.id = l.principal_id
		WHERE p.name = 'alice' ORDER BY l.seq DESC LIMIT 1`).Scan(&method); err != nil || method != "issuer_token" {
		t.Fatalf("ref_log auth_method %q, %v", method, err)
	}

	// Scope: read-only, and to acme/api only.
	var apiID int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM repos WHERE path = 'acme/api'`).Scan(&apiID); err != nil {
		t.Fatal(err)
	}
	ro := tok(map[string]any{"sub": "u-1", "gitdb_scope": map[string]any{"repos": []int64{apiID}, "max_role": "read"}})
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", ro))
	wantIn(t, g.pushFails(src, c.RepoURL(0, "acme/api", ro), "main:refs/heads/ro"), "403")
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/web", ro)); err == nil {
		t.Fatalf("a token scoped to acme/api read acme/web\n%s", out)
	}
	for name, bad := range map[string]string{
		"unlinked, bad username": tok(map[string]any{"sub": "u-2", "preferred_username": "Not A Login"}),
		"taken username":         tok(map[string]any{"sub": "u-3", "preferred_username": "alice"}),
		"bad scope":              tok(map[string]any{"sub": "u-1", "gitdb_scope": map[string]any{"max_role": "owner"}}),
		"wrong audience":         forge.Token(map[string]any{"aud": "other", "sub": "u-1"}),
	} {
		if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", bad)); err == nil {
			t.Errorf("%s: accepted\n%s", name, out)
		}
	}

	// Auto-provisioning: the first token for an unlinked subject creates its user, with no
	// access until it is granted some.
	bob := tok(map[string]any{"sub": "u-4", "preferred_username": "bob"})
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", bob)); err == nil {
		t.Fatalf("bob read before any grant\n%s", out)
	}
	admin.ok("grant", "add", "acme", "--principal", "bob", "--role", "read")
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", bob))

	// The public API through the importable client: alice's token reads, and the forge's
	// service token acts for alice.
	ac, err := client.New(c.APIAddr(0), client.WithInsecure(), client.WithToken(alice))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ac.Close() }()
	if _, err := ac.Ref.ListRefs(tctx(t), &gitv1.ListRefsRequest{Header: byPath("acme/api", 0)}); err != nil {
		t.Fatalf("alice's token on the API: %v", err)
	}
	fc, err := client.New(c.APIAddr(0), client.WithInsecure(), client.WithTokenSource(func(context.Context) (string, error) {
		return tok(map[string]any{"sub": "spiffe://hagane.example/forge"}), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fc.Close() }()
	if _, err := fc.Ref.UpdateRefs(client.ActingFor(tctx(t), "alice"), &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
		Changes: []*gitv1.RefChange{{Name: "refs/heads/forge", NewTarget: first}}}); err != nil {
		t.Fatalf("the forge acting for alice: %v", err)
	}
	var svc, actingFor string
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT p.name, a.name, l.auth_method FROM ref_log l
		JOIN principals p ON p.id = l.principal_id JOIN principals a ON a.id = l.acting_for_principal_id
		ORDER BY l.seq DESC LIMIT 1`).Scan(&svc, &actingFor, &method); err != nil ||
		svc != "acme/forge" || actingFor != "alice" || method != "federated" {
		t.Fatalf("ref_log: %s acting for %s by %s, %v", svc, actingFor, method, err)
	}
	_, err = fc.Ref.UpdateRefs(client.ActingFor(tctx(t), "bob"), &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
		Changes: []*gitv1.RefChange{{Name: "refs/heads/bob", NewTarget: first}}})
	code(t, err, codes.PermissionDenied) // bob only reads

	// Unlinking alice's identity cuts her forge tokens off without waiting for the cache TTL.
	admin.ok("identity", "unlink", "--issuer", id, "--subject", "u-1")
	eventually(t, "the unlinked identity to cut access", func() bool {
		_, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", alice))
		return err != nil
	})
}
