//go:build integration

package gitdbtest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/hyperspike/gitdb/api/client"
	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	authzv1 "github.com/hyperspike/gitdb/api/gen/gitdb/authz/v1"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/gitdbtest"
	"github.com/hyperspike/gitdb/internal/oidctest"
)

// The forge's view: its own PostgreSQL container (as Hagane runs one), gitdb started on it,
// history seeded with Push, and the forge reading and writing through the public client,
// creating orgs through the admin API, and acting for a user. Two Starts share the server.
func TestStart(t *testing.T) {
	ctx := context.Background()
	dsn := postgresDSN(t)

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
			bobTok := g.CreateUser(t, "bob", "acme", "read")

			// A user sync can recover an id: GET /api/v1/users/{name}, site admins only.
			getUser := func(token, name string) (int, map[string]any) {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, g.AdminURL+"/api/v1/users/"+name, nil)
				req.Header.Set("Authorization", "Bearer "+token)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				var v map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&v)
				return resp.StatusCode, v
			}
			if code, v := getUser(g.ForgeToken, "alice"); code != http.StatusOK || int64(v["id"].(float64)) != g.PrincipalID(t, "alice") || v["name"] != "alice" {
				t.Fatalf("GET alice: %d %v", code, v)
			}
			if code, _ := getUser(g.ForgeToken, "nobody"); code != http.StatusNotFound {
				t.Fatalf("GET nobody: %d", code)
			}
			if code, _ := getUser(g.ForgeToken, "forge"); code != http.StatusNotFound { // an org, not a user
				t.Fatalf("GET an org's name: %d", code)
			}
			if code, _ := getUser(bobTok, "alice"); code != http.StatusForbidden {
				t.Fatalf("GET by a non-admin: %d", code)
			}
			if out := g.Admin(t, "user", "get", "bob"); !strings.Contains(out, `"bob"`) {
				t.Fatalf("gitdb user get: %s", out)
			}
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

// haganeImage is the PostgreSQL Hagane's tests run on by default.
const haganeImage = "postgres:18-alpine"

// postgresDSN runs a PostgreSQL container for the test, as Hagane does, with a superuser
// that isn't "postgres": haganeImage, or GITDB_TEST_PG_IMAGE as gitdb's other tests take it.
func postgresDSN(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	image := haganeImage
	if v := os.Getenv("GITDB_TEST_PG_IMAGE"); v != "" {
		image = v
	}
	ctr, err := postgres.Run(ctx, image, postgres.WithDatabase("hagane"),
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
	return dsn
}

// provider is a forge's AuthzProvider on the generated stubs alone, as Hagane writes one:
// levels holds each principal's highest op, and watches feeds Watch events.
type provider struct {
	authzv1.UnimplementedAuthzProviderServiceServer
	mu      sync.Mutex
	levels  map[int64]authzv1.Op
	watches chan *authzv1.Invalidation
	seen    []*authzv1.CheckRequest
}

// last is the newest request matching ok.
func (p *provider) last(ok func(*authzv1.CheckRequest) bool) *authzv1.CheckRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.seen) - 1; i >= 0; i-- {
		if ok(p.seen[i]) {
			return p.seen[i]
		}
	}
	return nil
}

func (p *provider) Check(_ context.Context, r *authzv1.CheckRequest) (*authzv1.CheckResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, r)
	lvl := p.levels[r.GetPrincipalId()]
	allow := r.GetOp() <= lvl || (lvl >= authzv1.Op_OP_WRITE && r.GetOp() == authzv1.Op_OP_FORCE_PUSH) ||
		(lvl >= authzv1.Op_OP_WRITE && r.GetOp() == authzv1.Op_OP_DELETE_REF)
	if lvl == authzv1.Op_OP_UNSPECIFIED {
		allow = false
	}
	return &authzv1.CheckResponse{Allow: allow, Ttl: durationpb.New(time.Hour), Reason: "forge says"}, nil
}

func (p *provider) Watch(_ *authzv1.WatchRequest, st grpc.ServerStreamingServer[authzv1.WatchResponse]) error {
	for {
		select {
		case <-st.Context().Done():
			return nil
		case inv := <-p.watches:
			if err := st.Send(&authzv1.WatchResponse{Invalidation: inv}); err != nil {
				return err
			}
		}
	}
}

func (p *provider) set(id int64, op authzv1.Op) {
	p.mu.Lock()
	p.levels[id] = op
	p.mu.Unlock()
}

// With Options.AuthzProvider, git transport and the public API are decided by the forge:
// gitdb's grants count for nothing, a Watch invalidation applies at once, and an answer
// cached for its TTL runs out when the clock is advanced.
func TestAuthzProvider(t *testing.T) {
	sock := gitdbtest.SocketPath(t, "authz.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{levels: map[int64]authzv1.Op{}, watches: make(chan *authzv1.Invalidation, 8)}
	srv := grpc.NewServer()
	authzv1.RegisterAuthzProviderServiceServer(srv, p)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: postgresDSN(t), AuthzProvider: "unix://" + sock, AuthzMaxTTL: 10 * time.Minute})
	g.CreateOrg(t, "acme")
	g.CreateRepo(t, "acme/api")
	p.set(g.ForgeID, authzv1.Op_OP_ADMIN) // the forge seeds history, through the provider too
	c1 := g.Push(t, "acme/api", "main", map[string]string{"a": "1\n"})

	// alice holds a gitdb write grant, which counts for nothing; the forge says read.
	alice := g.CreateUser(t, "alice", "acme", "write")
	aliceID := g.PrincipalID(t, "alice")
	p.set(aliceID, authzv1.Op_OP_READ)
	api := g.Client(t, alice)
	byPath := &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/api"}}}
	if _, err := api.Ref.FindBranch(context.Background(), &gitv1.FindBranchRequest{Header: byPath, Name: "main"}); err != nil {
		t.Fatalf("read allowed by the forge: %v", err)
	}
	upd := func() error {
		_, err := api.Ref.UpdateRefs(context.Background(), &gitv1.UpdateRefsRequest{
			Header:  &gitv1.WriteHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/api"}}},
			Changes: []*gitv1.RefChange{{Name: "refs/heads/alice", NewTarget: c1}}})
		return err
	}
	if err := upd(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("write the forge refused: %v", err)
	}
	// The provider sees alice's login with her id.
	if r := p.last(func(r *authzv1.CheckRequest) bool { return r.GetPrincipalId() == aliceID }); r.GetPrincipalName() != "alice" ||
		r.GetAuthMethod() != "token" || r.GetSubject() != "" {
		t.Fatalf("alice's CheckRequest: %v", r)
	}

	// The forge acting for alice: its own login, and hers as the acting-for name.
	if _, err := g.Client(t, g.ForgeToken).Ref.FindBranch(client.ActingFor(context.Background(), "alice"),
		&gitv1.FindBranchRequest{Header: byPath, Name: "main"}); err != nil {
		t.Fatalf("forge acting for alice: %v", err)
	}
	if r := p.last(func(r *authzv1.CheckRequest) bool { return r.GetActingForPrincipalId() == aliceID }); r.GetPrincipalName() != g.Forge ||
		r.GetActingForPrincipalName() != "alice" || r.GetPrincipalId() != g.ForgeID {
		t.Fatalf("acting-for CheckRequest: %v", r)
	}

	// A forge-issued token: the provider gets its subject.
	idp := oidctest.New(t)
	var iss struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(g.Admin(t, "issuer", "add", "--oidc", idp.Issuer(), "--audience", "gitdb", "--user-tokens")), &iss); err != nil {
		t.Fatal(err)
	}
	g.Admin(t, "identity", "link", "alice", "--issuer", strconv.FormatInt(iss.ID, 10), "--subject", "u-1")
	if _, err := g.LsRemote(t, idp.Token(map[string]any{"aud": "gitdb", "sub": "u-1"}), "acme/api"); err != nil {
		t.Fatalf("ls-remote with alice's forge token: %v", err)
	}
	if r := p.last(func(r *authzv1.CheckRequest) bool { return r.GetSubject() == "u-1" }); r.GetPrincipalId() != aliceID ||
		r.GetPrincipalName() != "alice" || r.GetAuthMethod() != "issuer_token" {
		t.Fatalf("issuer-token CheckRequest: %v", r)
	}
	// Over git as alice: reads work, pushes are refused.
	if _, err := g.LsRemote(t, alice, "acme/api"); err != nil {
		t.Fatalf("ls-remote as alice: %v", err)
	}
	if _, err := g.PushAs(t, alice, "acme/api", "x", map[string]string{"b": "2\n"}); err == nil {
		t.Fatal("push as read-only alice went through")
	}

	// A grant needs an invalidation (or the TTL): admission uses the cached answer.
	p.set(aliceID, authzv1.Op_OP_WRITE)
	p.watches <- &authzv1.Invalidation{PrincipalIds: []int64{aliceID}}
	waitFor(t, func() bool { return upd() == nil })
	// A revoked write is refused at once, with no invalidation: the router re-checks writes
	// with the provider, uncached, right before the commit.
	p.set(aliceID, authzv1.Op_OP_READ)
	if _, err := api.Ref.UpdateRefs(context.Background(), &gitv1.UpdateRefsRequest{
		Header:  &gitv1.WriteHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/api"}}},
		Changes: []*gitv1.RefChange{{Name: "refs/heads/alice2", NewTarget: c1}}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("write right after a silent revocation: %v", err)
	}

	// Revoked: reads stay cached for the TTL, until the forge's invalidation drops them.
	p.set(aliceID, authzv1.Op_OP_UNSPECIFIED)
	read := func() error {
		_, err := api.Ref.FindBranch(context.Background(), &gitv1.FindBranchRequest{Header: byPath, Name: "main"})
		return err
	}
	if err := read(); err != nil {
		t.Fatalf("cached read right after the silent revocation: %v", err)
	}
	p.watches <- &authzv1.Invalidation{PrincipalIds: []int64{aliceID}}
	waitFor(t, func() bool { return read() != nil })

	// The deny is cached too; the next invalidation lets the new grant through.
	p.set(aliceID, authzv1.Op_OP_READ)
	p.watches <- &authzv1.Invalidation{PrincipalIds: []int64{aliceID}}
	waitFor(t, func() bool { return read() == nil })

	// TTL: a cached allow runs out once the clock passes it (the 1h TTL capped to AuthzMaxTTL).
	p.set(aliceID, authzv1.Op_OP_UNSPECIFIED)
	if err := read(); err != nil {
		t.Fatalf("cached read: %v", err)
	}
	g.Advance(11 * time.Minute)
	if err := read(); status.Code(err) == codes.OK {
		t.Fatal("read allowed past the capped TTL")
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out")
}

// AdminService over gRPC on the public API listener: orgs, repos and users as the REST admin
// API manages them, with the same permissions and gRPC codes for its errors.
func TestAdminService(t *testing.T) {
	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: postgresDSN(t)})
	ctx := context.Background()
	forge := g.Client(t, g.ForgeToken).Admin
	want := func(err error, c codes.Code, what string) {
		t.Helper()
		if status.Code(err) != c {
			t.Fatalf("%s: %v, want %v", what, err, c)
		}
	}

	// Orgs.
	o, err := forge.CreateOrg(ctx, &adminv1.CreateOrgRequest{Name: "acme"})
	if err != nil || o.GetOrg().GetId() == 0 || o.GetOrg().GetDefaultProtectionLevel() != "standard" {
		t.Fatalf("CreateOrg: %v %v", o, err)
	}
	_, err = forge.CreateOrg(ctx, &adminv1.CreateOrgRequest{Name: "acme"})
	want(err, codes.AlreadyExists, "CreateOrg twice")
	_, err = forge.CreateOrg(ctx, &adminv1.CreateOrgRequest{Name: "Bad Name"})
	want(err, codes.InvalidArgument, "CreateOrg with a bad name")
	_, err = forge.CreateOrg(ctx, &adminv1.CreateOrgRequest{Name: "x", DefaultProtectionLevel: "lax"})
	want(err, codes.InvalidArgument, "CreateOrg with an unknown level")
	if r, err := forge.GetOrg(ctx, &adminv1.GetOrgRequest{Name: "acme"}); err != nil || r.GetOrg().GetId() != o.GetOrg().GetId() {
		t.Fatalf("GetOrg: %v %v", r, err)
	}
	_, err = forge.GetOrg(ctx, &adminv1.GetOrgRequest{Name: "nope"})
	want(err, codes.NotFound, "GetOrg unknown")
	if l, err := forge.ListOrgs(ctx, &adminv1.ListOrgsRequest{}); err != nil || len(l.GetOrgs()) < 2 {
		t.Fatalf("ListOrgs: %v %v", l, err)
	}

	// Users.
	u, err := forge.CreateUser(ctx, &adminv1.CreateUserRequest{Name: "alice"})
	if err != nil || u.GetUser().GetId() == 0 {
		t.Fatalf("CreateUser: %v %v", u, err)
	}
	_, err = forge.CreateUser(ctx, &adminv1.CreateUserRequest{Name: "alice"})
	want(err, codes.AlreadyExists, "CreateUser twice")
	if r, err := forge.GetUser(ctx, &adminv1.GetUserRequest{Name: "alice"}); err != nil || r.GetUser().GetId() != u.GetUser().GetId() {
		t.Fatalf("GetUser: %v %v", r, err)
	}
	_, err = forge.GetUser(ctx, &adminv1.GetUserRequest{Name: "acme"})
	want(err, codes.NotFound, "GetUser of an org's name")

	// Repos. The forge, a site admin, gets an org-admin grant through the REST helper's CLI.
	g.Admin(t, "grant", "add", "acme", "--principal", g.Forge, "--role", "admin")
	r, err := forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "api"})
	if err != nil || r.GetRepo().GetId() == 0 || r.GetRepo().GetPath() != "acme/api" {
		t.Fatalf("CreateRepo: %v %v", r, err)
	}
	id := r.GetRepo().GetId()
	_, err = forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "api"})
	want(err, codes.AlreadyExists, "CreateRepo twice")
	_, err = forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "nope", Name: "api"})
	want(err, codes.NotFound, "CreateRepo in an unknown org")
	byID := &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}
	if got, err := forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: byID}); err != nil || got.GetRepo().GetPath() != "acme/api" {
		t.Fatalf("GetRepo by id: %v %v", got, err)
	}
	g.Push(t, "acme/api", "main", map[string]string{"a": "1\n"}) // a real repo on the node
	ren, err := forge.RenameRepo(ctx, &adminv1.RenameRepoRequest{Repository: byID, Name: "core", Redirect: durationpb.New(time.Hour)})
	if err != nil || ren.GetRepo().GetPath() != "acme/core" || ren.GetRepo().GetId() != id {
		t.Fatalf("RenameRepo: %v %v", ren, err)
	}
	if l, err := forge.ListRepos(ctx, &adminv1.ListReposRequest{Org: "acme"}); err != nil || len(l.GetRepos()) != 1 || l.GetRepos()[0].GetPath() != "acme/core" {
		t.Fatalf("ListRepos: %v %v", l, err)
	}

	// Another user: can't create orgs or users, can't see the repo, and gets NOT_FOUND for it.
	bob := g.Client(t, g.CreateUser(t, "bob", "acme", "")).Admin
	_, err = bob.CreateOrg(ctx, &adminv1.CreateOrgRequest{Name: "bobs"})
	want(err, codes.PermissionDenied, "CreateOrg by a non-admin")
	_, err = bob.GetUser(ctx, &adminv1.GetUserRequest{Name: "alice"})
	want(err, codes.PermissionDenied, "GetUser by a non-admin")
	_, err = bob.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: byID})
	want(err, codes.NotFound, "GetRepo of an unreadable repo")
	_, err = bob.DeleteRepo(ctx, &adminv1.DeleteRepoRequest{Repository: byID})
	want(err, codes.NotFound, "DeleteRepo of an unreadable repo")
	if l, err := bob.ListRepos(ctx, &adminv1.ListReposRequest{Org: "acme"}); err != nil || len(l.GetRepos()) != 0 {
		t.Fatalf("bob's ListRepos: %v %v", l, err)
	}

	// Refused outright: no credentials, and acting for someone.
	_, err = g.Client(t, "").Admin.ListOrgs(ctx, &adminv1.ListOrgsRequest{})
	want(err, codes.Unauthenticated, "anonymous")
	_, err = forge.ListOrgs(client.ActingFor(ctx, "alice"), &adminv1.ListOrgsRequest{})
	want(err, codes.InvalidArgument, "acting for a user")
	_, err = forge.GetRepo(ctx, &adminv1.GetRepoRequest{})
	want(err, codes.InvalidArgument, "GetRepo with no repository")

	// Delete, by path; then it's gone.
	byPath := &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/core"}}
	if _, err := forge.DeleteRepo(ctx, &adminv1.DeleteRepoRequest{Repository: byPath}); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	_, err = forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: byID})
	want(err, codes.NotFound, "GetRepo after delete")

	// Restore within delete_grace (M6.D1): the same id, back at its path, with its history.
	d, err := forge.ListDeletedRepos(ctx, &adminv1.ListDeletedReposRequest{Org: "acme"})
	if err != nil || len(d.GetRepos()) != 1 || d.GetRepos()[0].GetId() != id || d.GetRepos()[0].GetPath() != "acme/core" || !d.GetRepos()[0].GetRestorable() {
		t.Fatalf("ListDeletedRepos: %v %v", d, err)
	}
	_, err = bob.ListDeletedRepos(ctx, &adminv1.ListDeletedReposRequest{Org: "acme"})
	want(err, codes.PermissionDenied, "ListDeletedRepos by a non-admin")
	_, err = bob.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: id})
	want(err, codes.PermissionDenied, "RestoreRepo by a non-admin")
	if _, err := forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "core"}); err != nil {
		t.Fatal(err)
	}
	_, err = forge.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: id})
	want(err, codes.AlreadyExists, "RestoreRepo onto a path in use")
	rr, err := forge.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: id, Name: "core-old"})
	if err != nil || rr.GetRepo().GetId() != id || rr.GetRepo().GetPath() != "acme/core-old" || rr.GetRepo().GetGeneration() == 0 {
		t.Fatalf("RestoreRepo: %v %v", rr, err)
	}
	if out, err := g.LsRemote(t, g.ForgeToken, "acme/core-old"); err != nil || !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("the restored repo's refs: %q %v", out, err)
	}
	_, err = forge.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: id})
	want(err, codes.NotFound, "RestoreRepo of a live repo")

	// Deleted now: no grace, no restore.
	if _, err := forge.DeleteRepo(ctx, &adminv1.DeleteRepoRequest{Repository: byID, Now: true}); err != nil {
		t.Fatalf("DeleteRepo now: %v", err)
	}
	_, err = forge.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: id})
	want(err, codes.FailedPrecondition, "RestoreRepo after a delete with now")
}

// Forks and transfers over AdminService, as the REST admin API runs them (M3.M2, M5.M1): a
// fork shares its source's pool and history, detaches, and a repo moves between orgs after
// two approvals, keeping its id.
func TestAdminServiceForksAndTransfers(t *testing.T) {
	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: postgresDSN(t), Reconciler: true})
	ctx := context.Background()
	forge := g.Client(t, g.ForgeToken).Admin
	want := func(err error, c codes.Code, what string) {
		t.Helper()
		if status.Code(err) != c {
			t.Fatalf("%s: %v, want %v", what, err, c)
		}
	}
	g.CreateOrg(t, "acme")
	g.CreateOrg(t, "beta")
	id := g.CreateRepo(t, "acme/api")
	head := g.Push(t, "acme/api", "main", map[string]string{"a": "1\n"})
	src := &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}

	// Fork into beta under the source's name, then into acme under a new one.
	f, err := forge.ForkRepo(ctx, &adminv1.ForkRepoRequest{Repository: src, Org: "beta"})
	if err != nil || f.GetRepo().GetPath() != "beta/api" || f.GetForkedFrom() != "acme/api" || f.GetPool() == 0 {
		t.Fatalf("ForkRepo: %v %v", f, err)
	}
	if out, err := g.LsRemote(t, g.ForgeToken, "beta/api"); err != nil || !strings.Contains(out, head) {
		t.Fatalf("the fork's refs: %q %v", out, err)
	}
	f2, err := forge.ForkRepo(ctx, &adminv1.ForkRepoRequest{Repository: src, Name: "api-fork"})
	if err != nil || f2.GetRepo().GetPath() != "acme/api-fork" || f2.GetPool() != f.GetPool() {
		t.Fatalf("second ForkRepo: %v %v", f2, err)
	}
	_, err = forge.ForkRepo(ctx, &adminv1.ForkRepoRequest{Repository: src, Org: "beta"})
	want(err, codes.AlreadyExists, "ForkRepo onto an existing name")
	_, err = forge.ForkRepo(ctx, &adminv1.ForkRepoRequest{Repository: src, Org: "nope"})
	want(err, codes.NotFound, "ForkRepo into an unknown org")
	_, err = forge.ForkRepo(ctx, &adminv1.ForkRepoRequest{Repository: src, Name: "Bad Name"})
	want(err, codes.InvalidArgument, "ForkRepo with a bad name")
	bob := g.Client(t, g.CreateUser(t, "bob", "beta", "admin")).Admin
	_, err = bob.ForkRepo(ctx, &adminv1.ForkRepoRequest{Repository: src, Org: "beta", Name: "mine"})
	want(err, codes.NotFound, "ForkRepo of a repo bob can't read")
	if _, err := forge.DetachFork(ctx, &adminv1.DetachForkRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/api-fork"}}}); err != nil {
		t.Fatalf("DetachFork: %v", err)
	}
	if out, err := g.LsRemote(t, g.ForgeToken, "acme/api-fork"); err != nil || !strings.Contains(out, head) {
		t.Fatalf("the detached fork's refs: %q %v", out, err)
	}

	// Offer acme/api to beta, decline it, offer again, accept it.
	_, err = forge.OfferTransfer(ctx, &adminv1.OfferTransferRequest{Repository: src, ToOrg: "beta", Expires: durationpb.New(time.Second)})
	want(err, codes.InvalidArgument, "OfferTransfer expiring within a minute")
	o, err := forge.OfferTransfer(ctx, &adminv1.OfferTransferRequest{Repository: src, ToOrg: "beta", Name: "core"})
	if tr := o.GetTransfer(); err != nil || tr.GetRepoId() != id || tr.GetFromPath() != "acme/api" || tr.GetToPath() != "beta/core" ||
		tr.GetAcceptedAt() != nil || tr.GetExpiresAt().AsTime().Sub(tr.GetOfferedAt().AsTime()) != 7*24*time.Hour {
		t.Fatalf("OfferTransfer: %v %v", o, err)
	}
	_, err = forge.OfferTransfer(ctx, &adminv1.OfferTransferRequest{Repository: src, ToOrg: "beta"})
	want(err, codes.FailedPrecondition, "OfferTransfer of a repo being transferred")
	if l, err := forge.ListTransfers(ctx, &adminv1.ListTransfersRequest{Org: "beta"}); err != nil || len(l.GetTransfers()) != 1 || l.GetTransfers()[0].GetToOrg() != "beta" {
		t.Fatalf("beta's ListTransfers: %v %v", l, err)
	}
	if _, err := g.PushAs(t, g.ForgeToken, "acme/api", "main", map[string]string{"a": "2\n"}); err == nil {
		t.Fatal("a push to a repo being transferred")
	}
	_, err = forge.AcceptTransfer(ctx, &adminv1.AcceptTransferRequest{Org: "beta"})
	want(err, codes.InvalidArgument, "AcceptTransfer with no repo_id")
	if _, err := forge.CancelTransfer(ctx, &adminv1.CancelTransferRequest{Org: "beta", RepoId: id}); err != nil {
		t.Fatalf("CancelTransfer: %v", err)
	}
	if l, err := forge.ListTransfers(ctx, &adminv1.ListTransfersRequest{Org: "acme"}); err != nil || len(l.GetTransfers()) != 0 {
		t.Fatalf("acme's ListTransfers after the decline: %v %v", l, err)
	}
	if _, err := forge.OfferTransfer(ctx, &adminv1.OfferTransferRequest{Repository: src, ToOrg: "beta", Name: "core"}); err != nil {
		t.Fatal(err)
	}
	if _, err := forge.AcceptTransfer(ctx, &adminv1.AcceptTransferRequest{Org: "beta", RepoId: id}); err != nil {
		t.Fatalf("AcceptTransfer: %v", err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) { // the transfer loop runs every 10s
		r, err := forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: src})
		if err == nil && r.GetRepo().GetPath() == "beta/core" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reconciler didn't move the repo: %v %v", r, err)
		}
	}
	if out, err := g.LsRemote(t, g.ForgeToken, "beta/core"); err != nil || !strings.Contains(out, head) {
		t.Fatalf("the moved repo's refs: %q %v", out, err)
	}
	_, err = forge.CancelTransfer(ctx, &adminv1.CancelTransferRequest{Org: "beta", RepoId: id})
	want(err, codes.NotFound, "CancelTransfer after the move")
}

// Identity links over AdminService: a forge links its users to the subjects of the tokens it
// issues (M5.A2), with the issuer named by its URL.
func TestAdminServiceIdentities(t *testing.T) {
	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: postgresDSN(t)})
	ctx := context.Background()
	forge := g.Client(t, g.ForgeToken).Admin
	want := func(err error, c codes.Code, what string) {
		t.Helper()
		if status.Code(err) != c {
			t.Fatalf("%s: %v, want %v", what, err, c)
		}
	}
	idp := oidctest.New(t)
	g.Admin(t, "issuer", "add", "--oidc", idp.Issuer(), "--audience", "gitdb", "--user-tokens")
	g.CreateOrg(t, "acme")
	g.CreateRepo(t, "acme/api")
	for _, u := range []string{"alice", "bob"} {
		if _, err := forge.CreateUser(ctx, &adminv1.CreateUserRequest{Name: u}); err != nil {
			t.Fatal(err)
		}
	}
	g.Admin(t, "grant", "add", "acme", "--principal", "alice", "--role", "read")

	// The forge checks gitdb trusts it.
	iss, err := forge.GetIssuer(ctx, &adminv1.GetIssuerRequest{Issuer: idp.Issuer()})
	if err != nil || !iss.GetIssuer().GetUserTokens() || iss.GetIssuer().GetAudience() != "gitdb" || iss.GetIssuer().GetDisabled() {
		t.Fatalf("GetIssuer: %v %v", iss, err)
	}
	_, err = forge.GetIssuer(ctx, &adminv1.GetIssuerRequest{Issuer: "https://elsewhere.example"})
	want(err, codes.NotFound, "GetIssuer of an unknown issuer")

	tok := idp.Token(map[string]any{"aud": "gitdb", "sub": "u-1"})
	if _, err := g.LsRemote(t, tok, "acme/api"); err == nil {
		t.Fatal("an unlinked subject authenticated")
	}
	link := &adminv1.LinkIdentityRequest{User: "alice", Issuer: idp.Issuer(), Subject: "u-1"}
	l, err := forge.LinkIdentity(ctx, link)
	if err != nil || l.GetIdentity().GetUser() != "alice" {
		t.Fatalf("LinkIdentity: %v %v", l, err)
	}
	if _, err := forge.LinkIdentity(ctx, link); err != nil {
		t.Fatalf("LinkIdentity again, same user: %v", err)
	}
	_, err = forge.LinkIdentity(ctx, &adminv1.LinkIdentityRequest{User: "bob", Issuer: idp.Issuer(), Subject: "u-1"})
	want(err, codes.AlreadyExists, "LinkIdentity of a subject linked to another user")
	_, err = forge.LinkIdentity(ctx, &adminv1.LinkIdentityRequest{User: "carol", Issuer: idp.Issuer(), Subject: "u-3"})
	want(err, codes.NotFound, "LinkIdentity to an unknown user")
	_, err = forge.LinkIdentity(ctx, &adminv1.LinkIdentityRequest{User: "alice", Issuer: "https://elsewhere.example", Subject: "u-1"})
	want(err, codes.NotFound, "LinkIdentity with an unknown issuer")
	if _, err := g.LsRemote(t, tok, "acme/api"); err != nil {
		t.Fatalf("ls-remote with alice's linked token: %v", err)
	}

	// A non-admin sees the issuer (as gitdb issuer list shows it) but can't link or unlink.
	bob := g.Client(t, g.CreateUser(t, "bobby", "acme", "")).Admin
	if _, err := bob.GetIssuer(ctx, &adminv1.GetIssuerRequest{Issuer: idp.Issuer()}); err != nil {
		t.Fatalf("GetIssuer by a non-admin: %v", err)
	}
	_, err = bob.LinkIdentity(ctx, &adminv1.LinkIdentityRequest{User: "bobby", Issuer: idp.Issuer(), Subject: "u-9"})
	want(err, codes.PermissionDenied, "LinkIdentity by a non-admin")
	_, err = bob.UnlinkIdentity(ctx, &adminv1.UnlinkIdentityRequest{Issuer: idp.Issuer(), Subject: "u-1"})
	want(err, codes.PermissionDenied, "UnlinkIdentity by a non-admin")

	// Unlinked: the token stops authenticating at once.
	if _, err := forge.UnlinkIdentity(ctx, &adminv1.UnlinkIdentityRequest{Issuer: idp.Issuer(), Subject: "u-1"}); err != nil {
		t.Fatalf("UnlinkIdentity: %v", err)
	}
	if _, err := g.LsRemote(t, tok, "acme/api"); err == nil {
		t.Fatal("an unlinked token still authenticated")
	}
	_, err = forge.UnlinkIdentity(ctx, &adminv1.UnlinkIdentityRequest{Issuer: idp.Issuer(), Subject: "u-1"})
	want(err, codes.NotFound, "UnlinkIdentity twice")
	// Now free to move to bob.
	if _, err := forge.LinkIdentity(ctx, &adminv1.LinkIdentityRequest{User: "bob", Issuer: idp.Issuer(), Subject: "u-1"}); err != nil {
		t.Fatalf("LinkIdentity to bob after the unlink: %v", err)
	}
}

// EraseUser and EraseOrg (0041): the forge erases what its own retention has expired.
func TestAdminServiceErasure(t *testing.T) {
	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: postgresDSN(t)})
	ctx := context.Background()
	forge := g.Client(t, g.ForgeToken).Admin
	want := func(err error, c codes.Code, what string) {
		t.Helper()
		if status.Code(err) != c {
			t.Fatalf("%s: %v, want %v", what, err, c)
		}
	}
	g.CreateOrg(t, "acme")
	g.CreateRepo(t, "acme/api")
	u, err := forge.CreateUser(ctx, &adminv1.CreateUserRequest{Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	alice := u.GetUser().GetId()

	bob := g.Client(t, g.CreateUser(t, "bob", "acme", "")).Admin
	_, err = bob.EraseUser(ctx, &adminv1.EraseUserRequest{Id: alice})
	want(err, codes.PermissionDenied, "EraseUser by a non-admin")
	_, err = bob.EraseOrg(ctx, &adminv1.EraseOrgRequest{Org: "acme"})
	want(err, codes.PermissionDenied, "EraseOrg by a non-admin")

	if _, err := forge.EraseUser(ctx, &adminv1.EraseUserRequest{Id: alice}); err != nil {
		t.Fatalf("EraseUser: %v", err)
	}
	_, err = forge.GetUser(ctx, &adminv1.GetUserRequest{Name: "alice"})
	want(err, codes.NotFound, "GetUser of an erased user")
	_, err = forge.EraseUser(ctx, &adminv1.EraseUserRequest{Id: alice})
	want(err, codes.NotFound, "EraseUser twice")
	// The name is free again, for someone else.
	if _, err := forge.CreateUser(ctx, &adminv1.CreateUserRequest{Name: "alice"}); err != nil {
		t.Fatalf("CreateUser with an erased user's name: %v", err)
	}

	e, err := forge.EraseOrg(ctx, &adminv1.EraseOrgRequest{Org: "acme"})
	if err != nil || e.GetOrgId() == 0 {
		t.Fatalf("EraseOrg: %v %v", e, err)
	}
	if _, err := g.LsRemote(t, g.ForgeToken, "acme/api"); err == nil {
		t.Fatal("an erased org's repo still answers")
	}
	_, err = forge.GetOrg(ctx, &adminv1.GetOrgRequest{Name: "acme"})
	want(err, codes.NotFound, "GetOrg of an erased org")
	_, err = forge.EraseOrg(ctx, &adminv1.EraseOrgRequest{Org: "acme"})
	want(err, codes.NotFound, "EraseOrg twice")
}

// M6.A1 wikis: CreateRepo's with_wiki makes "<name>.wiki", which has its repo's access and
// moves with it through rename, delete and restore, and transfer.
func TestWikis(t *testing.T) {
	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: postgresDSN(t), Reconciler: true})
	ctx := context.Background()
	forge := g.Client(t, g.ForgeToken).Admin
	want := func(err error, c codes.Code, what string) {
		t.Helper()
		if status.Code(err) != c {
			t.Fatalf("%s: %v, want %v", what, err, c)
		}
	}
	g.CreateOrg(t, "acme")
	g.CreateOrg(t, "beta")
	cr, err := forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "docs", WithWiki: true})
	if err != nil || cr.GetRepo().GetWiki() != "acme/docs.wiki" {
		t.Fatalf("CreateRepo with_wiki: %v %v", cr, err)
	}
	id := cr.GetRepo().GetId()
	repo := &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}
	// A sibling made directly (M5.M1) is an ordinary repo, which keeps its namesake from
	// taking a wiki; the namesake isn't left half-made.
	if _, err := forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "notes.wiki"}); err != nil {
		t.Fatal(err)
	}
	_, err = forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "notes", WithWiki: true})
	want(err, codes.AlreadyExists, "a wiki whose name is taken")
	_, err = forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/notes"}}})
	want(err, codes.NotFound, "the repo of a refused wiki")
	w, err := forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/docs.wiki"}}})
	if err != nil || w.GetRepo().GetWikiOf() != id {
		t.Fatalf("GetRepo of the wiki: %v %v", w, err)
	}
	wid := w.GetRepo().GetId()
	wiki := &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: wid}}

	// Access is the repo's: a grant on docs alone lets carl write its wiki; dave sees nothing.
	carl, dave := g.CreateUser(t, "carl", "", ""), g.CreateUser(t, "dave", "", "")
	g.Admin(t, "grant", "add", "acme", "--principal", "carl", "--role", "write", "--repo", "docs")
	page, err := g.PushAs(t, carl, "acme/docs.wiki", "main", map[string]string{"Home.md": "# Home\n"})
	if err != nil {
		t.Fatalf("carl's push to the wiki: %v", err)
	}
	if _, err := g.LsRemote(t, dave, "acme/docs.wiki"); err == nil {
		t.Fatal("dave reads the wiki")
	}

	// A wiki doesn't move alone; its repo takes it along.
	_, err = forge.RenameRepo(ctx, &adminv1.RenameRepoRequest{Repository: wiki, Name: "other.wiki"})
	want(err, codes.InvalidArgument, "renaming a wiki alone")
	_, err = forge.OfferTransfer(ctx, &adminv1.OfferTransferRequest{Repository: wiki, ToOrg: "beta"})
	want(err, codes.InvalidArgument, "transferring a wiki alone")
	if _, err := forge.RenameRepo(ctx, &adminv1.RenameRepoRequest{Repository: repo, Name: "handbook"}); err != nil {
		t.Fatal(err)
	}
	if out, err := g.LsRemote(t, carl, "acme/handbook.wiki"); err != nil || !strings.Contains(out, page) {
		t.Fatalf("the renamed wiki: %q %v", out, err)
	}

	// Delete and restore: together; the wiki alone turns it off and back on.
	if _, err := forge.DeleteRepo(ctx, &adminv1.DeleteRepoRequest{Repository: repo}); err != nil {
		t.Fatal(err)
	}
	_, err = forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: wiki})
	want(err, codes.NotFound, "the wiki of a deleted repo")
	_, err = forge.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: wid})
	want(err, codes.FailedPrecondition, "restoring the wiki before its repo")
	if r, err := forge.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: id}); err != nil || r.GetRepo().GetWiki() != "acme/handbook.wiki" {
		t.Fatalf("RestoreRepo: %v %v", r, err)
	}
	if _, err := forge.DeleteRepo(ctx, &adminv1.DeleteRepoRequest{Repository: wiki}); err != nil {
		t.Fatal(err)
	}
	if r, err := forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: repo}); err != nil || r.GetRepo().GetWiki() != "" {
		t.Fatalf("the repo with its wiki off: %v %v", r, err)
	}
	if _, err := forge.RestoreRepo(ctx, &adminv1.RestoreRepoRequest{Org: "acme", RepoId: wid}); err != nil {
		t.Fatal(err)
	}
	if out, err := g.LsRemote(t, carl, "acme/handbook.wiki"); err != nil || !strings.Contains(out, page) {
		t.Fatalf("the restored wiki: %q %v", out, err)
	}

	// Transfer: offered, accepted and moved together.
	if _, err := forge.OfferTransfer(ctx, &adminv1.OfferTransferRequest{Repository: repo, ToOrg: "beta"}); err != nil {
		t.Fatal(err)
	}
	if l, err := forge.ListTransfers(ctx, &adminv1.ListTransfersRequest{Org: "beta"}); err != nil || len(l.GetTransfers()) != 2 {
		t.Fatalf("beta's transfers: %v %v", l, err)
	}
	if _, err := forge.AcceptTransfer(ctx, &adminv1.AcceptTransferRequest{Org: "beta", RepoId: id}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		r, err1 := forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: repo})
		w, err2 := forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: wiki})
		if err1 == nil && err2 == nil && r.GetRepo().GetPath() == "beta/handbook" && w.GetRepo().GetPath() == "beta/handbook.wiki" &&
			r.GetRepo().GetWiki() == "beta/handbook.wiki" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reconciler didn't move both: %v %v / %v %v", r, err1, w, err2)
		}
	}
}

// AdminService.SetReadOnly and GetVersion (0046): the forge turns gitdb read-only, which
// refuses admin writes and pushes with the reason and keeps reads; another source can't clear
// it; GetVersion says the build and both schema versions.
func TestAdminServiceReadOnly(t *testing.T) {
	g := gitdbtest.Start(t, gitdbtest.Options{PostgresDSN: postgresDSN(t)})
	ctx := context.Background()
	forge := g.Client(t, g.ForgeToken).Admin
	g.CreateOrg(t, "acme")
	id := g.CreateRepo(t, "acme/api")
	g.Push(t, "acme/api", "main", map[string]string{"a": "1\n"})

	v, err := forge.GetVersion(ctx, &adminv1.GetVersionRequest{})
	if err != nil || v.GetVersion() == "" || v.GetBinarySchemaVersion() == 0 || v.GetSchemaVersion() != v.GetBinarySchemaVersion() ||
		v.GetMinBinary() == 0 || v.GetMode().GetReadOnly() {
		t.Fatalf("GetVersion: %v %v", v, err)
	}
	if _, err := forge.SetReadOnly(ctx, &adminv1.SetReadOnlyRequest{ReadOnly: true, Source: "hagane"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no reason: %v", err)
	}
	on, err := forge.SetReadOnly(ctx, &adminv1.SetReadOnlyRequest{ReadOnly: true, Reason: "upgrade to 0.43", Source: "hagane"})
	if err != nil || !on.GetMode().GetReadOnly() || on.GetMode().GetSource() != "hagane" || on.GetMode().GetSince() == nil {
		t.Fatalf("SetReadOnly: %v %v", on, err)
	}
	time.Sleep(2500 * time.Millisecond) // the router's cache
	if _, err := forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "other"}); status.Code(err) != codes.Unavailable ||
		!strings.Contains(err.Error(), "upgrade to 0.43") {
		t.Fatalf("CreateRepo while read-only: %v", err)
	}
	if _, err := forge.GetRepo(ctx, &adminv1.GetRepoRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}}); err != nil {
		t.Fatalf("GetRepo while read-only: %v", err)
	}
	if v, err := forge.GetVersion(ctx, &adminv1.GetVersionRequest{}); err != nil || !v.GetMode().GetReadOnly() || v.GetMode().GetReason() != "upgrade to 0.43" {
		t.Fatalf("GetVersion while read-only: %v %v", v, err)
	}
	if off, err := forge.SetReadOnly(ctx, &adminv1.SetReadOnlyRequest{Source: "gitdb-admin"}); err != nil || !off.GetMode().GetReadOnly() {
		t.Fatalf("off from another source: %v %v", off, err)
	}
	if off, err := forge.SetReadOnly(ctx, &adminv1.SetReadOnlyRequest{Source: "hagane"}); err != nil || off.GetMode().GetReadOnly() {
		t.Fatalf("off: %v %v", off, err)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := forge.CreateRepo(ctx, &adminv1.CreateRepoRequest{Org: "acme", Name: "other"}); err != nil {
		t.Fatalf("CreateRepo after: %v", err)
	}
}
