-- ---------------------------------------------------------------------------------------------
-- 0008_authz_notify: tell routers when access changes (M3.A2, design §11.4).
--
-- Routers cache credential → principal and (principal, credential, repo) → role for
-- authz_cache_ttl. Every change to a table those answers come from sends NOTIFY gitdb_authz
-- with the affected ids, so routers drop the stale entries within milliseconds; the TTL only
-- bounds a missed notification, and a router that reconnects its LISTEN flushes everything
-- (F31). NOTIFY is transactional: a rolled-back change sends nothing.
--
-- Payload: JSON {"t": table, "p": principal, "c": credential, "tm": team, "r": repo}, with
-- absent ids left out. An UPDATE notifies for the old row and the new one.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.authz_payload(p_table text, p_row jsonb) RETURNS text
LANGUAGE sql IMMUTABLE
SET search_path = pg_catalog
AS $$
  SELECT jsonb_strip_nulls(jsonb_build_object('t', p_table) || CASE p_table
    WHEN 'principals'  THEN jsonb_build_object('p', p_row->'id')
    WHEN 'credentials' THEN jsonb_build_object('c', p_row->'id', 'p', p_row->'principal_id')
    WHEN 'repos'       THEN jsonb_build_object('r', p_row->'id')
    ELSE jsonb_build_object('p', p_row->'principal_id', 'tm', p_row->'team_id')
  END)::text
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.notify_authz() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  -- Using a credential stamps last_used_at (at most hourly); that changes no answer.
  IF TG_OP = 'UPDATE' AND TG_TABLE_NAME = 'credentials'
     AND to_jsonb(OLD) - 'last_used_at' = to_jsonb(NEW) - 'last_used_at' THEN
    RETURN NULL;
  END IF;
  IF TG_OP IN ('UPDATE', 'DELETE') THEN
    PERFORM pg_notify('gitdb_authz', gitdb.authz_payload(TG_TABLE_NAME, to_jsonb(OLD)));
  END IF;
  IF TG_OP IN ('INSERT', 'UPDATE') THEN
    PERFORM pg_notify('gitdb_authz', gitdb.authz_payload(TG_TABLE_NAME, to_jsonb(NEW)));
  END IF;
  RETURN NULL;
END
$$;
-- +goose StatementEnd

-- Identity and access tables: any change.
-- +goose StatementBegin
DO $$
DECLARE
  t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['grants', 'team_members', 'credentials', 'principals', 'trust_policies',
                           'ssh_revocations', 'trusted_issuers', 'org_members']
  LOOP
    EXECUTE format('CREATE TRIGGER %I AFTER INSERT OR UPDATE OR DELETE ON %I
                    FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz()', t || '_notify_authz', t);
  END LOOP;
END
$$;
-- +goose StatementEnd

-- Repos: only what changes a role (public_read) or ends access (deletion).
CREATE TRIGGER repos_notify_authz AFTER UPDATE OF public_read, deleted_at OR DELETE ON repos
  FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

REVOKE ALL ON FUNCTION gitdb.notify_authz() FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.authz_payload(text, jsonb) FROM PUBLIC;

UPDATE gitdb.schema_version SET version = 8, applied_at = now();

RESET ROLE;
