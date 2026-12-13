package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/hyperspike/gitdb/internal/transport"
)

// ErrDiskLost is a node whose data directory lost every repo PostgreSQL says it holds (F13).
var ErrDiskLost = errors.New("node: data directory lost")

// CheckDisk runs before the node registers. If PostgreSQL has this node at a generation of
// repos none of which is on disk, the disk was lost or replaced: serving would advertise
// replicas that are current in PostgreSQL and empty here, which the heal loop never repairs
// because they aren't behind. The node refuses to start instead, so it is marked dead and the
// reconciler re-replicates its repos elsewhere (design §12, F13). Once its replicas are
// retired it starts again, empty. Some repos missing is logged, not refused.
func (n *Node) CheckDisk(ctx context.Context) error {
	held, missing, err := n.missingReplicas(ctx)
	if err != nil {
		return err
	}
	switch {
	case len(missing) == 0:
		return nil
	case len(missing) == len(held):
		return fmt.Errorf("%w: PostgreSQL has %d replicas on node %s and none is in %s; "+
			"leave the node down until it is marked dead and its replicas move (F13)", ErrDiskLost, len(held), n.cfg.ID, n.repos)
	default:
		n.cfg.Log.ErrorContext(ctx, "replicas missing from disk; the invariant checker reports them (I1)",
			"missing", len(missing), "held", len(held), "first", int64(missing[0]))
		return nil
	}
}

// CheckReplicas runs every replica_check_interval: it stamps lost_at on the replicas
// PostgreSQL says this node holds that are missing from its disk, and clears it on those that
// are back (a rebuild, or a heal recreating one). The reconciler counts repos left with no
// replica that isn't lost, which is alert GitDBRepoReplicasLost (M4.G1 follow-up). It returns
// how many are missing, for gitdb_node_replicas_missing.
func (n *Node) CheckReplicas(ctx context.Context) (int, error) {
	_, missing, err := n.missingReplicas(ctx)
	if err != nil {
		return 0, err
	}
	if err := n.cfg.Store.SetReplicasLost(ctx, missing); err != nil {
		return 0, err
	}
	if len(missing) > 0 {
		n.cfg.Log.ErrorContext(ctx, "replicas missing from disk", "missing", len(missing), "first", int64(missing[0]))
	}
	n.missing.Store(int64(len(missing)))
	return len(missing), nil
}

// MissingReplicas is how many replicas the last CheckReplicas found missing.
func (n *Node) MissingReplicas() int { return int(n.missing.Load()) }

// missingReplicas lists the replicas PostgreSQL says this node holds, and those of them that
// aren't on its disk.
func (n *Node) missingReplicas(ctx context.Context) (held, missing []transport.RepoID, err error) {
	if held, err = n.cfg.Store.HeldReplicas(ctx); err != nil {
		return nil, nil, err
	}
	missing = []transport.RepoID{}
	for _, r := range held {
		dir, err := n.repoExists(r)
		switch {
		case errors.Is(err, transport.ErrRepoNotFound):
			missing = append(missing, r)
		case err != nil:
			return nil, nil, err
		default:
			empty, err := n.emptyButShouldNotBe(ctx, r, dir)
			if err != nil {
				return nil, nil, err
			}
			if empty {
				missing = append(missing, r)
			}
		}
	}
	return held, missing, nil
}

// emptyButShouldNotBe reports a replica whose directory exists but holds nothing (no objects
// of its own, no refs) while PostgreSQL has refs for it: an empty repo left where a lost one
// was, which counts as lost too. Only repos with no objects get the ref checks, so the usual
// cost is two directory reads.
func (n *Node) emptyButShouldNotBe(ctx context.Context, repo transport.RepoID, dir string) (bool, error) {
	if has, err := hasObjects(dir); err != nil || has {
		return false, err
	}
	local, err := n.cfg.Git.ForEachRef(ctx, dir)
	if err != nil || len(local) > 0 {
		return false, err
	}
	snap, err := n.cfg.Store.Snapshot(ctx, repo)
	if err != nil {
		return false, err
	}
	return len(snap.Refs) > 0, nil
}

// hasObjects reports whether a repo has objects of its own: a loose object directory, a file
// in objects/pack, or an alternates link (a fork borrowing from its pool).
func hasObjects(dir string) (bool, error) {
	objs := filepath.Join(dir, "objects")
	names, err := readNames(objs, -1)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if name != "info" && name != "pack" {
			return true, nil
		}
	}
	if packs, err := readNames(filepath.Join(objs, "pack"), 1); err != nil || len(packs) > 0 {
		return len(packs) > 0, err
	}
	_, err = os.Stat(filepath.Join(objs, "info", "alternates"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func readNames(dir string, n int) ([]string, error) {
	f, err := os.Open(dir) // #nosec G304 -- a path under the node's data directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(n)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return names, err
}
