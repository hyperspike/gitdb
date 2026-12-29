package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/transport"
)

// nodeStore is node.Store over PostgreSQL, run as the node's own login.
type nodeStore struct {
	q  *db.Queries
	id string

	violations prometheus.Counter
	log        *slog.Logger
}

// ErrIdentity is a write PostgreSQL refused because this node's login doesn't own the row
// (design §11.7, F35): a misconfigured or compromised node.
var ErrIdentity = errors.New("app: database login does not own this node's rows")

func (s *nodeStore) withViolations(reg prometheus.Registerer, log *slog.Logger) *nodeStore {
	s.violations = prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_node_identity_violations_total",
		Help: "Writes to replicas that row-level security refused because the login is another node's (F35). Alert on any."})
	if reg != nil {
		reg.MustRegister(s.violations)
	}
	s.log = log
	return s
}

// checkNodeIdentity refuses to start a node whose database login isn't node_<node_id>
// (M2.L4): the per-node policies would then silently refuse every CAS.
func checkNodeIdentity(ctx context.Context, pool *pgxpool.Pool, id string) error {
	var who string
	if err := pool.QueryRow(ctx, `SELECT gitdb.session_node()`).Scan(&who); err != nil {
		return fmt.Errorf("node identity: the database login must be node_%s (design §11.7): %w", id, err)
	}
	if who != id {
		return fmt.Errorf("node identity: logged into PostgreSQL as node_%s but node_id is %s (design §11.7)", who, id)
	}
	return nil
}

// NewNodeStore returns the node's PostgreSQL store.
func NewNodeStore(q *db.Queries, id string) node.Store { return newNodeStore(q, id) }

func newNodeStore(q *db.Queries, id string) *nodeStore { return &nodeStore{q: q, id: id} }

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

func (s *nodeStore) PruneGuard(ctx context.Context, repo transport.RepoID) (applied, generation transport.Generation, err error) {
	row, err := s.q.PruneGuard(ctx, db.PruneGuardParams{RepoID: int64(repo), NodeID: s.id})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, fmt.Errorf("%w: no replica row for repo %d on %s", transport.ErrRepoNotFound, repo, s.id)
	}
	return transport.Generation(row.AppliedGeneration), transport.Generation(row.Generation), err
}

func (s *nodeStore) HeldReplicas(ctx context.Context) ([]transport.RepoID, error) {
	ids, err := s.q.HeldReplicas(ctx, s.id)
	out := make([]transport.RepoID, len(ids))
	for i, id := range ids {
		out[i] = transport.RepoID(id)
	}
	return out, err
}

func (s *nodeStore) SetReplicasLost(ctx context.Context, missing []transport.RepoID) error {
	ids := make([]int64, len(missing))
	for i, r := range missing {
		ids[i] = int64(r)
	}
	_, err := s.q.SetReplicasLost(ctx, db.SetReplicasLostParams{Missing: ids, NodeID: s.id})
	return err
}

func (s *nodeStore) SetReplicaBytes(ctx context.Context, repo transport.RepoID, bytes int64) error {
	_, err := s.q.SetReplicaBytes(ctx, db.SetReplicaBytesParams{RepoID: int64(repo), NodeID: s.id, Bytes: &bytes})
	return err
}

func (s *nodeStore) CASApplied(ctx context.Context, repo transport.RepoID, from, to transport.Generation) (bool, error) {
	n, err := s.q.CASAppliedGeneration(ctx, db.CASAppliedGenerationParams{
		RepoID: int64(repo), NodeID: s.id, FromGeneration: int64(from), ToGeneration: int64(to)})
	if err != nil || n == 1 {
		return n == 1, err
	}
	// 0 rows: normally someone moved it first. But generations only rise, so if the row is
	// still at from, it was row-level security that refused the update (F35).
	cur, err := s.q.GetAppliedGeneration(ctx, db.GetAppliedGenerationParams{RepoID: int64(repo), NodeID: s.id})
	if err == nil && cur == int64(from) {
		if s.violations != nil {
			s.violations.Inc()
		}
		if s.log != nil {
			s.log.ErrorContext(ctx, "replicas update refused by row-level security: this login is not the node it claims (F35)",
				"repo", int64(repo), "node_id", s.id)
		}
		return false, fmt.Errorf("%w: CAS of repo %d on %s", ErrIdentity, repo, s.id)
	}
	return false, nil
}

func (s *nodeStore) Snapshot(ctx context.Context, repo transport.RepoID) (node.Snapshot, error) {
	rows, err := s.q.RepoSnapshot(ctx, int64(repo))
	if err != nil {
		return node.Snapshot{}, err
	}
	if len(rows) == 0 {
		return node.Snapshot{}, fmt.Errorf("%w: repo %d", transport.ErrRepoNotFound, repo)
	}
	snap := node.Snapshot{Generation: transport.Generation(rows[0].Generation), ObjectFormat: rows[0].ObjectFormat,
		Head: rows[0].Head, Refs: map[string]string{}}
	if rows[0].Incarnation.Valid {
		snap.Incarnation = rows[0].Incarnation.String()
	}
	if rows[0].PoolID != nil {
		snap.PoolID = *rows[0].PoolID
	}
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
