//go:build integration

package testcluster

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/transport"
)

// wipe stands in for a lost disk: the node's data directory is replaced by an empty one.
func wipe(t *testing.T, c *Cluster, id transport.NodeID) {
	t.Helper()
	dir := c.DataDir(id)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
}

func randomText(n int) string {
	b := make([]byte, n/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// F13: one node's disk is lost. On restart it finds none of the repos PostgreSQL says it
// holds and refuses to start, rather than serve empty replicas that PostgreSQL calls current
// and the heal loop would never repair. It is marked dead and the reconciler re-replicates
// every repo, under-replicated ones first; the time it takes is logged against repo count
// and size (real numbers come from the M2 benchmark hardware). Once its replicas are retired
// the node starts again, empty.
func TestF13DiskLoss(t *testing.T) {
	const repos = 8
	c := New(t, Options{Nodes: 4, Routers: 1, Reconciler: true,
		Env: append(reconcilerEnv, "GITDB_HEARTBEAT_TTL=2s", "GITDB_DEAD_AFTER=1s")})
	// Heartbeats tick on the fake clock and age on PostgreSQL's; keep them fresh while the
	// pushes take longer than heartbeat_ttl.
	stop := make(chan struct{})
	ticking := make(chan struct{})
	go func() {
		defer close(ticking)
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
				c.Clock().Advance(500 * time.Millisecond)
			}
		}
	}()
	g := newGitClient(t)
	for i := range repos {
		c.SeedOn(fmt.Sprintf("acme/r%d", i), false, "n1", "n2", "n3")
	}
	tok := c.Token("alice", "acme", "write")
	var bytes int
	for i := range repos {
		path := fmt.Sprintf("acme/r%d", i)
		src := t.TempDir()
		g.run(src, "init", "-q")
		for j := range i + 1 {
			body := randomText(32 << 10 * (i + 1))
			bytes += len(body)
			g.commit(src, fmt.Sprintf("f%d", j), body)
		}
		g.run(src, "push", "-q", c.RepoURL(0, path, tok), "main")
	}
	eventually(t, "n3 to apply every push", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas r JOIN repos p ON p.id = r.repo_id
			WHERE r.node_id = 'n3' AND r.applied_generation = p.generation`) == repos
	})
	close(stop)
	<-ticking

	c.Kill("n3")
	wipe(t, c, "n3")
	if err := c.TryRestart("n3"); err == nil || !strings.Contains(err.Error(), "data directory lost") {
		t.Fatalf("restart on a wiped disk: %v, want a refusal", err)
	}
	start := time.Now()
	tick(t, c, time.Second, "every repo re-replicated to n4", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas r JOIN repos p ON p.id = r.repo_id
			WHERE r.node_id = 'n4' AND r.state = 'healthy' AND r.applied_generation = p.generation`) == repos
	})
	t.Logf("F13: re-replicated %d repos (%d KiB of content) in %v", repos, bytes>>10, time.Since(start).Round(time.Millisecond))
	eventually(t, "n3's replicas retired", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE node_id = 'n3' AND state <> 'removing'`) == 0
	})
	if err := c.TryRestart("n3"); err != nil {
		t.Fatalf("restart once n3's replicas are retired: %v", err)
	}
	clone := t.TempDir()
	g.run(clone, "clone", "-q", c.RepoURL(0, "acme/r7", tok), ".")
	if _, err := os.Stat(node.RepoPath(c.DataDir("n3"), c.pathID(t, "acme/r7"))); !os.IsNotExist(err) {
		t.Fatalf("n3 holds acme/r7 again: %v", err)
	}
}

// F14, the documented limit (design §12): with RF 3 and write quorum 2, a push promoted on two
// nodes whose disks are both lost before the third heals is gone. Per-repo write_quorum = 3
// closes the window: the same push is refused while the third replica can't take it.
func TestF14DocumentedLimit(t *testing.T) {
	t.Run("quorum 2 loses the push", func(t *testing.T) {
		c := New(t, Options{Nodes: 3, Routers: 1})
		g, u, src := pushSetup(t, c)
		g.run(src, "push", "-q", u, "main")
		c.Failpoints(rule(t, "n3", failpoint.NodeBulkRPC, "error(down)"))
		lost := g.commit(src, "b", "2")
		g.run(src, "push", "-q", u, "main") // acknowledged with n1 and n2
		c.Failpoints(rule(t, "n3", failpoint.NodeBulkRPC, "off"))
		if pgRefs(t, c)["refs/heads/main"] != lost {
			t.Fatal("the push didn't commit")
		}
		for _, id := range []transport.NodeID{"n1", "n2"} {
			c.Kill(id)
			wipe(t, c, id)
		}
		// n3 can't heal: nobody has the objects. The ref in PostgreSQL names a commit no
		// replica holds, which is exactly the loss this row documents.
		_, err := c.Client(0, "n3").Heal(tctx(t), repoID(t, c), transport.Generation(generation(t, c)), "n1")
		if err == nil {
			t.Fatal("n3 healed with both promoting nodes gone")
		}
		if _, err := g.try(node.RepoPath(c.DataDir("n3"), repoID(t, c)), "cat-file", "-e", lost); err == nil {
			t.Fatal("n3 has the lost commit")
		}
		r, err := c.CheckReport(tctx(t), true)
		if err != nil {
			t.Fatal(err)
		}
		if r.OK() || !strings.Contains(r.String(), "I1") {
			t.Fatalf("the invariant checker didn't report the lost push: %s", r)
		}
		c.SkipFinalCheck()
	})
	t.Run("write_quorum 3 refuses it instead", func(t *testing.T) {
		c := New(t, Options{Nodes: 3, Routers: 1})
		g, u, src := pushSetup(t, c)
		g.run(src, "push", "-q", u, "main")
		if _, err := c.DB.Super.Exec(tctx(t), `UPDATE repos SET write_quorum = 3`); err != nil {
			t.Fatal(err)
		}
		c.Failpoints(rule(t, "n3", failpoint.NodeBulkRPC, "error(down)"))
		before := pgRefs(t, c)["refs/heads/main"]
		g.commit(src, "b", "2")
		if out, err := g.try(src, "push", "-q", u, "main"); err == nil {
			t.Fatalf("push accepted with one of three replicas down and write_quorum 3:\n%s", out)
		}
		if pgRefs(t, c)["refs/heads/main"] != before {
			t.Fatal("the refused push committed")
		}
		c.Failpoints(rule(t, "n3", failpoint.NodeBulkRPC, "off"))
		eventually(t, "the push to go through with n3 back", func() bool {
			_, err := g.try(src, "push", "-q", u, "main")
			return err == nil
		})
	})
}
