package gitapi

import (
	"strings"
	"testing"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

// Hagane's three rebases (M6.P1): rebase with the tip's message amended, rebase-merge, and a
// pull request's head brought up to date with its base by rebase.
func TestRebaseModes(t *testing.T) {
	f := newFixture(t)
	merge := func(method gitv1.MergeMethod, target, expected, source string, msg string) *nodev1.ComputeResult {
		t.Helper()
		res, pack, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: &gitv1.MergeBranchRequest{
			TargetBranch: target, ExpectedTarget: expected, Source: source, Method: method, Committer: bob, Message: []byte(msg)}}})
		if err != nil {
			t.Fatal(err)
		}
		f.land(res, pack)
		return res
	}
	// feature (from second) has one commit main (at rename) lacks; give it a second.
	git(t, f.work, "checkout", "-q", "feature")
	write(t, f.work, "more.txt", "more\n")
	git(t, f.work, "add", "-A")
	git(t, f.work, "commit", "-q", "-m", "more")
	head := git(t, f.work, "rev-parse", "HEAD")
	git(t, f.work, "checkout", "-q", "main")
	git(t, f.work, "branch", "pr", head)
	git(t, f.work, "branch", "pr2", head)
	main := f.ids["rename"]

	// Rebase with a message: two commits replayed, the last one's message replaced.
	res := merge(gitv1.MergeMethod_MERGE_METHOD_REBASE, "main", main, "pr", "Feature (#7)\n")
	if got := git(t, f.work, "log", "--format=%s|%P", main+".."+res.GetCommitId()); !strings.HasPrefix(got, "Feature (#7)|") ||
		!strings.HasSuffix(got, "feature|"+main) || strings.Count(got, "\n") != 1 {
		t.Fatalf("rebase with a message:\n%s", got)
	}
	main = res.GetCommitId()

	// Rebase onto source: pr2 (the head) brought up to date with main (the base).
	res = merge(gitv1.MergeMethod_MERGE_METHOD_REBASE_ONTO_SOURCE, "pr2", head, "main", "")
	if got := git(t, f.work, "rev-parse", "refs/heads/pr2"); got != res.GetCommitId() {
		t.Fatalf("pr2 = %s, want %s", got, res.GetCommitId())
	}
	if got := git(t, f.work, "log", "--format=%s", main+".."+res.GetCommitId()); got != "more\nfeature" {
		t.Fatalf("pr2 since main:\n%s", got)
	}
	if git(t, f.work, "merge-base", main, res.GetCommitId()) != main {
		t.Fatal("pr2 isn't on main")
	}
	// Already up to date: nothing to write.
	again, _, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: &gitv1.MergeBranchRequest{
		TargetBranch: "pr2", ExpectedTarget: res.GetCommitId(), Source: "main", Method: gitv1.MergeMethod_MERGE_METHOD_REBASE_ONTO_SOURCE, Committer: bob}}})
	if err != nil || len(again.GetChanges()) != 0 {
		t.Fatalf("an up-to-date rebase onto source: %v %v", again, err)
	}

	// Rebase-merge: a new commit on pr2 replayed onto main, then a merge commit of the two.
	git(t, f.work, "checkout", "-q", "pr2")
	write(t, f.work, "last.txt", "last\n")
	git(t, f.work, "add", "-A")
	git(t, f.work, "commit", "-q", "-m", "last")
	git(t, f.work, "checkout", "-q", "main")
	git(t, f.work, "commit", "-q", "--allow-empty", "-m", "base moved")
	moved := git(t, f.work, "rev-parse", "HEAD")
	res = merge(gitv1.MergeMethod_MERGE_METHOD_REBASE_MERGE, "main", moved, "pr2", "")
	parents := strings.Fields(git(t, f.work, "log", "-1", "--format=%P", res.GetCommitId()))
	if len(parents) != 2 || parents[0] != moved {
		t.Fatalf("rebase-merge parents %v", parents)
	}
	if got := git(t, f.work, "log", "--format=%s", moved+".."+parents[1]); got != "last\nmore\nfeature" {
		t.Fatalf("replayed side:\n%s", got)
	}
	if git(t, f.work, "rev-parse", parents[1]+"~3") != moved {
		t.Fatal("the replayed side isn't on the moved base")
	}
	if git(t, f.work, "rev-parse", res.GetCommitId()+"^{tree}") != git(t, f.work, "rev-parse", parents[1]+"^{tree}") {
		t.Fatal("the merge's tree isn't the replayed tip's")
	}
}
