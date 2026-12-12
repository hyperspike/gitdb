package app

import (
	"context"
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
