-- ---------------------------------------------------------------------------------------------
-- 0041_admin_erasure: AdminService.EraseUser and EraseOrg (design §11.10).
--
-- The erasure procedures of 0018 were break-glass operations for gitdb-admin, run as the
-- migrator. A forge that manages its own users and orgs (Hagane purging what its retention
-- has expired) needs them on the API: these wrappers let a site admin call them as the
-- router, and audit who did.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_erase_principal(p_actor bigint, p_cred bigint, p_principal bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'erasing a principal needs a site admin');
  PERFORM gitdb.require(p_principal IS DISTINCT FROM p_actor, 'a principal cannot erase itself');
  PERFORM gitdb.erase_principal(p_principal);
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'principal.erase', jsonb_build_object('principal', p_principal));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_erase_org(p_actor bigint, p_cred bigint, p_org text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'erasing an org needs a site admin');
  SELECT id INTO v_id FROM orgs WHERE name = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org % to erase', p_org USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.request_org_erasure(v_id, 'principal:' || p_actor);
  PERFORM gitdb.audit(v_id, p_actor, p_cred, 'org.erase', jsonb_build_object('org', v_id));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_erase_principal(bigint, bigint, bigint), gitdb.admin_erase_org(bigint, bigint, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_erase_principal(bigint, bigint, bigint), gitdb.admin_erase_org(bigint, bigint, text) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 41, applied_at = now();

RESET ROLE;
