-- ---------------------------------------------------------------------------------------------
-- 0032_principal_name: the login an AuthzProvider sees (M5.A1).
--
-- A CheckRequest names the principal by login as well as id, so the forge can map gitdb's
-- principals to its own. The router has no grant on principals, so it reads the name through
-- this function. Unknown ids read as NULL.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.principal_name(p_principal bigint) RETURNS text
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT name FROM principals WHERE id = p_principal
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.principal_name(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.principal_name(bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 32, applied_at = now();

RESET ROLE;
