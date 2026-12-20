-- ---------------------------------------------------------------------------------------------
-- 0031_issuer_tokens: tokens from a trusted issuer, such as the forge (M5.A2).
--
-- The forge issues the tokens its users, bots and agents present to gitdb (Hagane
-- architecture §8, open 2, decided 2026-12-20). It publishes a JWKS, and gitdb trusts it as one
-- more OIDC issuer with user_tokens on: a JWT it signed for gitdb's audience authenticates the
-- user its subject is linked to through oidc_identities, directly, with no session exchange
-- and no trust policy. Workload identities (SPIFFE JWT-SVIDs, CI tokens) still go through trust
-- policies to service accounts, from this issuer or any other.
--
-- A user-token issuer is site-wide, like a login issuer: it vouches for users across orgs.
-- With auto_provision, the first token for an unlinked subject creates the user, as login does
-- (without team sync: the forge is the authorization source, M5.A1).
--
-- ref_log records such a push as auth_method 'issuer_token'. oidc_identities joins the authz
-- NOTIFY tables, so unlinking an identity drops the routers' cached token at once.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE trusted_issuers ADD COLUMN user_tokens boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT trusted_issuers_user_tokens CHECK (NOT user_tokens OR (kind = 'oidc' AND owner_org_id IS NULL));
ALTER TABLE trusted_issuers DROP CONSTRAINT trusted_issuers_provision_login,
  ADD CONSTRAINT trusted_issuers_provision_login CHECK (NOT auto_provision OR login OR user_tokens);

ALTER TABLE ref_log DROP CONSTRAINT ref_log_auth_method_check,
  ADD CONSTRAINT ref_log_auth_method_check
  CHECK (auth_method IN ('token','ssh_key','ssh_cert','oidc_session','federated','restore','issuer_token'));

CREATE TRIGGER oidc_identities_notify_authz AFTER INSERT OR UPDATE OR DELETE ON oidc_identities
  FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

-- The lookup gains user_tokens; its return type changes, so it is dropped and created again.
DROP FUNCTION gitdb.lookup_oidc_issuer(text);
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_oidc_issuer(p_issuer text)
RETURNS TABLE (issuer_id bigint, audience text, owner_org_id bigint, login boolean, auto_provision boolean,
               user_tokens boolean)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT i.id, i.audience, i.owner_org_id, i.login, i.auto_provision, i.user_tokens
    FROM trusted_issuers i
    LEFT JOIN orgs o ON o.id = i.owner_org_id
   WHERE i.kind = 'oidc' AND i.issuer = p_issuer AND i.disabled_at IS NULL
     AND (i.owner_org_id IS NULL OR o.erased_at IS NULL)
$$;
-- +goose StatementEnd

-- The user a user-token issuer's subject names. Like every SECURITY DEFINER function the router
-- calls, it trusts the router's verification of the token. Returns no row when the subject isn't
-- linked (and the issuer doesn't auto-provision) or the user is disabled or erased; raises
-- invalid_parameter_value when auto-provisioning gets no valid login, and unique_violation when
-- the login is taken.
-- +goose StatementBegin
CREATE FUNCTION gitdb.issuer_token_user(p_issuer bigint, p_subject text, p_username text)
RETURNS TABLE (principal_id bigint)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_iss  record;
  v_user bigint;
BEGIN
  SELECT * INTO v_iss FROM trusted_issuers
   WHERE id = p_issuer AND kind = 'oidc' AND user_tokens AND disabled_at IS NULL;
  IF NOT FOUND OR p_subject IS NULL OR p_subject = '' THEN
    RETURN;
  END IF;
  SELECT i.principal_id INTO v_user FROM oidc_identities i WHERE i.issuer = v_iss.issuer AND i.subject = p_subject;
  IF NOT FOUND THEN
    IF NOT v_iss.auto_provision THEN
      RETURN;
    END IF;
    IF p_username IS NULL OR p_username !~ '^[a-z0-9][a-z0-9._-]{0,99}$' OR p_username ~ '\.\.|\.$|\.git$' THEN
      RAISE EXCEPTION 'the token''s username % is not a valid login', p_username USING ERRCODE = 'invalid_parameter_value';
    END IF;
    v_user := gitdb.new_user(p_username, false);
    INSERT INTO oidc_identities (issuer, subject, principal_id) VALUES (v_iss.issuer, p_subject, v_user);
    PERFORM gitdb.audit(NULL, v_user, NULL, 'identity.provision',
                        jsonb_build_object('issuer', p_issuer, 'subject', p_subject));
  END IF;
  RETURN QUERY SELECT p.id FROM principals p
   WHERE p.id = v_user AND p.kind = 'user' AND p.disabled_at IS NULL AND p.erased_at IS NULL;
END
$$;
-- +goose StatementEnd

-- Trusting an issuer gains p_user_tokens. A user-token issuer is site-wide.
DROP FUNCTION gitdb.admin_add_oidc_issuer(bigint, bigint, text, text, bigint, boolean, boolean);
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_add_oidc_issuer(p_actor bigint, p_cred bigint, p_issuer text, p_audience text,
                                            p_org bigint, p_login boolean, p_auto_provision boolean,
                                            p_user_tokens boolean)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.may_manage_issuer(p_actor, p_cred, p_org), 'trusting an OIDC issuer here');
  IF p_login AND p_org IS NOT NULL THEN
    RAISE EXCEPTION 'a login issuer is site-wide' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF p_user_tokens AND p_org IS NOT NULL THEN
    RAISE EXCEPTION 'an issuer of user tokens is site-wide' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF p_issuer !~ '^https://' AND p_issuer !~ '^http://(localhost|127\.0\.0\.1)(:[0-9]+)?(/|$)' THEN
    RAISE EXCEPTION 'issuer % must be an https URL', p_issuer USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO trusted_issuers (kind, issuer, audience, owner_org_id, login, auto_provision, user_tokens)
  VALUES ('oidc', p_issuer, p_audience, p_org, p_login, p_auto_provision, p_user_tokens)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'issuer.create',
                      jsonb_build_object('issuer', v_id, 'kind', 'oidc', 'url', p_issuer, 'audience', p_audience,
                                         'login', p_login, 'auto_provision', p_auto_provision,
                                         'user_tokens', p_user_tokens));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

DROP FUNCTION gitdb.admin_list_issuers(bigint, bigint);
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_issuers(p_actor bigint, p_cred bigint)
RETURNS TABLE (id bigint, kind text, issuer text, audience text, org text, login boolean,
               auto_provision boolean, principal_pattern text, disabled boolean, user_tokens boolean)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  RETURN QUERY
    SELECT i.id, i.kind, i.issuer, i.audience, o.name, i.login, i.auto_provision, i.principal_pattern,
           i.disabled_at IS NOT NULL, i.user_tokens
      FROM trusted_issuers i LEFT JOIN orgs o ON o.id = i.owner_org_id
     WHERE i.owner_org_id IS NULL OR gitdb.is_org_admin(p_actor, p_cred, i.owner_org_id)
     ORDER BY i.id;
END
$$;
-- +goose StatementEnd

-- An identity may be linked under a login issuer or a user-token issuer.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb.admin_link_identity(p_actor bigint, p_cred bigint, p_principal bigint, p_issuer bigint, p_subject text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_iss text;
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
  INSERT INTO oidc_identities (issuer, subject, principal_id) VALUES (v_iss, p_subject, p_principal);
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'identity.link',
                      jsonb_build_object('principal', p_principal, 'issuer', p_issuer, 'subject', p_subject));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.lookup_oidc_issuer(text)', 'gitdb.issuer_token_user(bigint,text,text)',
      'gitdb.admin_add_oidc_issuer(bigint,bigint,text,text,bigint,boolean,boolean,boolean)',
      'gitdb.admin_list_issuers(bigint,bigint)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 31, applied_at = now();

RESET ROLE;
