//go:build integration

package testcluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hyperspike/gitdb/internal/certs"
	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// writeTree writes a file, making its directories.
func writeTree(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, content)
}

// forgeCluster is a single-node cluster (M5.S1) with acme/api and a forge service account
// that acts for users, as Hagane runs it.
type forgeCluster struct {
	*Cluster
	forge, alice string
}

func newForgeCluster(t *testing.T) *forgeCluster {
	t.Helper()
	c := New(t, Options{Nodes: 1, Routers: 1, Env: []string{"GITDB_PROFILE=single-node"}})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("service-account", "create", "acme", "forge")
	admin.ok("grant", "add", "acme", "--principal", "acme/forge", "--role", "write")
	admin.ok("service-account", "act-as", "acme", "forge", "on")
	forge, _ := admin.token("--for", "acme/forge")
	return &forgeCluster{Cluster: c, forge: forge, alice: c.Token("alice", "acme", "write")}
}

// Hagane spikes 3 and 4 through the router on single-node gitdb: the page views answer at
// one generation; a merge-queue batch is published only by the forge, fetched by CI from its
// candidate refs, and landed with one fast-forward UpdateRefs that loses cleanly to a push.
func TestPageViewsAndMergeQueue(t *testing.T) {
	c := newForgeCluster(t)
	g := newGitClient(t)
	url := c.RepoURL(0, "acme/api", c.alice)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeTree(t, filepath.Join(src, "README.md"), "# api\n")
	writeTree(t, filepath.Join(src, "cmd/api/main.go"), "package main\n\nfunc main() {}\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	var prs []string
	for i := range 3 {
		g.run(src, "checkout", "-q", "-b", fmt.Sprintf("pr%d", i), first)
		writeTree(t, filepath.Join(src, fmt.Sprintf("pkg/p%d.go", i)), fmt.Sprintf("package pkg\n\nconst P%d = %d\n", i, i))
		g.run(src, "add", "-A")
		prs = append(prs, g.commit(src, fmt.Sprintf("pr %d", i), strconv.Itoa(i+2)))
	}
	g.run(src, "checkout", "-q", "-b", "clash", first)
	writeTree(t, filepath.Join(src, "pkg/p0.go"), "package pkg\n\nconst P0 = 99\n")
	g.run(src, "add", "-A")
	clash := g.commit(src, "clash", "9")
	g.run(src, "checkout", "-q", "main")
	g.run(src, "push", "-q", url, "main", "pr0", "pr1", "pr2", "clash")

	conn := c.APIConn(0)
	rctx := bearer(tctx(t), c.alice)
	views := gitv1.NewViewServiceClient(conn)
	home, err := views.GetTreeView(rctx, &gitv1.GetTreeViewRequest{Header: byPath("acme/api", 0), CountCommits: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(home.GetEntries()) != 2 || string(home.GetReadme().GetData()) != "# api\n" || home.GetCommitCount() != 1 ||
		home.GetEntries()[0].GetLastCommitId() != first || home.GetCommit().GetId() != first || home.GetHeader().GetRepositoryId() == 0 {
		t.Fatalf("GetTreeView = %v", home)
	}
	blob, err := views.GetBlobView(rctx, &gitv1.GetBlobViewRequest{Header: byPath("acme/api", 0), Path: []byte("cmd/api/main.go")})
	if err != nil {
		t.Fatal(err)
	}
	if blob.GetLanguage() != "Go" || blob.GetLines() != 3 || blob.GetLastCommit().GetId() != first {
		t.Fatalf("GetBlobView = %v", blob)
	}
	pr, err := views.GetCompareView(rctx, &gitv1.GetCompareViewRequest{Header: byPath("acme/api", 0), Base: "main", Head: "pr0",
		MergeBase: true, CheckMergeable: true})
	if err != nil {
		t.Fatal(err)
	}
	if pr.GetAhead() != 1 || len(pr.GetFiles()) != 1 || !pr.GetMergeable().GetMergeable() {
		t.Fatalf("GetCompareView = %v", pr)
	}
	// An anonymous caller sees no repo through the views either.
	_, err = views.GetTreeView(tctx(t), &gitv1.GetTreeViewRequest{Header: byPath("acme/api", 0)})
	code(t, err, codes.Unauthenticated)

	// A batch of the three PRs and the clashing one, which is skipped.
	ops := gitv1.NewOperationServiceClient(conn)
	mq := func(i int) string { return fmt.Sprintf("refs/merge-queue/main/b1/%d", i) }
	batch := &gitv1.SpeculativeMergeRequest{Header: wh("acme/api", "batch-1"), TargetBranch: "main", ExpectedTarget: first, Committer: bot,
		Entries: []*gitv1.SpeculativeEntry{
			{Source: prs[0], Ref: mq(0)}, {Source: clash, Ref: mq(1)},
			{Source: prs[1], Method: gitv1.MergeMethod_MERGE_METHOD_SQUASH, Ref: mq(2)},
			{Source: prs[2], Method: gitv1.MergeMethod_MERGE_METHOD_REBASE, Ref: mq(3)},
		}}
	// Only the forge writes candidates.
	_, err = ops.SpeculativeMerge(bearer(tctx(t), c.alice), batch)
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(status.Convert(err).Message(), "written by the forge") {
		t.Fatalf("alice's SpeculativeMerge = %v", err)
	}
	fctx := bearer(tctx(t), c.forge)
	sm, err := ops.SpeculativeMerge(fctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	rs := sm.GetResults()
	if len(rs) != 4 || rs[0].GetSkipped() || !rs[1].GetSkipped() || len(rs[1].GetConflicts()) != 1 || rs[2].GetSkipped() || rs[3].GetSkipped() {
		t.Fatalf("SpeculativeMerge = %v", sm)
	}
	// The retry of a published batch is already applied.
	again, err := ops.SpeculativeMerge(fctx, batch)
	if err != nil || !again.GetHeader().GetAlreadyApplied() || again.GetHeader().GetGeneration() != sm.GetHeader().GetGeneration() {
		t.Fatalf("retry = %v, %v", again, err)
	}
	// main didn't move; CI fetches a candidate like any ref.
	ls := g.run(src, "ls-remote", url)
	if !strings.Contains(ls, first+"\trefs/heads/main") || !strings.Contains(ls, rs[3].GetCommitId()+"\t"+mq(3)) || strings.Contains(ls, mq(1)) {
		t.Fatalf("ls-remote:\n%s", ls)
	}
	ci := t.TempDir()
	g.run(ci, "init", "-q")
	g.run(ci, "fetch", "-q", url, mq(3))
	if got := g.run(ci, "ls-tree", "-r", "--name-only", "FETCH_HEAD"); got != "README.md\ncmd/api/main.go\npkg/p0.go\npkg/p1.go\npkg/p2.go" {
		t.Fatalf("candidate tree:\n%s", got)
	}

	// Land the prefix that passed CI (entries 0–2), deleting the batch's refs. First a push
	// to main gets in, so the landing is ABORTED and nothing changes.
	refs := gitv1.NewRefServiceClient(conn)
	landing := func(old string) *gitv1.UpdateRefsRequest {
		cs := []*gitv1.RefChange{{Name: "refs/heads/main", OldTarget: old, NewTarget: rs[2].GetCommitId()}}
		for _, i := range []int{0, 2, 3} {
			cs = append(cs, &gitv1.RefChange{Name: mq(i), OldTarget: rs[i].GetCommitId()})
		}
		return &gitv1.UpdateRefsRequest{Header: wh("acme/api", ""), Changes: cs}
	}
	writeTree(t, filepath.Join(src, "CHANGELOG.md"), "x\n")
	g.run(src, "add", "-A")
	hot := g.commit(src, "hotfix", "10")
	g.run(src, "push", "-q", url, "main")
	_, err = refs.UpdateRefs(fctx, landing(first))
	code(t, err, codes.Aborted)
	// The queue rebuilds on the new tip and lands that.
	batch.Header, batch.ExpectedTarget = wh("acme/api", "batch-2"), hot
	for i, e := range batch.GetEntries() {
		e.Ref = fmt.Sprintf("refs/merge-queue/main/b2/%d", i)
	}
	sm2, err := ops.SpeculativeMerge(fctx, batch)
	if err != nil {
		t.Fatal(err)
	}
	tip := sm2.GetResults()[3].GetCommitId()
	land := &gitv1.UpdateRefsRequest{Header: wh("acme/api", "land-2"), Changes: []*gitv1.RefChange{{Name: "refs/heads/main", OldTarget: hot, NewTarget: tip}}}
	for i, r := range sm2.GetResults() {
		if !r.GetSkipped() {
			land.Changes = append(land.Changes, &gitv1.RefChange{Name: fmt.Sprintf("refs/merge-queue/main/b2/%d", i), OldTarget: r.GetCommitId()})
		}
	}
	lr, err := refs.UpdateRefs(fctx, land)
	if err != nil {
		t.Fatal(err)
	}
	after, err := views.GetTreeView(rctx, &gitv1.GetTreeViewRequest{Header: byPath("acme/api", lr.GetHeader().GetGeneration()), Path: []byte("pkg")})
	if err != nil {
		t.Fatal(err)
	}
	if after.GetCommit().GetId() != tip || len(after.GetEntries()) != 3 {
		t.Fatalf("main after landing = %v", after)
	}
	ls = g.run(src, "ls-remote", url)
	if strings.Contains(ls, "refs/merge-queue/main/b2/") || !strings.Contains(ls, mq(0)) {
		t.Fatalf("ls-remote after landing:\n%s", ls)
	}
}

// pageRow is one page's measurement.
type pageRow struct {
	Page  string `json:"page"`
	Calls int    `json:"calls"`
	// ColdMS is the first call after the node restarted, with no cache warm; the rest are
	// repeats of the same call, served from the node's caches where it has them.
	ColdMS  float64 `json:"cold_ms"`
	P50MS   float64 `json:"p50_ms"`
	P95MS   float64 `json:"p95_ms"`
	MaxMS   float64 `json:"max_ms"`
	Samples int     `json:"samples"`
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// measure runs fn once cold, after reset (which empties the node's caches), then n times
// warm, and records its latency.
func measure(t *testing.T, page string, calls, n int, reset func(), fn func(context.Context) error) pageRow {
	t.Helper()
	if reset != nil {
		reset()
	}
	run := func() time.Duration {
		start := time.Now()
		if err := fn(tctx(t)); err != nil {
			t.Fatalf("%s: %v", page, err)
		}
		return time.Since(start)
	}
	row := pageRow{Page: page, Calls: calls, ColdMS: ms(run()), Samples: n}
	ds := make([]time.Duration, n)
	for i := range ds {
		ds[i] = run()
	}
	slices.Sort(ds)
	row.P50MS, row.P95MS, row.MaxMS = ms(ds[n/2]), ms(ds[(n*95)/100]), ms(ds[n-1])
	return row
}

func drain[T any](st grpc.ServerStreamingClient[T]) error {
	for {
		if _, err := st.Recv(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// TestPageLatency measures the forge's pages on single-node gitdb (M5.R3's budgets, Hagane
// spike 3) and merge-queue batches (spike 4) against a real repository:
//
//	GITDB_PAGE_REPO=~/code/llama.cpp GITDB_PAGE_TREE=ggml/src GITDB_PAGE_BLOB=src/llama.cpp \
//	  go test -tags 'integration failpoints' -run TestPageLatency -v ./internal/testcluster
//
// GITDB_PAGE_OUT writes the rows as JSON. Everything is timed at the client, through the
// router's TLS listener: authn, authz, replica choice and forwarding included.
func TestPageLatency(t *testing.T) {
	repoDir := os.Getenv("GITDB_PAGE_REPO")
	if repoDir == "" {
		t.Skip("set GITDB_PAGE_REPO to a local repository")
	}
	treePath, blobPath := os.Getenv("GITDB_PAGE_TREE"), os.Getenv("GITDB_PAGE_BLOB")
	n := 30
	if v, err := strconv.Atoi(os.Getenv("GITDB_PAGE_SAMPLES")); err == nil && v > 0 {
		n = v
	}
	c := newForgeCluster(t)
	g := newGitClient(t)
	url := c.RepoURL(0, "acme/api", c.alice)
	// A single-branch copy: only its history goes up, under refs/heads.
	src := t.TempDir()
	g.run(src, "clone", "-q", "--single-branch", "--no-tags", repoDir, ".")
	headID := g.run(src, "rev-parse", "HEAD")
	baseID := g.run(src, "rev-parse", "HEAD~200")
	g.run(src, "branch", "-f", "base", baseID)
	start := time.Now()
	g.run(src, "push", "-q", url, "HEAD:refs/heads/main", "base")
	t.Logf("push: %v (%s commits)", time.Since(start).Round(time.Millisecond), g.run(src, "rev-list", "--count", "HEAD"))

	conn := c.APIConn(0)
	h := func() *gitv1.ReadHeader { return byPath("acme/api", 0) }
	ctxA := func(ctx context.Context) context.Context { return bearer(ctx, c.alice) }
	views := gitv1.NewViewServiceClient(conn)
	trees := gitv1.NewTreeServiceClient(conn)
	blobs := gitv1.NewBlobServiceClient(conn)
	commits := gitv1.NewCommitServiceClient(conn)
	diffs := gitv1.NewDiffServiceClient(conn)
	blame := gitv1.NewBlameServiceClient(conn)
	first, err := commits.GetCommit(ctxA(tctx(t)), &gitv1.GetCommitRequest{Header: h(), Revision: "main"})
	if err != nil {
		t.Fatal(err)
	}
	repoID := transport.RepoID(first.GetHeader().GetRepositoryId())

	// reset restarts the node, so that the next call finds no cache warm.
	reset := func() {
		c.Kill("n1")
		c.Restart("n1")
		c.RefreshRegistries()
		eventually(t, "the node to serve reads again", func() bool {
			_, err := commits.GetCommit(ctxA(tctx(t)), &gitv1.GetCommitRequest{Header: h(), Revision: headID})
			return err == nil
		})
	}
	pages := func(label string) []pageRow {
		var rows []pageRow
		add := func(page string, calls int, fn func(context.Context) error) {
			rows = append(rows, measure(t, label+" "+page, calls, n, reset, func(ctx context.Context) error { return fn(ctxA(ctx)) }))
		}
		add("home (GetTreeView, count)", 1, func(ctx context.Context) error {
			_, err := views.GetTreeView(ctx, &gitv1.GetTreeViewRequest{Header: h(), CountCommits: true})
			return err
		})
		add("home, fine-grained (4 calls in sequence)", 4, func(ctx context.Context) error {
			te, err := trees.GetTreeEntries(ctx, &gitv1.GetTreeEntriesRequest{Header: h(), Revision: headID})
			if err != nil {
				return err
			}
			var paths [][]byte
			for _, e := range te.GetEntries() {
				paths = append(paths, e.GetPath())
			}
			if _, err := commits.LastCommitForPaths(ctx, &gitv1.LastCommitForPathsRequest{Header: h(), Revision: headID, Paths: paths}); err != nil {
				return err
			}
			if _, err := blobs.GetBlobs(ctx, &gitv1.GetBlobsRequest{Header: h(), Revision: headID, Paths: [][]byte{[]byte("README.md")}}); err != nil {
				return err
			}
			_, err = commits.CountCommits(ctx, &gitv1.CountCommitsRequest{Header: h(), Filter: &gitv1.CommitFilter{Revision: headID}})
			return err
		})
		if treePath != "" {
			add("tree "+treePath+" (GetTreeView)", 1, func(ctx context.Context) error {
				_, err := views.GetTreeView(ctx, &gitv1.GetTreeViewRequest{Header: h(), Path: []byte(treePath)})
				return err
			})
		}
		if blobPath != "" {
			add("blob "+blobPath+" (GetBlobView)", 1, func(ctx context.Context) error {
				_, err := views.GetBlobView(ctx, &gitv1.GetBlobViewRequest{Header: h(), Path: []byte(blobPath)})
				return err
			})
			add("blame "+blobPath+" (Blame, first 5000 lines)", 1, func(ctx context.Context) error {
				st, err := blame.Blame(ctx, &gitv1.BlameRequest{Header: h(), Path: []byte(blobPath)})
				if err != nil {
					return err
				}
				return drain(st)
			})
		}
		add("commit (GetCommit ∥ CommitDiff)", 2, func(ctx context.Context) error {
			eg, ctx := errgroup.WithContext(ctx)
			eg.Go(func() error {
				_, err := commits.GetCommit(ctx, &gitv1.GetCommitRequest{Header: h(), Revision: headID})
				return err
			})
			eg.Go(func() error {
				st, err := diffs.CommitDiff(ctx, &gitv1.CommitDiffRequest{Header: h(), Revision: headID})
				if err != nil {
					return err
				}
				return drain(st)
			})
			return eg.Wait()
		})
		add("compare base...main, 200 commits (GetCompareView)", 1, func(ctx context.Context) error {
			_, err := views.GetCompareView(ctx, &gitv1.GetCompareViewRequest{Header: h(), Base: "base", Head: "main", MergeBase: true})
			return err
		})
		add("PR view base...main (GetCompareView, mergeable)", 1, func(ctx context.Context) error {
			_, err := views.GetCompareView(ctx, &gitv1.GetCompareViewRequest{Header: h(), Base: "base", Head: "main", MergeBase: true, CheckMergeable: true})
			return err
		})
		add("PR files, first 50 patches (CompareDiff)", 1, func(ctx context.Context) error {
			st, err := diffs.CompareDiff(ctx, &gitv1.CompareDiffRequest{Header: h(), Base: "base", Head: "main", MergeBase: true,
				Options: &gitv1.DiffOptions{MaxFiles: 50}})
			if err != nil {
				return err
			}
			return drain(st)
		})
		return rows
	}

	rows := pages("no commit-graph:")
	if err := c.ClientAs(certs.RoleReconciler, "n1").RunMaintenance(tctx(t), repoID, transport.MaintCommitGraph, 0); err != nil {
		t.Fatal(err)
	}
	rows = append(rows, pages("commit-graph:")...)

	// Merge-queue batches: k PRs, each one CommitFiles branch off main, as the forge would
	// make them; then SpeculativeMerge of the batch, as a dry run and published.
	fctx := func(ctx context.Context) context.Context { return bearer(ctx, c.forge) }
	ops := gitv1.NewOperationServiceClient(conn)
	var heads []string
	for i := range 20 {
		cf, err := commitFiles(fctx(tctx(t)), conn, &gitv1.CommitFilesHeader{Header: wh("acme/api", ""), Branch: fmt.Sprintf("pr/%d", i),
			StartPoint: headID, Author: bot, Committer: bot, Message: []byte(fmt.Sprintf("pr %d", i)),
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte(fmt.Sprintf("queue/pr%d.txt", i))}}}, fmt.Sprintf("pr %d\n", i))
		if err != nil {
			t.Fatal(err)
		}
		heads = append(heads, cf.GetCommitId())
	}
	batchNo := 0
	for _, k := range []int{1, 5, 20} {
		for _, publish := range []bool{false, true} {
			label := fmt.Sprintf("SpeculativeMerge, %d PRs, dry run", k)
			if publish {
				label = fmt.Sprintf("SpeculativeMerge, %d PRs, published", k)
			}
			rows = append(rows, measure(t, label, 1, min(n, 10), nil, func(ctx context.Context) error {
				batchNo++
				req := &gitv1.SpeculativeMergeRequest{Header: wh("acme/api", ""), TargetBranch: "main", ExpectedTarget: headID, Committer: bot}
				for i := range k {
					e := &gitv1.SpeculativeEntry{Source: heads[i]}
					if publish {
						e.Ref = fmt.Sprintf("refs/merge-queue/main/%d/%d", batchNo, i)
					}
					req.Entries = append(req.Entries, e)
				}
				resp, err := ops.SpeculativeMerge(fctx(ctx), req)
				if err == nil && slices.ContainsFunc(resp.GetResults(), func(r *gitv1.SpeculativeResult) bool { return r.GetSkipped() }) {
					err = fmt.Errorf("an entry was skipped: %v", resp)
				}
				return err
			}))
		}
	}

	t.Logf("%-62s %5s %9s %9s %9s %9s", "page", "calls", "cold ms", "warm p50", "warm p95", "warm max")
	for _, r := range rows {
		t.Logf("%-62s %5d %9.1f %9.1f %9.1f %9.1f", r.Page, r.Calls, r.ColdMS, r.P50MS, r.P95MS, r.MaxMS)
	}
	if out := os.Getenv("GITDB_PAGE_OUT"); out != "" {
		b, _ := json.MarshalIndent(rows, "", "  ")
		if err := os.WriteFile(out, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
