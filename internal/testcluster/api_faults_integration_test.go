//go:build integration && failpoints

package testcluster

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/hyperspike/gitdb/internal/failpoint"
	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// apiWriteSetup pushes one commit to acme/api and returns it with a writer's token.
func apiWriteSetup(t *testing.T, c *Cluster) (*gitClient, string, string, string) {
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	return g, u, src, g.run(src, "rev-parse", "HEAD")
}

func editHeader(key, base string) *gitv1.CommitFilesHeader {
	return &gitv1.CommitFilesHeader{Header: wh("acme/api", key), Branch: "main", ExpectedTarget: base, Committer: bot,
		Message: []byte("edit"), Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("f.txt")}}}
}

// scratchLeft lists what is in any node's scratch dir.
func scratchLeft(c *Cluster) []string {
	var out []string
	for _, n := range c.Nodes() {
		ents, _ := os.ReadDir(filepath.Join(c.DataDir(n), "scratch"))
		for _, e := range ents {
			out = append(out, string(n)+"/"+e.Name())
		}
	}
	return out
}

// F36: the compute node dies after building the objects, before answering. Nothing was
// published; the router computes again on another replica and the write lands. (A write
// with contents, which the router streams rather than holds, fails retryably instead.)
func TestF36ComputeNodeDies(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src, base := apiWriteSetup(t, c)
	tok := c.Token("bob", "acme", "write")
	g.run(src, "checkout", "-q", "-b", "topic")
	g.commit(src, "t", "1")
	g.run(src, "push", "-q", u, "topic")
	c.Failpoints(rule(t, "", failpoint.NodeComputeAfterWrite, "count(1):crash"))
	cf, err := gitv1.NewOperationServiceClient(c.APIConn(0)).MergeBranch(bearer(tctx(t), tok), &gitv1.MergeBranchRequest{
		Header: wh("acme/api", ""), TargetBranch: "main", ExpectedTarget: base, Source: "topic",
		Method: gitv1.MergeMethod_MERGE_METHOD_SQUASH, Committer: bot})
	failpoint.Reset()
	if err != nil {
		t.Fatalf("write with one compute node lost: %v", err)
	}
	var crashed transport.NodeID
	for _, n := range c.Nodes() {
		if c.Crashes(n) == 1 {
			crashed = n
		}
	}
	if crashed == "" {
		t.Fatal("no compute node crashed")
	}
	c.Restart(crashed)
	if left := scratchLeft(c); len(left) != 0 {
		t.Fatalf("scratch left behind: %v", left)
	}
	dst := t.TempDir()
	g.run(dst, "clone", "-q", u, ".")
	if got := g.run(dst, "rev-parse", "HEAD"); got != cf.GetCommitId() {
		t.Fatalf("clone at %s, want %s", got, cf.GetCommitId())
	}
}

// F37: the router fails after the compute and before the push path. Nothing commits and no
// txn opens; the retry, with the same key, is a fresh write.
func TestF37RouterFailsAfterCompute(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	_, _, _, base := apiWriteSetup(t, c)
	tok := c.Token("bob", "acme", "write")
	before, txns := pgRefs(t, c), txnStates(t, c)
	c.Failpoints(rule(t, "r1", failpoint.RouterAPIAfterCompute, "error(boom)"))
	_, err := commitFiles(bearer(tctx(t), tok), c.APIConn(0), editHeader("k1", base), "x\n")
	failpoint.Reset()
	code(t, err, codes.Unavailable)
	if after := pgRefs(t, c); after["refs/heads/main"] != before["refs/heads/main"] {
		t.Fatalf("refs moved: %v", after)
	}
	if s := txnStates(t, c); len(s) != len(txns) || s["committed"] != txns["committed"] {
		t.Fatalf("txns %v -> %v", txns, s)
	}
	// The node may still be sending its pack when the router gives up: its scratch goes when
	// the cancelled stream unwinds.
	eventually(t, "scratch removed", func() bool { return len(scratchLeft(c)) == 0 })
	cf, err := commitFiles(bearer(tctx(t), tok), c.APIConn(0), editHeader("k1", base), "x\n")
	if err != nil || cf.GetHeader().GetAlreadyApplied() {
		t.Fatalf("retry = %v, %v", cf, err)
	}
}

// F38: the router dies between the quorum and the CAS (after Promote, as F5). The objects
// are on the replicas and referenced by nothing; the sweep aborts the txn; the caller's retry
// with its key commits.
func TestF38RouterDiesBeforeAPICommit(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: sweepEnv})
	_, _, _, base := apiWriteSetup(t, c)
	tok := c.Token("bob", "acme", "write")
	before := pgRefs(t, c)
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterPromote, "crash"))
	_, err := commitFiles(bearer(tctx(t), tok), c.APIConn(0), editHeader("k2", base), "x\n")
	failpoint.Reset()
	code(t, err, codes.Unavailable)
	tick(t, c, time.Second, "promoted txn aborted", func() bool {
		s := txnStates(t, c)
		return s["promoted"] == 0 && s["preparing"] == 0
	})
	if after := pgRefs(t, c); after["refs/heads/main"] != before["refs/heads/main"] {
		t.Fatalf("refs moved: %v", after)
	}
	cf, err := commitFiles(bearer(tctx(t), tok), c.APIConn(0), editHeader("k2", base), "x\n")
	if err != nil || cf.GetHeader().GetAlreadyApplied() {
		t.Fatalf("retry = %v, %v", cf, err)
	}
	if got := pgRefs(t, c)["refs/heads/main"]; got != cf.GetCommitId() {
		t.Fatalf("PG main %s, want %s", got, cf.GetCommitId())
	}
}

// F39: a push lands while an API write on the same ref is between compute and CAS. The
// write fails on its old target (ABORTED) and the push's ref stands.
func TestF39APIWriteLosesToPush(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src, base := apiWriteSetup(t, c)
	tok := c.Token("bob", "acme", "write")
	c.Failpoints(rule(t, "r1", failpoint.RouterAPIAfterCompute, "delay(1500ms)"))
	errc := make(chan error, 1)
	go func() {
		_, err := commitFiles(bearer(tctx(t), tok), c.APIConn(0), editHeader("", base), "x\n")
		errc <- err
	}()
	time.Sleep(500 * time.Millisecond)
	pushed := g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	err := <-errc
	failpoint.Reset()
	code(t, err, codes.Aborted)
	if got := pgRefs(t, c)["refs/heads/main"]; got != pushed {
		t.Fatalf("PG main %s, want the push's %s", got, pushed)
	}
}
