-- ---------------------------------------------------------------------------------------------
-- 0019_backup_sweep: orphaned backup objects (M4.B4, F17).
--
-- A backup that dies after its bundle is uploaded leaves objects no backups row names. A
-- failed attempt, or a lease taken over from one that never finished, marks the repo; the
-- reconciler then sweeps the repo's backup prefix under the backup lease, deleting what no
-- row names, and clears the mark. The bucket's lifecycle rules (incomplete multipart uploads)
-- cover the rest.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE backup_jobs ADD COLUMN sweep boolean NOT NULL DEFAULT false;

UPDATE gitdb.schema_version SET version = 19, applied_at = now();

RESET ROLE;
