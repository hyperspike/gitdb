-- ---------------------------------------------------------------------------------------------
-- 0034_service_site_admin: make a service account a site admin, or stop it.
--
-- The forge's service account creates orgs and users (AdminService), which needs a site admin,
-- and until now only users could be one (gitdb user create --site-admin, or the bootstrap).
-- A site admin turns it on and off; the change is audited as principal.site_admin. Turning off
-- the last active site admin is refused, so the cluster always keeps one.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_service_site_admin(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'making a site admin needs a site admin');
  SELECT id INTO v_id FROM principals WHERE name = p_name AND kind = 'service' AND erased_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no service account %', p_name USING ERRCODE = 'no_data_found';
  END IF;
  IF NOT p_enabled THEN
    -- Serialize demotions, so two can't each see the other as the remaining site admin.
    PERFORM pg_advisory_xact_lock(hashtext('gitdb.site_admins'));
    PERFORM 1 FROM principals
     WHERE is_site_admin AND id <> v_id AND disabled_at IS NULL AND erased_at IS NULL;
    IF NOT FOUND THEN
      RAISE EXCEPTION '% is the last active site admin', p_name USING ERRCODE = 'object_in_use';
    END IF;
  END IF;
  UPDATE principals SET is_site_admin = p_enabled WHERE id = v_id;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'principal.site_admin',
                      jsonb_build_object('principal', v_id, 'enabled', p_enabled));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_set_service_site_admin(bigint, bigint, text, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_set_service_site_admin(bigint, bigint, text, boolean) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 34, applied_at = now();

RESET ROLE;
