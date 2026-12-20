-- ---------------------------------------------------------------------------------------------
-- 0033_get_user: look a user up by login (GET /api/v1/users/{name}).
--
-- The forge creates gitdb users and keeps their ids. If it creates one and then fails to
-- store the id, the next sync's create conflicts; this lookup lets it recover the id. Site
-- admins only, like creating users. Erased users aren't found (their login is gone).
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_get_user(p_actor bigint, p_cred bigint, p_name text)
RETURNS TABLE (id bigint, name text, site_admin boolean, disabled boolean)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'looking up a user needs a site admin');
  RETURN QUERY
    SELECT p.id, p.name, p.is_site_admin, p.disabled_at IS NOT NULL
      FROM principals p
     WHERE p.name = p_name AND p.kind = 'user' AND p.erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no user %', p_name USING ERRCODE = 'no_data_found';
  END IF;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_get_user(bigint, bigint, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_get_user(bigint, bigint, text) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 33, applied_at = now();

RESET ROLE;
