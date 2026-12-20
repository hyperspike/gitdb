-- 0026: the ref event stream (M5.E1).
--
-- ref_log is the outbox: EventService.StreamRefUpdates reads it after a consumer's cursor.
-- Every row gets a global seq and the id of the transaction that wrote it, both by column
-- default, so the CAS transaction (and restore, and forks) write nothing new.
--
-- A sequence alone can't give "everything committed before the cursor": nextval is taken
-- before commit, so seq 11 can commit while seq 10 is still in flight, or roll back and
-- leave a gap for good. Serializing the assignment would serialize every push in the
-- cluster. Instead the stream holds back at the oldest running transaction: every
-- transaction whose id is below pg_snapshot_xmin(pg_current_snapshot()) has finished, and
-- no new one can get an id that low, so the rows with xid below that horizon are final.
-- The stream reads them in batches [lo, hi) of xid, each in seq order, and a cursor is
-- (lo, hi, seq). Within one repo, seq follows generation: the CAS takes the repos row lock
-- before it inserts the ref_log row, so the next push's nextval comes after this commit.
--
-- NOTIFY gitdb_ref_log wakes streams; it carries no payload. It is sent at commit (NOTIFY is
-- transactional), once per transaction.
--
-- gitdb.ref_events reads every org's rows, for a site admin only (the forge's cross-org
-- consumers, until service identities arrive in M5.A2). It runs as gitdb_owner, which the
-- org fence covers; owner_ref_events opens ref_log to it while gitdb.ref_events is 'on',
-- which the function sets around its one query. A session that set the flag itself would
-- gain nothing: the router already chooses the org context its transactions run under, and
-- the reconciler and nodes already read ref_log unfenced.
--
-- Rows already in ref_log get seq in commit order and xid 0, so the first batch has them.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;
CREATE SEQUENCE ref_log_seq AS bigint;
ALTER TABLE ref_log ADD COLUMN seq bigint, ADD COLUMN xid xid8;

-- The backfill reads and writes every org's rows: as the migrator (BYPASSRLS, design §11.7),
-- which ran ALTER TABLE through gitdb_owner above.
RESET ROLE;
UPDATE ref_log l SET seq = o.n, xid = '0'
  FROM (SELECT repo_id, generation, row_number() OVER (ORDER BY committed_at, repo_id, generation) AS n FROM ref_log) o
 WHERE l.repo_id = o.repo_id AND l.generation = o.generation;
SELECT setval('ref_log_seq', coalesce((SELECT max(seq) FROM ref_log), 0) + 1, false);
SET LOCAL ROLE gitdb_owner;

ALTER TABLE ref_log
  ALTER COLUMN seq SET DEFAULT nextval('ref_log_seq'),
  ALTER COLUMN seq SET NOT NULL,
  ALTER COLUMN xid SET DEFAULT pg_current_xact_id(),
  ALTER COLUMN xid SET NOT NULL;
ALTER SEQUENCE ref_log_seq OWNED BY ref_log.seq;
CREATE UNIQUE INDEX ref_log_seq_key ON ref_log (seq);
CREATE INDEX ref_log_repo_seq ON ref_log (repo_id, seq);
CREATE INDEX ref_log_org_seq ON ref_log (org_id, seq);

GRANT USAGE ON SEQUENCE ref_log_seq TO gitdb_router, gitdb_reconciler;

-- +goose StatementBegin
CREATE FUNCTION gitdb.ref_log_notify() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  PERFORM pg_notify('gitdb_ref_log', '');
  RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER ref_log_notify AFTER INSERT ON ref_log
  FOR EACH STATEMENT EXECUTE FUNCTION gitdb.ref_log_notify();

CREATE POLICY owner_ref_events ON ref_log FOR SELECT TO gitdb_owner
  USING (current_setting('gitdb.ref_events', true) = 'on');

-- +goose StatementBegin
CREATE FUNCTION gitdb.ref_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit int)
RETURNS TABLE (seq bigint, repo_id bigint, org_id bigint, generation bigint, txid uuid, updates jsonb,
               principal_id bigint, auth_method text, committed_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s ref events need a site admin');
  PERFORM set_config('gitdb.ref_events', 'on', true);
  RETURN QUERY
    SELECT l.seq, l.repo_id, l.org_id, l.generation, l.txid, l.updates, l.principal_id, l.auth_method, l.committed_at
      FROM ref_log l
     WHERE l.xid >= p_lo AND l.xid < p_hi AND l.seq > p_after
     ORDER BY l.seq
     LIMIT p_limit;
  PERFORM set_config('gitdb.ref_events', '', true);
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.ref_events(bigint, bigint, xid8, xid8, bigint, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.ref_events(bigint, bigint, xid8, xid8, bigint, int) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 26, applied_at = now();

RESET ROLE;
