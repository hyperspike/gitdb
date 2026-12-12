-- ---------------------------------------------------------------------------------------------
-- 0011_secret_scan: secret scanning (M3.A3, design §11.9).
--
-- secret_findings gains the rule's category, and principal_id becomes optional: a finding from
-- the baseline rescan has no pusher. The router inserts a push's findings, its skip and bypass
-- audit rows, and a rescan job inside the CAS transaction. The reconciler works the rescan
-- queue, re-baselines a repo when the rule set changes, and revokes a live GitDB token found
-- in a public repo through gitdb.revoke_leaked_credential.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE secret_findings
  ADD COLUMN category text NOT NULL DEFAULT 'credential'
      CHECK (category IN ('credential','generic','pii','export_marker','gitdb_token')),
  ADD COLUMN line int,
  ADD COLUMN credential_id bigint REFERENCES credentials(id), -- a GitDB token's credential, live or not
  ADD COLUMN resolved_by bigint REFERENCES principals(id),
  ADD COLUMN resolved_at timestamptz,
  ALTER COLUMN principal_id DROP NOT NULL;
CREATE INDEX secret_findings_dedupe ON secret_findings (repo_id, blob_oid, fingerprint);

-- Work for the reconciler's rescan loop. tips are the objects to scan from; exclude what to
-- leave out (NULL: scan everything reachable from tips, for a baseline).
CREATE TABLE secret_scan_queue (
  id            bigserial PRIMARY KEY,
  org_id        bigint NOT NULL,
  repo_id       bigint NOT NULL,
  reason        text   NOT NULL CHECK (reason IN ('skipped','baseline')),
  generation    bigint NOT NULL,                 -- a replica must have applied this to scan
  tips          bytea[] NOT NULL,
  exclude       bytea[],
  txid          uuid,                            -- the push that was skipped
  principal_id  bigint REFERENCES principals(id),
  rules_version text,                            -- baseline: the rule set it scans with
  attempts      int    NOT NULL DEFAULT 0,
  next_at       timestamptz NOT NULL DEFAULT now(),
  last_error    text,
  created_at    timestamptz NOT NULL DEFAULT now(),
  done_at       timestamptz,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);
CREATE INDEX secret_scan_queue_pending ON secret_scan_queue (next_at) WHERE done_at IS NULL;

-- The rule set each repo was last baselined with.
CREATE TABLE secret_scan_baselines (
  repo_id       bigint PRIMARY KEY REFERENCES repos(id),
  org_id        bigint NOT NULL,
  rules_version text   NOT NULL,
  queued_at     timestamptz NOT NULL DEFAULT now()
);

-- A repo admin's approval for one secret-scan bypass on a restricted repo (§11.6). The id is
-- random and single-use; the push that uses it records its txid in the CAS transaction.
CREATE TABLE secret_bypass_approvals (
  id           text   PRIMARY KEY,
  org_id       bigint NOT NULL,
  repo_id      bigint NOT NULL,
  approved_by  bigint NOT NULL REFERENCES principals(id),
  note         text,
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,
  used_txid    uuid,
  used_at      timestamptz,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);
ALTER TABLE secret_bypass_approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE secret_bypass_approvals FORCE ROW LEVEL SECURITY;
CREATE POLICY org_fence ON secret_bypass_approvals FOR ALL TO gitdb_router, gitdb_owner
  USING (org_id = (SELECT gitdb.current_org())) WITH CHECK (org_id = (SELECT gitdb.current_org()));
CREATE POLICY reconciler_read ON secret_bypass_approvals FOR SELECT TO gitdb_reconciler USING (true);
GRANT SELECT, UPDATE (used_txid, used_at) ON secret_bypass_approvals TO gitdb_router;
GRANT SELECT ON secret_bypass_approvals TO gitdb_reconciler, gitdb_backup;

ALTER TABLE secret_scan_queue ENABLE ROW LEVEL SECURITY;
ALTER TABLE secret_scan_queue FORCE ROW LEVEL SECURITY;
ALTER TABLE secret_scan_baselines ENABLE ROW LEVEL SECURITY;
ALTER TABLE secret_scan_baselines FORCE ROW LEVEL SECURITY;
CREATE POLICY org_fence ON secret_scan_queue FOR INSERT TO gitdb_router
  WITH CHECK (org_id = (SELECT gitdb.current_org()));
CREATE POLICY reconciler_all ON secret_scan_queue     FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON secret_scan_baselines FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);

GRANT INSERT ON secret_scan_queue TO gitdb_router;
GRANT USAGE ON SEQUENCE secret_scan_queue_id_seq TO gitdb_router;
GRANT SELECT, INSERT, UPDATE, DELETE ON secret_scan_queue, secret_scan_baselines TO gitdb_reconciler;
GRANT USAGE ON SEQUENCE secret_scan_queue_id_seq TO gitdb_reconciler;
GRANT SELECT ON secret_scan_queue, secret_scan_baselines TO gitdb_backup;

-- The live credential a GitDB token found by the scanner belongs to, if any. The router uses
-- it to block a live token with no bypass (§11.6).
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_leaked_credential(p_lookup bytea) RETURNS bigint
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT c.id FROM credentials c JOIN principals p ON p.id = c.principal_id
   WHERE c.lookup = p_lookup AND c.kind = 'token' AND c.revoked_at IS NULL
     AND (c.expires_at IS NULL OR c.expires_at > now()) AND p.disabled_at IS NULL
$$;
-- +goose StatementEnd

-- Revokes a live GitDB token the rescan found in a public repo, and marks the finding.
-- +goose StatementBegin
CREATE FUNCTION gitdb.revoke_leaked_credential(p_finding bigint) RETURNS boolean
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  f record;
BEGIN
  SELECT * INTO f FROM secret_findings WHERE id = p_finding AND category = 'gitdb_token' AND credential_id IS NOT NULL;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  UPDATE credentials SET revoked_at = now() WHERE id = f.credential_id AND revoked_at IS NULL;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  UPDATE secret_findings SET state = 'revoked' WHERE id = p_finding;
  PERFORM gitdb.audit(f.org_id, NULL, NULL, 'credential.revoke_leaked',
                      jsonb_build_object('credential', f.credential_id, 'finding', p_finding, 'repo', f.repo_id));
  RETURN true;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.lookup_leaked_credential(bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.revoke_leaked_credential(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.lookup_leaked_credential(bytea) TO gitdb_router, gitdb_reconciler;
GRANT EXECUTE ON FUNCTION gitdb.revoke_leaked_credential(bigint) TO gitdb_reconciler;

UPDATE gitdb.schema_version SET version = 11, applied_at = now();

RESET ROLE;
