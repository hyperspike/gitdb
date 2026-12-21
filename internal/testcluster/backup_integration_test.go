//go:build integration

package testcluster

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/node"
)

// M4.B1: the reconciler backs up a changed repo, full first and then incremental, on a
// current replica; each bundle in the bucket is encrypted under the org's KEK, has its
// manifest, and once decrypted git clones the full bundle and fetches the incremental to the
// repo's refs. Rotating the KEK re-wraps the rows, and the new wrapping still opens the
// bundles. F32: with the KEK store unavailable backups wait, and pushes don't notice.
func TestBackups(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true,
		Env: append([]string{"GITDB_KEK_ROTATION=3h", "GITDB_BACKUP_RETENTION=2h", "GITDB_DELETE_GRACE=2h"}, reconcilerEnv...)}) // backup_interval stays 1h
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	var org int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT org_id FROM repos WHERE id = $1`, int64(repo)).Scan(&org); err != nil {
		t.Fatal(err)
	}
	backups := func() int { return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1`, int64(repo)) }
	tick(t, c, time.Minute, "the first backup", func() bool { return backups() == 1 })
	var kind, key string
	var gen int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT kind, object_key, generation FROM backups WHERE repo_id = $1`, int64(repo)).Scan(&kind, &key, &gen); err != nil {
		t.Fatal(err)
	}
	if kind != "full" || gen != 1 {
		t.Fatalf("first backup: %s at %d", kind, gen)
	}

	// restore decrypts a row's bundle with the row's wrapping (which after a rotation is
	// newer than the bundle header's) and returns it as a file.
	restore := func(gen int64, kind string) string {
		t.Helper()
		var (
			key     string
			wrapped []byte
			version int
		)
		if err := c.DB.Super.QueryRow(tctx(t), `SELECT object_key, wrapped_dek, kek_version FROM backups
			WHERE repo_id = $1 AND generation = $2 AND kind = $3`, int64(repo), gen, kind).Scan(&key, &wrapped, &version); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Objects().Get(tctx(t), node.ManifestKey(key)); err != nil {
			t.Fatalf("manifest of %s: %v", key, err)
		}
		kek, err := c.OrgKEKs().For(tctx(t), org, false)
		if err != nil {
			t.Fatal(err)
		}
		aad := keys.BundleAAD(org, int64(repo), gen, kind)
		dek, err := keys.UnwrapDEK(tctx(t), kek, wrapped, version, aad)
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.Objects().Get(tctx(t), key)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		pt, _, err := keys.DecryptWithDEK(r, dek, aad)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(pt)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), kind+".bundle")
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	head1 := g.run(src, "rev-parse", "HEAD")

	// Two more pushes; nothing happens until backup_interval has passed, then one incremental
	// covers both.
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	g.run(src, "tag", "v1")
	g.run(src, "push", "-q", u, "v1")
	head3 := g.run(src, "rev-parse", "HEAD")
	c.Clock().Advance(time.Minute)
	time.Sleep(200 * time.Millisecond)
	if n := backups(); n != 1 {
		t.Fatalf("%d backups before backup_interval passed", n)
	}
	tick(t, c, 10*time.Minute, "the incremental", func() bool { return backups() == 2 })
	var base int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT generation, base_generation FROM backups WHERE repo_id = $1 AND kind = 'incremental'`,
		int64(repo)).Scan(&gen, &base); err != nil {
		t.Fatal(err)
	}
	if gen != 3 || base != 1 {
		t.Fatalf("incremental at %d on %d, want 3 on 1", gen, base)
	}

	check := func() {
		t.Helper()
		dst := filepath.Join(t.TempDir(), "r.git")
		g.run(filepath.Dir(dst), "clone", "-q", "--bare", restore(1, "full"), dst)
		if got := g.run(dst, "rev-parse", "refs/heads/main"); got != head1 {
			t.Fatalf("full bundle: main %s, want %s", got, head1)
		}
		g.run(dst, "fetch", "-q", restore(3, "incremental"), "+refs/*:refs/*")
		if got := g.run(dst, "rev-parse", "refs/heads/main", "refs/tags/v1"); got != head3+"\n"+head3 {
			t.Fatalf("after the incremental: %s", got)
		}
		g.run(dst, "fsck", "--strict")
	}
	check()
	if got := c.ReconcilerMetric(0, `gitdb_backups_total{kind="incremental",result="ok"}`); got != 1 {
		t.Fatalf("incremental backups metric %v", got)
	}
	if got := c.ReconcilerMetric(0, "gitdb_backup_oldest_unbacked_seconds"); got != 0 {
		t.Fatalf("oldest unbacked change %vs after the backup", got)
	}

	// KEK rotation: every row is re-wrapped under version 2 and still opens its bundle.
	tick(t, c, 10*time.Minute, "the KEK rotation", func() bool {
		return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1 AND kek_version = 2`, int64(repo)) == 2
	})
	check()

	// F32: the KEK store is unreadable. Pushes go on; backups fail and wait.
	if err := os.Chmod(c.kekDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(c.kekDir, 0o700) })
	g.commit(src, "c", "4")
	g.run(src, "push", "-q", u, "main")
	tick(t, c, 10*time.Minute, "a failed backup", func() bool {
		return c.count(t, `SELECT count(*) FROM backup_jobs WHERE repo_id = $1 AND failures > 0 AND last_error LIKE 'org KEK%'`, int64(repo)) == 1
	})
	if n := backups(); n != 2 {
		t.Fatalf("%d backups with the KEK store down", n)
	}
	if c.ReconcilerMetric(0, "gitdb_backup_oldest_unbacked_seconds") <= 0 {
		t.Fatal("no unbacked change reported while backups fail")
	}
	if err := os.Chmod(c.kekDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tick(t, c, 10*time.Minute, "the backup once the KEK store is back", func() bool { return backups() == 3 })
}
