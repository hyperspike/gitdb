-- ---------------------------------------------------------------------------------------------
-- 0016_backups: repo backups (M4.B1, design §9.2, §11.8).
--
-- backups gains the bundle's tips (object ids only, no ref names: the next incremental
-- excludes them) and the KEK that wraps its DEK. backup_jobs is the reconciler's lease and
-- retry state per repo; org_keks records each org's KEK and its rotations.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE backups
  ADD COLUMN tips    bytea[] NOT NULL DEFAULT '{}',
  ADD COLUMN kek_ref text    NOT NULL DEFAULT '';

CREATE INDEX backups_repo_latest ON backups (repo_id, generation DESC);

CREATE TABLE backup_jobs (
  repo_id    bigint PRIMARY KEY,
  org_id     bigint NOT NULL,
  started_at timestamptz,                         -- leased by a reconciler
  failures   int    NOT NULL DEFAULT 0,
  retry_at   timestamptz NOT NULL DEFAULT '-infinity',
  last_error text,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);

CREATE TABLE org_keks (
  org_id       bigint PRIMARY KEY REFERENCES orgs(id),
  kek_ref      text   NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  rotated_at   timestamptz NOT NULL DEFAULT now(),
  destroyed_at timestamptz
);

ALTER TABLE backup_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE backup_jobs FORCE ROW LEVEL SECURITY;
ALTER TABLE org_keks ENABLE ROW LEVEL SECURITY;
ALTER TABLE org_keks FORCE ROW LEVEL SECURITY;
CREATE POLICY reconciler_all ON backup_jobs FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON org_keks    FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);

GRANT SELECT, INSERT, UPDATE, DELETE ON backup_jobs, org_keks TO gitdb_reconciler;
GRANT SELECT ON backup_jobs, org_keks TO gitdb_backup;

UPDATE gitdb.schema_version SET version = 16, applied_at = now();

RESET ROLE;
