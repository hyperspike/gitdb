//go:build integration

package testcluster

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// F17: the node crashes after uploading a bundle and before its manifest, the commit
// marker. The orphan is ignored (no row, so no restore sees it), the backup is retried on
// another attempt once the node is back, and the sweep deletes the orphan under the backup
// lease.
func TestF17BackupDiesBeforeManifest(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	prefix := fmt.Sprintf("repos/%d/backups/", repo)
	objects := func() []string {
		keys, err := c.Objects().List(tctx(t), prefix)
		if err != nil {
			t.Fatal(err)
		}
		return keys
	}
	// Whichever current replica the backup picks dies before its manifest.
	eventually(t, "every replica to apply", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1 AND applied_generation = 1`, int64(repo)) == 3
	})
	for _, id := range c.Nodes() {
		c.Failpoints(rule(t, string(id), failpoint.NodeBackupBeforeManifest, "crash"))
	}
	tick(t, c, time.Minute, "the backup to die before its manifest", func() bool {
		return c.count(t, `SELECT count(*) FROM backup_jobs WHERE repo_id = $1 AND failures > 0`, int64(repo)) == 1
	})
	var crashed string
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT split_part(last_error, ' ', 1) FROM backup_jobs WHERE repo_id = $1`, int64(repo)).Scan(&crashed); err != nil {
		t.Fatal(err)
	}
	for _, id := range c.Nodes() {
		c.Failpoints(rule(t, string(id), failpoint.NodeBackupBeforeManifest, "off"))
	}
	// The sweep may already have run; if not, the orphan is a bundle with no manifest.
	if orphans := objects(); len(orphans) > 1 || (len(orphans) == 1 && !strings.HasSuffix(orphans[0], ".bundle")) {
		t.Fatalf("after the crash the prefix holds %v, want at most a bundle without a manifest", orphans)
	}
	if n := c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1`, int64(repo)); n != 0 {
		t.Fatalf("%d backups rows for a backup that died", n)
	}
	// Readers only follow rows: there is nothing to restore.
	if _, err := (store.ReconcilerStore{Pool: c.DB.Super}).PlanRestore(tctx(t), repo, 0, false); !errors.Is(err, store.ErrNoBackup) {
		t.Fatalf("restore plan with only an orphan: %v", err)
	}

	c.Restart(transport.NodeID(crashed))
	tick(t, c, 10*time.Minute, "the retried backup and the sweep", func() bool {
		var key string
		if err := c.DB.Super.QueryRow(tctx(t), `SELECT object_key FROM backups WHERE repo_id = $1`, int64(repo)).Scan(&key); err != nil {
			return false
		}
		got := objects()
		return len(got) == 2 && got[0] == key && got[1] == key+".manifest.json" &&
			c.count(t, `SELECT count(*) FROM backup_jobs WHERE repo_id = $1 AND sweep`, int64(repo)) == 0
	})
	if n := c.ReconcilerMetric(0, "gitdb_backup_orphans_deleted_total"); n != 1 {
		t.Errorf("gitdb_backup_orphans_deleted_total = %v, want 1", n)
	}
	c.Check(t)
}

// F21: with the object store unreachable, pushes and clones don't notice; backups fail and
// back off, the RPO gauges climb past the alert, and once it is back the backup lands and the
// gauges fall.
func TestF21ObjectStoreDown(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	backups := func() int { return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1`, int64(repo)) }
	tick(t, c, time.Minute, "the first backup", func() bool { return backups() == 1 })

	c.ObjectStoreDown(true)
	for i := range 3 {
		g.commit(src, "down", fmt.Sprint(i))
		g.run(src, "push", "-q", u, "main")
	}
	tip := g.run(src, "rev-parse", "HEAD")
	clone := t.TempDir()
	g.run(clone, "clone", "-q", u, ".")
	if got := g.run(clone, "rev-parse", "HEAD"); got != tip {
		t.Fatalf("clone with the object store down: %s, want %s", got, tip)
	}
	// The RPO gauges measure from ref_log's commit times in PostgreSQL's clock, which the fake
	// clock doesn't move: age the pushes as the hours of the outage would.
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE ref_log SET committed_at = committed_at - interval '3 hours'
		WHERE repo_id = $1 AND generation > 1`, int64(repo)); err != nil {
		t.Fatal(err)
	}
	tick(t, c, 10*time.Minute, "the RPO alert", func() bool {
		return c.ReconcilerMetric(0, "gitdb_backup_overdue_repos") >= 1 &&
			c.count(t, `SELECT count(*) FROM backup_jobs WHERE repo_id = $1 AND failures > 0`, int64(repo)) == 1
	})
	if backups() != 1 {
		t.Fatal("a backup landed with the object store down")
	}
	if age := c.ReconcilerMetric(0, "gitdb_backup_oldest_unbacked_seconds"); age < 2*3600 {
		t.Errorf("gitdb_backup_oldest_unbacked_seconds = %v while overdue", age)
	}

	c.ObjectStoreDown(false)
	tick(t, c, 10*time.Minute, "the backup after the outage", func() bool {
		return backups() == 2 && c.ReconcilerMetric(0, "gitdb_backup_overdue_repos") == 0
	})
	c.Check(t)
}

// F23: in a bucket set up as production's, a node's credentials put bundles but can't read,
// list or delete them, and object lock keeps every version for the retention even from the
// reconciler. Erasing the org hides the bundles behind delete markers and destroys the KEK,
// so the versions the lock keeps can no longer be opened.
func TestF23NodeCantDeleteBackups(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true, ObjectLock: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	var (
		org int64
		key string
	)
	tick(t, c, time.Minute, "the first backup, written with write-only credentials", func() bool {
		return c.DB.Super.QueryRow(tctx(t), `SELECT org_id, object_key FROM backups WHERE repo_id = $1`, int64(repo)).Scan(&org, &key) == nil
	})

	// The compromised node.
	node := c.NodeObjects()
	for what, err := range map[string]error{
		"delete":          node.Delete(tctx(t), key),
		"delete manifest": node.Delete(tctx(t), key+".manifest.json"),
	} {
		if !errors.Is(err, objstore.ErrDenied) {
			t.Errorf("node %s: %v, want ErrDenied", what, err)
		}
	}
	if _, err := node.Get(tctx(t), key); !errors.Is(err, objstore.ErrDenied) {
		t.Errorf("node get: %v, want ErrDenied", err)
	}
	if _, err := node.List(tctx(t), fmt.Sprintf("repos/%d/", repo)); !errors.Is(err, objstore.ErrDenied) {
		t.Errorf("node list: %v, want ErrDenied", err)
	}
	if _, _, err := node.Put(tctx(t), "pg/basebackups_005/x", strings.NewReader("x")); !errors.Is(err, objstore.ErrDenied) {
		t.Errorf("node put outside repos/ and pools/: %v, want ErrDenied", err)
	}

	// Even the reconciler can't remove a locked version.
	admin := c.Objects()
	versions, err := admin.Versions(tctx(t), key)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions of %s: %v %v", key, versions, err)
	}
	if err := admin.DeleteVersion(tctx(t), key, versions[0]); !errors.Is(err, objstore.ErrDenied) {
		t.Fatalf("deleting a locked version: %v, want ErrDenied", err)
	}

	// Erasure: delete markers, then the KEK. The locked version survives, unreadable.
	mig, err := store.Open(tctx(t), c.DB.DSN("gitdb_migrator"))
	if err != nil {
		t.Fatal(err)
	}
	defer mig.Close()
	if _, err := store.RequestOrgErasure(tctx(t), mig, fmt.Sprint(org), "test"); err != nil {
		t.Fatal(err)
	}
	tick(t, c, time.Minute, "the erasure to complete", func() bool {
		return c.count(t, `SELECT count(*) FROM org_erasures WHERE org_id = $1 AND completed_at IS NOT NULL`, org) == 1
	})
	if _, err := admin.Get(tctx(t), key); !errors.Is(err, objstore.ErrNotFound) {
		t.Errorf("bundle still visible after erasure: %v", err)
	}
	r, err := admin.GetVersion(tctx(t), key, versions[0])
	if err != nil {
		t.Fatalf("the locked version after erasure: %v", err)
	}
	defer func() { _ = r.Close() }()
	h, err := keys.ReadHeader(r)
	if err != nil {
		t.Fatalf("the locked version's envelope: %v", err)
	}
	if _, err := c.OrgKEKs().For(tctx(t), org, false); !errors.Is(err, keys.ErrNoKEK) {
		t.Fatalf("the KEK that wrapped %s (%s v%d): %v, want destroyed", key, h.KEKRef, h.KEKVersion, err)
	}
}
