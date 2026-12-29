package node

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/transport"
)

// fakeStore is PostgreSQL's ref_log and replicas for one node.
type fakeStore struct {
	mu      sync.Mutex
	log     map[transport.Generation][]reflog.Update
	applied transport.Generation
	held    []transport.RepoID // HeldReplicas
	lost    []transport.RepoID // the last SetReplicasLost
	bytes   map[transport.RepoID]int64
	// incarnation is repos.incarnation; "" is fakeIncarnation.
	incarnation string
	// orphan is a repo with no replica row for this node: Applied finds none.
	orphan bool
}

const fakeIncarnation = "00000000-0000-4000-8000-000000000001"

func (s *fakeStore) RefLog(_ context.Context, _ transport.RepoID, g transport.Generation) ([]reflog.Update, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.log[g]
	if !ok {
		return nil, fmt.Errorf("no ref_log row for generation %d", g)
	}
	return u, nil
}

func (s *fakeStore) Applied(_ context.Context, repo transport.RepoID) (transport.Generation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.orphan {
		return 0, fmt.Errorf("%w: no replica row for repo %d", transport.ErrRepoNotFound, repo)
	}
	return s.applied, nil
}

func (s *fakeStore) CASApplied(_ context.Context, _ transport.RepoID, from, to transport.Generation) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applied != from {
		return false, nil
	}
	s.applied = to
	return true, nil
}

// Snapshot replays the whole log: the fake keeps every generation.
func (s *fakeStore) HeldReplicas(context.Context) ([]transport.RepoID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held, nil
}

func (s *fakeStore) SetReplicasLost(_ context.Context, missing []transport.RepoID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lost = missing
	return nil
}

func (s *fakeStore) SetReplicaBytes(_ context.Context, repo transport.RepoID, b int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bytes == nil {
		s.bytes = map[transport.RepoID]int64{}
	}
	s.bytes[repo] = b
	return nil
}

func (s *fakeStore) PruneGuard(context.Context, transport.RepoID) (applied, generation transport.Generation, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for g := range s.log {
		generation = max(generation, g)
	}
	return s.applied, generation, nil
}

func (s *fakeStore) Snapshot(context.Context, transport.RepoID) (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := Snapshot{ObjectFormat: "sha1", Refs: map[string]string{}, Incarnation: s.incarnation}
	if snap.Incarnation == "" {
		snap.Incarnation = fakeIncarnation
	}
	for g := transport.Generation(1); ; g++ {
		ups, ok := s.log[g]
		if !ok {
			break
		}
		snap.Generation = g
		for _, u := range ups {
			if u.New == "" {
				delete(snap.Refs, u.Name)
			} else {
				snap.Refs[u.Name] = u.New
			}
		}
	}
	return snap, nil
}

func (s *fakeStore) LiveTxns(context.Context) ([]transport.TxID, error) { return nil, nil }

func (s *fakeStore) HealSources(context.Context, transport.RepoID) ([]transport.NodeID, error) {
	return nil, nil
}

func (s *fakeStore) commit(g transport.Generation, u ...reflog.Update) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log[g] = u
}

// client is a git working repo that builds commits and packs, as a pushing client would.
type client struct {
	t   *testing.T
	git *gitexec.Runner
	dir string
}

func (c *client) run(stdin string, args ...string) string {
	c.t.Helper()
	cmd := gitexec.Cmd{Dir: c.dir, Args: args}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := c.git.Output(context.Background(), cmd)
	if err != nil {
		c.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func (c *client) commit(content, parent string) string {
	blob := c.run(content, "hash-object", "-w", "--stdin")
	tree := c.run("100644 blob "+blob+"\tf.txt\n", "mktree")
	args := []string{"-c", "user.name=t", "-c", "user.email=t@e", "commit-tree", tree, "-m", content}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return c.run("", args...)
}

func (c *client) pack(tip, base string) []byte {
	revs := tip + "\n"
	args := []string{"pack-objects", "--stdout", "--revs"}
	if base != "" {
		revs += "^" + base + "\n"
		args = append(args, "--thin")
	}
	var b bytes.Buffer
	if err := c.git.Run(context.Background(), gitexec.Cmd{Dir: c.dir, Args: args, Stdin: strings.NewReader(revs), Stdout: &b}); err != nil {
		c.t.Fatal(err)
	}
	return b.Bytes()
}

func setup(t *testing.T) (*Node, *fakeStore, *client) {
	t.Helper()
	ctx := context.Background()
	git, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Skipf("no usable git: %v", err)
	}
	st := &fakeStore{log: map[transport.Generation][]reflog.Update{}}
	n, err := New(Config{ID: "n1", DataDir: t.TempDir(), Git: git, Store: st, MaxInputSize: 1 << 30, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, git: git, dir: t.TempDir()}
	c.run("", "init", "-q")
	return n, st, c
}

func raw(t *testing.T, oid string) []byte {
	b, err := hex.DecodeString(oid)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPushCycle(t *testing.T) {
	n, st, c := setup(t)
	ctx := context.Background()
	if _, err := n.CreateRepo(ctx, 7, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := n.CreateRepo(ctx, 7, "sha1", 0); err != nil {
		t.Fatalf("idempotent create: %v", err)
	}
	if _, err := n.CreateRepo(ctx, 7, "sha256", 0); !errors.Is(err, transport.ErrConflict) {
		t.Fatalf("format change: %v", err)
	}
	if !strings.HasSuffix(n.RepoDir(7), filepath.Join("repos", "07", "7.git")) || !strings.HasSuffix(n.RepoDir(300), filepath.Join("2c", "300.git")) {
		t.Fatalf("layout: %s %s", n.RepoDir(7), n.RepoDir(300))
	}
	if got, _ := n.cfg.Git.ConfigGet(ctx, n.RepoDir(7), "uploadpack.allowAnySHA1InWant", false); got != "false" {
		t.Fatalf("repo config not set: %q", got)
	}

	big := strings.Repeat("deltas well\n", 4000)
	c1 := c.commit(big, "")
	c2 := c.commit(big+"more\n", c1)

	push := func(tx transport.TxID, tip, base string, cmds ...transport.Command) transport.Prepared {
		t.Helper()
		p, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 7, Tx: tx, Commands: cmds}, bytes.NewReader(c.pack(tip, base)))
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if st, err := n.Promote(ctx, 7, tx); err != nil || st != transport.TxnPromoted {
			t.Fatalf("promote: %v %v", st, err)
		}
		return p
	}
	tx1 := transport.TxID{1}
	p1 := push(tx1, c1, "", transport.Command{Name: "refs/heads/main", New: raw(t, c1)})
	if st, err := n.Promote(ctx, 7, tx1); err != nil || st != transport.TxnPromoted {
		t.Fatalf("repeat promote: %v %v", st, err)
	}
	if st, err := n.Abort(ctx, 7, tx1); err != nil || st != transport.TxnPromoted {
		t.Fatalf("abort after promote must keep it: %v %v", st, err)
	}
	// A repeated Prepare with the same bytes returns the stored result.
	if p, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 7, Tx: tx1}, bytes.NewReader(c.pack(c1, ""))); err != nil || !bytes.Equal(p.SHA256, p1.SHA256) {
		t.Fatalf("repeat prepare: %v", err)
	}
	if _, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 7, Tx: tx1}, strings.NewReader("other bytes")); !errors.Is(err, transport.ErrRejected) {
		t.Fatalf("repeat prepare, different bytes: %v", err)
	}

	st.commit(1, reflog.Update{Name: "refs/heads/main", New: c1})
	if g, err := n.Apply(ctx, 7, 1); err != nil || g != 1 {
		t.Fatalf("apply 1: %d %v", g, err)
	}
	if g, err := n.Apply(ctx, 7, 1); err != nil || g != 1 {
		t.Fatalf("repeat apply: %d %v", g, err)
	}
	if _, err := n.Apply(ctx, 7, 3); !errors.Is(err, transport.ErrConflict) {
		t.Fatalf("apply ahead: %v", err)
	}

	// Thin pack: the delta base comes from the repo through the alternate.
	push(transport.TxID{2}, c2, c1, transport.Command{Name: "refs/heads/main", Old: raw(t, c1), New: raw(t, c2)})
	st.commit(2, reflog.Update{Name: "refs/heads/main", Old: c1, New: c2}, reflog.Update{Name: "refs/tags/v1", New: c1})
	// A crash between update-ref and the CAS: refs already at New, CAS still pending.
	if err := n.cfg.Git.UpdateRefs(ctx, n.RepoDir(7), []gitexec.RefUpdate{{Name: "refs/heads/main", Old: c1, New: c2}, {Name: "refs/tags/v1", New: c1}}, strings.Repeat("0", 40)); err != nil {
		t.Fatal(err)
	}
	if g, err := n.Apply(ctx, 7, 2); err != nil || g != 2 {
		t.Fatalf("apply after crash: %d %v", g, err)
	}

	// Delete-only push: no pack at all.
	tx3 := transport.TxID{3}
	if _, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 7, Tx: tx3, Commands: []transport.Command{{Name: "refs/tags/v1", Old: raw(t, c1)}}}, bytes.NewReader(nil)); err != nil {
		t.Fatalf("delete-only prepare: %v", err)
	}
	if _, err := n.Promote(ctx, 7, tx3); err != nil {
		t.Fatal(err)
	}
	st.commit(3, reflog.Update{Name: "refs/tags/v1", Old: c1})
	if g, err := n.Apply(ctx, 7, 3); err != nil || g != 3 {
		t.Fatalf("apply delete: %d %v", g, err)
	}
	refs, err := n.cfg.Git.ForEachRef(ctx, n.RepoDir(7))
	if err != nil || len(refs) != 1 || refs[0].OID != c2 {
		t.Fatalf("refs = %v %v", refs, err)
	}

	// Local refs that match neither side are a conflict for the reconciler.
	st.commit(4, reflog.Update{Name: "refs/heads/main", Old: c1, New: c.commit("elsewhere", c1)}) // local main is c2
	if _, err := n.Apply(ctx, 7, 4); !errors.Is(err, transport.ErrConflict) {
		t.Fatalf("diverged apply: %v", err)
	}

	var adv bytes.Buffer
	rw := struct {
		io.Reader
		io.Writer
	}{strings.NewReader(""), &adv}
	if err := n.UploadPack(ctx, transport.UploadPackHeader{Repo: 7, AdvertiseRefs: true}, rw); err != nil || !strings.Contains(adv.String(), c2+" refs/heads/main") {
		t.Fatalf("advertise: %q %v", adv.String(), err)
	}
	if err := n.UploadPack(ctx, transport.UploadPackHeader{Repo: 7, AdvertiseRefs: true, MinGeneration: 9}, rw); !errors.Is(err, transport.ErrConflict) {
		t.Fatalf("below min generation: %v", err)
	}
}

// A bad pack is rejected, leaves the repo's objects byte-for-byte unchanged, and leaves no
// quarantine behind.
func TestPrepareRejects(t *testing.T) {
	n, _, c := setup(t)
	ctx := context.Background()
	if _, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 9, Tx: transport.TxID{1}}, strings.NewReader("x")); !errors.Is(err, transport.ErrRepoNotFound) {
		t.Fatalf("no repo: %v", err)
	}
	if _, err := n.CreateRepo(ctx, 9, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	before := tree(t, filepath.Join(n.RepoDir(9), "objects"))
	c1 := c.commit("one", "")
	good := c.pack(c1, "")
	cases := map[string]struct {
		body []byte
		cmds []transport.Command
		max  int64
	}{
		"garbage":         {body: []byte("PACK not really")},
		"truncated":       {body: good[:len(good)-30]},
		"too large":       {body: good, max: 10},
		"tip not in pack": {body: good, cmds: []transport.Command{{Name: "refs/heads/x", New: raw(t, strings.Repeat("ab", 20))}}},
	}
	i := byte(10)
	for name, tc := range cases {
		i++
		_, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 9, Tx: transport.TxID{i}, Commands: tc.cmds, MaxInputSize: tc.max}, bytes.NewReader(tc.body))
		if !errors.Is(err, transport.ErrRejected) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Stat(n.txDir(transport.TxID{i})); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: quarantine left behind", name)
		}
	}
	if got := tree(t, filepath.Join(n.RepoDir(9), "objects")); got != before {
		t.Fatalf("objects/ changed:\n%s\nvs\n%s", got, before)
	}
	if st, err := n.Promote(ctx, 9, transport.TxID{99}); !errors.Is(err, transport.ErrConflict) || st != transport.TxnUnknown {
		t.Fatalf("promote unknown: %v %v", st, err)
	}
	// Prepare then Abort removes the quarantine.
	tx := transport.TxID{50}
	if _, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 9, Tx: tx}, bytes.NewReader(good)); err != nil {
		t.Fatal(err)
	}
	if st, err := n.Abort(ctx, 9, tx); err != nil || st != transport.TxnAborted {
		t.Fatalf("abort: %v %v", st, err)
	}
	if _, err := os.Stat(n.txDir(tx)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("abort left the quarantine")
	}
	if got := tree(t, filepath.Join(n.RepoDir(9), "objects")); got != before {
		t.Fatal("abort changed objects/")
	}
}

func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	fsys := os.DirFS(dir)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %d %v\n", p, fi.Size(), fi.ModTime().UnixNano())
		if !d.IsDir() {
			data, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "  %x\n", data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// CheckReplicas reports the held replicas missing from disk, and an empty list once they are
// back, so PostgreSQL's lost_at stamps clear (alert GitDBRepoReplicasLost).
func TestCheckReplicas(t *testing.T) {
	n, st, _ := setup(t)
	n.cfg.Log = slog.New(slog.DiscardHandler)
	ctx := context.Background()
	for _, r := range []transport.RepoID{7, 8} {
		if _, err := n.CreateRepo(ctx, r, "sha1", 0); err != nil {
			t.Fatal(err)
		}
	}
	st.held = []transport.RepoID{7, 8}
	if k, err := n.CheckReplicas(ctx); err != nil || k != 0 || st.lost == nil || len(st.lost) != 0 {
		t.Fatalf("all present: %d %v lost=%v", k, err, st.lost)
	}
	if err := os.RemoveAll(n.RepoDir(8)); err != nil {
		t.Fatal(err)
	}
	if k, err := n.CheckReplicas(ctx); err != nil || k != 1 || len(st.lost) != 1 || st.lost[0] != 8 || n.MissingReplicas() != 1 {
		t.Fatalf("one missing: %d %v lost=%v", k, err, st.lost)
	}
	if _, err := n.CreateRepo(ctx, 8, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	if k, err := n.CheckReplicas(ctx); err != nil || k != 0 || len(st.lost) != 0 || n.MissingReplicas() != 0 {
		t.Fatalf("back: %d %v lost=%v", k, err, st.lost)
	}
	// Empty repos where PostgreSQL has refs (a heal or a failed rebuild left them) are lost too.
	st.mu.Lock()
	st.log[1] = []reflog.Update{{Name: "refs/heads/main", New: strings.Repeat("a", 40)}}
	st.mu.Unlock()
	if k, err := n.CheckReplicas(ctx); err != nil || k != 2 || len(st.lost) != 2 {
		t.Fatalf("empty but PostgreSQL has refs: %d %v lost=%v", k, err, st.lost)
	}
}
