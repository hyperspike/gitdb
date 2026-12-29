package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Restart recovery (M2.L3, design F8). A node may have crashed between update-ref and the
// CAS of an Apply, or in the middle of anything else that touches refs. Before a repo is used
// after start, the node compares its local refs with PostgreSQL's refs at its
// applied_generation. If they match, the repo is fine. If not, it is repaired through the
// same path as Heal: converge to PG's newest refs, fetching from a sibling only what is
// missing, then CAS forward. For the F8 case that fetches nothing and moves applied_generation
// past N. Each repo is checked once per process: on first use, and by a background walk, so
// startup isn't O(repos).

// recoverOnce checks repo if this process hasn't yet. The check runs under the repo lock.
func (n *Node) recoverOnce(ctx context.Context, repo transport.RepoID) error {
	if _, done := n.recovered.Load(repo); done {
		return nil
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	if _, done := n.recovered.Load(repo); done {
		return nil
	}
	done, err := n.recoverLocked(ctx, repo)
	if err != nil {
		return err
	}
	if done {
		n.recovered.Store(repo, struct{}{})
	}
	return nil
}

// recoverLocked checks repo's directory against PostgreSQL and repairs it. It reports whether
// the check is done for this process: an orphan directory (no replica row) isn't, so it is
// checked again once a replica row appears, rather than used as it is (docs/ops/repo-incarnation.md).
func (n *Node) recoverLocked(ctx context.Context, repo transport.RepoID) (bool, error) {
	repoDir, err := n.repoExists(repo)
	if errors.Is(err, transport.ErrRepoNotFound) {
		return true, nil // nothing on disk; Heal seeds it when asked
	} else if err != nil {
		return false, err
	}
	if k, err := clearStaleLocks(repoDir); err != nil {
		return false, err
	} else if k > 0 {
		n.cfg.Log.WarnContext(ctx, "restart recovery: removed ref locks left by a crash", "repo", int64(repo), "locks", k)
	}
	applied, err := n.cfg.Store.Applied(ctx, repo)
	if errors.Is(err, transport.ErrRepoNotFound) {
		return false, nil // no replica row: an orphan directory, not ours to touch or use
	} else if err != nil {
		return false, err
	}
	snap, err := n.cfg.Store.Snapshot(ctx, repo)
	if err != nil {
		return false, err
	}
	local, err := n.cfg.Git.ForEachRef(ctx, repoDir)
	if err != nil {
		return false, err
	}
	have := make(map[string]string, len(local))
	for _, r := range local {
		have[r.Name] = r.OID
	}
	if ours, err := n.checkIncarnation(ctx, repo, repoDir, snap, applied, have); err != nil || !ours {
		return err == nil, err
	}
	want, err := n.rewind(ctx, repo, snap, applied)
	if err != nil {
		return false, err
	}
	if maps.Equal(have, want) {
		return true, nil
	}
	n.cfg.Log.WarnContext(ctx, "restart recovery: local refs don't match applied_generation; repairing",
		"repo", int64(repo), "applied", int64(applied), "pg_generation", int64(snap.Generation))
	var sibling transport.NodeID
	if srcs, err := n.cfg.Store.HealSources(ctx, repo); err == nil && len(srcs) > 0 {
		sibling = srcs[0]
	}
	if err := n.converge(ctx, repo, repoDir, snap, sibling); err != nil {
		return false, fmt.Errorf("restart recovery of repo %d: %w", repo, err)
	}
	if snap.Generation > applied {
		if _, err := n.cfg.Store.CASApplied(ctx, repo, applied, snap.Generation); err != nil {
			return false, err
		}
	}
	return true, nil
}

// rewind returns PostgreSQL's refs at generation g, undoing ref_log entries from snap's
// generation back to g+1. Those entries exist: ref_log is pruned only below every replica's
// applied_generation.
func (n *Node) rewind(ctx context.Context, repo transport.RepoID, snap Snapshot, g transport.Generation) (map[string]string, error) {
	refs := maps.Clone(snap.Refs)
	for gen := snap.Generation; gen > g; gen-- {
		ups, err := n.cfg.Store.RefLog(ctx, repo, gen)
		if err != nil {
			return nil, err
		}
		for _, u := range reflog.Refs(ups) {
			if u.Old == "" {
				delete(refs, u.Name)
			} else {
				refs[u.Name] = u.Old
			}
		}
	}
	return refs, nil
}

// Recover checks every repo on disk once (the background half of M2.L3). Errors are logged
// and the repo is retried on first use.
func (n *Node) Recover(ctx context.Context) error {
	shards, err := os.ReadDir(n.repos)
	if err != nil {
		return err
	}
	checked, failed := 0, 0
	for _, sh := range shards {
		entries, err := os.ReadDir(filepath.Join(n.repos, sh.Name()))
		if err != nil {
			continue
		}
		for _, e := range entries {
			id, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), ".git"), 10, 64)
			if err != nil || !strings.HasSuffix(e.Name(), ".git") {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			checked++
			if err := n.recoverOnce(ctx, transport.RepoID(id)); err != nil {
				failed++
				n.cfg.Log.WarnContext(ctx, "restart recovery failed; will retry on first use", "repo", id, "err", err)
			}
		}
	}
	n.cfg.Log.InfoContext(ctx, "restart recovery done", "repos", checked, "failed", failed)
	return nil
}

// updateRefs is every ref write on a node. The caller holds the repo lock. The write is not
// killed when ctx is cancelled (a router giving up on Apply): update-ref is short, and
// killing it mid-transaction is what leaves lock files behind. It has its own minute.
func (n *Node) updateRefs(ctx context.Context, repoDir string, ups []gitexec.RefUpdate, zero string) error {
	if k, err := clearStaleLocks(repoDir); err != nil {
		return err
	} else if k > 0 {
		n.cfg.Log.WarnContext(ctx, "removed stale ref locks", "locks", k)
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	return n.cfg.Git.UpdateRefs(wctx, repoDir, ups, zero)
}

// clearStaleLocks removes the lock files a git process killed mid-write leaves behind: the
// reftable stack's (tables.list.lock, and a table's lock during compaction), HEAD's and the
// config's. Without this, every later ref update fails with "cannot lock references".
//
// It is safe only under the repo lock. Every git process that writes a repo's refs on this
// node runs under that lock, and gitexec reaps the whole process group before returning, so
// a lock file seen while holding the repo lock belongs to a process that is gone. That
// includes processes of a previous node process: systemd's KillMode=control-group and a
// container restart kill them with it.
func clearStaleLocks(repoDir string) (int, error) {
	locks, err := filepath.Glob(filepath.Join(repoDir, "reftable", "*.lock"))
	if err != nil {
		return 0, err
	}
	locks = append(locks, filepath.Join(repoDir, "HEAD.lock"), filepath.Join(repoDir, "config.lock"))
	removed := 0
	for _, l := range locks {
		err := os.Remove(l)
		switch {
		case err == nil:
			removed++
		case !errors.Is(err, os.ErrNotExist):
			return removed, err
		}
	}
	return removed, nil
}
