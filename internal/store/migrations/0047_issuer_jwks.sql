-- ---------------------------------------------------------------------------------------------
-- 0047_issuer_jwks: where an OIDC issuer's keys are fetched from, and the CA they're fetched with.
--
-- An issuer's tokens carry its public URL as iss, and the router finds its keys from that URL's
-- discovery document. Inside a cluster the public URL often doesn't resolve, or resolves to a
-- load balancer the pods can't hairpin through, and its certificate may come from a CA the
-- router's image doesn't have. jwks_url is where the router fetches the issuer's JWKS instead,
-- skipping discovery; ca_pem is the PEM bundle the fetch (of the JWKS, or of discovery when
-- there is no jwks_url) trusts in place of the system roots. Tokens are still checked against
-- the public issuer: neither column changes what iss must be.
--
-- Both are optional and only for OIDC issuers. jwks_url is https, or http on loopback as the
-- issuer may be: the keys it serves decide whom every token names, so they're never fetched in
-- the clear from another host.
--
-- gitdb.admin_add_oidc_issuer gains both; gitdb.admin_set_issuer_fetch changes them on an
-- issuer that exists, as its manager may (a rotated CA, a moved Service), audited as
-- issuer.update. The router's lookup and the issuer list return them.
--
-- Forward-only (plan §3): there is no Down section. The previous release never reads the
-- columns, so during the rollout its routers keep fetching from the public issuer.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE trusted_issuers ADD COLUMN jwks_url text, ADD COLUMN ca_pem text,
  ADD CONSTRAINT trusted_issuers_fetch_oidc CHECK (kind = 'oidc' OR (jwks_url IS NULL AND ca_pem IS NULL)),
  ADD CONSTRAINT trusted_issuers_jwks_url CHECK (jwks_url IS NULL OR jwks_url ~ '^https://'
    OR jwks_url ~ '^http://(localhost|127\.0\.0\.1)(:[0-9]+)?(/|$)'),
  ADD CONSTRAINT trusted_issuers_ca_pem CHECK (ca_pem IS NULL OR ca_pem LIKE '%-----BEGIN CERTIFICATE-----%');

DROP FUNCTION gitdb.lookup_oidc_issuer(text);
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_oidc_issuer(p_issuer text)
RETURNS TABLE (issuer_id bigint, audience text, owner_org_id bigint, login boolean, auto_provision boolean,
               user_tokens boolean, jwks_url text, ca_pem text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT i.id, i.audience, i.owner_org_id, i.login, i.auto_provision, i.user_tokens, i.jwks_url, i.ca_pem
    FROM trusted_issuers i
    LEFT JOIN orgs o ON o.id = i.owner_org_id
   WHERE i.kind = 'oidc' AND i.issuer = p_issuer AND i.disabled_at IS NULL
     AND (i.owner_org_id IS NULL OR o.erased_at IS NULL)
$$;
-- +goose StatementEnd

DROP FUNCTION gitdb.admin_add_oidc_issuer(bigint, bigint, text, text, bigint, boolean, boolean, boolean);
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_add_oidc_issuer(p_actor bigint, p_cred bigint, p_issuer text, p_audience text,
                                            p_org bigint, p_login boolean, p_auto_provision boolean,
                                            p_user_tokens boolean, p_jwks_url text, p_ca_pem text)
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
  IF coalesce(p_jwks_url, '') <> '' AND p_jwks_url !~ '^https://'
     AND p_jwks_url !~ '^http://(localhost|127\.0\.0\.1)(:[0-9]+)?(/|$)' THEN
    RAISE EXCEPTION 'jwks_url % must be an https URL', p_jwks_url USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO trusted_issuers (kind, issuer, audience, owner_org_id, login, auto_provision, user_tokens,
                               jwks_url, ca_pem)
  VALUES ('oidc', p_issuer, p_audience, p_org, p_login, p_auto_provision, p_user_tokens,
          nullif(p_jwks_url, ''), nullif(p_ca_pem, ''))
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'issuer.create',
                      jsonb_build_object('issuer', v_id, 'kind', 'oidc', 'url', p_issuer, 'audience', p_audience,
                                         'login', p_login, 'auto_provision', p_auto_provision,
                                         'user_tokens', p_user_tokens, 'jwks_url', nullif(p_jwks_url, ''),
                                         'ca', coalesce(p_ca_pem, '') <> ''));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

-- Where an OIDC issuer's keys come from, set again: NULL or '' clears either, so the router goes
-- back to the public issuer's discovery and the system roots.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_issuer_fetch(p_actor bigint, p_cred bigint, p_issuer bigint,
                                             p_jwks_url text, p_ca_pem text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_org bigint;
BEGIN
  SELECT owner_org_id INTO v_org FROM trusted_issuers WHERE id = p_issuer AND kind = 'oidc';
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no OIDC issuer %', p_issuer USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.may_manage_issuer(p_actor, p_cred, v_org), 'changing this issuer');
  IF coalesce(p_jwks_url, '') <> '' AND p_jwks_url !~ '^https://'
     AND p_jwks_url !~ '^http://(localhost|127\.0\.0\.1)(:[0-9]+)?(/|$)' THEN
    RAISE EXCEPTION 'jwks_url % must be an https URL', p_jwks_url USING ERRCODE = 'invalid_parameter_value';
  END IF;
  UPDATE trusted_issuers SET jwks_url = nullif(p_jwks_url, ''), ca_pem = nullif(p_ca_pem, '')
   WHERE id = p_issuer;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'issuer.update',
                      jsonb_build_object('issuer', p_issuer, 'jwks_url', nullif(p_jwks_url, ''),
                                         'ca', coalesce(p_ca_pem, '') <> ''));
END
$$;
-- +goose StatementEnd

DROP FUNCTION gitdb.admin_list_issuers(bigint, bigint);
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_issuers(p_actor bigint, p_cred bigint)
RETURNS TABLE (id bigint, kind text, issuer text, audience text, org text, login boolean,
               auto_provision boolean, principal_pattern text, disabled boolean, user_tokens boolean,
               jwks_url text, ca_pem text)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  RETURN QUERY
    SELECT i.id, i.kind, i.issuer, i.audience, o.name, i.login, i.auto_provision, i.principal_pattern,
           i.disabled_at IS NOT NULL, i.user_tokens, i.jwks_url, i.ca_pem
      FROM trusted_issuers i LEFT JOIN orgs o ON o.id = i.owner_org_id
     WHERE i.owner_org_id IS NULL OR gitdb.is_org_admin(p_actor, p_cred, i.owner_org_id)
     ORDER BY i.id;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.lookup_oidc_issuer(text)',
      'gitdb.admin_add_oidc_issuer(bigint,bigint,text,text,bigint,boolean,boolean,boolean,text,text)',
      'gitdb.admin_set_issuer_fetch(bigint,bigint,bigint,text,text)',
      'gitdb.admin_list_issuers(bigint,bigint)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 47, applied_at = now();

RESET ROLE;
