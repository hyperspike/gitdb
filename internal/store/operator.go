package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OperatorStore is what gitdb-operator (M4.K1) does in PostgreSQL, as gitdb_operator
// (migration 0022): read node and replica counts, change node states, and manage per-node
// logins. It never sees a repo's name or a ref.
type OperatorStore struct {
	Pool *pgxpool.Pool
}

// OperatorNode is one row of nodes with its replica counts.
type OperatorNode struct {
	ID           string
	State        string // active, draining or dead
	HeartbeatAge time.Duration
	// Replicas counts its replicas that aren't removing: a draining node is done when this
	// reaches 0. A replica turns removing only once its replacement elsewhere is current
	// (design §7, replace replicas), and its row stays for archive_grace.
	Replicas int
	// Behind counts its replicas that aren't removing and are healing or lack a generation.
	Behind int
	// Zone and Host are its failure domain (design §7, "Placement").
	Zone, Host string
}

// Nodes lists every node, in id order.
func (s OperatorStore) Nodes(ctx context.Context) ([]OperatorNode, error) {
	rows, err := s.Pool.Query(ctx, `SELECT n.id, n.state, extract(epoch FROM now() - n.last_heartbeat)::float8,
		  (SELECT count(*) FROM replicas r WHERE r.node_id = n.id AND r.state <> 'removing'),
		  (SELECT count(*) FROM replicas r JOIN repos p ON p.id = r.repo_id
		    WHERE r.node_id = n.id AND r.state <> 'removing' AND p.deleted_at IS NULL
		      AND (r.state = 'healing' OR r.applied_generation < p.generation)),
		  n.zone, n.host
		FROM nodes n ORDER BY n.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (OperatorNode, error) {
		var (
			n           OperatorNode
			secs        float64
			reps, behnd int64
		)
		err := r.Scan(&n.ID, &n.State, &secs, &reps, &behnd, &n.Zone, &n.Host)
		n.HeartbeatAge = time.Duration(secs * float64(time.Second))
		n.Replicas, n.Behind = int(reps), int(behnd)
		return n, err
	})
}

// SetNodeDomain writes where a node runs (design §7, "Placement"; migration 0023).
func (s OperatorStore) SetNodeDomain(ctx context.Context, id, zone, host string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE nodes SET zone = $2, host = $3
		WHERE id = $1 AND (zone, host) IS DISTINCT FROM ($2, $3)`, id, zone, host)
	return err
}

// BelowQuorum counts hot repos with fewer than quorum healthy replicas on active nodes whose
// heartbeat is younger than alive: the reconciler's gitdb_repos_below_quorum.
func (s OperatorStore) BelowQuorum(ctx context.Context, quorum int, alive time.Duration) (int, error) {
	var n int64
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM repos p
		WHERE p.deleted_at IS NULL AND p.generation > 0 AND p.tier = 'hot'
		  AND (SELECT count(*) FROM replicas rp
		         JOIN nodes n ON n.id = rp.node_id AND n.state = 'active'
		              AND n.last_heartbeat > now() - $2::bigint * interval '1 microsecond'
		        WHERE rp.repo_id = p.id AND rp.state = 'healthy') < $1`,
		quorum, alive.Microseconds()).Scan(&n)
	return int(n), err
}

// SetNodeState is `gitdb-admin node drain|undrain|dead`, as the operator.
func (s OperatorStore) SetNodeState(ctx context.Context, id, action string) (string, error) {
	return setNodeState(ctx, s.Pool, id, action)
}

// NodeLogin is the PostgreSQL login of a node (design §11.7).
func NodeLogin(id string) string { return "node_" + id }

// EnsureNodeLogin creates the node's login in gitdb_node if it doesn't exist, and lets it log
// in if it does. It reports whether it created it. Authentication (a client certificate whose
// CN is the login, or a password) is the deployment's: the role has no password.
func (s OperatorStore) EnsureNodeLogin(ctx context.Context, id string) (bool, error) {
	role := pgx.Identifier{NodeLogin(id)}.Sanitize()
	if len(NodeLogin(id)) > 63 {
		return false, fmt.Errorf("store: node id %q is too long for a login", id)
	}
	var exists bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, NodeLogin(id)).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		_, err := s.Pool.Exec(ctx, "ALTER ROLE "+role+" LOGIN")
		if isInsufficientPrivilege(err) {
			return false, nil // provisioned by someone else; theirs to manage
		}
		return false, err
	}
	_, err := s.Pool.Exec(ctx, "CREATE ROLE "+role+" LOGIN IN ROLE gitdb_node")
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42710" { // duplicate_object: created concurrently
		return false, nil
	}
	return err == nil, err
}

// EnsureNodeLoginDSN is EnsureNodeLogin on a pool of its own, for `gitdb-admin node login`:
// a deployer that runs a node without gitdb-operator (forge-operator's one-pod Hagane) makes
// the node's login as gitdb_operator, as gitdb-operator would.
func EnsureNodeLoginDSN(ctx context.Context, dsn, id string) (bool, error) {
	pool, err := Open(ctx, dsn)
	if err != nil {
		return false, err
	}
	defer pool.Close()
	return OperatorStore{Pool: pool}.EnsureNodeLogin(ctx, id)
}

// DisableNodeLogin stops a retired node's login from connecting. The role stays: rows name
// node ids, not roles, but the audit trail is clearer with the login kept.
func (s OperatorStore) DisableNodeLogin(ctx context.Context, id string) error {
	_, err := s.Pool.Exec(ctx, "ALTER ROLE "+pgx.Identifier{NodeLogin(id)}.Sanitize()+" NOLOGIN")
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42704" { // undefined_object
		return nil
	}
	if isInsufficientPrivilege(err) {
		return nil
	}
	return err
}

func isInsufficientPrivilege(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}
