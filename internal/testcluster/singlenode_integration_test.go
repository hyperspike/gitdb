//go:build integration

package testcluster

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/transport"
)

// M5.S1: one node, the single-node profile. Pushes, clones and API reads work with one
// replica; the reconciler's loops run without warnings; adding two nodes and dropping the
// profile raises every repo to three replicas through healing, with pushes still landing.
func TestSingleNode(t *testing.T) {
	env := append(append([]string{}, reconcilerEnv...), "GITDB_PROFILE=single-node")
	c := New(t, Options{Nodes: 1, Routers: 1, Reconciler: true, Env: env})
	c.Seed("acme/api", false)
	alice := c.Token("alice", "acme", "write")
	g := newGitClient(t)
	u := c.RepoURL(0, "acme/api", alice)
	src := t.TempDir()
	g.run(src, "init", "-q")
	first := g.commit(src, "a", "1")
	if out := g.run(src, "push", "--progress", u, "main"); !strings.Contains(out, "replicated 1/1") {
		t.Errorf("push progress:\n%s", out)
	}
	dst := t.TempDir()
	g.run(dst, "clone", "-q", u, ".")
	if got := g.run(dst, "rev-parse", "HEAD"); got != first {
		t.Fatalf("clone HEAD = %s, want %s", got, first)
	}

	// The reconciler's loops find nothing to do and nothing to warn about.
	logs := len(c.logs.String())
	for range 20 {
		c.Clock().Advance(time.Second)
		time.Sleep(20 * time.Millisecond)
	}
	tick(t, c, time.Second, "the status gauges", func() bool { return c.ReconcilerMetric(0, "gitdb_single_replica_repos") == 1 })
	if n := c.ReconcilerMetric(0, "gitdb_repos_below_quorum"); n != 0 {
		t.Errorf("gitdb_repos_below_quorum = %v", n)
	}
	warn := regexp.MustCompile(`level=(WARN|ERROR) .*service=gitdb-reconciler`)
	if w := warn.FindAllString(c.logs.String()[logs:], -1); len(w) > 0 {
		t.Errorf("reconciler warned with one node:\n%s", strings.Join(w, "\n"))
	}

	// Leaving single-node mode: two more nodes, the profile dropped from the reconciler and
	// the router; healing places and seeds the new replicas.
	c.startNode("n2", true)
	c.startNode("n3", true)
	c.RefreshRegistries()
	c.opts.Env = slices.DeleteFunc(c.opts.Env, func(s string) bool { return s == "GITDB_PROFILE=single-node" })
	c.KillReconciler(0)
	c.StartReconciler()
	tick(t, c, time.Second, "three healthy replicas", func() bool {
		s := replicaStates(t, c)
		return s["n1"] == "healthy@1/1" && s["n2"] == "healthy@1/1" && s["n3"] == "healthy@1/1"
	})
	tick(t, c, time.Second, "gitdb_single_replica_repos to clear", func() bool {
		return c.ReconcilerMetric(1, "gitdb_single_replica_repos") == 0
	})
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	eventually(t, "every replica to apply the push", func() bool {
		s := replicaStates(t, c)
		for _, id := range []transport.NodeID{"n1", "n2", "n3"} {
			if s[string(id)] != "healthy@2/2" {
				return false
			}
		}
		return true
	})
}
