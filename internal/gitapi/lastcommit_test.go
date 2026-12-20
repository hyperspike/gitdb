package gitapi

import (
	"testing"
	"time"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
)

// A merge that kept main's p but changed q itself (so it isn't TREESAME to either parent for
// {p, q}), whose discarded side changed p more recently than main did; then a later change
// to q. git log -1 -- p says m1, but one walk over {p, q} finds a1 first. The old check
// (any merge not reachable from every answer's parents) missed it: the merge is below q's
// answer, c. Found by Hagane spike 3.
func TestLastCommitAcrossDiscardingMerge(t *testing.T) {
	f := &fixture{t: t, work: t.TempDir(), ids: map[string]string{}, scratchDir: t.TempDir() + "/s"}
	w := f.work
	git(t, w, "init", "-q", "--initial-branch=main", ".")
	write(t, w, "p", "base\n")
	write(t, w, "q", "base\n")
	git(t, w, "add", "-A")
	git(t, w, "-c", "user.name=A", "commit", "-q", "-m", "base", "--date=1700000000 +0000")
	base := git(t, w, "rev-parse", "HEAD")
	write(t, w, "p", "main\n")
	git(t, w, "commit", "-q", "-am", "m1")
	m1 := git(t, w, "rev-parse", "HEAD")
	time.Sleep(1100 * time.Millisecond) // a1's committer date after m1's
	git(t, w, "checkout", "-q", "-b", "side", base)
	write(t, w, "p", "side\n")
	git(t, w, "commit", "-q", "-am", "a1")
	a1 := git(t, w, "rev-parse", "HEAD")
	git(t, w, "checkout", "-q", "main")
	git(t, w, "merge", "-q", "--no-commit", "-s", "ours", "side")
	write(t, w, "q", "evil\n")
	git(t, w, "add", "-A")
	git(t, w, "commit", "-q", "-m", "merge")
	write(t, w, "q", "later\n")
	git(t, w, "commit", "-q", "-am", "c")
	want := git(t, w, "log", "-1", "--format=%H", "--", "p")
	if want != m1 {
		t.Fatalf("setup: git log -1 -- p = %s, want m1 %s (a1 %s)", want, m1, a1)
	}
	f.serve()
	resp, err := gitv1.NewCommitServiceClient(f.conn).LastCommitForPaths(f.ctx, &gitv1.LastCommitForPathsRequest{Header: hdr(), Paths: [][]byte{[]byte("p"), []byte("q")}})
	if err != nil {
		t.Fatal(err)
	}
	for _, pc := range resp.GetCommits() {
		t.Logf("%s -> %s", pc.GetPath(), pc.GetCommit().GetSubject())
		if string(pc.GetPath()) == "p" && pc.GetCommit().GetId() != m1 {
			t.Errorf("p: got %s (%s), want m1", pc.GetCommit().GetId(), pc.GetCommit().GetSubject())
		}
	}
}
