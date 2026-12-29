-- Replica state and the ref log, as a node reads and advances them (design §5.1 step 8).
-- The node runs these as node_<id>; its update policy limits it to its own replica rows.

-- name: GetRefLog :one
SELECT updates FROM ref_log WHERE repo_id = @repo_id AND generation = @generation;

-- name: GetAppliedGeneration :one
SELECT applied_generation FROM replicas WHERE repo_id = @repo_id AND node_id = @node_id;

-- name: CASAppliedGeneration :execrows
-- I4: one step at a time, compare-and-swap.
UPDATE replicas
   SET applied_generation = @to_generation, updated_at = now()
 WHERE repo_id = @repo_id AND node_id = @node_id AND applied_generation = @from_generation;

-- name: RepoSnapshot :many
-- PostgreSQL's refs and generation in one statement, so they are consistent (design §7 step 3).
-- RLS shows a node the refs of repos it holds a replica of; an empty repo is one row with no ref.
SELECT p.generation, p.object_format, p.pool_id, p.head, p.incarnation, r.name, r.target
  FROM repos p LEFT JOIN refs r ON r.repo_id = p.id
 WHERE p.id = @repo_id;

-- name: LiveTxns :many
-- Transactions whose incoming/<txid> must stay (M2.C4). RLS shows a node only live rows.
SELECT id FROM txns WHERE state IN ('preparing', 'promoted');

-- name: HealSources :many
-- Where a restarting node can fetch from: the repo's other healthy replicas on live nodes,
-- furthest ahead first (M2.L3).
SELECT r.node_id FROM replicas r JOIN nodes n ON n.id = r.node_id
 WHERE r.repo_id = @repo_id AND r.node_id <> @node_id AND r.state = 'healthy' AND n.state <> 'dead'
 ORDER BY r.applied_generation DESC, n.last_heartbeat DESC;

-- name: PruneGuard :one
-- I5: this node's applied_generation and the repo's generation, read in one statement.
SELECT rp.applied_generation, p.generation
  FROM replicas rp JOIN repos p ON p.id = rp.repo_id
 WHERE rp.repo_id = @repo_id AND rp.node_id = @node_id;

-- name: HeldReplicas :many
-- The replicas this node has applied something to: their repos must be on its disk (F13).
SELECT repo_id FROM replicas
 WHERE node_id = @node_id AND applied_generation > 0 AND state <> 'removing'
 ORDER BY repo_id;

-- name: SetReplicasLost :execrows
-- Stamps this node's replicas in missing as lost (keeping the first stamp) and clears the
-- stamp on the others: the node's periodic disk check (migration 0021).
UPDATE replicas
   SET lost_at = CASE WHEN repo_id = ANY(@missing::bigint[]) THEN coalesce(lost_at, now()) END
 WHERE node_id = @node_id AND (lost_at IS NOT NULL OR repo_id = ANY(@missing::bigint[]));

-- name: SetReplicaBytes :execrows
-- Records this node's replica's size on disk, after weekly maintenance (migration 0024).
UPDATE replicas SET bytes = @bytes WHERE repo_id = @repo_id AND node_id = @node_id;
