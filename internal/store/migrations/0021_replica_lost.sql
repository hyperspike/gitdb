-- ---------------------------------------------------------------------------------------------
-- 0021_replica_lost: replicas missing from their node's disk (M4.G1 follow-up).
--
-- Each node checks every replica_check_interval that the repos PostgreSQL says it holds are on
-- its disk, and stamps lost_at on the ones that aren't (clearing it once they are back). The
-- reconciler counts repos left with no healthy replica that isn't lost or on a dead node:
-- gitdb_repos_lost, alert GitDBRepoReplicasLost. Their only copy is the backups
-- (`gitdb-admin restore --rebuild`). A node may stamp only its own rows (node_self_update).
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE replicas ADD COLUMN lost_at timestamptz;
GRANT UPDATE (lost_at) ON replicas TO gitdb_node;

UPDATE gitdb.schema_version SET version = 21, applied_at = now();

RESET ROLE;
