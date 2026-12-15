-- ---------------------------------------------------------------------------------------------
-- 0024_rebalance: moving replicas off full nodes (design §7, "Placement"; after M4.K1).
--
-- bytes is a replica's size on its node's disk, written by the node after each weekly
-- maintenance (NULL until the first). The reconciler sizes a repo by its largest replica, and
-- moves replicas from nodes fuller than the cluster's mean onto emptier ones.
--
-- move_from is, on a healing replica, the node it replaces: once the seed is current,
-- FinishSeed gives up the replica there rather than the worst-placed one.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE replicas ADD COLUMN bytes bigint CHECK (bytes >= 0),
                     ADD COLUMN move_from text;
GRANT UPDATE (bytes) ON replicas TO gitdb_node;

UPDATE gitdb.schema_version SET version = 24, applied_at = now();

RESET ROLE;
