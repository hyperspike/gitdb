-- ---------------------------------------------------------------------------------------------
-- 0040_org_signing_format: an org's signature format (M6.G1).
--
-- orgs.signing_format overrides the nodes' signing_format for the org's repos: ssh (git's
-- gpg.format=ssh) or openpgp (gpg). NULL keeps the nodes'. The router reads it with the repo,
-- as it does signing_mode (0039), and passes it to the compute node.
--
-- Forward-only (plan §3): there is no Down section. The previous release ignores the column.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE orgs ADD COLUMN signing_format text CHECK (signing_format IN ('ssh', 'openpgp'));

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_org_signing_format(p_actor bigint, p_cred bigint, p_org bigint, p_format text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'setting an org''s signing format needs an org admin');
  UPDATE orgs SET signing_format = nullif(p_format, '') WHERE id = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', p_org USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'org.signing_format', jsonb_build_object('format', nullif(p_format, '')));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.org_signing_format(p_org bigint) RETURNS text
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT signing_format FROM orgs WHERE id = p_org
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_set_org_signing_format(bigint, bigint, bigint, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.org_signing_format(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_set_org_signing_format(bigint, bigint, bigint, text) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.org_signing_format(bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 40, applied_at = now();

RESET ROLE;
