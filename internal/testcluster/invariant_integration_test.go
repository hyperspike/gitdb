//go:build integration

package testcluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/transport"
)

type clusterClients struct{ c *Cluster }

func (cc clusterClients) Get(id transport.NodeID) (transport.NodeClient, error) {
	return cc.c.Client(0, id), nil
}

// M1.T5 through the nodes' RPCs, as gitdb-admin check --full runs it: clean after a push, then
// I1 and I2 catch a replica set that lost objects and a replica whose ref moved.
func TestInvariantsOverRPC(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	repo := c.Seed("acme/api", false)
	g, u := newGitClient(t), c.RepoURL(0, "acme/api", c.Token("alice", "acme", "write"))
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", u, "main")
	g.commit(src, "a", "2")
	g.run(src, "push", "-q", u, "main", "main:refs/heads/dev")
	// A push answers after the first Apply; the checker reads each replica's refs at its
	// applied generation, so let the others finish rather than race them.
	eventually(t, "every replica to apply", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas rp JOIN repos r ON r.id = rp.repo_id
			WHERE rp.applied_generation <> r.generation`) == 0
	})

	remote := invariant.Remote{Nodes: clusterClients{c}, Git: g.git, Scratch: t.TempDir()}
	env := invariant.Env{DB: c.DB.Super, Nodes: remote, Repo: int64(repo)}
	r, err := invariant.Run(tctx(t), env, invariant.LocalRefs, invariant.ObjectsOnQuorum)
	if err != nil || !r.OK() {
		t.Fatalf("after pushes: %s, %v", r, err)
	}

	// n1 and n2 lose their packs; n3 gets a ref PostgreSQL never committed.
	for _, id := range []transport.NodeID{"n1", "n2"} {
		packs, _ := filepath.Glob(filepath.Join(node.RepoPath(c.DataDir(id), repo), "objects", "pack", "*"))
		for _, p := range packs {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	n3 := node.RepoPath(c.DataDir("n3"), repo)
	first := g.run(src, "rev-parse", "HEAD~1")
	g.run(n3, "update-ref", "refs/heads/dev", first)

	r, err = invariant.Run(tctx(t), env, invariant.LocalRefs, invariant.ObjectsOnQuorum)
	if err != nil {
		t.Fatal(err)
	}
	s := r.String()
	if !strings.Contains(s, "I2-local-refs: repo") || !strings.Contains(s, "node n3") || !strings.Contains(s, "refs/heads/dev") ||
		!strings.Contains(s, "I1-objects-on-quorum") {
		t.Fatalf("want I1 and I2 violations, got:\n%s", s)
	}
	// Put things back so the cleanup check passes: n3 still has every object, so its packs
	// restore the others.
	g.run(n3, "update-ref", "refs/heads/dev", g.run(src, "rev-parse", "HEAD"))
	packs, _ := filepath.Glob(filepath.Join(n3, "objects", "pack", "*"))
	for _, id := range []transport.NodeID{"n1", "n2"} {
		for _, p := range packs {
			b, err := os.ReadFile(p) // #nosec G304 -- test reads its own node's pack
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(node.RepoPath(c.DataDir(id), repo), "objects", "pack", filepath.Base(p)), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
