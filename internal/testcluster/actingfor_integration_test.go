//go:build integration && failpoints

package testcluster

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	"github.com/hyperspike/gitdb/api/client"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/store"
)

func actingAs(ctx context.Context, user string) context.Context {
	return client.ActingFor(ctx, user)
}

// M5.A3: a service with act_as calls the public API for a user. It gets the lesser of the
// two roles, and the user is recorded next to the service in ref_log and the event stream.
// Without act_as, for an unknown or disabled user, or anonymously, the header is refused.
func TestActingFor(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("service-account", "create", "acme", "forge")
	admin.ok("grant", "add", "acme", "--principal", "acme/forge", "--role", "write")
	forge, _ := admin.token("--for", "acme/forge")
	alice := c.Token("alice", "acme", "write")
	c.Token("rita", "acme", "read")
	c.Token("nora", "acme", "")
	c.Token("dora", "acme", "write")
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE principals SET disabled_at = now() WHERE name = 'dora'`); err != nil {
		t.Fatal(err)
	}

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")

	conn := c.APIConn(0)
	refs := gitv1.NewRefServiceClient(conn)
	create := func(ctx context.Context, name string) error {
		_, err := refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""),
			Changes: []*gitv1.RefChange{{Name: name, NewTarget: first}}})
		return err
	}
	forgeCtx := bearer(tctx(t), forge)

	code(t, create(actingAs(forgeCtx, "alice"), "refs/heads/a1"), codes.PermissionDenied) // no act_as yet
	admin.fails("no service account", "service-account", "act-as", "acme", "alice", "on")
	admin.ok("service-account", "act-as", "acme", "forge", "on")

	ev := openEvents(bearer(tctx(t), alice), t, gitv1.NewEventServiceClient(conn), &gitv1.StreamRefUpdatesRequest{
		Scope: &gitv1.StreamRefUpdatesRequest_Repository{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/api"}}}, StartAtNow: true})
	if err := create(actingAs(forgeCtx, "alice"), "refs/heads/a1"); err != nil {
		t.Fatal(err)
	}
	var principal, actingFor, aliceID, forgeID int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT principal_id, acting_for_principal_id FROM ref_log ORDER BY seq DESC LIMIT 1`).
		Scan(&principal, &actingFor); err != nil {
		t.Fatal(err)
	}
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT (SELECT id FROM principals WHERE name = 'alice'), (SELECT id FROM principals WHERE name = 'acme/forge')`).
		Scan(&aliceID, &forgeID); err != nil {
		t.Fatal(err)
	}
	if principal != forgeID || actingFor != aliceID {
		t.Fatalf("ref_log principal %d acting for %d, want %d for %d", principal, actingFor, forgeID, aliceID)
	}
	if e := ev.take(1)[0]; e.GetPrincipalId() != forgeID || e.GetActingForPrincipalId() != aliceID {
		t.Fatalf("event = %v", e)
	}

	// The lesser role: rita reads, so the forge acting for her can't write; nora can't see it.
	code(t, create(actingAs(forgeCtx, "rita"), "refs/heads/r1"), codes.PermissionDenied)
	_, err = refs.FindBranch(actingAs(forgeCtx, "rita"), &gitv1.FindBranchRequest{Header: byPath("acme/api", 0), Name: "main"})
	if err != nil {
		t.Fatalf("FindBranch for rita: %v", err)
	}
	_, err = refs.FindBranch(actingAs(forgeCtx, "nora"), &gitv1.FindBranchRequest{Header: byPath("acme/api", 0), Name: "main"})
	code(t, err, codes.NotFound)

	// Refused outright: an unknown or disabled user, two names, and no credentials.
	code(t, create(actingAs(forgeCtx, "nobody"), "refs/heads/n1"), codes.PermissionDenied)
	code(t, create(actingAs(forgeCtx, "dora"), "refs/heads/d1"), codes.PermissionDenied)
	code(t, create(metadata.AppendToOutgoingContext(forgeCtx, client.ActingForHeader, "alice", client.ActingForHeader, "rita"), "refs/heads/x1"), codes.InvalidArgument)
	code(t, create(actingAs(tctx(t), "alice"), "refs/heads/x2"), codes.Unauthenticated)

	// act_as off again: refused.
	admin.ok("service-account", "act-as", "acme", "forge", "off")
	code(t, create(actingAs(forgeCtx, "alice"), "refs/heads/a2"), codes.PermissionDenied)
}
