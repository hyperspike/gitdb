-- ---------------------------------------------------------------------------------------------
-- 0035_link_identity_idempotent: linking an identity to the user it's already linked to is a
-- no-op, so a forge's user sync can retry it.
--
-- A subject linked to another user stays a unique_violation (ALREADY_EXISTS over gRPC, 409 over
-- REST): moving it is an unlink, then a link.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb.admin_link_identity(p_actor bigint, p_cred bigint, p_principal bigint, p_issuer bigint, p_subject text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_iss text;
  v_have bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'linking identities needs a site admin');
  SELECT issuer INTO v_iss FROM trusted_issuers
   WHERE id = p_issuer AND kind = 'oidc' AND (login OR user_tokens) AND disabled_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no login or user-token issuer %', p_issuer USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM 1 FROM principals WHERE id = p_principal AND kind = 'user' AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no user %', p_principal USING ERRCODE = 'no_data_found';
  END IF;
  INSERT INTO oidc_identities (issuer, subject, principal_id) VALUES (v_iss, p_subject, p_principal)
  ON CONFLICT (issuer, subject) DO NOTHING;
  IF NOT FOUND THEN
    SELECT principal_id INTO v_have FROM oidc_identities WHERE issuer = v_iss AND subject = p_subject;
    IF v_have = p_principal THEN
      RETURN;
    END IF;
    RAISE EXCEPTION 'subject % is linked to another user', p_subject USING ERRCODE = 'unique_violation';
  END IF;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'identity.link',
                      jsonb_build_object('principal', p_principal, 'issuer', p_issuer, 'subject', p_subject));
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 35, applied_at = now();

RESET ROLE;
