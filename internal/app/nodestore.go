package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/transport"
)

// nodeStore is node.Store over PostgreSQL, run as the node's own login.
type nodeStore struct {
	q  *db.Queries
	id string
}

// NewNodeStore returns the node's PostgreSQL store.
func NewNodeStore(q *db.Queries, id string) node.Store { return &nodeStore{q: q, id: id} }

func (s *nodeStore) RefLog(ctx context.Context, repo transport.RepoID, gen transport.Generation) ([]reflog.Update, error) {
	b, err := s.q.GetRefLog(ctx, db.GetRefLogParams{RepoID: int64(repo), Generation: int64(gen)})
	if err != nil {
		return nil, fmt.Errorf("ref_log %d@%d: %w", repo, gen, err)
	}
	return reflog.Decode(b)
}

func (s *nodeStore) Applied(ctx context.Context, repo transport.RepoID) (transport.Generation, error) {
	g, err := s.q.GetAppliedGeneration(ctx, db.GetAppliedGenerationParams{RepoID: int64(repo), NodeID: s.id})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("%w: no replica row for repo %d on %s", transport.ErrRepoNotFound, repo, s.id)
	}
	return transport.Generation(g), err
}

func (s *nodeStore) CASApplied(ctx context.Context, repo transport.RepoID, from, to transport.Generation) (bool, error) {
	n, err := s.q.CASAppliedGeneration(ctx, db.CASAppliedGenerationParams{
		RepoID: int64(repo), NodeID: s.id, FromGeneration: int64(from), ToGeneration: int64(to)})
	return n == 1, err
}

func (s *nodeStore) Snapshot(ctx context.Context, repo transport.RepoID) (node.Snapshot, error) {
	rows, err := s.q.RepoSnapshot(ctx, int64(repo))
	if err != nil {
		return node.Snapshot{}, err
	}
	if len(rows) == 0 {
		return node.Snapshot{}, fmt.Errorf("%w: repo %d", transport.ErrRepoNotFound, repo)
	}
	snap := node.Snapshot{Generation: transport.Generation(rows[0].Generation), ObjectFormat: rows[0].ObjectFormat, Refs: map[string]string{}}
	for _, r := range rows {
		if r.Name != nil {
			snap.Refs[*r.Name] = hex.EncodeToString(r.Target)
		}
	}
	return snap, nil
}

func (s *nodeStore) LiveTxns(ctx context.Context) ([]transport.TxID, error) {
	ids, err := s.q.LiveTxns(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]transport.TxID, 0, len(ids))
	for _, id := range ids {
		if id.Valid {
			out = append(out, transport.TxID(id.Bytes))
		}
	}
	return out, nil
}

func (s *nodeStore) HealSources(ctx context.Context, repo transport.RepoID) ([]transport.NodeID, error) {
	ids, err := s.q.HealSources(ctx, db.HealSourcesParams{RepoID: int64(repo), NodeID: s.id})
	out := make([]transport.NodeID, len(ids))
	for i, id := range ids {
		out[i] = transport.NodeID(id)
	}
	return out, err
}
