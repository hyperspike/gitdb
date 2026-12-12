-- ---------------------------------------------------------------------------------------------
-- 0009_federation: OIDC issuers, trust policies and login identities (M3.O1, M3.O2, design
-- §11.2, §11.5).
--
-- An OIDC issuer is trusted either for federated JWTs, through trust policies that map a
-- workload's claims to a service account, or for `gitdb login` (login = true), through
-- oidc_identities that link an IdP account to a user. auto_provision lets a login issuer create
-- the user on first login. Issuers and trust policies are disabled, not deleted, so audit rows
-- and ssh_revocations keep pointing at them.
--
-- The router holds no grant on these tables; it reads them through the lookup functions here
-- and changes them through the admin ones.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE trusted_issuers ADD COLUMN auto_provision boolean NOT NULL DEFAULT false;
ALTER TABLE trusted_issuers ADD COLUMN disabled_at timestamptz;
ALTER TABLE trusted_issuers ADD CONSTRAINT trusted_issuers_provision_login CHECK (NOT auto_provision OR login);
ALTER TABLE trust_policies ADD COLUMN description text;
ALTER TABLE trust_policies ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE trust_policies ADD CONSTRAINT trust_policies_claims_object
  CHECK (jsonb_typeof(claims) = 'object' AND claims <> '{}');

-- A disabled CA authenticates no one.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb.lookup_ssh_ca(p_fingerprint text)
RETURNS TABLE (issuer_id bigint, ca_public_key bytea, principal_pattern text, owner_org_id bigint)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT i.id, i.ca_public_key, i.principal_pattern, i.owner_org_id
    FROM trusted_issuers i
    LEFT JOIN orgs o ON o.id = i.owner_org_id
   WHERE i.kind = 'ssh_ca' AND i.issuer = p_fingerprint AND i.disabled_at IS NULL
     AND (i.owner_org_id IS NULL OR o.erased_at IS NULL)
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_oidc_issuer(p_issuer text)
RETURNS TABLE (issuer_id bigint, audience text, owner_org_id bigint, login boolean, auto_provision boolean)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT i.id, i.audience, i.owner_org_id, i.login, i.auto_provision
    FROM trusted_issuers i
    LEFT JOIN orgs o ON o.id = i.owner_org_id
   WHERE i.kind = 'oidc' AND i.issuer = p_issuer AND i.disabled_at IS NULL
     AND (i.owner_org_id IS NULL OR o.erased_at IS NULL)
$$;
-- +goose StatementEnd

-- The issuer's live policies. An org's issuer only ever maps to that org's service accounts,
-- and only to active ones.
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_trust_policies(p_issuer bigint)
RETURNS TABLE (policy_id bigint, claims jsonb, principal_id bigint, scope jsonb)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT t.id, t.claims, t.principal_id, t.scope
    FROM trust_policies t
    JOIN trusted_issuers i ON i.id = t.issuer_id
    JOIN principals p ON p.id = t.principal_id
   WHERE t.issuer_id = p_issuer AND t.disabled_at IS NULL AND i.disabled_at IS NULL
     AND p.kind = 'service' AND p.disabled_at IS NULL AND p.erased_at IS NULL
     AND (i.owner_org_id IS NULL OR i.owner_org_id = p.owner_org_id)
   ORDER BY t.id
$$;
-- +goose StatementEnd

-- Trust an OIDC issuer. Login issuers are site-wide and need a site admin.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_add_oidc_issuer(p_actor bigint, p_cred bigint, p_issuer text, p_audience text,
                                            p_org bigint, p_login boolean, p_auto_provision boolean)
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
  IF p_issuer !~ '^https://' AND p_issuer !~ '^http://(localhost|127\.0\.0\.1)(:[0-9]+)?(/|$)' THEN
    RAISE EXCEPTION 'issuer % must be an https URL', p_issuer USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO trusted_issuers (kind, issuer, audience, owner_org_id, login, auto_provision)
  VALUES ('oidc', p_issuer, p_audience, p_org, p_login, p_auto_provision)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'issuer.create',
                      jsonb_build_object('issuer', v_id, 'kind', 'oidc', 'url', p_issuer, 'audience', p_audience,
                                         'login', p_login, 'auto_provision', p_auto_provision));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

-- Issuers the actor may see: all for a site admin; otherwise site-wide ones and those of orgs
-- the actor administers.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_issuers(p_actor bigint, p_cred bigint)
RETURNS TABLE (id bigint, kind text, issuer text, audience text, org text, login boolean,
               auto_provision boolean, principal_pattern text, disabled boolean)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  RETURN QUERY
    SELECT i.id, i.kind, i.issuer, i.audience, o.name, i.login, i.auto_provision, i.principal_pattern,
           i.disabled_at IS NOT NULL
      FROM trusted_issuers i LEFT JOIN orgs o ON o.id = i.owner_org_id
     WHERE i.owner_org_id IS NULL OR gitdb.is_org_admin(p_actor, p_cred, i.owner_org_id)
     ORDER BY i.id;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_disable_issuer(p_actor bigint, p_cred bigint, p_issuer bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_org bigint;
BEGIN
  SELECT owner_org_id INTO v_org FROM trusted_issuers WHERE id = p_issuer;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no issuer %', p_issuer USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.may_manage_issuer(p_actor, p_cred, v_org), 'disabling this issuer');
  UPDATE trusted_issuers SET disabled_at = now() WHERE id = p_issuer AND disabled_at IS NULL;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'issuer.disable', jsonb_build_object('issuer', p_issuer));
END
$$;
-- +goose StatementEnd

-- A trust policy maps an issuer's tokens whose claims match to one service account. Its org's
-- admins manage it; the issuer must be site-wide or the same org's.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_add_trust_policy(p_actor bigint, p_cred bigint, p_issuer bigint, p_claims jsonb,
                                             p_principal bigint, p_scope jsonb, p_description text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_org    bigint;
  v_issuer record;
  v_id     bigint;
BEGIN
  SELECT owner_org_id INTO v_org FROM principals WHERE id = p_principal AND kind = 'service' AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no service account %', p_principal USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_org), 'trust policies need an admin of the service account''s org');
  SELECT * INTO v_issuer FROM trusted_issuers WHERE id = p_issuer AND kind = 'oidc' AND disabled_at IS NULL;
  IF NOT FOUND OR (v_issuer.owner_org_id IS NOT NULL AND v_issuer.owner_org_id <> v_org) THEN
    RAISE EXCEPTION 'no OIDC issuer % for this org', p_issuer USING ERRCODE = 'no_data_found';
  END IF;
  IF jsonb_typeof(p_claims) <> 'object' OR p_claims = '{}'
     OR EXISTS (SELECT 1 FROM jsonb_each(p_claims) e WHERE jsonb_typeof(e.value) <> 'string') THEN
    RAISE EXCEPTION 'claims must be a non-empty object of strings' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO trust_policies (issuer_id, claims, principal_id, scope, description)
  VALUES (p_issuer, p_claims, p_principal, coalesce(p_scope, '{}'), p_description)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'trust_policy.create',
                      jsonb_build_object('policy', v_id, 'issuer', p_issuer, 'principal', p_principal,
                                         'claims', p_claims, 'scope', p_scope));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_trust_policies(p_actor bigint, p_cred bigint, p_org bigint)
RETURNS TABLE (id bigint, issuer text, claims jsonb, principal text, scope jsonb, description text,
               disabled boolean, created_at timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'listing trust policies needs an org admin');
  RETURN QUERY
    SELECT t.id, i.issuer, t.claims, p.name, t.scope, t.description, t.disabled_at IS NOT NULL, t.created_at
      FROM trust_policies t
      JOIN trusted_issuers i ON i.id = t.issuer_id
      JOIN principals p ON p.id = t.principal_id
     WHERE p.owner_org_id = p_org
     ORDER BY t.id;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_disable_trust_policy(p_actor bigint, p_cred bigint, p_policy bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_org bigint;
BEGIN
  SELECT p.owner_org_id INTO v_org FROM trust_policies t JOIN principals p ON p.id = t.principal_id WHERE t.id = p_policy;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no trust policy %', p_policy USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_org), 'disabling a trust policy needs an org admin');
  UPDATE trust_policies SET disabled_at = now() WHERE id = p_policy AND disabled_at IS NULL;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'trust_policy.disable', jsonb_build_object('policy', p_policy));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.lookup_oidc_issuer(text)', 'gitdb.lookup_trust_policies(bigint)',
      'gitdb.admin_add_oidc_issuer(bigint,bigint,text,text,bigint,boolean,boolean)',
      'gitdb.admin_list_issuers(bigint,bigint)', 'gitdb.admin_disable_issuer(bigint,bigint,bigint)',
      'gitdb.admin_add_trust_policy(bigint,bigint,bigint,jsonb,bigint,jsonb,text)',
      'gitdb.admin_list_trust_policies(bigint,bigint,bigint)',
      'gitdb.admin_disable_trust_policy(bigint,bigint,bigint)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 9, applied_at = now();

RESET ROLE;
