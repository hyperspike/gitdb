-- ---------------------------------------------------------------------------------------------
-- 0042_import_history: imports from other forges (Hagane's importers).
--
-- FetchMirror with import_history lands old history whose secrets are recorded, not refused.
--   - secret_scan_queue takes 'import' jobs. Unlike a skipped push's, their findings are
--     stored as bypassed, with the reason 'imported': nobody could have fixed them first.
--   - txns.open_for is how much longer than txn_ttl a transaction may stay open: replicating a
--     large import takes more than the hour an ordinary push gets.
--   - gitdb.import_scan tells the router, which can't read the queue, how the scans went.
--
-- Forward-only (plan §3): there is no Down section. The previous release ignores the column;
-- its reconciler works an 'import' job as a skipped push's, recording findings as open.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE secret_scan_queue DROP CONSTRAINT secret_scan_queue_reason_check;
ALTER TABLE secret_scan_queue ADD CONSTRAINT secret_scan_queue_reason_check CHECK (reason IN ('skipped','baseline','import'));
CREATE INDEX secret_scan_queue_imports ON secret_scan_queue (repo_id) WHERE reason = 'import';

ALTER TABLE txns ADD COLUMN open_for interval NOT NULL DEFAULT '0' CHECK (open_for >= '0' AND open_for <= '24 hours');

-- The scans of a repo's imports: how many, how many aren't done, the pending one that failed
-- most, and the findings by rule, with how many are gitdb tokens still valid. It runs under
-- the repo's org (the org fence on secret_findings binds gitdb_owner), and the router asks
-- the authorization provider first.
-- +goose StatementBegin
CREATE FUNCTION gitdb.import_scan(p_repo bigint, OUT jobs bigint, OUT pending bigint, OUT attempts int, OUT last_error text,
  OUT next_at timestamptz, OUT live_tokens bigint, OUT rules jsonb)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_txids uuid[];
BEGIN
  SELECT count(*), count(*) FILTER (WHERE q.done_at IS NULL), array_agg(q.txid)
    INTO jobs, pending, v_txids
    FROM secret_scan_queue q WHERE q.repo_id = p_repo AND q.reason = 'import';
  SELECT q.attempts, q.last_error, q.next_at INTO attempts, last_error, next_at
    FROM secret_scan_queue q WHERE q.repo_id = p_repo AND q.reason = 'import' AND q.done_at IS NULL
   ORDER BY q.attempts DESC, q.id LIMIT 1;
  SELECT coalesce(jsonb_agg(jsonb_build_object('rule', x.rule_id, 'category', x.category, 'findings', x.n) ORDER BY x.n DESC, x.rule_id), '[]')
    INTO rules
    FROM (SELECT f.rule_id, f.category, count(*) AS n FROM secret_findings f
           WHERE f.repo_id = p_repo AND f.txid = ANY(v_txids) GROUP BY f.rule_id, f.category) x;
  -- Whatever scan found them; a blocked push's never landed.
  SELECT count(DISTINCT c.id) INTO live_tokens
    FROM secret_findings f JOIN credentials c ON c.id = f.credential_id JOIN principals p ON p.id = c.principal_id
   WHERE f.repo_id = p_repo AND f.state <> 'blocked' AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at > now())
     AND p.disabled_at IS NULL;
END
$$;
-- +goose StatementEnd
CREATE POLICY owner_imports ON secret_scan_queue FOR SELECT TO gitdb_owner
  USING (reason = 'import' AND org_id = (SELECT gitdb.current_org()));
REVOKE ALL ON FUNCTION gitdb.import_scan(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.import_scan(bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 42, applied_at = now();

RESET ROLE;
