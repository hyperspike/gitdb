-- 0002_touch_credential: let the router record when a credential was last used (M1.I1) without
-- a grant on `credentials`. Updates at most hourly, so the hot path rarely writes.
--
-- Forward-only (plan §3): there is no Down section.

-- +goose Up

SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.touch_credential(p_credential bigint) RETURNS void
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  UPDATE credentials SET last_used_at = now()
   WHERE id = p_credential
     AND (last_used_at IS NULL OR last_used_at < now() - interval '1 hour')
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.touch_credential(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.touch_credential(bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 2, applied_at = now();

RESET ROLE;
