//go:build integration

package testcluster

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

func bearer(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

func byPath(path string, atLeast int64) *gitv1.ReadHeader {
	return &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: path}}, MinGeneration: atLeast}
}

func byID(id int64) *gitv1.ReadHeader {
	return &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: id}}}
}

func code(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if status.Code(err) != want {
		t.Fatalf("got %v, want %v", err, want)
	}
}

// M5.R1–R4 end to end: git pushes, the public API reads through the router from PostgreSQL
// and from replicas, with authz, read-your-writes, pinned pages and a replica failing over.
func TestPublicAPIReads(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	id := int64(c.Seed("acme/api", false))
	alice := c.Token("alice", "acme", "write")
	rita := c.Token("rita", "acme", "read")
	mallory := c.Token("mallory", "", "")
	g := newGitClient(t)
	url := c.RepoURL(0, "acme/api", alice)

	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "README.md"), "hello\n")
	if err := os.Mkdir(filepath.Join(src, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "src", "main.go"), "package main\n")
	lfs := strings.Repeat("ab", 32)
	writeFile(t, filepath.Join(src, "src", "logo.psd"), "version https://git-lfs.github.com/spec/v1\noid sha256:"+lfs+"\nsize 7\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	g.run(src, "tag", "v1")
	g.run(src, "push", "-q", url, "main", "v1")

	conn := c.APIConn(0)
	refs := gitv1.NewRefServiceClient(conn)
	commits := gitv1.NewCommitServiceClient(conn)
	trees := gitv1.NewTreeServiceClient(conn)
	ctx := bearer(tctx(t), rita)

	lr, err := refs.ListRefs(ctx, &gitv1.ListRefsRequest{Header: byPath("acme/api", 0)})
	if err != nil {
		t.Fatal(err)
	}
	if len(lr.GetRefs()) != 2 || lr.GetRefs()[0].GetName() != "refs/heads/main" || lr.GetRefs()[0].GetTarget() != first {
		t.Fatalf("ListRefs = %v", lr)
	}
	gen := lr.GetHeader().GetGeneration()
	if gen < 1 || lr.GetHeader().GetRepositoryId() != id {
		t.Fatalf("ListRefs header = %v", lr.GetHeader())
	}

	gc, err := commits.GetCommit(ctx, &gitv1.GetCommitRequest{Header: byID(id), Revision: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if gc.GetCommit().GetId() != first || gc.GetHeader().GetGeneration() != gen {
		t.Fatalf("GetCommit = %v (want %s at %d)", gc, first, gen)
	}
	te, err := trees.GetTreeEntries(ctx, &gitv1.GetTreeEntriesRequest{Header: byPath("acme/api", 0), Revision: "v1"})
	if err != nil || len(te.GetEntries()) != 2 || string(te.GetEntries()[0].GetPath()) != "src" {
		t.Fatalf("GetTreeEntries = %v, %v", te, err)
	}

	// Who may read: an outsider sees no repo, an anonymous caller is asked to authenticate.
	_, err = commits.GetCommit(bearer(tctx(t), mallory), &gitv1.GetCommitRequest{Header: byPath("acme/api", 0), Revision: "main"})
	code(t, err, codes.NotFound)
	_, err = refs.ListRefs(tctx(t), &gitv1.ListRefsRequest{Header: byPath("acme/api", 0)})
	code(t, err, codes.Unauthenticated)
	_, err = commits.GetCommit(bearer(tctx(t), "gdb_bogus"), &gitv1.GetCommitRequest{Header: byPath("acme/api", 0), Revision: "main"})
	code(t, err, codes.Unauthenticated)
	ex, err := gitv1.NewRepositoryServiceClient(conn).Exists(bearer(tctx(t), mallory), &gitv1.ExistsRequest{Header: byPath("acme/api", 0)})
	if err != nil || ex.GetExists() {
		t.Fatalf("Exists for an outsider = %v, %v", ex, err)
	}
	_, err = commits.GetCommit(ctx, &gitv1.GetCommitRequest{Header: byPath("acme/api", gen+100), Revision: "main"})
	code(t, err, codes.OutOfRange)

	// A page pinned at gen keeps answering for gen after a push changes the refs.
	p1, err := refs.ListRefs(ctx, &gitv1.ListRefsRequest{Header: byPath("acme/api", 0), Page: &gitv1.Page{Size: 1}})
	if err != nil || p1.GetNextPageToken() == "" {
		t.Fatalf("ListRefs page 1 = %v, %v", p1, err)
	}
	second := g.commit(src, "second", "2")
	g.run(src, "push", "-q", url, "main", ":refs/tags/v1")
	p2, err := refs.ListRefs(ctx, &gitv1.ListRefsRequest{Header: byPath("acme/api", 0), Page: &gitv1.Page{Size: 1, Token: p1.GetNextPageToken()}})
	if err != nil || len(p2.GetRefs()) != 1 || p2.GetRefs()[0].GetName() != "refs/tags/v1" || p2.GetHeader().GetGeneration() != gen {
		t.Fatalf("ListRefs page 2 = %v, %v", p2, err)
	}

	// Read-your-writes: the push's generation as min_generation sees the push.
	fb, err := refs.FindBranch(ctx, &gitv1.FindBranchRequest{Header: byPath("acme/api", 0), Name: "main"})
	if err != nil || fb.GetRef().GetTarget() != second {
		t.Fatalf("FindBranch = %v, %v", fb, err)
	}
	now := fb.GetHeader().GetGeneration()
	gc, err = commits.GetCommit(ctx, &gitv1.GetCommitRequest{Header: byPath("acme/api", now), Revision: "main"})
	if err != nil || gc.GetCommit().GetId() != second || gc.GetHeader().GetGeneration() < now {
		t.Fatalf("GetCommit at %d = %v, %v", now, gc, err)
	}

	// The pull-request reads (M6.P1) go through the router like the rest.
	only := func(keep ...string) int {
		t.Helper()
		r, err := commits.ListCommits(ctx, &gitv1.ListCommitsRequest{Header: byPath("acme/api", now),
			Filter: &gitv1.CommitFilter{Revision: "main", ExcludeAllRefs: true, KeepRefs: keep}})
		if err != nil {
			t.Fatal(err)
		}
		return len(r.GetCommits())
	}
	if a, b := only("refs/heads/main"), only(); a != 2 || b != 0 {
		t.Fatalf("main's own commits = %d, with every ref excluded = %d", a, b)
	}
	pid, err := gitv1.NewDiffServiceClient(conn).PatchID(ctx, &gitv1.PatchIDRequest{Header: byPath("acme/api", now), Base: first, Head: "main", PerCommit: true})
	// second is an empty commit: it and the range have no patch id.
	if err != nil || pid.GetPatchId() != "" || len(pid.GetCommits()) != 1 || pid.GetCommits()[0].GetCommitId() != second || pid.GetCommits()[0].GetPatchId() != "" {
		t.Fatalf("PatchID = %v, %v", pid, err)
	}
	am, err := commits.ListAncestryMerges(ctx, &gitv1.ListAncestryMergesRequest{Header: byPath("acme/api", now), Commit: first})
	if err != nil || !am.GetMerged() || len(am.GetMerges()) != 0 {
		t.Fatalf("ListAncestryMerges = %v, %v", am, err)
	}
	// And the other reads (M6.R1).
	gs, err := trees.Grep(ctx, &gitv1.GrepRequest{Header: byPath("acme/api", now), Revision: "main", Pattern: []byte("package")})
	if err != nil {
		t.Fatal(err)
	}
	gm, err := gs.Recv()
	if err != nil || len(gm.GetMatches()) != 1 || string(gm.GetMatches()[0].GetPath()) != "src/main.go" {
		t.Fatalf("Grep = %v, %v", gm, err)
	}
	bs, err := gitv1.NewArchiveServiceClient(conn).GetBundle(ctx, &gitv1.GetBundleRequest{Header: byPath("acme/api", now)})
	if err != nil {
		t.Fatal(err)
	}
	bm, err := bs.Recv()
	if err != nil || len(bm.GetRefs()) != 1 || bm.GetRefs()[0].GetTarget() != second || !bytes.HasPrefix(bm.GetData(), []byte("# v2 git bundle\n")) {
		t.Fatalf("GetBundle = refs %v, %v", bm.GetRefs(), err)
	}

	// The one stream of a service the router answers part of itself.
	ls, err := gitv1.NewRepositoryServiceClient(conn).ListLFSPointers(ctx, &gitv1.ListLFSPointersRequest{Header: byPath("acme/api", now)})
	if err != nil {
		t.Fatal(err)
	}
	lm, err := ls.Recv()
	if err != nil || len(lm.GetPointers()) != 1 || lm.GetPointers()[0].GetOid() != lfs || lm.GetPointers()[0].GetSize() != 7 {
		t.Fatalf("ListLFSPointers = %v, %v", lm, err)
	}

	// Reads move past dead replicas before answering.
	nodes := c.Nodes()
	c.Kill(nodes[0])
	c.Kill(nodes[1])
	for range 5 {
		if _, err := commits.GetCommit(ctx, &gitv1.GetCommitRequest{Header: byID(id), Revision: first}); err != nil {
			t.Fatalf("GetCommit with two replicas down: %v", err)
		}
	}
	c.Restart(nodes[0])
	c.Restart(nodes[1])
}

// events reads a stream's responses in the background.
type events struct {
	t  *testing.T
	ch chan *gitv1.StreamRefUpdatesResponse
	// cursor is the cursor of the last response received.
	cursor string
	errc   chan error
}

func openEvents(ctx context.Context, t *testing.T, conn gitv1.EventServiceClient, req *gitv1.StreamRefUpdatesRequest) *events {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	st, err := conn.StreamRefUpdates(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	e := &events{t: t, ch: make(chan *gitv1.StreamRefUpdatesResponse, 100), errc: make(chan error, 1)}
	go func() {
		for {
			r, err := st.Recv()
			if err != nil {
				e.errc <- err
				return
			}
			e.ch <- r
		}
	}()
	first := e.next(10 * time.Second) // the starting cursor
	if first == nil || len(first.GetEvents()) != 0 || first.GetCursor() == "" {
		t.Fatalf("first response = %v", first)
	}
	return e
}

// next returns the next response, or nil after wait.
func (e *events) next(wait time.Duration) *gitv1.StreamRefUpdatesResponse {
	e.t.Helper()
	select {
	case r := <-e.ch:
		e.cursor = r.GetCursor()
		return r
	case err := <-e.errc:
		e.t.Fatalf("stream ended: %v", err)
	case <-time.After(wait):
	}
	return nil
}

// take returns the next n events, skipping cursor-only responses.
func (e *events) take(n int) []*gitv1.RefEvent {
	e.t.Helper()
	var out []*gitv1.RefEvent
	deadline := time.Now().Add(20 * time.Second)
	for len(out) < n {
		r := e.next(time.Until(deadline))
		if r == nil {
			e.t.Fatalf("got %d events, want %d: %v", len(out), n, out)
		}
		out = append(out, r.GetEvents()...)
	}
	if len(out) != n {
		e.t.Fatalf("got %d events, want %d: %v", len(out), n, out)
	}
	return out
}

// quiet fails if an event arrives within wait.
func (e *events) quiet(wait time.Duration) {
	e.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		r := e.next(time.Until(deadline))
		if r == nil {
			return
		}
		if len(r.GetEvents()) > 0 {
			e.t.Fatalf("unexpected events: %v", r.GetEvents())
		}
	}
}

func streamErr(ctx context.Context, t *testing.T, conn gitv1.EventServiceClient, req *gitv1.StreamRefUpdatesRequest) error {
	t.Helper()
	st, err := conn.StreamRefUpdates(ctx, req)
	if err != nil {
		return err
	}
	_, err = st.Recv()
	return err
}

// M5.E1: the ref event stream delivers pushes in generation order per repo, by scope and
// prefix, resumes from a cursor, holds back behind an older open transaction, and refuses
// scopes the caller can't read.
func TestRefEventStream(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	api := int64(c.Seed("acme/api", false))
	web := int64(c.Seed("acme/web", false))
	other := int64(c.Seed("globex/app", false))
	alice := c.Token("alice", "acme", "write")
	rita := c.Token("rita", "acme", "read")
	olga := c.Token("olga", "acme", "admin")
	gus := c.Token("gus", "globex", "write")
	root := c.Token("root", "", "")
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE principals SET is_site_admin = true WHERE name = 'root'`); err != nil {
		t.Fatal(err)
	}
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	first := g.commit(src, "a", "1")
	ev := gitv1.NewEventServiceClient(c.APIConn(0))
	repoScope := func(path string) *gitv1.StreamRefUpdatesRequest_Repository {
		return &gitv1.StreamRefUpdatesRequest_Repository{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: path}}}
	}

	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/web", alice), "main")
	g.run(src, "push", "-q", c.RepoURL(0, "globex/app", gus), "main")

	// A reader of acme/api sees its history from the start, and nothing of the other repos.
	reader := openEvents(bearer(tctx(t), rita), t, ev, &gitv1.StreamRefUpdatesRequest{Scope: repoScope("acme/api")})
	got := reader.take(1)
	if e := got[0]; e.GetRepositoryId() != api || e.GetGeneration() != 1 || len(e.GetUpdates()) != 1 ||
		e.GetUpdates()[0].GetName() != "refs/heads/main" || e.GetUpdates()[0].GetNewTarget() != first || e.GetUpdates()[0].GetOldTarget() != "" ||
		e.GetAuthMethod() != "token" || e.GetPrincipalId() == 0 || e.GetCommittedAt() == nil || e.GetTransactionId() == "" {
		t.Fatalf("first event = %v", e)
	}
	// Live: a push arrives without polling for it; generations stay in order.
	second := g.commit(src, "b", "2")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main", "main:refs/heads/dev")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/web", alice), "main")
	got = reader.take(1)
	if e := got[0]; e.GetGeneration() != 2 || len(e.GetUpdates()) != 2 {
		t.Fatalf("second event = %v", e)
	}
	for _, u := range got[0].GetUpdates() {
		if u.GetNewTarget() != second {
			t.Fatalf("second event = %v", got[0])
		}
	}

	// An org admin streams the org with a prefix: tags only.
	tags := openEvents(bearer(tctx(t), olga), t, ev, &gitv1.StreamRefUpdatesRequest{
		Scope: &gitv1.StreamRefUpdatesRequest_Org{Org: "acme"}, RefPrefixes: []string{"refs/tags/"}, StartAtNow: true})
	g.run(src, "tag", "v1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/web", alice), "v1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "v1", ":refs/heads/dev")
	got = tags.take(2)
	if got[0].GetRepositoryId() != web || got[1].GetRepositoryId() != api || len(got[1].GetUpdates()) != 1 || got[1].GetUpdates()[0].GetName() != "refs/tags/v1" {
		t.Fatalf("tag events = %v", got)
	}
	if got = reader.take(1); got[0].GetGeneration() != 3 || len(got[0].GetUpdates()) != 2 {
		t.Fatalf("reader's third event = %v", got)
	}

	// A site admin sees every org; resuming from a cursor sends only what came after it.
	all := openEvents(bearer(tctx(t), root), t, ev, &gitv1.StreamRefUpdatesRequest{})
	got = all.take(7)
	orgs := map[int64]bool{}
	for _, e := range got {
		orgs[e.GetRepositoryId()] = true
	}
	if !orgs[api] || !orgs[web] || !orgs[other] {
		t.Fatalf("every-org events = %v", got)
	}
	cursor := all.cursor
	g.run(src, "push", "-q", c.RepoURL(0, "globex/app", gus), "v1")
	resumed := openEvents(bearer(tctx(t), root), t, ev, &gitv1.StreamRefUpdatesRequest{Cursor: cursor})
	if got = resumed.take(1); got[0].GetRepositoryId() != other || got[0].GetGeneration() != 2 {
		t.Fatalf("resumed = %v", got)
	}
	resumed.quiet(500 * time.Millisecond)

	// Hold-back: a push that commits while an older transaction is open waits for it, so a
	// cursor never moves past a row that could still appear below it.
	conn, err := c.DB.Super.Acquire(tctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(tctx(t), `BEGIN; SELECT pg_current_xact_id()`); err != nil {
		t.Fatal(err)
	}
	third := g.commit(src, "c", "3")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")
	reader.quiet(2 * time.Second)
	if _, err := conn.Exec(tctx(t), `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if got = reader.take(1); got[0].GetUpdates()[0].GetNewTarget() != third {
		t.Fatalf("held-back event = %v", got)
	}

	// Who may stream what.
	code(t, streamErr(bearer(tctx(t), gus), t, ev, &gitv1.StreamRefUpdatesRequest{Scope: repoScope("acme/api")}), codes.NotFound)
	code(t, streamErr(bearer(tctx(t), rita), t, ev, &gitv1.StreamRefUpdatesRequest{Scope: &gitv1.StreamRefUpdatesRequest_Org{Org: "acme"}}), codes.NotFound)
	code(t, streamErr(tctx(t), t, ev, &gitv1.StreamRefUpdatesRequest{Scope: &gitv1.StreamRefUpdatesRequest_Org{Org: "acme"}}), codes.Unauthenticated)
	code(t, streamErr(tctx(t), t, ev, &gitv1.StreamRefUpdatesRequest{}), codes.Unauthenticated)
	code(t, streamErr(bearer(tctx(t), olga), t, ev, &gitv1.StreamRefUpdatesRequest{}), codes.PermissionDenied)
	code(t, streamErr(bearer(tctx(t), root), t, ev, &gitv1.StreamRefUpdatesRequest{Cursor: "!!"}), codes.InvalidArgument)
	future := base64.RawURLEncoding.EncodeToString([]byte(`{"l":"0","h":"99999999999","s":0}`))
	code(t, streamErr(bearer(tctx(t), root), t, ev, &gitv1.StreamRefUpdatesRequest{Cursor: future}), codes.OutOfRange)

	// A draining router ends its streams at once (they never end on their own), and the
	// consumer resumes from its cursor elsewhere.
	stopped := c.StopRouter(0)
	select {
	case err := <-reader.errc:
		code(t, err, codes.Unavailable)
	case <-time.After(10 * time.Second):
		t.Fatal("stream still open 10s into the drain")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("router still draining after 20s")
	}
}
