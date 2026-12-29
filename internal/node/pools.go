package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Fork networks (design §8.2). A pool is a bare repo, pools/<pool_id % 256>/<pool_id>.git,
// holding every member's refs under refs/members/<repo_id>/. Forks link to it through
// objects/info/alternates; the upstream gets a pool but never links to it, so it never
// depends on one. Pools aren't generation-tracked: losing one costs disk, not correctness,
// because healing fetches through alternates and the fork's sibling serves the objects.

const membersPrefix = "refs/members/"

// PoolDir is where the node keeps a pool.
func (n *Node) PoolDir(pool int64) string {
	return filepath.Join(n.pools, fmt.Sprintf("%02x", uint64(pool)%256), fmt.Sprintf("%d.git", pool)) // #nosec G115 -- ids are positive
}

// PoolPath is where a node with dataDir keeps pool, for tools that read a node's disk.
func PoolPath(dataDir string, pool int64) string {
	return (&Node{pools: filepath.Join(dataDir, "pools")}).PoolDir(pool)
}

// poolKey keys a pool's lock in the maintenance lock table, apart from repo ids.
func poolKey(pool int64) transport.RepoID { return transport.RepoID(-pool) }

// SyncPool implements transport.NodeServer.
func (n *Node) SyncPool(ctx context.Context, req transport.PoolSync) (int, error) {
	if err := n.inject(ctx, false); err != nil {
		return 0, err
	}
	if req.Pool <= 0 || (req.Partial && req.Repack) {
		return 0, fmt.Errorf("%w: pool %d: bad sync request", transport.ErrRejected, req.Pool)
	}
	select {
	case n.maint.sem <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-n.maint.sem }()
	unlock := n.maint.locks.lock(poolKey(req.Pool))
	defer unlock()
	dir, err := n.ensurePool(ctx, req.Pool, req.ObjectFormat)
	if err != nil {
		return 0, err
	}
	git := n.cfg.Git
	keep := map[string]bool{}
	synced := 0
	for _, m := range req.Members {
		prefix := fmt.Sprintf("%s%d/", membersPrefix, m)
		keep[prefix] = true
		src, err := n.checkedRepo(ctx, m)
		if errors.Is(err, transport.ErrRepoNotFound) {
			continue // not a replica here; its pool refs stay until it leaves the network
		}
		if err != nil {
			return synced, err
		}
		if err := git.FetchMember(ctx, dir, src, prefix); err != nil {
			return synced, fmt.Errorf("pool %d: fetch member %d: %w", req.Pool, m, err)
		}
		synced++
	}
	if req.Partial {
		return synced, nil
	}
	// Members that left: drop their refs, so the next repack may let their objects go.
	refs, err := git.ForEachRef(ctx, dir)
	if err != nil {
		return synced, err
	}
	var drop []gitexec.RefUpdate
	for _, r := range refs {
		rest, ok := strings.CutPrefix(r.Name, membersPrefix)
		id, _, _ := strings.Cut(rest, "/")
		if _, err := strconv.ParseInt(id, 10, 64); !ok || err != nil {
			continue
		}
		if !keep[membersPrefix+id+"/"] {
			drop = append(drop, gitexec.RefUpdate{Name: r.Name, Old: r.OID})
		}
	}
	if len(drop) > 0 {
		if err := git.UpdateRefs(ctx, dir, drop, strings.Repeat("0", len(drop[0].Old))); err != nil {
			return synced, err
		}
	}
	if req.Repack {
		// Every member's refs are in the pool, so an object unreachable here is unreachable
		// in every member, and prune_grace covers one a member's push just started to use.
		expire := gitexec.Expiry(n.cfg.Maint.PruneGrace)
		if err := git.CruftRepack(ctx, dir, expire); err != nil {
			return synced, err
		}
		if err := git.Prune(ctx, dir, expire); err != nil {
			return synced, err
		}
		return synced, git.WriteMIDX(ctx, dir)
	}
	c, err := git.CountObjects(ctx, dir)
	if err != nil {
		return synced, err
	}
	if c.Packs > maxPacks {
		return synced, git.GeometricRepack(ctx, dir)
	}
	return synced, nil
}

// ensurePool returns the pool's directory, creating an empty pool if it is missing.
func (n *Node) ensurePool(ctx context.Context, pool int64, objectFormat string) (string, error) {
	dir := n.PoolDir(pool)
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	}
	if objectFormat != "sha1" && objectFormat != "sha256" {
		return "", fmt.Errorf("%w: object format %q", transport.ErrRejected, objectFormat)
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(parent, ".create-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := n.cfg.Git.Init(ctx, tmp, objectFormat); err != nil {
		return "", err
	}
	for _, kv := range repoConfig {
		if err := n.cfg.Git.ConfigSet(ctx, tmp, kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	if err := syncTree(tmp); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	return dir, syncDir(parent)
}

func alternatesFile(repoDir string) string {
	return filepath.Join(repoDir, "objects", "info", "alternates")
}

// linkPool points the repo's alternates at the pool, if the pool is on this node. It reports
// whether the repo is linked.
func (n *Node) linkPool(repoDir string, pool int64) (bool, error) {
	if pool <= 0 {
		return false, nil
	}
	if _, err := os.Stat(alternatesFile(repoDir)); err == nil {
		return true, nil
	}
	poolObjects := filepath.Join(n.PoolDir(pool), "objects")
	if _, err := os.Stat(poolObjects); err != nil {
		return false, nil //nolint:nilerr // no pool here: the repo keeps its own objects
	}
	rel, err := filepath.Rel(filepath.Join(repoDir, "objects"), poolObjects)
	if err != nil {
		return false, err
	}
	info := filepath.Dir(alternatesFile(repoDir))
	if err := os.MkdirAll(info, 0o750); err != nil {
		return false, err
	}
	tmp := alternatesFile(repoDir) + ".tmp"
	if err := os.WriteFile(tmp, []byte(rel+"\n"), 0o600); err != nil {
		return false, err
	}
	if err := syncDir(tmp); err != nil { // fsyncs a file as well
		return false, err
	}
	if err := os.Rename(tmp, alternatesFile(repoDir)); err != nil {
		return false, err
	}
	return true, syncDir(info)
}

// DeleteRepo implements transport.NodeServer. Under the maintenance lock and then the repo
// lock (the order maintenance takes them), the repo directory is renamed aside, so nothing
// opens a half-removed repo, and then removed. Prepared txns of the repo are left to the
// txn sweep, which finds no repo to promote into.
func (n *Node) DeleteRepo(ctx context.Context, repo transport.RepoID) error {
	if err := n.inject(ctx, false); err != nil {
		return err
	}
	if repo <= 0 {
		return fmt.Errorf("%w: repo %d", transport.ErrRejected, repo)
	}
	unlockMaint := n.maint.locks.lock(repo)
	defer unlockMaint()
	unlock := n.locks.lock(repo)
	defer unlock()
	return removeDir(n.RepoDir(repo))
}

// DeletePool implements transport.NodeServer. The reconciler calls it only once no live repo
// is a member, so no alternates file here still points into it.
func (n *Node) DeletePool(ctx context.Context, pool int64) error {
	if err := n.inject(ctx, false); err != nil {
		return err
	}
	if pool <= 0 {
		return fmt.Errorf("%w: pool %d", transport.ErrRejected, pool)
	}
	unlock := n.maint.locks.lock(poolKey(pool))
	defer unlock()
	return removeDir(n.PoolDir(pool))
}

// removeDir renames dir aside, so nothing opens it half-removed, removes it and syncs its
// parent. A missing dir is already removed.
func removeDir(dir string) error {
	parent := filepath.Dir(dir)
	trash := filepath.Join(parent, ".deleting-"+filepath.Base(dir))
	if err := os.Rename(dir, trash); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(trash); err != nil {
		return err
	}
	if _, err := os.Stat(parent); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return syncDir(parent)
}

// LeavePool implements transport.NodeServer. Under the repo lock, so no Promote or Apply
// lands between the copy and the unlink.
func (n *Node) LeavePool(ctx context.Context, repo transport.RepoID) error {
	if err := n.inject(ctx, false); err != nil {
		return err
	}
	dir, err := n.checkedRepo(ctx, repo)
	if err != nil {
		return err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	if _, err := os.Stat(alternatesFile(dir)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := n.cfg.Git.RepackLocal(ctx, dir); err != nil {
		return err
	}
	if err := os.Remove(alternatesFile(dir)); err != nil {
		return err
	}
	return syncDir(filepath.Dir(alternatesFile(dir)))
}
