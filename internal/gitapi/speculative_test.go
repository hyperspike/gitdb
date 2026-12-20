package gitapi

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

// prBranch makes a branch from main with one commit writing name.
func (f *fixture) prBranch(branch, name, content string) string {
	f.t.Helper()
	git(f.t, f.work, "checkout", "-q", "-b", branch, f.ids["rename"])
	write(f.t, f.work, name, content)
	git(f.t, f.work, "add", "-A")
	git(f.t, f.work, "commit", "-q", "-m", branch)
	id := git(f.t, f.work, "rev-parse", "HEAD")
	git(f.t, f.work, "checkout", "-q", "main")
	return id
}

func (f *fixture) speculative(req *gitv1.SpeculativeMergeRequest) (*nodev1.ComputeResult, []byte, error) {
	f.t.Helper()
	return f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_SpeculativeMerge{SpeculativeMerge: req}})
}

func TestSpeculativeMerge(t *testing.T) {
	f := newFixture(t)
	base := f.ids["rename"]
	pr1 := f.prBranch("pr1", "a.txt", "a\n")
	f.prBranch("pr2", "b.txt", "b\n")
	pr3 := f.prBranch("pr3", "DOCS.md", "hello, three\n")
	pr4 := f.prBranch("pr4", "DOCS.md", "hello, four\n") // conflicts with pr3
	git(t, f.work, "checkout", "-q", "pr2")
	write(t, f.work, "b2.txt", "b2\n")
	git(t, f.work, "add", "-A")
	git(t, f.work, "commit", "-q", "-m", "pr2 again")
	pr2 := git(t, f.work, "rev-parse", "HEAD") // two commits: squashed into one
	git(t, f.work, "checkout", "-q", "main")
	q := func(i string) string { return "refs/merge-queue/main/b1/" + i }

	req := &gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob, Entries: []*gitv1.SpeculativeEntry{
		{Source: pr1, Ref: q("0"), Message: []byte("Merge #1")},
		{Source: pr2, Method: gitv1.MergeMethod_MERGE_METHOD_SQUASH, Author: ada, Ref: q("1")},
		{Source: pr3, Method: gitv1.MergeMethod_MERGE_METHOD_REBASE, Ref: q("2")},
		{Source: pr4, Ref: q("3")},
		{Source: pr1, Ref: q("4")},
		{Source: f.ids["feature"], Method: gitv1.MergeMethod_MERGE_METHOD_FAST_FORWARD, Ref: q("5")},
	}}
	res, pack, err := f.speculative(req)
	if err != nil {
		t.Fatal(err)
	}
	rs := res.GetSpeculative()
	if len(rs) != 6 || len(pack) == 0 {
		t.Fatalf("results %v, %d pack bytes", rs, len(pack))
	}
	c0, c1, c2 := rs[0].GetCommitId(), rs[1].GetCommitId(), rs[2].GetCommitId()
	switch {
	case rs[0].GetSkipped() || rs[1].GetSkipped() || rs[2].GetSkipped():
		t.Fatalf("a clean entry was skipped: %v", rs)
	case !rs[3].GetSkipped() || len(rs[3].GetConflicts()) != 1 || string(rs[3].GetConflicts()[0].GetPath()) != "DOCS.md" || rs[3].GetCommitId() != c2:
		t.Fatalf("conflicting entry = %v", rs[3])
	case !rs[4].GetUpToDate() || rs[4].GetCommitId() != c2:
		t.Fatalf("up-to-date entry = %v", rs[4])
	case !rs[5].GetSkipped() || !strings.Contains(rs[5].GetReason(), "not a fast-forward") || rs[5].GetCommitId() != c2:
		t.Fatalf("fast-forward entry = %v", rs[5])
	case res.GetCommitId() != c2:
		t.Fatalf("stack tip = %s, want %s", res.GetCommitId(), c2)
	}
	// Published: every entry with a ref that wasn't skipped, all new refs.
	var names []string
	for _, c := range res.GetChanges() {
		if c.GetOldTarget() != "" {
			t.Fatalf("change %v has an old target", c)
		}
		names = append(names, strings.TrimPrefix(c.GetName(), q("")))
	}
	if strings.Join(names, ",") != "0,1,2,4" {
		t.Fatalf("published %v", names)
	}
	f.land(res, pack)

	// The stack's shape: a merge commit, a squash on it, a rebased commit on that.
	if got := git(t, f.work, "rev-parse", c0+"^1", c0+"^2"); got != base+"\n"+pr1 {
		t.Fatalf("c0 parents = %s", got)
	}
	if got := git(t, f.work, "log", "-1", "--format=%P|%an|%cn|%s", c1); got != c0+"|Ada|Bob|Squashed "+pr2+" into main" {
		t.Fatalf("c1 = %s", got)
	}
	if got := git(t, f.work, "log", "-1", "--format=%P|%an|%cn|%s", c2); got != c1+"|Ada|Bob|pr3" {
		t.Fatalf("c2 = %s", got)
	}
	if got := git(t, f.work, "log", "-1", "--format=%s", c0); got != "Merge #1" {
		t.Fatalf("c0 message = %s", got)
	}
	if got := git(t, f.work, "ls-tree", "--name-only", c2); got != "DOCS.md\na.txt\nb.txt\nb2.txt\nbin.dat\nsrc" {
		t.Fatalf("c2 tree:\n%s", got)
	}
	if got := git(t, f.work, "show", c2+":DOCS.md"); got != "hello, three" {
		t.Fatalf("c2 DOCS.md = %q", got)
	}
	if rs[2].GetTreeId() != git(t, f.work, "rev-parse", c2+"^{tree}") {
		t.Fatalf("tree id %s", rs[2].GetTreeId())
	}

	// Landing the passing prefix (here: up to c1) is one UpdateRefs: a fast-forward of main,
	// and the batch's refs deleted, with nothing new to send.
	land, lpack, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_UpdateRefs{UpdateRefs: &gitv1.UpdateRefsRequest{Changes: []*gitv1.RefChange{
		{Name: "refs/heads/main", OldTarget: base, NewTarget: c1},
		{Name: q("0"), OldTarget: c0}, {Name: q("1"), OldTarget: c1}, {Name: q("2"), OldTarget: c2}, {Name: q("4"), OldTarget: c2},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(lpack) != 0 || len(land.GetChanges()) != 5 {
		t.Fatalf("landing = %v, %d pack bytes", land, len(lpack))
	}

	// A moved target, or a candidate ref that exists, is ABORTED.
	_, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: f.ids["second"], Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: pr1}}})
	wantCode(t, err, codes.Aborted)
	_, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: pr1, Ref: q("0")}}})
	wantCode(t, err, codes.Aborted)

	// A dry run publishes nothing and still reports the stack.
	res, pack, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: pr3}, {Source: pr4}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetChanges()) != 0 || len(pack) != 0 || res.GetSpeculative()[0].GetSkipped() || !res.GetSpeculative()[1].GetSkipped() {
		t.Fatalf("dry run = %v, %d pack bytes", res, len(pack))
	}

	// Candidates go only where the forge writes; sources must be reachable.
	for _, ref := range []string{"refs/heads/mq", "refs/pull/3/head", "refs/merge-queue/", "refs/pull/0/merge"} {
		_, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
			Entries: []*gitv1.SpeculativeEntry{{Source: pr1, Ref: ref}}})
		wantCode(t, err, codes.InvalidArgument)
	}
	// A pull request's merge ref: created, then moved with its old target.
	res, pack, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: pr1, Ref: "refs/pull/3/merge"}}})
	if err != nil {
		t.Fatalf("refs/pull/3/merge: %v", err)
	}
	f.land(res, pack)
	merge1 := res.GetCommitId()
	_, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: pr2, Ref: "refs/pull/3/merge"}}})
	wantCode(t, err, codes.Aborted) // exists
	res, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: pr2, Ref: "refs/pull/3/merge", RefOldTarget: merge1}}})
	if err != nil || len(res.GetChanges()) != 1 || res.GetChanges()[0].GetOldTarget() != merge1 {
		t.Fatalf("moving refs/pull/3/merge = %v, %v", res, err)
	}
	_, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: f.ids["orphan"]}}})
	wantCode(t, err, codes.NotFound)
	_, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: make([]*gitv1.SpeculativeEntry, maxBatch+1)})
	wantCode(t, err, codes.InvalidArgument)
	_, _, err = f.speculative(&gitv1.SpeculativeMergeRequest{TargetBranch: "main", ExpectedTarget: base, Committer: bob,
		Entries: []*gitv1.SpeculativeEntry{{Source: pr1, Ref: q("9")}, {Source: pr2, Ref: q("9")}}})
	wantCode(t, err, codes.InvalidArgument)
}
