-- ---------------------------------------------------------------------------------------------
-- 0020_rebuild: restoring a repo whose replicas are all lost, and schema compatibility for
-- rolling upgrades (M4.G1).
--
-- restore_jobs.rebuild: the reconciler stages the backup chain into fresh repos on the repo's
-- replicas instead of into existing ones, and the commit names every ref of the backup, so a
-- rebuilt replica applies it (design §9.2).
--
-- schema_version.min_binary: the oldest binary schema version that still works against this
-- schema. Upgrades run migrations before the rollout (plan §8), so old binaries meet a newer
-- schema, and one that restarts mid-rollout must not refuse it. A binary accepts a newer
-- schema when its own version is at least min_binary. A migration that breaks older binaries
-- (none should, plan §8) raises it.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE restore_jobs ADD COLUMN rebuild boolean NOT NULL DEFAULT false;

ALTER TABLE gitdb.schema_version ADD COLUMN min_binary int NOT NULL DEFAULT 19;

UPDATE gitdb.schema_version SET version = 20, min_binary = 19, applied_at = now();

RESET ROLE;
