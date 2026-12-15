-- ---------------------------------------------------------------------------------------------
-- 0023_failure_domains: where each node runs, so a repo's replicas spread across hosts and
-- zones (design §7, "Placement"; after M4.K1).
--
-- zone and host are free text; '' means unknown. An unknown host counts as a host of its own,
-- as every node did before. A node writes its own from its zone and host settings when they
-- are set, and leaves them alone when not; on Kubernetes gitdb-operator writes them from the
-- pod's Kubernetes node and its topology.kubernetes.io/zone label.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE nodes ADD COLUMN zone text NOT NULL DEFAULT '',
                  ADD COLUMN host text NOT NULL DEFAULT '';

GRANT INSERT (zone, host), UPDATE (zone, host) ON nodes TO gitdb_node;
GRANT UPDATE (zone, host) ON nodes TO gitdb_operator;

UPDATE gitdb.schema_version SET version = 23, applied_at = now();

RESET ROLE;
