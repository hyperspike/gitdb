//go:build integration

package gitdbtest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hyperspike/gitdb/api/client"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/gitdbtest"
)

// The forge's view: its own PostgreSQL container (as Hagane runs one), gitdb started on it,
// history seeded with Push, and the forge reading and writing through the public client,
// creating orgs through the admin API, and acting for a user. Two Starts share the server.
func TestStart(t *testing.T) {
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:17-alpine", postgres.WithDatabase("hagane"),
		postgres.WithUsername("hagane"), postgres.WithPassword("secret"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(2*time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: dsn})
			g.CreateOrg(t, "acme")
			id := g.CreateRepo(t, "acme/api")
			c1 := g.Push(t, "acme/api", "main", map[string]string{"README.md": "hi\n", "src/a.go": "package a\n"})
			c2 := g.Push(t, "acme/api", "main", map[string]string{"src/a.go": "package a // 2\n"})

			forge := g.Client(t, g.ForgeToken)
			byID := &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}}
			b, err := forge.Ref.FindBranch(ctx, &gitv1.FindBranchRequest{Header: byID, Name: "main"})
			if err != nil || b.GetRef().GetTarget() != c2 || c1 == c2 {
				t.Fatalf("FindBranch: %v %v (pushed %s then %s)", b, err, c1, c2)
			}

			// The forge creates an org through the admin API, as a site admin.
			body, _ := json.Marshal(map[string]string{"name": "globex"})
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, g.AdminURL+"/api/v1/orgs", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+g.ForgeToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil || resp.StatusCode != http.StatusCreated {
				t.Fatalf("forge creating an org: %v %v", resp, err)
			}
			_ = resp.Body.Close()

			// Acting for a user: alice may write, bob may only read.
			g.CreateUser(t, "alice", "acme", "write")
			g.CreateUser(t, "bob", "acme", "read")
			write := func(user, ref string) error {
				_, err := forge.Ref.UpdateRefs(client.ActingFor(ctx, user), &gitv1.UpdateRefsRequest{
					Header:  &gitv1.WriteHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}},
					Changes: []*gitv1.RefChange{{Name: ref, NewTarget: c1}}})
				return err
			}
			if err := write("alice", "refs/heads/alice"); err != nil {
				t.Fatalf("acting for alice: %v", err)
			}
			if err := write("bob", "refs/heads/bob"); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("acting for bob: %v, want PermissionDenied", err)
			}
		})
	}
}
