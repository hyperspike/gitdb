package gitapi

import (
	"io"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// M6.P1, the reads a forge's pull requests need: the commits only a branch has
// (exclude_all_refs), patch ids that survive a rebase, merges that brought a commit into a
// branch, and reverse blame.
func TestPullRequestReads(t *testing.T) {
	f := newFixture(t)
	commits := gitv1.NewCommitServiceClient(f.conn)
	diffs := gitv1.NewDiffServiceClient(f.conn)

	// The commits only feature has: its own commit; with feature's own ref not kept, none.
	list := func(keep ...string) []string {
		t.Helper()
		r, err := commits.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(),
			Filter: &gitv1.CommitFilter{Revision: "feature", ExcludeAllRefs: true, KeepRefs: keep}})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range r.GetCommits() {
			ids = append(ids, c.GetId())
		}
		return ids
	}
	if got := list("refs/heads/feature"); len(got) != 1 || got[0] != f.ids["feature"] {
		t.Fatalf("feature's own commits = %v, want [%s]", got, f.ids["feature"])
	}
	if got := list("refs/heads/f*"); len(got) != 1 {
		t.Fatalf("with a glob = %v", got)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("with every ref excluded = %v", got)
	}
	// HEAD is no ref here: with main kept, main's own commits are there though HEAD is main.
	if r, err := commits.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(),
		Filter: &gitv1.CommitFilter{Revision: "main", ExcludeAllRefs: true, KeepRefs: []string{"refs/heads/main"}}}); err != nil || len(r.GetCommits()) != 1 || r.GetCommits()[0].GetId() != f.ids["rename"] {
		t.Fatalf("main's own commits = %v, %v", r, err)
	}
	if n, err := commits.CountCommits(f.ctx, &gitv1.CountCommitsRequest{Header: hdr(),
		Filter: &gitv1.CommitFilter{Revision: "feature", ExcludeAllRefs: true, KeepRefs: []string{"refs/heads/feature"}}}); err != nil || n.GetCount() != 1 {
		t.Fatalf("CountCommits = %v, %v", n, err)
	}
	_, err := commits.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(), Filter: &gitv1.CommitFilter{Revision: "feature", KeepRefs: []string{"refs/heads/feature"}}})
	wantCode(t, err, codes.InvalidArgument)
	_, err = commits.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(), Filter: &gitv1.CommitFilter{Revision: "feature", ExcludeAllRefs: true, KeepRefs: []string{"heads/feature"}}})
	wantCode(t, err, codes.InvalidArgument)

	// feature rebased onto main keeps its patch id; an amended change doesn't.
	git(t, f.work, "checkout", "-q", "-b", "rebased", f.ids["rename"])
	git(t, f.work, "cherry-pick", f.ids["feature"])
	rebased := git(t, f.work, "rev-parse", "HEAD")
	git(t, f.work, "checkout", "-q", "-b", "changed", f.ids["second"])
	write(t, f.work, "feature.txt", "y\n")
	git(t, f.work, "add", "-A")
	git(t, f.work, "commit", "-q", "-m", "feature")
	git(t, f.work, "checkout", "-q", "main")
	pid := func(base, head string) *gitv1.PatchIDResponse {
		t.Helper()
		r, err := diffs.PatchID(f.ctx, &gitv1.PatchIDRequest{Header: hdr(), Base: base, Head: head, MergeBase: true, PerCommit: true})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	orig, after, other := pid("main", "feature"), pid("main", "rebased"), pid("main", "changed")
	if orig.GetPatchId() == "" || orig.GetPatchId() != after.GetPatchId() || orig.GetPatchId() == other.GetPatchId() {
		t.Fatalf("patch ids: original %q, rebased %q, changed %q", orig.GetPatchId(), after.GetPatchId(), other.GetPatchId())
	}
	if orig.GetBaseId() != f.ids["second"] || after.GetBaseId() != f.ids["rename"] {
		t.Fatalf("merge bases: %s, %s", orig.GetBaseId(), after.GetBaseId())
	}
	if len(orig.GetCommits()) != 1 || len(after.GetCommits()) != 1 || orig.GetCommits()[0].GetCommitId() != f.ids["feature"] ||
		after.GetCommits()[0].GetCommitId() != rebased || orig.GetCommits()[0].GetPatchId() != after.GetCommits()[0].GetPatchId() {
		t.Fatalf("per-commit patch ids: %v / %v", orig.GetCommits(), after.GetCommits())
	}
	if r := pid("main", "main"); r.GetPatchId() != "" || len(r.GetCommits()) != 0 {
		t.Fatalf("an empty range: %v", r)
	}

	// Changed paths only: statuses and paths, no line counts.
	fl, err := diffs.FileList(f.ctx, &gitv1.FileListRequest{Header: hdr(), Base: f.ids["first"], Head: "main", PathsOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	full, err := diffs.FileList(f.ctx, &gitv1.FileListRequest{Header: hdr(), Base: f.ids["first"], Head: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fl.GetFiles()) == 0 || len(fl.GetFiles()) != len(full.GetFiles()) {
		t.Fatalf("paths only: %v, full: %v", fl.GetFiles(), full.GetFiles())
	}
	for i, x := range fl.GetFiles() {
		y := full.GetFiles()[i]
		if x.GetStatus() != y.GetStatus() || string(x.GetNewPath()) != string(y.GetNewPath()) || x.GetAdditions() != 0 || x.GetDeletions() != 0 {
			t.Fatalf("paths only file %d = %v, full %v", i, x, y)
		}
	}

	// Merged outside the forge: feature merged into main with a merge commit.
	anc := func(commit string) *gitv1.ListAncestryMergesResponse {
		t.Helper()
		r, err := commits.ListAncestryMerges(f.ctx, &gitv1.ListAncestryMergesRequest{Header: hdr(), Commit: commit, Branch: "main"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := anc("feature"); r.GetMerged() || len(r.GetMerges()) != 0 {
		t.Fatalf("before the merge: %v", r)
	}
	git(t, f.work, "merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	merge := git(t, f.work, "rev-parse", "HEAD")
	if r := anc("feature"); !r.GetMerged() || len(r.GetMerges()) != 1 || r.GetMerges()[0].GetId() != merge {
		t.Fatalf("after the merge: %v", r)
	}
	if r := anc(f.ids["rename"]); !r.GetMerged() || len(r.GetMerges()) != 1 {
		t.Fatalf("main's own commit: %v", r)
	}
	if r := anc(merge); !r.GetMerged() || len(r.GetMerges()) != 0 {
		t.Fatalf("the tip itself: %v", r)
	}
	_, err = commits.ListAncestryMerges(f.ctx, &gitv1.ListAncestryMergesRequest{Header: hdr(), Commit: "feature", Max: 1001})
	wantCode(t, err, codes.InvalidArgument)

	// Reverse blame: src/main.go at first has three lines. Its first two survive to main;
	// "func main() {}" was last there in first itself.
	bl := gitv1.NewBlameServiceClient(f.conn)
	st, err := bl.Blame(f.ctx, &gitv1.BlameRequest{Header: hdr(), Revision: f.ids["first"], Path: []byte("src/main.go"), ReverseUntil: "main"})
	if err != nil {
		t.Fatal(err)
	}
	byLine := map[int32]string{}
	for {
		m, err := st.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, rg := range m.GetRanges() {
			for i := range rg.GetCount() {
				byLine[rg.GetFirstLine()+i] = rg.GetCommitId()
			}
		}
	}
	if len(byLine) != 3 || byLine[1] == f.ids["first"] || byLine[2] == f.ids["first"] || byLine[3] != f.ids["first"] {
		t.Fatalf("reverse blame by line: %v (first %s)", byLine, f.ids["first"])
	}
	st, err = bl.Blame(f.ctx, &gitv1.BlameRequest{Header: hdr(), Revision: "main", Path: []byte("src/main.go"), ReverseUntil: f.ids["first"]})
	if err == nil {
		_, err = st.Recv()
	}
	wantCode(t, err, codes.InvalidArgument)
}
