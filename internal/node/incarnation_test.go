package node

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/transport"
)

// pushMain creates repo with one commit on main at generation 1 and returns the commit.
func pushMain(t *testing.T, n *Node, st *fakeStore, c *client, repo transport.RepoID, content string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := n.CreateRepo(ctx, repo, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	tip := c.commit(content, "")
	tx := transport.TxID{byte(repo % 256), 9} // #nosec G115 -- small test ids
	if _, err := n.Prepare(ctx, transport.PrepareHeader{Repo: repo, Tx: tx, Commands: []transport.Command{{Name: "refs/heads/main", New: raw(t, tip)}}},
		bytes.NewReader(c.pack(tip, ""))); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Promote(ctx, repo, tx); err != nil {
		t.Fatal(err)
	}
	st.commit(1, reflog.Update{Name: "refs/heads/main", New: tip})
	if _, err := n.Apply(ctx, repo, 1); err != nil {
		t.Fatal(err)
	}
	return tip
}

// restart is the same disk under a new node process with st as its PostgreSQL.
func restart(t *testing.T, n *Node, st *fakeStore) *Node {
	t.Helper()
	m, err := New(Config{ID: n.cfg.ID, DataDir: n.cfg.DataDir, Git: n.cfg.Git, Store: st, MaxInputSize: 1 << 30, Log: n.cfg.Log})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// served is the refs a read of repo would see: Pin runs restart recovery first, as every read
// does.
func served(t *testing.T, n *Node, repo transport.RepoID) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	err := n.Pin(ctx, repo, 0, func(dir string, _ transport.Generation) error {
		refs, err := n.cfg.Git.ForEachRef(ctx, dir)
		for _, r := range refs {
			out[r.Name] = r.OID
		}
		return err
	})
	if err != nil {
		t.Fatalf("read of repo %d: %v", repo, err)
	}
	return out
}

func stamp(t *testing.T, n *Node, repo transport.RepoID) string {
	t.Helper()
	s, err := readIncarnation(n.RepoDir(repo))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The minikube incident: a fresh database on an old disk. Repo 2 is an orphan when the new
// process starts (no replica row yet), then is created as a new repo. The old directory must be
// quarantined, not adopted: before the fix, CreateRepo took it as created and reads served the
// old repo's refs.
func TestIncarnationNewDatabaseOnOldDisk(t *testing.T) {
	t.Parallel()
	n, st, c := setup(t)
	ctx := context.Background()
	old := pushMain(t, n, st, c, 2, "the old install's repo")
	if got := stamp(t, n, 2); got != fakeIncarnation {
		t.Fatalf("created repo stamped %q", got)
	}

	fresh := &fakeStore{log: map[transport.Generation][]reflog.Update{}, incarnation: "11111111-1111-4111-8111-111111111111", orphan: true}
	m := restart(t, n, fresh)
	if err := m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, done := m.recovered.Load(transport.RepoID(2)); done {
		t.Fatal("an orphan directory was marked as checked")
	}
	fresh.mu.Lock()
	fresh.orphan = false // the new repo 2's replica row
	fresh.mu.Unlock()
	if _, err := m.CreateRepo(ctx, 2, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	if got := served(t, m, 2); len(got) != 0 {
		t.Fatalf("the new repo 2 serves %v; the old repo's main was %s", got, old)
	}
	if got := stamp(t, m, 2); got != fresh.incarnation {
		t.Fatalf("stamp %q, want %q", got, fresh.incarnation)
	}
	if q := m.Quarantined(); q != 1 {
		t.Fatalf("quarantined %d, want 1", q)
	}
}

// A directory stamped for another incarnation that already has a replica row (an id reused after
// a PITR, with the node still running through it) is quarantined on first use. Here PostgreSQL's
// repo has refs, so the replica is left missing for the heal loop rather than served.
func TestIncarnationForeignStampNotServed(t *testing.T) {
	t.Parallel()
	n, st, c := setup(t)
	ctx := context.Background()
	pushMain(t, n, st, c, 7, "the repo that had id 7 before the PITR")

	reused := &fakeStore{log: map[transport.Generation][]reflog.Update{}, incarnation: "22222222-2222-4222-8222-222222222222"}
	other := c.commit("the new repo 7", "")
	reused.commit(1, reflog.Update{Name: "refs/heads/main", New: other})
	m := restart(t, n, reused)
	err := m.Pin(ctx, 7, 0, func(string, transport.Generation) error { return nil })
	if err == nil {
		t.Fatal("a read was served from another incarnation's directory")
	}
	if _, serr := os.Stat(m.RepoDir(7)); !os.IsNotExist(serr) {
		t.Fatalf("the directory is still in repos/: %v", serr)
	}
	if q := m.Quarantined(); q != 1 {
		t.Fatalf("quarantined %d, want 1", q)
	}
	// The replica check now reports it lost, so the heal loop reseeds it.
	reused.held = []transport.RepoID{7}
	if k, err := m.CheckReplicas(ctx); err != nil || k != 1 {
		t.Fatalf("missing %d %v, want 1", k, err)
	}
	// Nothing in quarantine is deleted by the node.
	q, _ := filepath.Glob(filepath.Join(m.quarantineRoot(), "7-*.git"))
	if len(q) != 1 {
		t.Fatalf("quarantine holds %v", q)
	}
	if refs, err := m.cfg.Git.ForEachRef(ctx, q[0]); err != nil || len(refs) != 1 {
		t.Fatalf("quarantined refs %v %v", refs, err)
	}
}

// Existing disks upgrade: a directory from before incarnations whose refs are PostgreSQL's is
// adopted and stamped, and keeps serving.
func TestIncarnationLegacyAdopted(t *testing.T) {
	t.Parallel()
	n, st, c := setup(t)
	tip := pushMain(t, n, st, c, 5, "made before 0048")
	if err := os.Remove(filepath.Join(n.RepoDir(5), incarnationFile)); err != nil {
		t.Fatal(err)
	}
	m := restart(t, n, st)
	if got := served(t, m, 5); !reflect.DeepEqual(got, map[string]string{"refs/heads/main": tip}) {
		t.Fatalf("served %v", got)
	}
	if got := stamp(t, m, 5); got != fakeIncarnation {
		t.Fatalf("not stamped on adoption: %q", got)
	}
	if q := m.Quarantined(); q != 0 {
		t.Fatalf("quarantined %d", q)
	}
}

// An unstamped directory whose refs aren't PostgreSQL's is another repo's: quarantined. Here
// PostgreSQL's repo is empty, so an empty stamped repo is recreated at once.
func TestIncarnationLegacyForeignQuarantined(t *testing.T) {
	t.Parallel()
	n, st, c := setup(t)
	pushMain(t, n, st, c, 3, "another install's repo, from before 0048")
	if err := os.Remove(filepath.Join(n.RepoDir(3), incarnationFile)); err != nil {
		t.Fatal(err)
	}
	empty := &fakeStore{log: map[transport.Generation][]reflog.Update{}, incarnation: "33333333-3333-4333-8333-333333333333"}
	m := restart(t, n, empty)
	if got := served(t, m, 3); len(got) != 0 {
		t.Fatalf("served %v", got)
	}
	if got := stamp(t, m, 3); got != empty.incarnation {
		t.Fatalf("stamp %q", got)
	}
	if q := m.Quarantined(); q != 1 {
		t.Fatalf("quarantined %d, want 1", q)
	}
}

// A PITR keeps a surviving repo's incarnation and moves its refs back. The directory is the
// repo's own, ahead of PostgreSQL: not quarantined, but converged back to PostgreSQL's refs, as
// restart recovery always did (I2; pitr-resync then moves the generation forward).
func TestIncarnationPITRKeepsDirectory(t *testing.T) {
	t.Parallel()
	n, st, c := setup(t)
	ctx := context.Background()
	c1 := pushMain(t, n, st, c, 4, "before the recovery target")
	c2 := c.commit("after the recovery target", c1)
	tx := transport.TxID{4, 2}
	if _, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 4, Tx: tx, Commands: []transport.Command{{Name: "refs/heads/main", Old: raw(t, c1), New: raw(t, c2)}}},
		bytes.NewReader(c.pack(c2, c1))); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Promote(ctx, 4, tx); err != nil {
		t.Fatal(err)
	}
	st.commit(2, reflog.Update{Name: "refs/heads/main", Old: c1, New: c2})
	if _, err := n.Apply(ctx, 4, 2); err != nil {
		t.Fatal(err)
	}

	recovered := &fakeStore{log: map[transport.Generation][]reflog.Update{1: st.log[1]}, applied: 1}
	m := restart(t, n, recovered)
	if got := served(t, m, 4); !reflect.DeepEqual(got, map[string]string{"refs/heads/main": c1}) {
		t.Fatalf("served %v, want main at %s", got, c1)
	}
	if q := m.Quarantined(); q != 0 {
		t.Fatalf("quarantined %d", q)
	}
}

// CreateRepo again for the same incarnation is still idempotent, and keeps the repo.
func TestIncarnationCreateIdempotent(t *testing.T) {
	t.Parallel()
	n, st, c := setup(t)
	tip := pushMain(t, n, st, c, 6, "kept")
	if _, err := n.CreateRepo(context.Background(), 6, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	if got := served(t, n, 6); got["refs/heads/main"] != tip {
		t.Fatalf("served %v", got)
	}
	if q := n.Quarantined(); q != 0 {
		t.Fatalf("quarantined %d", q)
	}
}
