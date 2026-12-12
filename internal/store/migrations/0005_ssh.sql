-- ---------------------------------------------------------------------------------------------
-- 0005_ssh: SSH keys, SSH certificate authorities and certificate revocation (M3.S2, design
-- §11.2).
--
-- The router still holds no grant on credentials, trusted_issuers, principals or
-- ssh_revocations. It reads them through the SECURITY DEFINER lookups below, and writes them
-- through admin_* functions that check the actor's authority and audit in one transaction,
-- like 0003.
--
-- Registered SSH keys are credentials rows (kind 'ssh_key'), looked up by the raw SHA-256
-- fingerprint of the key's wire form through gitdb.lookup_credential (0001), so a key's scope
-- applies exactly as a token's does. That is what makes a deploy key: a service account's key
-- scoped to one repo. A key is removed with admin_revoke_token, which sets revoked_at; the row
-- stays because ref_log refers to it.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- A trusted SSH CA by its key's fingerprint ("SHA256:<base64>", as ssh-keygen -l prints it,
-- which is what trusted_issuers.issuer holds for kind 'ssh_ca'). No row for an unknown key.
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_ssh_ca(p_fingerprint text)
RETURNS TABLE (issuer_id bigint, ca_public_key bytea, principal_pattern text, owner_org_id bigint)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT i.id, i.ca_public_key, i.principal_pattern, i.owner_org_id
    FROM trusted_issuers i
    LEFT JOIN orgs o ON o.id = i.owner_org_id
   WHERE i.kind = 'ssh_ca' AND i.issuer = p_fingerprint
     AND (i.owner_org_id IS NULL OR o.erased_at IS NULL)
$$;
-- +goose StatementEnd

-- The user a certificate names, and whether the certificate is revoked. No row when there is no
-- active user by that name: certificates only ever authenticate users (design §11.2).
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_ssh_cert_user(p_issuer bigint, p_name text, p_key_id text, p_serial bigint)
RETURNS TABLE (principal_id bigint, revoked boolean)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT p.id,
         EXISTS (SELECT 1 FROM ssh_revocations r
                  WHERE r.issuer_id = p_issuer
                    AND (r.key_id = p_key_id OR r.serial = p_serial))
    FROM principals p
   WHERE p.name = p_name AND p.kind = 'user'
     AND p.disabled_at IS NULL AND p.erased_at IS NULL
$$;
-- +goose StatementEnd

-- Register an SSH key for a principal. Who may: as for tokens (gitdb.may_manage_tokens).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_add_ssh_key(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea,
                                        p_public_key bytea, p_scope jsonb, p_description text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id  bigint;
  v_org bigint;
BEGIN
  PERFORM gitdb.require(gitdb.may_manage_tokens(p_actor, p_cred, p_principal), 'adding an SSH key for this principal');
  INSERT INTO credentials (principal_id, kind, lookup, public_key, scope, description)
  VALUES (p_principal, 'ssh_key', p_lookup, p_public_key, coalesce(p_scope, '{}'), p_description)
  RETURNING id INTO v_id;
  SELECT owner_org_id INTO v_org FROM principals WHERE id = p_principal;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'credential.create',
                      jsonb_build_object('credential', v_id, 'principal', p_principal, 'kind', 'ssh_key'));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

-- A principal's live SSH keys. Who may: as for tokens.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_ssh_keys(p_actor bigint, p_cred bigint, p_principal bigint)
RETURNS TABLE (id bigint, public_key bytea, scope jsonb, description text, created_at timestamptz,
               last_used_at timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.may_manage_tokens(p_actor, p_cred, p_principal), 'listing this principal''s SSH keys');
  RETURN QUERY
    SELECT c.id, c.public_key, c.scope, c.description, c.created_at, c.last_used_at
      FROM credentials c
     WHERE c.principal_id = p_principal AND c.kind = 'ssh_key' AND c.revoked_at IS NULL
     ORDER BY c.id;
END
$$;
-- +goose StatementEnd

-- Who may manage an issuer: site admins for site-wide ones, org admins for their org's.
-- +goose StatementBegin
CREATE FUNCTION gitdb.may_manage_issuer(p_actor bigint, p_cred bigint, p_org bigint) RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF p_org IS NULL THEN
    RETURN gitdb.is_site_admin(p_actor, p_cred);
  END IF;
  RETURN gitdb.is_org_admin(p_actor, p_cred, p_org);
END
$$;
-- +goose StatementEnd

-- Trust an SSH CA. p_fingerprint is the CA key's SHA-256 fingerprint, p_pattern the glob that
-- certified user names must match (NULL: any), p_org the owning org (NULL: site-wide).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_add_ssh_ca(p_actor bigint, p_cred bigint, p_fingerprint text, p_key bytea,
                                       p_pattern text, p_org bigint)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.may_manage_issuer(p_actor, p_cred, p_org), 'trusting an SSH CA here');
  INSERT INTO trusted_issuers (kind, issuer, ca_public_key, principal_pattern, owner_org_id)
  VALUES ('ssh_ca', p_fingerprint, p_key, p_pattern, p_org)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'issuer.create',
                      jsonb_build_object('issuer', v_id, 'kind', 'ssh_ca', 'fingerprint', p_fingerprint));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

-- Revoke SSH certificates by key ID, serial, or both.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_revoke_ssh_cert(p_actor bigint, p_cred bigint, p_issuer bigint, p_key_id text, p_serial bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_org bigint;
BEGIN
  SELECT owner_org_id INTO v_org FROM trusted_issuers WHERE id = p_issuer AND kind = 'ssh_ca';
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no SSH CA %', p_issuer USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.may_manage_issuer(p_actor, p_cred, v_org), 'revoking this CA''s certificates');
  INSERT INTO ssh_revocations (issuer_id, key_id, serial) VALUES (p_issuer, p_key_id, p_serial);
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'ssh_cert.revoke',
                      jsonb_build_object('issuer', p_issuer, 'key_id', p_key_id, 'serial', p_serial));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.lookup_ssh_ca(text)', 'gitdb.lookup_ssh_cert_user(bigint,text,text,bigint)',
      'gitdb.admin_add_ssh_key(bigint,bigint,bigint,bytea,bytea,jsonb,text)',
      'gitdb.admin_list_ssh_keys(bigint,bigint,bigint)',
      'gitdb.may_manage_issuer(bigint,bigint,bigint)',
      'gitdb.admin_add_ssh_ca(bigint,bigint,text,bytea,text,bigint)',
      'gitdb.admin_revoke_ssh_cert(bigint,bigint,bigint,text,bigint)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
  FOREACH f IN ARRAY ARRAY[
      'gitdb.lookup_ssh_ca(text)', 'gitdb.lookup_ssh_cert_user(bigint,text,text,bigint)',
      'gitdb.admin_add_ssh_key(bigint,bigint,bigint,bytea,bytea,jsonb,text)',
      'gitdb.admin_list_ssh_keys(bigint,bigint,bigint)',
      'gitdb.admin_add_ssh_ca(bigint,bigint,text,bytea,text,bigint)',
      'gitdb.admin_revoke_ssh_cert(bigint,bigint,bigint,text,bigint)']
  LOOP
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 5, applied_at = now();

RESET ROLE;
