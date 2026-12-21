//go:build integration

package testcluster

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/node"
)

// M4.B5, history-rewrite erasure (design §11.10): after a force-push that drops a commit,
// the commit is pruned from every replica after prune_grace, and its bundles leave the
// bucket once backup_retention has passed: a consolidating full is taken after
// backup_full_interval, and the old chain expires behind it.
func TestHistoryRewriteErasure(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true,
		// The bounds scaled down, so the fake clock has hours rather than weeks to advance.
		Env: append([]string{"GITDB_PRUNE_GRACE=1s", "GITDB_BACKUP_FULL_INTERVAL=3h", "GITDB_BACKUP_RETENTION=6h", "GITDB_DELETE_GRACE=6h"}, reconcilerEnv...)})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	pii := g.commit(src, "contact.txt", "jane doe, 1 main st")
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	backups := func(q string) int {
		return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1 `+q, int64(repo))
	}
	tick(t, c, time.Minute, "the first backup", func() bool { return backups("") == 1 })
	var oldKey string
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT object_key FROM backups WHERE repo_id = $1`, int64(repo)).Scan(&oldKey); err != nil {
		t.Fatal(err)
	}

	// The rewrite.
	g.run(src, "reset", "-q", "--hard", "HEAD~1")
	g.commit(src, "contact.txt", "redacted")
	g.run(src, "push", "-q", "-f", u, "main")
	tick(t, c, time.Hour, "the incremental after the rewrite", func() bool { return backups("") == 2 })

	// Live systems: gone from every replica after prune_grace. The hourly geometric repacks the
	// ticks above ran can rewrite the old commit's pack, with a fresh mtime, after the push; so
	// the weekly maintenance runs until a pass finds it older than prune_grace on each replica.
	time.Sleep(1100 * time.Millisecond)
	held := func() []string {
		var on []string
		for _, id := range c.Nodes() {
			if _, err := g.try(node.RepoPath(c.DataDir(id), repo), "cat-file", "-e", pii); err == nil {
				on = append(on, string(id))
			}
		}
		return on
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET maintained_at = now() - interval '8 days'`); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the weekly maintenance to visit every replica", func() bool {
			c.Clock().Advance(time.Minute)
			return c.count(t, `SELECT count(*) FROM replicas WHERE maintained_at < now() - interval '1 day'`) == 0
		})
		on := held()
		if len(on) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v still hold the rewritten commit %s", on, pii)
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Backups: a consolidating full after backup_full_interval, then the old chain expires
	// once that full is older than backup_retention.
	tick(t, c, 30*time.Minute, "the old chain to expire", func() bool {
		return backups("") == 1 && backups("AND kind = 'full' AND generation = 3") == 1
	})
	keys, err := c.Objects().List(tctx(t), fmt.Sprintf("repos/%d/", repo))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Errorf("bucket holds %v, want the consolidating full and its manifest", keys)
	}
	for _, k := range keys {
		if strings.HasPrefix(k, oldKey) {
			t.Errorf("bundle %s with the rewritten commit is still in the bucket", k)
		}
	}
	if n := c.ReconcilerMetric(0, "gitdb_backups_expired_total"); n != 2 {
		t.Errorf("gitdb_backups_expired_total = %v, want 2", n)
	}
	c.Check(t)
}
