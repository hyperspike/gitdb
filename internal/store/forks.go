package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/placement"
	"github.com/hyperspike/gitdb/internal/transport"
)

// CreateFork implements adminapi.ForkStore.
func (s AdminStore) CreateFork(ctx context.Context, actor *auth.Principal, srcOrg, srcRepo, org int64, path string,
	live []adminapi.Node, rf int) (adminapi.ForkPlacement, error) {
	var fp adminapi.ForkPlacement
	method := actor.Method
	if method == "" {
		method = "token"
	}
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		var poolNodes []string
		if err := tx.QueryRow(ctx, `SELECT repo_id, pool_id, pool_nodes, protection_level, object_format
			FROM gitdb.admin_create_fork($1, $2, $3, $4, $5, $6, $7)`,
			actor.ID, cred(actor), method, srcOrg, srcRepo, org, path).
			Scan(&fp.Repo.ID, &fp.Pool, &poolNodes, &fp.Repo.ProtectionLevel, &fp.ObjectFormat); err != nil {
			return err
		}
		fp.Repo.Path, fp.Repo.Generation = path, 1
		// Only the pool's nodes, a hard constraint; spread among them (design §7, "Placement").
		var cands []placement.Node
		for _, n := range live {
			if slices.Contains(poolNodes, string(n.ID)) {
				cands = append(cands, n.Placement())
			}
		}
		for _, n := range placement.Pick(cands, nil, rf) {
			fp.Nodes = append(fp.Nodes, transport.NodeID(n.ID))
		}
		if len(fp.Nodes) < rf {
			return fmt.Errorf("%w: %d of the pool's nodes are live, %d needed", adminapi.ErrNoNodes, len(fp.Nodes), rf)
		}
		for _, n := range fp.Nodes {
			if _, err := tx.Exec(ctx, `INSERT INTO replicas (repo_id, node_id, state) VALUES ($1, $2, 'healthy')`, fp.Repo.ID, string(n)); err != nil {
				return err
			}
		}
		return nil
	})
	return fp, err
}

// DetachFork implements adminapi.ForkStore.
func (s AdminStore) DetachFork(ctx context.Context, actor *auth.Principal, org, repo int64) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_detach_fork($1, $2, $3)`, actor.ID, cred(actor), repo)
		return err
	})
}

// RepoReplicas implements adminapi.ForkStore.
func (s AdminStore) RepoReplicas(ctx context.Context, repo int64) ([]transport.NodeID, error) {
	rows, err := s.Pool.Query(ctx, `SELECT node_id FROM replicas WHERE repo_id = $1 AND state <> 'removing' ORDER BY node_id`, repo)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (transport.NodeID, error) {
		var n string
		err := r.Scan(&n)
		return transport.NodeID(n), err
	})
}
