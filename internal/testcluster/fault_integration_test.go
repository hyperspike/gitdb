//go:build integration && failpoints

package testcluster

import (
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

func rule(t *testing.T, scope, name, action string) failpoint.Rule {
	t.Helper()
	a, err := failpoint.ParseAction(action)
	if err != nil {
		t.Fatal(err)
	}
	return failpoint.Rule{Scope: scope, Name: name, Action: a}
}

// pushSetup seeds acme/api and returns a client, a writer's URL and a work tree with one commit.
func pushSetup(t *testing.T, c *Cluster) (*gitClient, string, string) {
	c.Seed("acme/api", false)
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	return g, c.RepoURL(0, "acme/api", c.Token("alice", "acme", "write")), src
}

func pgRefs(t *testing.T, c *Cluster) map[string]string {
	t.Helper()
	rows, err := c.DB.Super.Query(tctx(t), `SELECT name, encode(target, 'hex') FROM refs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var n, v string
		if err := rows.Scan(&n, &v); err != nil {
			t.Fatal(err)
		}
		out[n] = v
	}
	return out
}

func txnStates(t *testing.T, c *Cluster) map[string]int {
	t.Helper()
	rows, err := c.DB.Super.Query(tctx(t), `SELECT state, count(*) FROM txns GROUP BY state`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			t.Fatal(err)
		}
		out[s] = n
	}
	return out
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// F2: one node dies during Prepare. The push succeeds on the other two.
func TestF2OneNodeDiesDuringPrepare(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	c.Failpoints(rule(t, "n2", failpoint.NodeBulkRPC, "crash"))
	out := g.run(src, "push", "--progress", u, "main")
	if !strings.Contains(out, "replicated 2/3") {
		t.Errorf("progress didn't report 2/3:\n%s", out)
	}
	if c.Crashes("n2") != 1 {
		t.Fatalf("n2 crashes = %d", c.Crashes("n2"))
	}
	head := g.run(src, "rev-parse", "HEAD")
	if got := pgRefs(t, c)["refs/heads/main"]; got != head {
		t.Fatalf("PG main = %q, want %s", got, head)
	}
	if s := txnStates(t, c); s["committed"] != 1 {
		t.Fatalf("txns: %v", s)
	}
	dst := t.TempDir()
	g.run(dst, "clone", "-q", u, ".")
	if got := g.run(dst, "rev-parse", "HEAD"); got != head {
		t.Fatalf("clone HEAD %s, want %s", got, head)
	}
	failpoint.Reset()
	c.Restart("n2")
}

// F3: two nodes die during Prepare. The client gets a retryable error and nothing commits;
// once the nodes are back, the same push goes through.
func TestF3TwoNodesDieDuringPrepare(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	c.Failpoints(rule(t, "n2", failpoint.NodeBulkRPC, "crash"))
	c.Failpoints(rule(t, "n3", failpoint.NodeBulkRPC, "crash"))
	out, err := g.try(src, "push", u, "main")
	if err == nil || !strings.Contains(out, "retry the push") {
		t.Fatalf("push with 2 nodes dead: err=%v\n%s", err, out)
	}
	if refs := pgRefs(t, c); len(refs) != 0 {
		t.Fatalf("refs after failed push: %v", refs)
	}
	eventually(t, "txn aborted", func() bool { s := txnStates(t, c); return s["aborted"] == 1 && len(s) == 1 })
	failpoint.Reset()
	c.Restart("n2")
	c.Restart("n3")
	g.run(src, "push", "-q", u, "main")
}

// F33: the CAS runs without the repo's org context. The push fails as an internal error,
// never as "stale info", and no ref changes.
func TestF33CommitWithoutOrgContext(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	before := pgRefs(t, c)
	g.commit(src, "a", "2")
	c.Failpoints(rule(t, "r1", failpoint.RouterCommitNoOrg, "error"))
	out, err := g.try(src, "push", u, "main")
	if err == nil || !strings.Contains(out, "internal error") || strings.Contains(out, "stale") {
		t.Fatalf("push without org context: err=%v\n%s", err, out)
	}
	if after := pgRefs(t, c); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("refs changed: %v -> %v", before, after)
	}
	eventually(t, "txn aborted", func() bool { return txnStates(t, c)["aborted"] == 1 })
	failpoint.Reset()
	g.run(src, "push", "-q", u, "main")
}

// F1: the client disconnects at 10%, 50% and 99% of the pack. Nothing commits, the txn is
// aborted, and every node's incoming/ is emptied.
func TestF1ClientDisconnectsMidStream(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	blob := make([]byte, 4<<20)
	_, _ = rand.Read(blob)
	if err := os.WriteFile(filepath.Join(src, "big"), blob, 0o600); err != nil {
		t.Fatal(err)
	}
	g.run(src, "add", "big")
	head := g.commit(src, "big", "1")
	pack, err := g.git.Output(tctx(t), gitexec.Cmd{Dir: src, Args: []string{"pack-objects", "--revs", "--stdout", "-q"}, Stdin: strings.NewReader(head + "\n")})
	if err != nil {
		t.Fatal(err)
	}
	for i, frac := range []float64{0.10, 0.50, 0.99} {
		cmd := pkt(zero+" "+head+" refs/heads/main\x00report-status side-band-64k\n") + "0000"
		abortedPush(t, u, cmd, pack[:int(float64(len(pack))*frac)])
		eventually(t, "txn aborted", func() bool { return txnStates(t, c)["aborted"] == i+1 })
	}
	if refs := pgRefs(t, c); len(refs) != 0 {
		t.Fatalf("refs after disconnects: %v", refs)
	}
	for _, id := range c.Nodes() {
		eventually(t, string(id)+" incoming/ empty", func() bool {
			ents, err := os.ReadDir(filepath.Join(c.DataDir(id), "incoming"))
			return (err == nil || os.IsNotExist(err)) && len(ents) == 0
		})
	}
	g.run(src, "push", "-q", u, "main")
}

// abortedPush sends a receive-pack request whose body breaks off after partial.
func abortedPush(t *testing.T, rawURL, commands string, partial []byte) {
	t.Helper()
	pu, err := url.Parse(rawURL + "/git-receive-pack")
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := pu.User.Password()
	pu.User = nil
	r, w := io.Pipe()
	req, err := http.NewRequestWithContext(tctx(t), http.MethodPost, pu.String(), r)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("git", pw)
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	go func() {
		_, _ = io.WriteString(w, commands)
		_, _ = w.Write(partial)
		time.Sleep(200 * time.Millisecond) // let the tee get going before the hang-up
		_ = w.CloseWithError(io.ErrUnexpectedEOF)
	}()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

// F10: two routers push the same ref concurrently. Exactly one wins each round, and PG's ref
// is the winner's commit.
func TestF10RoutersRaceSameRef(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 2})
	g, u0, src := pushSetup(t, c)
	g.run(src, "push", "-q", u0, "main")
	tok := strings.TrimPrefix(strings.SplitN(strings.TrimPrefix(u0, "http://git:"), "@", 2)[0], "")
	urls := []string{u0, c.RepoURL(1, "acme/api", tok)}
	trees := []string{t.TempDir(), t.TempDir()}
	for i, d := range trees {
		g.run(d, "clone", "-q", urls[i], ".")
	}
	for round := range 10 {
		var heads [2]string
		errs := make([]error, 2)
		outs := make([]string, 2)
		for i, d := range trees {
			g.run(d, "fetch", "-q", "origin")
			g.run(d, "reset", "-q", "--hard", "origin/main")
			heads[i] = g.commit(d, "r", fmt.Sprintf("%d-%d", round, i))
		}
		var wg sync.WaitGroup
		for i, d := range trees {
			wg.Go(func() { outs[i], errs[i] = g.try(d, "push", "origin", "main") })
		}
		wg.Wait()
		won := -1
		for i := range 2 {
			if errs[i] == nil {
				if won != -1 {
					t.Fatalf("round %d: both pushes succeeded", round)
				}
				won = i
			} else if !strings.Contains(outs[i], "fetch first") && !strings.Contains(outs[i], "stale info") && !strings.Contains(outs[i], "rejected") {
				t.Fatalf("round %d: loser's error:\n%s", round, outs[i])
			}
		}
		if won == -1 {
			t.Fatalf("round %d: neither push succeeded:\n%s\n%s", round, outs[0], outs[1])
		}
		if got := pgRefs(t, c)["refs/heads/main"]; got != heads[won] { // #nosec G602 -- won is 0 or 1
			t.Fatalf("round %d: PG main %s, winner pushed %s", round, got, heads[won])
		}
	}
}

// F25: with a small tee budget and the nodes slowed, concurrent pushes past admission_wait get
// a retryable error; the rest succeed, and every chunk is returned.
func TestF25TeeBudgetExhausted(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{
		"GITDB_BULK_STREAM_WINDOW=64KiB", "GITDB_BULK_CONN_WINDOW=64KiB", "GITDB_BULK_CHUNK_SIZE=256KiB", "GITDB_TEE_REPLICA_BUFFER=1MiB", "GITDB_TEE_BUFFER_BUDGET=2MiB", "GITDB_ADMISSION_WAIT=50ms", "GITDB_TEE_DROP_AFTER=1s",
	}})
	g, u, _ := pushSetup(t, c)
	c.Failpoints(rule(t, "", failpoint.NodeBulkRPC, "delay(500ms)"))
	const n = 16
	trees := make([]string, n)
	for i := range trees {
		trees[i] = t.TempDir()
		g.run(trees[i], "init", "-q")
		blob := make([]byte, 2<<20)
		_, _ = rand.Read(blob)
		if err := os.WriteFile(filepath.Join(trees[i], "blob"), blob, 0o600); err != nil {
			t.Fatal(err)
		}
		g.run(trees[i], "add", "blob")
		g.commit(trees[i], "blob", "x")
	}
	outs := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, d := range trees {
		wg.Go(func() { outs[i], errs[i] = g.try(d, "push", u, fmt.Sprintf("main:refs/heads/b%d", i)) })
	}
	wg.Wait()
	ok, busy := 0, 0
	for i := range n {
		switch {
		case errs[i] == nil:
			ok++
		case strings.Contains(outs[i], "retry the push"):
			// "router busy" for admission or a budget stall; under load, a replica dropped
			// for a full buffer can also cost the quorum. Both are retryable.
			busy++
		default:
			t.Errorf("push %d failed unexpectedly:\n%s", i, outs[i])
		}
	}
	if ok == 0 || busy == 0 {
		t.Fatalf("ok=%d busy=%d; want both", ok, busy)
	}
	if refs := pgRefs(t, c); len(refs) != ok {
		t.Fatalf("%d refs for %d successful pushes", len(refs), ok)
	}
	eventually(t, "budget returned", func() bool {
		return c.Metric(0, "gitdb_tee_buffer_bytes_in_use") == 0 && c.Metric(0, "gitdb_tee_chunks_outstanding") == 0
	})
	t.Logf("F25: %d pushes admitted, %d refused for admission", ok, busy)
}

// F12 (M2.P1): the connection to PostgreSQL breaks around COMMIT. If the commit landed, the
// router finds the txn committed and the push succeeds; if not, the txn is fenced to aborted
// and the push fails without moving a ref. Either way every replica converges.
func TestF12CommitAckLost(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")

	// Committed, ack lost: success.
	want := g.commit(src, "a", "2")
	c.Failpoints(rule(t, "r1", failpoint.RouterCommitLostAck, "count(1):error(connection reset)"))
	g.run(src, "push", "-q", u, "main")
	if refs := pgRefs(t, c); refs["refs/heads/main"] != want {
		t.Fatalf("PG main = %s, want %s", refs["refs/heads/main"], want)
	}
	if s := txnStates(t, c); s["committed"] != 2 || s["aborted"] != 0 {
		t.Fatalf("txns %v", s)
	}
	eventually(t, "replicas applied", func() bool {
		for _, n := range c.Nodes() {
			if applied(t, c, n) != generation(t, c) {
				return false
			}
		}
		return true
	})

	// Lost before COMMIT: failure, no ref moved, txn aborted.
	before := pgRefs(t, c)
	g.commit(src, "a", "3")
	c.Failpoints(rule(t, "r1", failpoint.RouterCommitLostBefore, "count(1):error(connection reset)"))
	out, err := g.try(src, "push", u, "main")
	if err == nil || strings.Contains(out, "stale") {
		t.Fatalf("push with a lost commit: err=%v\n%s", err, out)
	}
	if after := pgRefs(t, c); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("refs changed: %v -> %v", before, after)
	}
	if s := txnStates(t, c); s["aborted"] != 1 {
		t.Fatalf("txns %v, want one aborted", s)
	}
	failpoint.Reset()
	g.run(src, "push", "-q", u, "main")
	c.Check(t)
}
