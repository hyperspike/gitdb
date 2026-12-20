-- 0027: public API writes (M5.W1, W2).
--
-- ref_log records how a generation came in: via 'git' (a push, and restore and fork rows,
-- which predate the column) or 'api' (a public API write), and the API write's idempotency
-- key. A retry whose expected old targets fail because its own write already committed finds
-- that write by (repo_id, idempotency_key). Keys aren't unique: a caller reusing one for a
-- different write is told ABORTED, since the router also compares the refs the rows changed.
--
-- SetHead commits a generation whose updates are one {"name":"HEAD","head":"refs/heads/x"}
-- entry; replicas apply it with git symbolic-ref. repos.head (0001) is the source of truth.
--
-- gitdb.ref_events returns the new columns too, so it is recreated (its row type changes).
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE ref_log
  ADD COLUMN via text NOT NULL DEFAULT 'git' CHECK (via IN ('git', 'api')),
  ADD COLUMN idempotency_key text CHECK (length(idempotency_key) BETWEEN 1 AND 128);
CREATE INDEX ref_log_idempotency ON ref_log (repo_id, idempotency_key) WHERE idempotency_key IS NOT NULL;

DROP FUNCTION gitdb.ref_events(bigint, bigint, xid8, xid8, bigint, int);

-- +goose StatementBegin
CREATE FUNCTION gitdb.ref_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit int)
RETURNS TABLE (seq bigint, repo_id bigint, org_id bigint, generation bigint, txid uuid, updates jsonb,
               principal_id bigint, auth_method text, committed_at timestamptz, via text, idempotency_key text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s ref events need a site admin');
  PERFORM set_config('gitdb.ref_events', 'on', true);
  RETURN QUERY
    SELECT l.seq, l.repo_id, l.org_id, l.generation, l.txid, l.updates, l.principal_id, l.auth_method, l.committed_at,
           l.via, l.idempotency_key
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

UPDATE gitdb.schema_version SET version = 27, applied_at = now();

RESET ROLE;
