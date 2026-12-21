-- ---------------------------------------------------------------------------------------------
-- 0039_org_signing: an org's commit-signing mode, and who may rotate signing keys (M6.G1).
--
-- orgs.signing_mode overrides the nodes' signing_mode for the org's repos: required (a write
-- that can't be signed fails, retryably), best_effort (it's written unsigned and counted) or
-- off (API writes aren't signed). NULL keeps the nodes' setting. The router reads it with
-- the repo and passes it to the compute node.
--
-- gitdb.admin_authorize_signing_key checks, and audits, a rotation of an org's key (org
-- admins) or the instance key (org 0, site admins). The key itself lives in Transit (or the
-- key directory); the router rotates it there once this passes.
--
-- Forward-only (plan §3): there is no Down section. The previous release ignores the column.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE orgs ADD COLUMN signing_mode text CHECK (signing_mode IN ('required', 'best_effort', 'off'));

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_org_signing_mode(p_actor bigint, p_cred bigint, p_org bigint, p_mode text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'setting an org''s signing mode needs an org admin');
  UPDATE orgs SET signing_mode = nullif(p_mode, '') WHERE id = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', p_org USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'org.signing_mode', jsonb_build_object('mode', nullif(p_mode, '')));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_authorize_signing_key(p_actor bigint, p_cred bigint, p_org bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF coalesce(p_org, 0) = 0 THEN
    PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'rotating the instance signing key needs a site admin');
    PERFORM gitdb.audit(NULL, p_actor, p_cred, 'signing_key.rotate', jsonb_build_object('org', 0));
    RETURN;
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'rotating an org''s signing key needs an org admin');
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'signing_key.rotate', jsonb_build_object('org', p_org));
END
$$;
-- +goose StatementEnd

-- gitdb.org_signing_mode is an org's mode, for the router's repo lookups (orgs is not
-- router-readable row by row).
-- +goose StatementBegin
CREATE FUNCTION gitdb.org_signing_mode(p_org bigint) RETURNS text
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT signing_mode FROM orgs WHERE id = p_org
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION gitdb.org_signing_mode(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.org_signing_mode(bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_org_signing_mode(bigint, bigint, bigint, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.admin_authorize_signing_key(bigint, bigint, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_set_org_signing_mode(bigint, bigint, bigint, text) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.admin_authorize_signing_key(bigint, bigint, bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 39, applied_at = now();

RESET ROLE;
