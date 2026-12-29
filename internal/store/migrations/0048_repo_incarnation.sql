-- ---------------------------------------------------------------------------------------------
-- 0048_repo_incarnation: which repo a node's directory belongs to.
--
-- A node keeps a replica at repos/NN/<id>.git, and nothing on disk said which repo that was.
-- When an id named a different repo than the directory held, the node served the old one's
-- refs: a fresh database on an old disk, or an id that point-in-time recovery wound back and
-- handed out again. incarnation is a random id per row. A node writes it into the directory it
-- creates and compares it before first use; a directory whose stamp differs is quarantined,
-- never served (docs/ops/repo-incarnation.md).
--
-- Every row gets one now, including those that exist: nodes adopt their existing directories
-- by comparing refs on first use after the upgrade, and stamp them. Nodes read it with the
-- snapshot, under the SELECT on repos they already have.
--
-- Forward-only (plan §3): there is no Down section. The previous release never reads the column.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE repos ADD COLUMN incarnation uuid NOT NULL DEFAULT gen_random_uuid();

UPDATE gitdb.schema_version SET version = 48, applied_at = now();

RESET ROLE;
