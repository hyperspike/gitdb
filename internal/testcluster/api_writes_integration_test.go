//go:build integration

package testcluster

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/policyhook"
)

func wh(path, key string) *gitv1.WriteHeader {
	return &gitv1.WriteHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: path}}, IdempotencyKey: key}
}

var bot = &gitv1.Signature{Name: []byte("Forge Bot"), Email: []byte("bot@forge.test")}

// commitFiles runs CommitFiles with one content per content-taking action.
func commitFiles(ctx context.Context, conn grpc.ClientConnInterface, h *gitv1.CommitFilesHeader, contents ...string) (*gitv1.CommitFilesResponse, error) {
	st, err := gitv1.NewOperationServiceClient(conn).CommitFiles(ctx)
	if err != nil {
		return nil, err
	}
	if err := st.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Header{Header: h}}); err != nil {
		return nil, err
	}
	for _, c := range contents {
		if err := st.Send(&gitv1.CommitFilesRequest{Msg: &gitv1.CommitFilesRequest_Content{Content: &gitv1.FileContent{Data: []byte(c), Last: true}}}); err != nil {
			return nil, err
		}
	}
	return st.CloseAndRecv()
}

// M5.W1–W4 end to end: API writes go through the push path (quorum, ref rules, PolicyHook,
// the CAS), are visible to git and to reads at their generation, retry idempotently, lose
// cleanly to a concurrent push, and SetHead moves the default branch on the replicas.
func TestPublicAPIWrites(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "hook.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan policyhook.Push, 64)
	srv := grpc.NewServer()
	policyhook.Register(srv, policyhook.HandlerFunc(func(_ context.Context, req *policyhook.Request) ([]policyhook.Rejection, error) {
		seen <- req.Push
		var rej []policyhook.Rejection
		for _, u := range req.Updates {
			if u.Ref == "refs/heads/frozen" {
				rej = append(rej, policyhook.Rejection{Ref: u.Ref, Message: "frozen by the forge"})
			}
		}
		return rej, nil
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_POLICY_HOOK_ADDR=unix://" + sock}})
	repo := c.Seed("acme/api", false)
	alice := c.Token("alice", "acme", "write")
	adam := c.Token("adam", "acme", "admin")
	rita := c.Token("rita", "acme", "read")
	g := newGitClient(t)
	url := c.RepoURL(0, "acme/api", alice)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "README.md"), "hello\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	g.run(src, "checkout", "-q", "-b", "feature")
	writeFile(t, filepath.Join(src, "feature.txt"), "feature\n")
	g.run(src, "add", "-A")
	feature := g.commit(src, "feature", "2")
	g.run(src, "checkout", "-q", "main")
	g.run(src, "push", "-q", url, "main", "feature")
	for len(seen) > 0 {
		<-seen
	}

	conn := c.APIConn(0)
	ctx := bearer(tctx(t), alice)
	refs := gitv1.NewRefServiceClient(conn)
	ops := gitv1.NewOperationServiceClient(conn)

	// CommitFiles: a commit built on a replica, replicated by the push path.
	h := &gitv1.CommitFilesHeader{Header: wh("acme/api", "edit-1"), Branch: "main", ExpectedTarget: first, Author: bot, Committer: bot,
		Message: []byte("web edit"), Actions: []*gitv1.FileAction{
			{Kind: gitv1.FileAction_KIND_UPDATE, Path: []byte("README.md")},
			{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("docs/guide.md")},
		}}
	cf, err := commitFiles(ctx, conn, h, "hello, web\n", "# Guide\n")
	if err != nil {
		t.Fatal(err)
	}
	edit, gen := cf.GetCommitId(), cf.GetHeader().GetGeneration()
	if gen < 2 || cf.GetHeader().GetAlreadyApplied() || cf.GetHeader().GetIdempotencyKey() != "edit-1" {
		t.Fatalf("CommitFiles = %v", cf)
	}
	p := <-seen
	if p.Via != "api" || p.AuthMethod != "token" || len(p.Updates) != 1 || p.Updates[0].Ref != "refs/heads/main" || p.Updates[0].Old != first {
		t.Fatalf("PolicyHook saw %+v", p)
	}
	// Every replica has it: reads pinned at gen from each, and git.
	for range 6 {
		gb, err := gitv1.NewTreeServiceClient(conn).GetPathInfo(bearer(tctx(t), rita), &gitv1.GetPathInfoRequest{
			Header: byPath("acme/api", gen), Revision: "main", Path: []byte("docs/guide.md")})
		if err != nil || gb.GetHeader().GetGeneration() < gen {
			t.Fatalf("GetPathInfo at %d = %v, %v", gen, gb, err)
		}
	}
	g.run(src, "pull", "-q", "--ff-only", url, "main")
	if got := g.run(src, "log", "-1", "--format=%H %an %s"); got != edit+" Forge Bot web edit" {
		t.Fatalf("git sees %q", got)
	}

	// The retry of a write whose answer was lost: already applied, same generation.
	cf, err = commitFiles(ctx, conn, h, "hello, web\n", "# Guide\n")
	if err != nil || !cf.GetHeader().GetAlreadyApplied() || cf.GetHeader().GetGeneration() != gen {
		t.Fatalf("retry = %v, %v", cf, err)
	}
	// Without a key, the same write is just stale.
	h.Header.IdempotencyKey = ""
	_, err = commitFiles(ctx, conn, h, "hello, web\n", "# Guide\n")
	code(t, err, codes.Aborted)

	// A concurrent push wins; the API write on the old tip changes nothing.
	writeFile(t, filepath.Join(src, "push.txt"), "pushed\n")
	g.run(src, "add", "-A")
	pushed := g.commit(src, "pushed", "3")
	g.run(src, "push", "-q", url, "main")
	_, err = ops.CreateBranchFromCommit(ctx, &gitv1.CreateBranchFromCommitRequest{Header: wh("acme/api", ""), Branch: "main", StartPoint: edit})
	code(t, err, codes.Aborted)
	h.ExpectedTarget = edit
	_, err = commitFiles(ctx, conn, h, "x\n", "y\n")
	code(t, err, codes.Aborted)

	// UpdateRefs: create, refuse an unreachable target, PolicyHook and ref rules apply.
	if _, err := refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/release", NewTarget: first}, {Name: "refs/tags/v1", NewTarget: pushed}}}); err != nil {
		t.Fatal(err)
	}
	_, err = refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/frozen", NewTarget: first}}})
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "frozen by the forge") {
		t.Fatalf("frozen: %v", err)
	}
	// Ref rules and the force-push check refuse API writes as they refuse pushes.
	if _, err := c.DB.Super.Exec(tctx(t), `INSERT INTO ref_rules (org_id, repo_id, pattern) SELECT org_id, id, 'refs/heads/release' FROM repos WHERE id = $1`,
		int64(repo)); err != nil {
		t.Fatal(err)
	}
	c.Clock().Advance(time.Minute)
	if _, err := refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/release", OldTarget: first, NewTarget: pushed}}}); err != nil {
		t.Fatalf("fast-forward of a protected branch: %v", err)
	}
	_, err = refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/release", OldTarget: pushed, NewTarget: first}}})
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "non-fast-forward") {
		t.Fatalf("force on a protected branch: %v", err)
	}
	_, err = refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/release", OldTarget: pushed}}})
	code(t, err, codes.PermissionDenied)
	// The secret scan refuses a secret on a restricted repo.
	vault := c.Seed("acme/vault", false)
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE repos SET protection_level = 'restricted' WHERE id = $1`, int64(vault)); err != nil {
		t.Fatal(err)
	}
	_, err = commitFiles(ctx, conn, &gitv1.CommitFilesHeader{Header: wh("acme/vault", ""), Branch: "main", Committer: bot, Message: []byte("oops"),
		Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("creds.txt")}}}, "aws_access_key_id = "+testAWSKey()+"\n")
	code(t, err, codes.PermissionDenied)
	if n := c.count(t, `SELECT count(*) FROM refs WHERE repo_id = $1`, int64(vault)); n != 0 {
		t.Fatalf("vault has %d refs after a blocked write", n)
	}
	_, err = refs.UpdateRefs(bearer(tctx(t), rita), &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/rita", NewTarget: first}}})
	code(t, err, codes.PermissionDenied)
	_, err = refs.UpdateRefs(tctx(t), &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/anon", NewTarget: first}}})
	code(t, err, codes.Unauthenticated)

	// MergeBranch: a merge commit of feature into main.
	mb, err := ops.MergeBranch(ctx, &gitv1.MergeBranchRequest{Header: wh("acme/api", ""), TargetBranch: "main", ExpectedTarget: pushed,
		Source: "feature", Committer: bot})
	if err != nil {
		t.Fatal(err)
	}
	g.run(src, "pull", "-q", "--ff-only", url, "main")
	if got := g.run(src, "log", "-1", "--format=%H %P"); got != mb.GetCommitId()+" "+pushed+" "+feature {
		t.Fatalf("merge: %q", got)
	}

	// Conflicts: two branches editing the same line.
	for _, side := range []string{"left", "right"} {
		g.run(src, "checkout", "-q", "-b", side, mb.GetCommitId())
		writeFile(t, filepath.Join(src, "README.md"), side+"\n")
		g.run(src, "add", "-A")
		g.commit(src, side, "4")
	}
	g.run(src, "push", "-q", url, "left", "right")
	left := g.run(src, "rev-parse", "left")
	cm, err := gitv1.NewConflictServiceClient(conn).CheckMergeable(bearer(tctx(t), rita), &gitv1.CheckMergeableRequest{
		Header: byPath("acme/api", 0), Target: "left", Source: "right"})
	if err != nil || cm.GetMergeable() || cm.GetConflictedPaths() != 1 {
		t.Fatalf("CheckMergeable = %v, %v", cm, err)
	}
	_, err = ops.MergeBranch(ctx, &gitv1.MergeBranchRequest{Header: wh("acme/api", ""), TargetBranch: "left", ExpectedTarget: left,
		Source: "right", Committer: bot})
	st := status.Convert(err)
	if st.Code() != codes.FailedPrecondition || len(st.Details()) != 1 {
		t.Fatalf("conflicted merge: %v", err)
	}
	if lc, ok := st.Details()[0].(*gitv1.ListConflictsResponse); !ok || string(lc.GetConflicts()[0].GetPath()) != "README.md" {
		t.Fatalf("conflict details: %v", st.Details())
	}
	rs, err := ops.ResolveConflicts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = rs.Send(&gitv1.ResolveConflictsRequest{Msg: &gitv1.ResolveConflictsRequest_Header{Header: &gitv1.ResolveConflictsHeader{
		Header: wh("acme/api", ""), TargetBranch: "left", ExpectedTarget: left, Source: "right", Committer: bot,
		Resolutions: []*gitv1.Resolution{{Path: []byte("README.md")}}}}})
	_ = rs.Send(&gitv1.ResolveConflictsRequest{Msg: &gitv1.ResolveConflictsRequest_Content{Content: &gitv1.FileContent{Data: []byte("both\n"), Last: true}}})
	if _, err := rs.CloseAndRecv(); err != nil {
		t.Fatal(err)
	}
	g.run(src, "fetch", "-q", url, "left")
	if got := g.run(src, "show", "FETCH_HEAD:README.md"); got != "both" {
		t.Fatalf("resolved README: %q", got)
	}

	// SetHead: admin only; clones then check out the new default branch.
	repos := gitv1.NewRepositoryServiceClient(conn)
	_, err = repos.SetHead(ctx, &gitv1.SetHeadRequest{Header: wh("acme/api", ""), Branch: "feature"})
	code(t, err, codes.PermissionDenied)
	_, err = repos.SetHead(bearer(tctx(t), adam), &gitv1.SetHeadRequest{Header: wh("acme/api", ""), Branch: "nope"})
	code(t, err, codes.FailedPrecondition)
	_, err = repos.SetHead(bearer(tctx(t), adam), &gitv1.SetHeadRequest{Header: wh("acme/api", ""), Branch: "feature", ExpectedHead: "refs/heads/dev"})
	code(t, err, codes.Aborted)
	sh, err := repos.SetHead(bearer(tctx(t), adam), &gitv1.SetHeadRequest{Header: wh("acme/api", "head-1"), Branch: "feature"})
	if err != nil || sh.GetHead() != "refs/heads/feature" {
		t.Fatalf("SetHead = %v, %v", sh, err)
	}
	fd, err := refs.FindDefaultBranch(ctx, &gitv1.FindDefaultBranchRequest{Header: byPath("acme/api", sh.GetHeader().GetGeneration())})
	if err != nil || fd.GetRef().GetName() != "refs/heads/feature" {
		t.Fatalf("FindDefaultBranch = %v, %v", fd, err)
	}
	// The default branch can't be deleted, through the API as through git.
	_, err = refs.UpdateRefs(ctx, &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: []*gitv1.RefChange{
		{Name: "refs/heads/feature", OldTarget: feature}}})
	code(t, err, codes.FailedPrecondition)
	// Every replica serves the new HEAD (clones go to replicas in turn).
	for i := range 3 {
		dst := filepath.Join(t.TempDir(), "clone")
		g.run(t.TempDir(), "clone", "-q", url, dst)
		if got := g.run(dst, "rev-parse", "--abbrev-ref", "HEAD"); got != "feature" {
			t.Fatalf("clone %d checked out %q", i, got)
		}
	}
	// The retry of SetHead with its key is already applied.
	sh2, err := repos.SetHead(bearer(tctx(t), adam), &gitv1.SetHeadRequest{Header: wh("acme/api", "head-1"), Branch: "feature",
		ExpectedHead: "refs/heads/main"})
	if err != nil || !sh2.GetHeader().GetAlreadyApplied() || sh2.GetHeader().GetGeneration() != sh.GetHeader().GetGeneration() {
		t.Fatalf("SetHead retry = %v, %v", sh2, err)
	}

	// I2 and the quorum hold after every kind of write.
	for deadline := time.Now().Add(30 * time.Second); c.count(t, `SELECT count(*) FROM replicas rp JOIN repos r ON r.id = rp.repo_id
		WHERE rp.applied_generation <> r.generation`) != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("replicas didn't all apply")
		}
	}
	remote := invariant.Remote{Nodes: clusterClients{c}, Git: g.git, Scratch: t.TempDir()}
	r, err := invariant.Run(tctx(t), invariant.Env{DB: c.DB.Super, Nodes: remote, Repo: int64(repo)}, invariant.LocalRefs, invariant.ObjectsOnQuorum)
	if err != nil || !r.OK() {
		t.Fatalf("invariants: %s, %v", r, err)
	}
}
