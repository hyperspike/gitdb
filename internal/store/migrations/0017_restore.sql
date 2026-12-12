-- ---------------------------------------------------------------------------------------------
-- 0017_restore: restoring repos from backups (M4.B2, design §9.2).
--
-- A restore is an ordinary forward push that the reconciler runs: generation N+1, recorded in
-- ref_log under the system:restore principal with auth_method 'restore'. The reconciler gets
-- write access to refs for it. restore_jobs holds requests from gitdb-admin and their outcome.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- System principals: GitDB acting on its own, owned by no org, with no credentials.
ALTER TABLE principals DROP CONSTRAINT principals_kind_check,
  ADD CONSTRAINT principals_kind_check CHECK (kind IN ('user', 'service', 'system'));
ALTER TABLE principals DROP CONSTRAINT principals_check,
  ADD CONSTRAINT principals_check CHECK (kind <> 'service' OR owner_org_id IS NOT NULL);
-- A fixed negative id keeps it out of the sequence and out of every test's way.
INSERT INTO principals (id, kind, name) VALUES (-1, 'system', 'system:restore');

ALTER TABLE ref_log DROP CONSTRAINT ref_log_auth_method_check,
  ADD CONSTRAINT ref_log_auth_method_check
  CHECK (auth_method IN ('token','ssh_key','ssh_cert','oidc_session','federated','restore'));

CREATE POLICY reconciler_restore ON refs FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);
GRANT INSERT, UPDATE, DELETE ON refs TO gitdb_reconciler;

CREATE TABLE restore_jobs (
  id                 bigserial PRIMARY KEY,
  repo_id            bigint NOT NULL,
  org_id             bigint NOT NULL,
  backup_generation  bigint NOT NULL,            -- the backup restored (the chain ending there)
  prune_newer_refs   boolean NOT NULL DEFAULT false,
  requested_by       text   NOT NULL,            -- who ran gitdb-admin (free text, for the audit log)
  state              text   NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','running','done','failed')),
  started_at         timestamptz,                -- lease while running
  attempts           int    NOT NULL DEFAULT 0,
  result_generation  bigint,                     -- the forward generation the restore committed
  error              text,
  created_at         timestamptz NOT NULL DEFAULT now(),
  finished_at        timestamptz,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id),
  CHECK ((state = 'done') = (result_generation IS NOT NULL))
);
CREATE INDEX restore_jobs_open ON restore_jobs (created_at) WHERE state IN ('pending','running');
-- One restore of a repo at a time.
CREATE UNIQUE INDEX restore_jobs_one ON restore_jobs (repo_id) WHERE state IN ('pending','running');

ALTER TABLE restore_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE restore_jobs FORCE ROW LEVEL SECURITY;
CREATE POLICY reconciler_all ON restore_jobs FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);
GRANT SELECT, INSERT, UPDATE, DELETE ON restore_jobs TO gitdb_reconciler;
GRANT USAGE ON SEQUENCE restore_jobs_id_seq TO gitdb_reconciler;

UPDATE gitdb.schema_version SET version = 17, applied_at = now();

RESET ROLE;
