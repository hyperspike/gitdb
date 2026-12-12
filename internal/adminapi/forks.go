package adminapi

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ForkPlacement is a new fork and where it lives: on its pool's nodes (design §8.2).
type ForkPlacement struct {
	Repo         Repo
	Pool         int64
	ObjectFormat string
	Nodes        []transport.NodeID
}

// ForkStore is the Store's fork-network part (M3.M2).
type ForkStore interface {
	// CreateFork creates the fork (and the source's pool on its first fork) and places its
	// replicas on the first rf of the pool's nodes that are in live, all in one transaction.
	CreateFork(ctx context.Context, actor *auth.Principal, srcOrg, srcRepo, org int64, path string, live []transport.NodeID, rf int) (ForkPlacement, error)
	// DetachFork unlinks a repo from its pool in PostgreSQL.
	DetachFork(ctx context.Context, actor *auth.Principal, org, repo int64) error
	// RepoReplicas lists the nodes holding a repo.
	RepoReplicas(ctx context.Context, repo int64) ([]transport.NodeID, error)
}

// poolTimeout bounds fork creation's pool syncs and heals: the first sync copies the upstream.
const poolTimeout = 10 * time.Minute

// liveNodes returns the active nodes with a fresh heartbeat, most free space first.
func (a *API) liveNodes(ctx context.Context) ([]Node, error) {
	nodes, err := a.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	nodes = slices.DeleteFunc(nodes, func(n Node) bool {
		return n.State != "active" || (a.cfg.HeartbeatTTL > 0 && n.HeartbeatAge > a.cfg.HeartbeatTTL)
	})
	slices.SortStableFunc(nodes, func(x, y Node) int {
		if x.FreeBytes != y.FreeBytes {
			if x.FreeBytes > y.FreeBytes {
				return -1
			}
			return 1
		}
		if x.ID < y.ID {
			return -1
		}
		return 1
	})
	return nodes, nil
}

// createFork forks a repo (design §8.2): PostgreSQL gets the fork at generation 1 with the
// source's refs; then each of the pool's nodes syncs the source into the pool and heals the
// fork, which links it to the pool and finds every object already there. If a node fails,
// the fork is deleted again and the caller may retry.
func (a *API) createFork(r *request) (any, error) {
	o, src, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Org  string `json:"org"`
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in.Name == "" {
		in.Name = r.PathValue("repo")
	}
	if err := checkName("repo", in.Name); err != nil {
		return nil, err
	}
	to := o
	if in.Org != "" && in.Org != o.Name {
		if to, err = a.cfg.Store.OrgByName(r.ctx, in.Org); err != nil {
			return nil, err
		}
	}
	nodes, err := a.liveNodes(r.ctx)
	if err != nil {
		return nil, err
	}
	live := make([]transport.NodeID, len(nodes))
	for i, n := range nodes {
		live[i] = n.ID
	}
	path := to.Name + "/" + in.Name
	fp, err := a.cfg.Store.CreateFork(r.ctx, r.actor, o.ID, src.ID, to.ID, path, live, a.cfg.Replication)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, poolTimeout)
	defer cancel()
	for i, n := range fp.Nodes {
		sibling := fp.Nodes[(i+1)%len(fp.Nodes)]
		err := a.seedFork(ctx, n, sibling, fp, transport.RepoID(src.ID))
		if err == nil {
			continue
		}
		a.cfg.Log.WarnContext(r.ctx, "admin api: fork on node failed; rolling back", "node", n, "repo", fp.Repo.ID, "err", err)
		if derr := a.cfg.Store.DeleteRepo(context.WithoutCancel(r.ctx), r.actor, to.ID, fp.Repo.ID); derr != nil {
			a.cfg.Log.ErrorContext(r.ctx, "admin api: rollback of fork failed", "repo", fp.Repo.ID, "err", derr)
		}
		return nil, fmt.Errorf("%w: node %s: %v", ErrNoNodes, n, err)
	}
	return map[string]any{"id": fp.Repo.ID, "path": fp.Repo.Path, "protection_level": fp.Repo.ProtectionLevel,
		"generation": fp.Repo.Generation, "forked_from": src.Path, "pool": fp.Pool}, nil
}

func (a *API) seedFork(ctx context.Context, n, sibling transport.NodeID, fp ForkPlacement, src transport.RepoID) error {
	cl, err := a.cfg.Nodes.Get(n)
	if err != nil {
		return err
	}
	if _, err := cl.SyncPool(ctx, transport.PoolSync{Pool: fp.Pool, ObjectFormat: fp.ObjectFormat,
		Members: []transport.RepoID{src}, Partial: true}); err != nil {
		return err
	}
	_, err = cl.Heal(ctx, transport.RepoID(fp.Repo.ID), transport.Generation(fp.Repo.Generation), sibling)
	return err
}

// detachFork takes a fork out of its network: every replica copies what it borrows from the
// pool and unlinks, and only then does PostgreSQL forget the pool, so a replica that couldn't
// leave still has the pool's refs protecting its objects. Retrying is safe.
func (a *API) detachFork(r *request) (any, error) {
	o, rp, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	nodes, err := a.cfg.Store.RepoReplicas(r.ctx, rp.ID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, poolTimeout)
	defer cancel()
	for _, n := range nodes {
		cl, err := a.cfg.Nodes.Get(n)
		if err == nil {
			err = cl.LeavePool(ctx, transport.RepoID(rp.ID))
		}
		if err != nil {
			return nil, fmt.Errorf("%w: node %s: %v", ErrNoNodes, n, err)
		}
	}
	return map[string]string{"status": "detached"}, a.cfg.Store.DetachFork(r.ctx, r.actor, o.ID, rp.ID)
}
