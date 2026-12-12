//go:build integration

package testcluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

func (c *Cluster) replicaNodes(t *testing.T, path string) []string {
	t.Helper()
	rows, err := c.DB.Super.Query(tctx(t), `SELECT rp.node_id FROM replicas rp JOIN repos r ON r.id = rp.repo_id
		WHERE r.path = $1 AND r.deleted_at IS NULL ORDER BY rp.node_id`, path)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func (c *Cluster) pathID(t *testing.T, path string) transport.RepoID {
	t.Helper()
	return transport.RepoID(c.count(t, `SELECT id FROM repos WHERE path = $1 AND deleted_at IS NULL`, path))
}

// M3.M2: forks share their upstream's objects through a pool on the upstream's replica set;
// the pool sync keeps every member's refs in the pool so its repack never drops what a fork
// reaches; detaching gives the fork its own copy. Forks of restricted repos stay in the org.
func TestForks(t *testing.T) {
	c := New(t, Options{Nodes: 4, Routers: 1, Reconciler: true, Env: []string{"GITDB_PRUNE_GRACE=1s"}})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("org", "create", "beta")
	admin.ok("repo", "create", "acme/api")
	admin.ok("repo", "create", "acme/vault")
	admin.ok("repo", "protect", "acme/vault", "restricted")
	admin.ok("user", "create", "dev")
	admin.ok("user", "create", "eve")
	admin.ok("grant", "add", "acme", "--principal", "dev", "--role", "admin")
	admin.ok("grant", "add", "beta", "--principal", "dev", "--role", "admin")
	admin.ok("grant", "add", "beta", "--principal", "eve", "--role", "admin")
	devTok, _ := admin.token("--for", "dev", "--expires", "7d")
	eveTok, _ := admin.token("--for", "eve", "--expires", "7d")
	dev, eve := newCLI(t, c.GitURL(0), devTok), newCLI(t, c.GitURL(0), eveTok)

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	for i := range 3 {
		g.commit(src, "f", string(rune('a'+i)))
	}
	first := g.run(src, "rev-list", "--max-parents=0", "HEAD")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", devTok), "main")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/vault", devTok), "main")
	upstreamTip := g.run(src, "rev-parse", "HEAD")

	// Rules: read access to the source, an org admin of the target, restricted stays home.
	eve.fails("40", "repo", "fork", "acme/api", "--to", "beta")
	dev.fails("400", "repo", "fork", "acme/vault", "--to", "beta")
	var vf struct {
		ProtectionLevel string `json:"protection_level"`
	}
	if err := json.Unmarshal([]byte(dev.ok("repo", "fork", "acme/vault", "--name", "vault-fork")), &vf); err != nil || vf.ProtectionLevel != "restricted" {
		t.Fatalf("fork of a restricted repo: %v %+v", err, vf)
	}

	// The fork lives on the pool's nodes, links to the pool, and has no objects of its own.
	dev.ok("repo", "fork", "acme/api", "--to", "beta")
	if up, fork := c.replicaNodes(t, "acme/api"), c.replicaNodes(t, "beta/api"); !slices.Equal(up, fork) {
		t.Fatalf("fork on %v, upstream on %v: the fork must be on the pool's nodes", fork, up)
	}
	forkID, upID := c.pathID(t, "beta/api"), c.pathID(t, "acme/api")
	pool := int64(c.count(t, `SELECT pool_id FROM repos WHERE path = 'beta/api'`))
	for _, n := range c.replicaNodes(t, "beta/api") {
		dir := node.RepoPath(c.DataDir(transport.NodeID(n)), forkID)
		if _, err := os.Stat(filepath.Join(dir, "objects", "info", "alternates")); err != nil {
			t.Fatalf("%s: fork not linked to its pool: %v", n, err)
		}
		if out := g.run(dir, "count-objects", "-v"); !strings.Contains(out, "count: 0") || !strings.Contains(out, "packs: 0") {
			t.Fatalf("%s: the fork copied objects it should borrow:\n%s", n, out)
		}
	}
	clone := t.TempDir()
	g.run(clone, "clone", "-q", c.RepoURL(0, "beta/api", devTok), ".")
	if got := g.run(clone, "rev-parse", "HEAD"); got != upstreamTip {
		t.Fatalf("fork HEAD %s, upstream %s", got, upstreamTip)
	}
	forkTip := g.commit(clone, "fork", "1")
	g.run(clone, "push", "-q", "origin", "main")
	c.Check(t) // I1/I2 on the fork count the pool's objects

	// The upstream rewinds; the pool sync keeps the fork's refs in the pool, so the pool's
	// weekly repack keeps what the fork reaches even past prune_grace.
	g.run(src, "reset", "-q", "--hard", first)
	g.run(src, "push", "-q", "-f", c.RepoURL(0, "acme/api", devTok), "main")
	time.Sleep(1100 * time.Millisecond)
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE pool_replicas SET synced_at = NULL, maintained_at = now() - interval '8 days'`); err != nil {
		t.Fatal(err)
	}
	poolRefs := func(n string) string {
		return g.run(node.PoolPath(c.DataDir(transport.NodeID(n)), pool), "for-each-ref", "--format=%(refname)")
	}
	eventually(t, "every pool replica to sync and repack", func() bool {
		c.Clock().Advance(time.Minute)
		return c.count(t, `SELECT count(*) FROM pool_replicas WHERE synced_at IS NULL OR maintained_at < now() - interval '1 day'`) == 0
	})
	for _, n := range c.replicaNodes(t, "beta/api") {
		refs := poolRefs(n)
		for _, id := range []transport.RepoID{upID, forkID} {
			if !strings.Contains(refs, "refs/members/"+jsonID(int64(id))+"/heads/main") {
				t.Fatalf("%s: pool lacks member %d's refs:\n%s", n, id, refs)
			}
		}
	}
	verify := t.TempDir()
	g.run(verify, "clone", "-q", c.RepoURL(0, "beta/api", devTok), ".")
	if got := g.run(verify, "rev-parse", "HEAD"); got != forkTip {
		t.Fatalf("fork HEAD %s after the pool repack, want %s", got, forkTip)
	}
	c.Check(t)

	// Detach: each replica copies what it borrowed and unlinks; the next sync drops its refs.
	dev.ok("repo", "detach", "beta/api")
	for _, n := range c.replicaNodes(t, "beta/api") {
		dir := node.RepoPath(c.DataDir(transport.NodeID(n)), forkID)
		if _, err := os.Stat(filepath.Join(dir, "objects", "info", "alternates")); !os.IsNotExist(err) {
			t.Fatalf("%s: still linked after detach: %v", n, err)
		}
	}
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE pool_replicas SET synced_at = NULL`); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool to drop the detached fork", func() bool {
		c.Clock().Advance(time.Minute)
		for _, n := range c.replicaNodes(t, "acme/api") {
			if strings.Contains(poolRefs(n), "refs/members/"+jsonID(int64(forkID))+"/") {
				return false
			}
		}
		return true
	})
	again := t.TempDir()
	g.run(again, "clone", "-q", c.RepoURL(0, "beta/api", devTok), ".")
	c.Check(t)
}
