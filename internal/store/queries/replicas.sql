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
