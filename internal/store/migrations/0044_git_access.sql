-- ---------------------------------------------------------------------------------------------
-- 0044_git_access: who cloned and fetched what, and every refusal at the git front door (M5.E2).
--
-- gitdb is the only component that sees a fetch, so the router records each upload-pack
-- exchange here, with the refusals: a request refused before the service ran (authentication
-- or authorization), and a push one or more of whose refs were refused. Successful pushes are
-- in ref_log. EventService.StreamGitAccess streams the table and ListGitAccess pages it.
--
-- The cursor is ref_log's (0026): every row gets id from a sequence and xid, the id of the
-- transaction that wrote it, both by column default, and the stream reads batches [lo, hi) of
-- xid below the oldest running transaction, each in id order. The router writes rows in
-- batches of up to 500, one statement per batch, so a batch's rows share one xid.
--
-- Plain table, not partitioned by day: the stream reads in id order across the whole table,
-- and gitdb partitions nothing else. git_access_retention is kept by the reconciler, which
-- deletes the oldest rows by at in batches and records in git_access_pruned the highest xid it
-- deleted. A cursor whose lo is at or below that has lost rows: OUT_OF_RANGE, as for a cursor
-- from another database.
--
-- No foreign keys: a record outlives the repo, credential and principal it names, for the
-- retention. org_id and repo_id are NULL for a refusal that came before the path resolved,
-- with repo_path the path asked for.
--
-- Row security: the router inserts any org's rows (one batch holds many orgs; the router is
-- what decides access in the first place) and reads one org's under the org fence. Every
-- org's rows are read through gitdb.git_access_events and gitdb.git_access_list, for a site
-- admin, as gitdb.ref_events reads ref_log. The reconciler prunes.
--
-- NOTIFY gitdb_git_access wakes streams, as gitdb_ref_log does; it carries no payload.
--
-- Forward-only (plan §3): there is no Down section. The previous release writes nothing here.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

CREATE SEQUENCE git_access_id_seq AS bigint;
CREATE TABLE git_access (
  id                      bigint      NOT NULL DEFAULT nextval('git_access_id_seq') PRIMARY KEY,
  xid                     xid8        NOT NULL DEFAULT pg_current_xact_id(),
  at                      timestamptz NOT NULL,             -- when the exchange began
  org_id                  bigint,                           -- org fence (§11.7); NULL: no repo resolved
  repo_id                 bigint,
  repo_path               text        NOT NULL DEFAULT '',
  principal_id            bigint,                           -- NULL: anonymous
  credential_id           bigint,
  auth_method             text        NOT NULL DEFAULT '',
  acting_for_principal_id bigint,
  transport               text        NOT NULL CHECK (transport IN ('http', 'ssh')),
  service                 text        NOT NULL CHECK (service IN ('upload-pack', 'receive-pack')),
  kind                    text        NOT NULL CHECK (kind IN ('clone', 'fetch', 'ls-refs', 'advertise', 'push', 'auth')),
  wants                   int         NOT NULL DEFAULT 0,
  haves                   int         NOT NULL DEFAULT 0,
  shallow                 boolean     NOT NULL DEFAULT false,
  filter                  boolean     NOT NULL DEFAULT false,
  bytes_in                bigint      NOT NULL DEFAULT 0,
  bytes_out               bigint      NOT NULL DEFAULT 0,
  duration_us             bigint      NOT NULL DEFAULT 0,
  outcome                 text        NOT NULL CHECK (outcome IN ('ok', 'refused', 'unavailable', 'error')),
  reason                  text        NOT NULL DEFAULT '',
  detail                  text        NOT NULL DEFAULT '',
  ref                     text        NOT NULL DEFAULT '',
  client_ip               text        NOT NULL DEFAULT '',
  user_agent              text        NOT NULL DEFAULT '',
  git_protocol            text        NOT NULL DEFAULT '',
  node                    text        NOT NULL DEFAULT '',
  trace_id                text        NOT NULL DEFAULT '',
  CHECK ((org_id IS NULL) = (repo_id IS NULL))
);
ALTER SEQUENCE git_access_id_seq OWNED BY git_access.id;
CREATE INDEX git_access_org_id ON git_access (org_id, id);
CREATE INDEX git_access_repo_id ON git_access (repo_id, id);
CREATE INDEX git_access_principal_id ON git_access (principal_id, id);
CREATE INDEX git_access_at ON git_access (at);

-- The highest xid pruning has deleted: a cursor at or below it can't be resumed.
CREATE TABLE git_access_pruned (
  one boolean PRIMARY KEY DEFAULT true CHECK (one),
  xid xid8    NOT NULL
);
INSERT INTO git_access_pruned (xid) VALUES ('0');

ALTER TABLE git_access ENABLE ROW LEVEL SECURITY;
ALTER TABLE git_access FORCE ROW LEVEL SECURITY;
CREATE POLICY org_fence ON git_access FOR SELECT TO gitdb_router, gitdb_owner
  USING (org_id = (SELECT gitdb.current_org()));
CREATE POLICY router_insert ON git_access FOR INSERT TO gitdb_router WITH CHECK (true);
CREATE POLICY owner_git_access ON git_access FOR SELECT TO gitdb_owner
  USING (current_setting('gitdb.git_access', true) = 'on');
CREATE POLICY reconciler_all ON git_access FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);

GRANT SELECT, INSERT ON git_access TO gitdb_router;
GRANT USAGE ON SEQUENCE git_access_id_seq TO gitdb_router;
GRANT SELECT ON git_access_pruned TO gitdb_router;
GRANT SELECT, DELETE ON git_access TO gitdb_reconciler;
GRANT SELECT, UPDATE ON git_access_pruned TO gitdb_reconciler;
GRANT SELECT ON git_access, git_access_pruned TO gitdb_backup;

-- +goose StatementBegin
CREATE FUNCTION gitdb.git_access_notify() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
  PERFORM pg_notify('gitdb_git_access', '');
  RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER git_access_notify AFTER INSERT ON git_access
  FOR EACH STATEMENT EXECUTE FUNCTION gitdb.git_access_notify();

-- Every org's records, for the stream: as gitdb.ref_events.
-- +goose StatementBegin
CREATE FUNCTION gitdb.git_access_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit int)
RETURNS SETOF git_access
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s git access needs a site admin');
  PERFORM set_config('gitdb.git_access', 'on', true);
  RETURN QUERY
    SELECT * FROM git_access a
     WHERE a.xid >= p_lo AND a.xid < p_hi AND a.id > p_after
     ORDER BY a.id
     LIMIT p_limit;
  PERFORM set_config('gitdb.git_access', '', true);
END
$$;
-- +goose StatementEnd

-- Every org's records, newest first, for ListGitAccess. NULL filters keep everything.
-- +goose StatementBegin
CREATE FUNCTION gitdb.git_access_list(p_actor bigint, p_cred bigint, p_principal bigint, p_since timestamptz,
  p_until timestamptz, p_outcome text, p_before bigint, p_limit int)
RETURNS SETOF git_access
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s git access needs a site admin');
  PERFORM set_config('gitdb.git_access', 'on', true);
  RETURN QUERY
    SELECT * FROM git_access a
     WHERE (p_principal IS NULL OR a.principal_id = p_principal)
       AND (p_since IS NULL OR a.at >= p_since)
       AND (p_until IS NULL OR a.at < p_until)
       AND (p_outcome IS NULL OR a.outcome = p_outcome)
       AND (p_before IS NULL OR a.id < p_before)
     ORDER BY a.id DESC
     LIMIT p_limit;
  PERFORM set_config('gitdb.git_access', '', true);
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.git_access_events(bigint, bigint, xid8, xid8, bigint, int) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.git_access_list(bigint, bigint, bigint, timestamptz, timestamptz, text, bigint, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.git_access_events(bigint, bigint, xid8, xid8, bigint, int) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.git_access_list(bigint, bigint, bigint, timestamptz, timestamptz, text, bigint, int) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 44, applied_at = now();

RESET ROLE;
