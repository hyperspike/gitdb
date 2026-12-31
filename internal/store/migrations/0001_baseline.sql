-- gitdb's schema, as of 2026-12-30 (design §4, §11.5-§11.9): its roles and
-- row-level security (design §11.7), repositories, refs and objects, nodes
-- and replication, principals, organizations and credentials, the admin and
-- git APIs' functions, and the audit and restore tables.
--
-- This one migration replaces the 48 that built it (0001-0048), which were
-- squashed before gitdb was published. It was generated with pg_dump from a
-- database those migrations built, and checked against it. The old
-- migrations, and the comments that explained them, are in the git history
-- at the tag migrations-before-squash; comments in the code that cite a
-- migration by a number mean those.
--
-- Who runs this: `gitdb-admin migrate up`, connected as the migrator. In
-- production that is a login with BYPASSRLS and CREATEROLE that owns the
-- database (and so the public schema); in tests it is the container's
-- superuser. Objects are owned by gitdb_owner (NOLOGIN), so no login owns a
-- table and FORCE ROW LEVEL SECURITY applies to the owner too.
--
-- Forward-only (plan §3): there is no Down section.

-- +goose Up
-- +goose StatementBegin
-- Roles (design §11.7). Roles are cluster-wide, so they may already exist
-- from another database. Login roles are created without a password; the
-- deployment sets credentials. Per-node logins (node_<id>, members of
-- gitdb_node) are created by deployment tooling or by gitdb_operator.
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN SELECT * FROM (VALUES
      ('gitdb_owner',      'NOLOGIN'),
      ('gitdb_migrator',   'LOGIN BYPASSRLS'),
      ('gitdb_router',     'LOGIN'),
      ('gitdb_node',       'NOLOGIN'),
      ('gitdb_reconciler', 'LOGIN'),
      ('gitdb_backup',     'LOGIN BYPASSRLS'),
      ('gitdb_operator',   'LOGIN')
    ) AS t(name, attrs)
  LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r.name) THEN
      EXECUTE format('CREATE ROLE %I %s', r.name, r.attrs);
    END IF;
  END LOOP;
  -- The migrator must be able to act as the owner, and so must
  -- gitdb_migrator, whoever runs this (`gitdb-admin bootstrap` relies on it).
  IF NOT (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) THEN
    EXECUTE format('GRANT gitdb_owner TO %I', current_user);
  END IF;
  IF NOT pg_has_role('gitdb_migrator', 'gitdb_owner', 'MEMBER') THEN
    GRANT gitdb_owner TO gitdb_migrator;
  END IF;
  EXECUTE format('GRANT CREATE ON DATABASE %I TO gitdb_owner', current_database());
  -- The operator provisions node logins, from PostgreSQL 16, which can
  -- grant a role without its privileges.
  IF current_setting('server_version_num')::int >= 160000 THEN
    ALTER ROLE gitdb_operator CREATEROLE;
    EXECUTE 'GRANT gitdb_node TO gitdb_operator WITH ADMIN OPTION, INHERIT FALSE, SET FALSE';
  ELSE
    RAISE NOTICE 'PostgreSQL before 16: gitdb_operator gets no CREATEROLE; provision node logins outside the operator';
  END IF;
END
$$;

SET LOCAL standard_conforming_strings = on;
SET LOCAL check_function_bodies = false;
SET LOCAL xmloption = content;
SET LOCAL client_min_messages = warning;
SET LOCAL row_security = off;

CREATE SCHEMA gitdb;

ALTER SCHEMA gitdb OWNER TO gitdb_owner;

-- Before any object: handing a table in public to gitdb_owner needs
-- gitdb_owner to have CREATE there, which a migrator that is not a
-- superuser (CloudNativePG's) can't do without it.
GRANT ALL ON SCHEMA public TO gitdb_owner;
GRANT USAGE ON SCHEMA public TO gitdb_router;
GRANT USAGE ON SCHEMA public TO gitdb_node;
GRANT USAGE ON SCHEMA public TO gitdb_reconciler;
GRANT USAGE ON SCHEMA public TO gitdb_backup;
GRANT USAGE ON SCHEMA public TO gitdb_operator;

CREATE FUNCTION gitdb.acting_for(p_actor bigint, p_name text) RETURNS bigint
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(EXISTS (SELECT 1 FROM principals
                                 WHERE id = p_actor AND act_as AND disabled_at IS NULL AND erased_at IS NULL),
                        'acting for a user needs act_as');
  SELECT id INTO v_id FROM principals
   WHERE name = p_name AND kind = 'user' AND disabled_at IS NULL AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no user %', p_name USING ERRCODE = 'no_data_found';
  END IF;
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.acting_for(p_actor bigint, p_name text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.actor_scope(p_actor bigint, p_cred bigint) RETURNS jsonb
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_scope jsonb := '{}';
BEGIN
  PERFORM 1 FROM principals WHERE id = p_actor AND disabled_at IS NULL AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'actor % is not an active principal', p_actor USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF p_cred IS NOT NULL THEN
    SELECT scope INTO v_scope FROM credentials
     WHERE id = p_cred AND principal_id = p_actor AND revoked_at IS NULL
       AND (expires_at IS NULL OR expires_at > now());
    IF NOT FOUND THEN
      RAISE EXCEPTION 'credential % is not live', p_cred USING ERRCODE = 'insufficient_privilege';
    END IF;
  END IF;
  RETURN v_scope;
END
$$;

ALTER FUNCTION gitdb.actor_scope(p_actor bigint, p_cred bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.actor_unscoped(p_actor bigint, p_cred bigint) RETURNS void
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_scope jsonb := gitdb.actor_scope(p_actor, p_cred);
BEGIN
  IF v_scope ? 'repos' OR v_scope ? 'ref_patterns' OR (v_scope ? 'max_role' AND v_scope->>'max_role' <> 'admin') THEN
    RAISE EXCEPTION 'a scoped credential cannot administer' USING ERRCODE = 'insufficient_privilege';
  END IF;
END
$$;

ALTER FUNCTION gitdb.actor_unscoped(p_actor bigint, p_cred bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_accept_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  t record;
BEGIN
  SELECT * INTO t FROM repo_transfers WHERE repo_id = p_repo FOR UPDATE;
  IF NOT FOUND OR t.to_org_id <> gitdb.current_org() THEN
    RAISE EXCEPTION 'no transfer of repo % to this org', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, t.to_org_id), 'accepting a transfer needs an admin of the receiving org');
  IF t.accepted_at IS NOT NULL THEN
    RETURN;
  END IF;
  IF t.expires_at <= now() THEN
    RAISE EXCEPTION 'the transfer offer of repo % expired', p_repo USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF EXISTS (SELECT 1 FROM org_erasures WHERE org_id IN (t.from_org_id, t.to_org_id)) THEN
    RAISE EXCEPTION 'an org being erased takes part in no transfer' USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF EXISTS (SELECT 1 FROM repos WHERE path = t.to_path) THEN
    RAISE EXCEPTION 'path % is taken', t.to_path USING ERRCODE = 'unique_violation';
  END IF;
  UPDATE repo_transfers SET accepted_by = p_actor, accepted_at = now() WHERE repo_id = p_repo;
  PERFORM gitdb.audit(t.to_org_id, p_actor, p_cred, 'repo.transfer.accept',
                      jsonb_build_object('repo', p_repo, 'from_org', t.from_org_id, 'to_path', t.to_path));
END
$$;

ALTER FUNCTION gitdb.admin_accept_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_add_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'adding members needs an org admin');
  PERFORM 1 FROM principals WHERE id = p_principal AND kind = 'user' AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no user %', p_principal USING ERRCODE = 'no_data_found';
  END IF;
  INSERT INTO org_members (org_id, principal_id, source) VALUES (p_org, p_principal, 'manual');
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'member.add', jsonb_build_object('principal', p_principal));
END
$$;

ALTER FUNCTION gitdb.admin_add_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_add_oidc_issuer(p_actor bigint, p_cred bigint, p_issuer text, p_audience text, p_org bigint, p_login boolean, p_auto_provision boolean, p_user_tokens boolean, p_jwks_url text, p_ca_pem text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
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
$_$;

ALTER FUNCTION gitdb.admin_add_oidc_issuer(p_actor bigint, p_cred bigint, p_issuer text, p_audience text, p_org bigint, p_login boolean, p_auto_provision boolean, p_user_tokens boolean, p_jwks_url text, p_ca_pem text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_add_ssh_ca(p_actor bigint, p_cred bigint, p_fingerprint text, p_key bytea, p_pattern text, p_org bigint) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_add_ssh_ca(p_actor bigint, p_cred bigint, p_fingerprint text, p_key bytea, p_pattern text, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_add_ssh_key(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_public_key bytea, p_scope jsonb, p_description text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_add_ssh_key(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_public_key bytea, p_scope jsonb, p_description text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_add_trust_policy(p_actor bigint, p_cred bigint, p_issuer bigint, p_claims jsonb, p_principal bigint, p_scope jsonb, p_description text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_add_trust_policy(p_actor bigint, p_cred bigint, p_issuer bigint, p_claims jsonb, p_principal bigint, p_scope jsonb, p_description text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_authorize_signing_key(p_actor bigint, p_cred bigint, p_org bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF coalesce(p_org, 0) = 0 THEN
    PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'rotating the instance signing key needs a site admin');
    PERFORM gitdb.audit(NULL, p_actor, p_cred, 'signing_key.rotate', jsonb_build_object('org', 0));
    RETURN;
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'rotating an org''s signing key needs an org admin');
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'signing_key.rotate', jsonb_build_object('org', p_org));
END
$$;

ALTER FUNCTION gitdb.admin_authorize_signing_key(p_actor bigint, p_cred bigint, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_cancel_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  t     record;
  v_ctx bigint := gitdb.current_org();
  v_act jsonb;
BEGIN
  SELECT * INTO t FROM repo_transfers WHERE repo_id = p_repo FOR UPDATE;
  IF NOT FOUND OR v_ctx NOT IN (t.from_org_id, t.to_org_id) THEN
    RAISE EXCEPTION 'no transfer of repo % from or to this org', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_ctx), 'cancelling a transfer needs an org admin');
  IF t.accepted_at IS NOT NULL THEN
    RAISE EXCEPTION 'the transfer of repo % was accepted: it finishes on its own', p_repo
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  DELETE FROM repo_transfers WHERE repo_id = p_repo;
  v_act := jsonb_build_object('repo', p_repo, 'from_org', t.from_org_id, 'to_org', t.to_org_id);
  -- The repo, and the old org's audit log, under the old org's context.
  PERFORM set_config('gitdb.org_id', t.from_org_id::text, true);
  UPDATE repos SET read_only = t.was_read_only WHERE id = p_repo;
  PERFORM gitdb.audit(t.from_org_id, p_actor, p_cred, 'repo.transfer.cancel', v_act);
  PERFORM set_config('gitdb.org_id', v_ctx::text, true);
  IF v_ctx = t.to_org_id THEN
    PERFORM gitdb.audit(t.to_org_id, p_actor, p_cred, 'repo.transfer.cancel', v_act);
  END IF;
END
$$;

ALTER FUNCTION gitdb.admin_cancel_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_bypass_approval(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_id text, p_note text, p_expires timestamptz) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_level text;
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  SELECT protection_level INTO v_level FROM repos WHERE id = p_repo AND org_id = p_org AND deleted_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org)
                        OR gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin', 'approving a bypass needs a repo admin');
  IF v_level = 'standard' THEN
    RAISE EXCEPTION 'standard repos take a bypass reason without an approval' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF p_expires <= now() OR p_expires > now() + interval '7 days' THEN
    RAISE EXCEPTION 'an approval expires within 7 days' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO secret_bypass_approvals (id, org_id, repo_id, approved_by, note, expires_at)
  VALUES (p_id, p_org, p_repo, p_actor, nullif(p_note, ''), p_expires);
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'secret_scan.bypass_approved',
                      jsonb_build_object('repo', p_repo, 'approval', p_id, 'expires', p_expires));
END
$$;

ALTER FUNCTION gitdb.admin_create_bypass_approval(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_id text, p_note text, p_expires timestamptz) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_fork(p_actor bigint, p_cred bigint, p_method text, p_src_org bigint, p_src_repo bigint, p_org bigint, p_path text) RETURNS TABLE(repo_id bigint, pool_id bigint, pool_nodes text[], protection_level text, object_format text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
  s       record;
  v_org   record;
  v_pool  bigint;
  v_names text[];
  v_tgts  bytea[];
  v_level text;
  v_id    bigint;
  v_zero  text;
BEGIN
  PERFORM gitdb.require(gitdb.current_org() = p_org, 'org context does not match');
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);

  -- The source, under its org's context.
  PERFORM set_config('gitdb.org_id', p_src_org::text, true);
  SELECT r.id, r.org_id, r.protection_level, r.object_format, r.pool_id, r.generation INTO s
    FROM repos r WHERE r.id = p_src_repo AND r.org_id = p_src_org AND r.deleted_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_src_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb_effective_role(p_actor, p_cred, p_src_repo) IS NOT NULL, 'forking needs read access to the repo');
  IF s.protection_level <> 'standard' AND p_org <> p_src_org THEN
    RAISE EXCEPTION 'a % repo is forked only within its org', s.protection_level USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF s.generation = 0 THEN
    RAISE EXCEPTION 'the repo is empty; nothing to fork' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  v_pool := s.pool_id;
  IF v_pool IS NULL THEN
    INSERT INTO pools (object_format) VALUES (s.object_format) RETURNING id INTO v_pool;
    UPDATE repos SET pool_id = v_pool WHERE id = p_src_repo;
    INSERT INTO pool_replicas (pool_id, node_id)
      SELECT v_pool, rp.node_id FROM replicas rp WHERE rp.repo_id = p_src_repo AND rp.state <> 'removing';
  END IF;
  SELECT array_agg(f.name ORDER BY f.name), array_agg(f.target ORDER BY f.name) INTO v_names, v_tgts
    FROM refs f WHERE f.repo_id = p_src_repo;

  -- The fork, under the target org's.
  PERFORM set_config('gitdb.org_id', p_org::text, true);
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'forking into an org needs an org admin');
  SELECT o.name, o.default_protection_level INTO v_org FROM orgs o WHERE o.id = p_org AND o.erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', p_org USING ERRCODE = 'no_data_found';
  END IF;
  IF split_part(p_path, '/', 1) <> v_org.name THEN
    RAISE EXCEPTION 'path % is not in org %', p_path, v_org.name USING ERRCODE = 'check_violation';
  END IF;
  v_level := CASE WHEN gitdb.level_rank(s.protection_level) > gitdb.level_rank(v_org.default_protection_level)
                  THEN s.protection_level ELSE v_org.default_protection_level END;
  INSERT INTO repos (org_id, path, object_format, pool_id, forked_from, protection_level, generation)
  VALUES (p_org, p_path, s.object_format, v_pool, p_src_repo, v_level, 1)
  RETURNING id INTO v_id;
  INSERT INTO refs (repo_id, org_id, name, target)
    SELECT v_id, p_org, n, t FROM unnest(v_names, v_tgts) AS u(n, t);
  v_zero := repeat('0', CASE s.object_format WHEN 'sha256' THEN 64 ELSE 40 END);
  INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, credential_id, auth_method)
  VALUES (v_id, p_org, 1, gen_random_uuid(),
          coalesce((SELECT jsonb_agg(jsonb_build_object('name', n, 'old', v_zero, 'new', encode(t, 'hex')) ORDER BY n)
                      FROM unnest(v_names, v_tgts) AS u(n, t)), '[]'::jsonb),
          p_actor, p_cred, p_method);
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'repo.fork',
                      jsonb_build_object('repo', v_id, 'from', p_src_repo, 'pool', v_pool, 'protection_level', v_level));

  repo_id := v_id;
  pool_id := v_pool;
  protection_level := v_level;
  object_format := s.object_format;
  SELECT array_agg(pr.node_id ORDER BY pr.node_id) INTO pool_nodes FROM pool_replicas pr WHERE pr.pool_id = v_pool;
  RETURN NEXT;
END
$$;

ALTER FUNCTION gitdb.admin_create_fork(p_actor bigint, p_cred bigint, p_method text, p_src_org bigint, p_src_repo bigint, p_org bigint, p_path text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_grant(p_actor bigint, p_cred bigint, p_principal bigint, p_org bigint, p_repo bigint, p_role text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_org bigint := p_org;
  v_id  bigint;
BEGIN
  IF p_repo IS NOT NULL THEN
    SELECT org_id INTO v_org FROM repos WHERE id = p_repo AND deleted_at IS NULL;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
    END IF;
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_org), 'granting needs an org admin');
  PERFORM 1 FROM principals WHERE id = p_principal AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no principal %', p_principal USING ERRCODE = 'no_data_found';
  END IF;
  INSERT INTO grants (principal_id, org_id, repo_id, role)
  VALUES (p_principal, CASE WHEN p_repo IS NULL THEN p_org END, p_repo, p_role)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'grant.create',
                      jsonb_build_object('grant', v_id, 'principal', p_principal, 'repo', p_repo, 'role', p_role));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_grant(p_actor bigint, p_cred bigint, p_principal bigint, p_org bigint, p_repo bigint, p_role text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_org(p_actor bigint, p_cred bigint, p_name text, p_level text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'creating an org needs a site admin');
  INSERT INTO orgs (name, default_protection_level) VALUES (p_name, coalesce(p_level, 'standard'))
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(v_id, p_actor, p_cred, 'org.create', jsonb_build_object('org', v_id));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_org(p_actor bigint, p_cred bigint, p_name text, p_level text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_pattern text, p_block_force boolean, p_block_delete boolean, p_min_role text, p_admin_bypass boolean) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id bigint;
BEGIN
  IF p_repo IS NOT NULL THEN
    PERFORM 1 FROM repos WHERE id = p_repo AND org_id = p_org AND deleted_at IS NULL;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
    END IF;
  END IF;
  PERFORM gitdb.require(gitdb.may_manage_ref_rules(p_actor, p_cred, p_org, p_repo), 'managing ref rules needs an admin');
  IF p_pattern NOT LIKE 'refs/%' OR length(p_pattern) > 255 THEN
    RAISE EXCEPTION 'ref pattern % must start with refs/', p_pattern USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO ref_rules (org_id, repo_id, pattern, block_force, block_delete, min_role, admin_bypass)
  VALUES (p_org, p_repo, p_pattern, p_block_force, p_block_delete, p_min_role, p_admin_bypass)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'ref_rule.create',
                      jsonb_build_object('rule', v_id, 'repo', p_repo, 'pattern', p_pattern,
                                         'block_force', p_block_force, 'block_delete', p_block_delete,
                                         'min_role', p_min_role, 'admin_bypass', p_admin_bypass));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_pattern text, p_block_force boolean, p_block_delete boolean, p_min_role text, p_admin_bypass boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_repo(p_actor bigint, p_cred bigint, p_org bigint, p_path text, p_public_read boolean) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_org record;
  v_id  bigint;
BEGIN
  PERFORM gitdb.require(gitdb.current_org() = p_org, 'org context does not match');
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'creating a repo needs an org admin');
  SELECT name, default_protection_level INTO v_org FROM orgs WHERE id = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', p_org USING ERRCODE = 'no_data_found';
  END IF;
  IF split_part(p_path, '/', 1) <> v_org.name THEN
    RAISE EXCEPTION 'path % is not in org %', p_path, v_org.name USING ERRCODE = 'check_violation';
  END IF;
  INSERT INTO repos (org_id, path, public_read, protection_level)
  VALUES (p_org, p_path, coalesce(p_public_read, false), v_org.default_protection_level)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'repo.create',
                      jsonb_build_object('repo', v_id, 'protection_level', v_org.default_protection_level));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_repo(p_actor bigint, p_cred bigint, p_org bigint, p_path text, p_public_read boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_restore_point(p_actor bigint, p_cred bigint, p_name text, OUT lsn text, OUT timeline integer, OUT wal_file text, OUT created_at timestamptz, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
DECLARE
  v_lsn pg_lsn;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'a restore point needs a site admin');
  IF p_name IS NULL OR p_name !~ '^[A-Za-z0-9._:-]{1,63}$' THEN
    RAISE EXCEPTION 'a restore point''s name is 1 to 63 of [A-Za-z0-9._:-]' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  v_lsn := pg_create_restore_point(p_name);
  lsn := v_lsn::text;
  wal_file := pg_walfile_name(v_lsn);
  timeline := ('x' || substr(wal_file, 1, 8))::bit(32)::int;
  created_at := clock_timestamp();
  archiving := current_setting('archive_mode') <> 'off';
  SELECT a.last_archived_wal, a.last_archived_time, a.failed_count
    INTO last_archived_wal, last_archived_at, archive_failed
    FROM pg_stat_archiver a;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'restore_point.create',
    jsonb_build_object('name', p_name, 'lsn', lsn, 'timeline', timeline));
END
$_$;

ALTER FUNCTION gitdb.admin_create_restore_point(p_actor bigint, p_cred bigint, p_name text, OUT lsn text, OUT timeline integer, OUT wal_file text, OUT created_at timestamptz, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_service_account(p_actor bigint, p_cred bigint, p_org bigint, p_name text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_org text;
  v_id  bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'creating a service account needs an org admin');
  SELECT name INTO v_org FROM orgs WHERE id = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', p_org USING ERRCODE = 'no_data_found';
  END IF;
  INSERT INTO principals (kind, name, owner_org_id) VALUES ('service', v_org || '/' || p_name, p_org)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'service_account.create', jsonb_build_object('principal', v_id));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_service_account(p_actor bigint, p_cred bigint, p_org bigint, p_name text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_team(p_actor bigint, p_cred bigint, p_org bigint, p_name text, p_idp_group text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'creating a team needs an org admin');
  PERFORM 1 FROM orgs WHERE id = p_org AND personal_principal_id IS NOT NULL;
  IF FOUND THEN
    RAISE EXCEPTION 'a personal org has no teams' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  INSERT INTO teams (org_id, name, idp_group) VALUES (p_org, p_name, nullif(p_idp_group, '')) RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'team.create',
                      jsonb_build_object('team', v_id, 'name', p_name, 'idp_group', p_idp_group));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_team(p_actor bigint, p_cred bigint, p_org bigint, p_name text, p_idp_group text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_team_grant(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_repo bigint, p_role text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_team bigint;
  v_id   bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'granting needs an org admin');
  SELECT id INTO v_team FROM teams WHERE org_id = p_org AND name = p_team;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no team %', p_team USING ERRCODE = 'no_data_found';
  END IF;
  IF p_repo IS NOT NULL THEN
    PERFORM 1 FROM repos WHERE id = p_repo AND org_id = p_org AND deleted_at IS NULL;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
    END IF;
  END IF;
  INSERT INTO grants (team_id, org_id, repo_id, role)
  VALUES (v_team, CASE WHEN p_repo IS NULL THEN p_org END, p_repo, p_role)
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'grant.create',
                      jsonb_build_object('grant', v_id, 'team', v_team, 'repo', p_repo, 'role', p_role));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_team_grant(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_repo bigint, p_role text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_token(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_expires timestamptz, p_scope jsonb, p_description text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id  bigint;
  v_org bigint;
BEGIN
  PERFORM gitdb.require(gitdb.may_manage_tokens(p_actor, p_cred, p_principal), 'creating a token for this principal');
  IF p_expires IS NULL OR p_expires <= now() THEN
    RAISE EXCEPTION 'a token needs an expiry in the future' USING ERRCODE = 'check_violation';
  END IF;
  INSERT INTO credentials (principal_id, kind, lookup, expires_at, scope, description)
  VALUES (p_principal, 'token', p_lookup, p_expires, coalesce(p_scope, '{}'), p_description)
  RETURNING id INTO v_id;
  SELECT owner_org_id INTO v_org FROM principals WHERE id = p_principal;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'credential.create',
                      jsonb_build_object('credential', v_id, 'principal', p_principal));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_token(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_expires timestamptz, p_scope jsonb, p_description text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_create_user(p_actor bigint, p_cred bigint, p_name text, p_site_admin boolean) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'creating a user needs a site admin');
  v_id := gitdb.new_user(p_name, p_site_admin);
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'user.create',
                      jsonb_build_object('principal', v_id, 'site_admin', coalesce(p_site_admin, false)));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_create_user(p_actor bigint, p_cred bigint, p_name text, p_site_admin boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_delete_grant(p_actor bigint, p_cred bigint, p_grant bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_grant record;
  v_org   bigint;
BEGIN
  SELECT * INTO v_grant FROM grants WHERE id = p_grant;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no grant %', p_grant USING ERRCODE = 'no_data_found';
  END IF;
  v_org := v_grant.org_id;
  IF v_grant.repo_id IS NOT NULL THEN
    -- Fenced: a repo in another org than the caller's context isn't visible.
    SELECT org_id INTO v_org FROM repos WHERE id = v_grant.repo_id;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'no grant %', p_grant USING ERRCODE = 'no_data_found';
    END IF;
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_org), 'revoking a grant needs an org admin');
  DELETE FROM grants WHERE id = p_grant;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'grant.delete',
                      jsonb_build_object('grant', p_grant, 'principal', v_grant.principal_id, 'role', v_grant.role));
END
$$;

ALTER FUNCTION gitdb.admin_delete_grant(p_actor bigint, p_cred bigint, p_grant bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_delete_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_rule bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_rule record;
BEGIN
  SELECT * INTO v_rule FROM ref_rules WHERE id = p_rule AND org_id = p_org;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no ref rule %', p_rule USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.may_manage_ref_rules(p_actor, p_cred, p_org, v_rule.repo_id), 'managing ref rules needs an admin');
  DELETE FROM ref_rules WHERE id = p_rule;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'ref_rule.delete',
                      jsonb_build_object('rule', p_rule, 'repo', v_rule.repo_id, 'pattern', v_rule.pattern));
END
$$;

ALTER FUNCTION gitdb.admin_delete_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_rule bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_org bigint;
BEGIN
  SELECT org_id INTO v_org FROM repos WHERE id = p_repo AND deleted_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_org)
                        OR gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin', 'deleting a repo needs a repo admin');
  UPDATE repos SET deleted_at = now(), path = path || '.deleted-' || id WHERE id = p_repo;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'repo.delete', jsonb_build_object('repo', p_repo));
END
$$;

ALTER FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_now boolean) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_org bigint;
BEGIN
  SELECT org_id INTO v_org FROM repos WHERE id = p_repo AND deleted_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_org)
                        OR gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin', 'deleting a repo needs a repo admin');
  UPDATE repos SET deleted_at = now(), path = path || '.deleted-' || id, purge_now = coalesce(p_now, false)
   WHERE id = p_repo;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'repo.delete',
                      jsonb_build_object('repo', p_repo, 'now', coalesce(p_now, false)));
END
$$;

ALTER FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_now boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_detach_fork(p_actor bigint, p_cred bigint, p_repo bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v record;
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  SELECT id, org_id, pool_id INTO v FROM repos WHERE id = p_repo AND deleted_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v.org_id)
                        OR gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin', 'detaching a fork needs a repo admin');
  IF v.pool_id IS NULL THEN
    RETURN;
  END IF;
  UPDATE repos SET pool_id = NULL WHERE id = p_repo;
  PERFORM gitdb.audit(v.org_id, p_actor, p_cred, 'repo.detach', jsonb_build_object('repo', p_repo, 'pool', v.pool_id));
END
$$;

ALTER FUNCTION gitdb.admin_detach_fork(p_actor bigint, p_cred bigint, p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_disable_issuer(p_actor bigint, p_cred bigint, p_issuer bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_disable_issuer(p_actor bigint, p_cred bigint, p_issuer bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_disable_trust_policy(p_actor bigint, p_cred bigint, p_policy bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_disable_trust_policy(p_actor bigint, p_cred bigint, p_policy bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_erase_org(p_actor bigint, p_cred bigint, p_org text) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'erasing an org needs a site admin');
  SELECT id INTO v_id FROM orgs WHERE name = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org % to erase', p_org USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.request_org_erasure(v_id, 'principal:' || p_actor);
  PERFORM gitdb.audit(v_id, p_actor, p_cred, 'org.erase', jsonb_build_object('org', v_id));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_erase_org(p_actor bigint, p_cred bigint, p_org text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_erase_principal(p_actor bigint, p_cred bigint, p_principal bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'erasing a principal needs a site admin');
  PERFORM gitdb.require(p_principal IS DISTINCT FROM p_actor, 'a principal cannot erase itself');
  PERFORM gitdb.erase_principal(p_principal);
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'principal.erase', jsonb_build_object('principal', p_principal));
END
$$;

ALTER FUNCTION gitdb.admin_erase_principal(p_actor bigint, p_cred bigint, p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_get_user(p_actor bigint, p_cred bigint, p_name text) RETURNS TABLE(id bigint, name text, site_admin boolean, disabled boolean)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_get_user(p_actor bigint, p_cred bigint, p_name text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_instance(p_actor bigint, p_cred bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz, OUT schema_version integer, OUT min_binary integer)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'gitdb''s version needs a site admin');
  SELECT m.read_only, m.reason, m.source, m.set_by, m.since INTO read_only, reason, source, set_by, since
    FROM instance_mode m;
  SELECT v.version, v.min_binary INTO schema_version, min_binary FROM gitdb.schema_version v;
END
$$;

ALTER FUNCTION gitdb.admin_instance(p_actor bigint, p_cred bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz, OUT schema_version integer, OUT min_binary integer) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_link_identity(p_actor bigint, p_cred bigint, p_principal bigint, p_issuer bigint, p_subject text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_link_identity(p_actor bigint, p_cred bigint, p_principal bigint, p_issuer bigint, p_subject text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_link_wiki(p_actor bigint, p_cred bigint, p_repo bigint, p_wiki bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_repo record;
  v_wiki record;
BEGIN
  SELECT org_id, path, wiki_of INTO v_repo FROM repos WHERE id = p_repo AND deleted_at IS NULL FOR UPDATE;
  SELECT org_id, path, generation INTO v_wiki FROM repos WHERE id = p_wiki AND deleted_at IS NULL FOR UPDATE;
  IF v_repo IS NULL OR v_wiki IS NULL THEN
    RAISE EXCEPTION 'no repo % or %', p_repo, p_wiki USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.current_org() = v_repo.org_id AND v_wiki.org_id = v_repo.org_id, 'org context does not match');
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_repo.org_id), 'creating a wiki needs an org admin');
  IF v_repo.wiki_of IS NOT NULL OR v_wiki.path <> v_repo.path || '.wiki' OR v_wiki.generation <> 0
     OR EXISTS (SELECT 1 FROM repos WHERE wiki_of = p_repo AND deleted_at IS NULL) THEN
    RAISE EXCEPTION 'repo % can''t take % as its wiki', v_repo.path, v_wiki.path USING ERRCODE = 'check_violation';
  END IF;
  UPDATE repos SET wiki_of = p_repo WHERE id = p_wiki;
  PERFORM gitdb.audit(v_repo.org_id, p_actor, p_cred, 'repo.wiki', jsonb_build_object('repo', p_repo, 'wiki', p_wiki));
END
$$;

ALTER FUNCTION gitdb.admin_link_wiki(p_actor bigint, p_cred bigint, p_repo bigint, p_wiki bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_deleted_repos(p_actor bigint, p_cred bigint, p_org bigint) RETURNS TABLE(id bigint, path text, deleted_at timestamptz, restorable boolean)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
BEGIN
  PERFORM gitdb.require(gitdb.current_org() = p_org, 'org context does not match');
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'listing deleted repos needs an org admin');
  RETURN QUERY
    SELECT p.id, regexp_replace(p.path, '\.deleted-' || p.id || '$', ''), p.deleted_at,
           NOT p.purge_now AND p.purge_started_at IS NULL
             AND EXISTS (SELECT 1 FROM replicas r JOIN nodes n ON n.id = r.node_id
                          WHERE r.repo_id = p.id AND r.state = 'healthy' AND n.state <> 'dead')
      FROM repos p
     WHERE p.org_id = p_org AND p.deleted_at IS NOT NULL
     ORDER BY p.deleted_at DESC, p.id;
END
$_$;

ALTER FUNCTION gitdb.admin_list_deleted_repos(p_actor bigint, p_cred bigint, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_issuers(p_actor bigint, p_cred bigint) RETURNS TABLE(id bigint, kind text, issuer text, audience text, org text, login boolean, auto_provision boolean, principal_pattern text, disabled boolean, user_tokens boolean, jwks_url text, ca_pem text)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_list_issuers(p_actor bigint, p_cred bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_members(p_actor bigint, p_cred bigint, p_org bigint) RETURNS TABLE(principal_id bigint, name text, source text, created_at timestamptz)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.actor_scope(p_actor, p_cred);
  PERFORM gitdb.require(
    EXISTS (SELECT 1 FROM org_members m WHERE m.org_id = p_org AND m.principal_id = p_actor)
    OR gitdb.is_org_admin(p_actor, p_cred, p_org), 'listing members needs membership');
  RETURN QUERY
    SELECT m.principal_id, p.name, m.source, m.created_at
      FROM org_members m JOIN principals p ON p.id = m.principal_id
     WHERE m.org_id = p_org AND p.erased_at IS NULL
     ORDER BY p.name;
END
$$;

ALTER FUNCTION gitdb.admin_list_members(p_actor bigint, p_cred bigint, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_orgs(p_actor bigint, p_cred bigint) RETURNS TABLE(id bigint, name text, default_protection_level text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_site  boolean := false;
  v_org   record;
  v_repos bigint[];
BEGIN
  PERFORM gitdb.actor_scope(p_actor, p_cred);
  SELECT is_site_admin INTO v_site FROM principals WHERE principals.id = p_actor;
  SELECT array_agg(g.repo_id) INTO v_repos FROM grants g
   WHERE g.repo_id IS NOT NULL
     AND (g.principal_id = p_actor
          OR g.team_id IN (SELECT tm.team_id FROM team_members tm WHERE tm.principal_id = p_actor));
  FOR v_org IN SELECT o.id, o.name, o.default_protection_level FROM orgs o
                WHERE o.erased_at IS NULL ORDER BY o.name LOOP
    IF v_site
       OR EXISTS (SELECT 1 FROM org_members m WHERE m.org_id = v_org.id AND m.principal_id = p_actor)
       OR EXISTS (SELECT 1 FROM principals s WHERE s.id = p_actor AND s.owner_org_id = v_org.id)
       OR EXISTS (
         SELECT 1 FROM grants g
          WHERE g.org_id = v_org.id
            AND (g.principal_id = p_actor
                 OR g.team_id IN (SELECT tm.team_id FROM team_members tm WHERE tm.principal_id = p_actor))) THEN
      id := v_org.id; name := v_org.name; default_protection_level := v_org.default_protection_level;
      RETURN NEXT;
    ELSIF v_repos IS NOT NULL THEN
      PERFORM set_config('gitdb.org_id', v_org.id::text, true);
      IF EXISTS (SELECT 1 FROM repos r WHERE r.id = ANY (v_repos) AND r.deleted_at IS NULL) THEN
        id := v_org.id; name := v_org.name; default_protection_level := v_org.default_protection_level;
        RETURN NEXT;
      END IF;
    END IF;
  END LOOP;
  PERFORM set_config('gitdb.org_id', '', true);
END
$$;

ALTER FUNCTION gitdb.admin_list_orgs(p_actor bigint, p_cred bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint) RETURNS TABLE(id bigint, repo_id bigint, pattern text, block_force boolean, block_delete boolean, min_role text, admin_bypass boolean)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF NOT gitdb.is_org_admin(p_actor, p_cred, p_org) THEN
    PERFORM gitdb.require(p_repo IS NOT NULL AND gitdb_effective_role(p_actor, p_cred, p_repo) IS NOT NULL,
                          'listing ref rules needs read access to the repo');
  END IF;
  RETURN QUERY
    SELECT r.id, r.repo_id, r.pattern, r.block_force, r.block_delete, r.min_role, r.admin_bypass
      FROM ref_rules r
     WHERE r.org_id = p_org AND (p_repo IS NULL OR r.repo_id IS NULL OR r.repo_id = p_repo)
     ORDER BY r.id;
END
$$;

ALTER FUNCTION gitdb.admin_list_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_secret_findings(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_state text) RETURNS TABLE(id bigint, repo text, rule_id text, category text, path text, line integer, commit_oid bytea, state text, bypass_reason text, pusher text, generation bigint, created_at timestamptz)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
#variable_conflict use_column
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org)
                        OR (p_repo IS NOT NULL AND gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin'),
                        'listing findings needs an org or repo admin');
  RETURN QUERY
    SELECT f.id, r.path, f.rule_id, f.category, f.path, f.line, f.commit_oid, f.state, f.bypass_reason,
           p.name, f.generation, f.created_at
      FROM secret_findings f
      JOIN repos r ON r.id = f.repo_id
      LEFT JOIN principals p ON p.id = f.principal_id
     WHERE f.org_id = p_org AND (p_repo IS NULL OR f.repo_id = p_repo) AND (p_state IS NULL OR f.state = p_state)
     ORDER BY f.id DESC
     LIMIT 1000;
END
$$;

ALTER FUNCTION gitdb.admin_list_secret_findings(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_state text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_ssh_keys(p_actor bigint, p_cred bigint, p_principal bigint) RETURNS TABLE(id bigint, public_key bytea, scope jsonb, description text, created_at timestamptz, last_used_at timestamptz)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_list_ssh_keys(p_actor bigint, p_cred bigint, p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_teams(p_actor bigint, p_cred bigint, p_org bigint) RETURNS TABLE(id bigint, name text, idp_group text, members text[])
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
#variable_conflict use_column
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'listing teams needs an org admin');
  RETURN QUERY
    SELECT t.id, t.name, t.idp_group,
           coalesce(array_agg(p.name ORDER BY p.name) FILTER (WHERE p.id IS NOT NULL), '{}')
      FROM teams t
      LEFT JOIN team_members tm ON tm.team_id = t.id
      LEFT JOIN principals p ON p.id = tm.principal_id
     WHERE t.org_id = p_org
     GROUP BY t.id ORDER BY t.name;
END
$$;

ALTER FUNCTION gitdb.admin_list_teams(p_actor bigint, p_cred bigint, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_list_trust_policies(p_actor bigint, p_cred bigint, p_org bigint) RETURNS TABLE(id bigint, issuer text, claims jsonb, principal text, scope jsonb, description text, disabled boolean, created_at timestamptz)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_list_trust_policies(p_actor bigint, p_cred bigint, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_offer_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint, p_to_path text, p_ttl interval) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  r    record;
  v_to bigint;
BEGIN
  SELECT id, org_id, path, read_only, tier, protection_level, pool_id INTO r
    FROM repos WHERE id = p_repo AND deleted_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.current_org() = r.org_id, 'org context does not match');
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, r.org_id), 'transferring a repo needs an admin of its org');
  IF EXISTS (SELECT 1 FROM repo_transfers WHERE repo_id = p_repo) THEN
    RAISE EXCEPTION 'repo % already has a transfer pending', p_repo USING ERRCODE = 'object_in_use';
  END IF;
  IF r.tier <> 'hot' THEN
    RAISE EXCEPTION 'repo % is %: it moves once it is hot again', p_repo, r.tier USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF EXISTS (SELECT 1 FROM restore_jobs WHERE repo_id = p_repo AND state IN ('pending', 'running')) THEN
    RAISE EXCEPTION 'repo % is being restored', p_repo USING ERRCODE = 'object_in_use';
  END IF;
  -- Pools span orgs, but a restricted or regulated repo is forked only within its org: it
  -- can't leave a pool it shares (the RLS context shows exactly the org's other members).
  IF r.protection_level <> 'standard' AND r.pool_id IS NOT NULL
     AND EXISTS (SELECT 1 FROM repos x WHERE x.pool_id = r.pool_id AND x.id <> r.id AND x.deleted_at IS NULL) THEN
    RAISE EXCEPTION 'a % repo that shares its object pool with forks can''t leave its org', r.protection_level
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  SELECT id INTO v_to FROM orgs WHERE name = split_part(p_to_path, '/', 1) AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', split_part(p_to_path, '/', 1) USING ERRCODE = 'no_data_found';
  END IF;
  IF v_to = r.org_id THEN
    RAISE EXCEPTION 'repo % is already in that org: rename it instead', p_repo USING ERRCODE = 'check_violation';
  END IF;
  IF EXISTS (SELECT 1 FROM org_erasures WHERE org_id IN (r.org_id, v_to)) THEN
    RAISE EXCEPTION 'an org being erased takes part in no transfer' USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  UPDATE repos SET read_only = true WHERE id = p_repo;
  INSERT INTO repo_transfers (repo_id, from_org_id, to_org_id, to_path, was_read_only, offered_by, expires_at)
  VALUES (p_repo, r.org_id, v_to, p_to_path, r.read_only, p_actor, now() + coalesce(p_ttl, '7 days'::interval));
  PERFORM gitdb.audit(r.org_id, p_actor, p_cred, 'repo.transfer.offer',
                      jsonb_build_object('repo', p_repo, 'to_org', v_to, 'to_path', p_to_path));
END
$$;

ALTER FUNCTION gitdb.admin_offer_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint, p_to_path text, p_ttl interval) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_principal_id(p_actor bigint, p_cred bigint, p_name text) RETURNS bigint
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred) OR EXISTS (
      SELECT 1 FROM grants g WHERE g.principal_id = p_actor AND g.org_id IS NOT NULL AND g.role = 'admin'),
    'resolving principals needs an admin');
  RETURN (SELECT id FROM principals WHERE name = p_name AND erased_at IS NULL);
END
$$;

ALTER FUNCTION gitdb.admin_principal_id(p_actor bigint, p_cred bigint, p_name text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_remove_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  -- A member may leave on their own; otherwise it takes an org admin.
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  PERFORM gitdb.require(p_actor = p_principal OR gitdb.is_org_admin(p_actor, p_cred, p_org), 'removing members needs an org admin');
  DELETE FROM org_members WHERE org_id = p_org AND principal_id = p_principal;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'not a member' USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'member.remove', jsonb_build_object('principal', p_principal));
END
$$;

ALTER FUNCTION gitdb.admin_remove_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_rename_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text, p_redirect interval) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_org  bigint;
  v_old  text;
  v_name text;
BEGIN
  SELECT org_id, path INTO v_org, v_old FROM repos WHERE id = p_repo AND deleted_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.current_org() = v_org, 'org context does not match');
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_org), 'renaming a repo needs an org admin');
  SELECT name INTO v_name FROM orgs WHERE id = v_org;
  IF split_part(p_path, '/', 1) <> v_name THEN
    RAISE EXCEPTION 'path % is not in org %: moving repos between orgs is not supported', p_path, v_name
      USING ERRCODE = 'check_violation';
  END IF;
  IF p_path = v_old THEN
    RETURN;
  END IF;
  UPDATE repos SET path = p_path WHERE id = p_repo;          -- unique: a live repo there fails
  IF coalesce(p_redirect, '0'::interval) > '0'::interval THEN
    INSERT INTO repo_redirects (path, org_id, repo_id, expires_at)
    VALUES (v_old, v_org, p_repo, now() + p_redirect)
    ON CONFLICT (path) DO UPDATE SET repo_id = EXCLUDED.repo_id, created_at = now(), expires_at = EXCLUDED.expires_at;
  END IF;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'repo.rename',
                      jsonb_build_object('repo', p_repo, 'redirect_seconds', extract(epoch FROM coalesce(p_redirect, '0'::interval))));
END
$$;

ALTER FUNCTION gitdb.admin_rename_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text, p_redirect interval) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_resolve_secret_finding(p_actor bigint, p_cred bigint, p_org bigint, p_finding bigint, p_state text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  f record;
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  SELECT * INTO f FROM secret_findings WHERE id = p_finding AND org_id = p_org;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no finding %', p_finding USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org)
                        OR gitdb_effective_role(p_actor, p_cred, f.repo_id) = 'admin', 'resolving a finding needs a repo admin');
  IF p_state NOT IN ('resolved','false_positive','used_in_tests','revoked') THEN
    RAISE EXCEPTION 'resolve as resolved, false_positive, used_in_tests or revoked' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF f.state NOT IN ('open','bypassed') THEN
    RAISE EXCEPTION 'finding % is %', p_finding, f.state USING ERRCODE = 'invalid_parameter_value';
  END IF;
  UPDATE secret_findings SET state = p_state, resolved_by = p_actor, resolved_at = now() WHERE id = p_finding;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'secret_finding.resolve',
                      jsonb_build_object('finding', p_finding, 'repo', f.repo_id, 'from', f.state, 'to', p_state));
END
$$;

ALTER FUNCTION gitdb.admin_resolve_secret_finding(p_actor bigint, p_cred bigint, p_org bigint, p_finding bigint, p_state text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_restore_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
DECLARE
  v record;
  v_org_name text;
  v_path text;
BEGIN
  SELECT id, org_id, path, purge_now, purge_started_at INTO v
    FROM repos WHERE id = p_repo AND deleted_at IS NOT NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no deleted repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.current_org() = v.org_id, 'org context does not match');
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v.org_id), 'restoring a repo needs an org admin');
  IF v.purge_now OR v.purge_started_at IS NOT NULL THEN
    RAISE EXCEPTION 'repo % is being purged: restore it from backup instead', p_repo
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM replicas r JOIN nodes n ON n.id = r.node_id
                  WHERE r.repo_id = p_repo AND r.state = 'healthy' AND n.state <> 'dead') THEN
    RAISE EXCEPTION 'repo % has no healthy replica left: restore it from backup instead', p_repo
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  SELECT name INTO v_org_name FROM orgs WHERE id = v.org_id;
  v_path := coalesce(nullif(p_path, ''), regexp_replace(v.path, '\.deleted-' || p_repo || '$', ''));
  IF split_part(v_path, '/', 1) <> v_org_name THEN
    RAISE EXCEPTION 'path % is not in org %', v_path, v_org_name USING ERRCODE = 'check_violation';
  END IF;
  UPDATE repos SET deleted_at = NULL, path = v_path WHERE id = p_repo;  -- unique: a live repo there fails
  PERFORM gitdb.audit(v.org_id, p_actor, p_cred, 'repo.restore', jsonb_build_object('repo', p_repo, 'path', v_path));
  RETURN v_path;
END
$_$;

ALTER FUNCTION gitdb.admin_restore_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_revoke_ssh_cert(p_actor bigint, p_cred bigint, p_issuer bigint, p_key_id text, p_serial bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_revoke_ssh_cert(p_actor bigint, p_cred bigint, p_issuer bigint, p_key_id text, p_serial bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_revoke_token(p_actor bigint, p_cred bigint, p_credential bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_principal bigint;
  v_org       bigint;
BEGIN
  SELECT principal_id INTO v_principal FROM credentials WHERE id = p_credential AND revoked_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no live credential %', p_credential USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.may_manage_tokens(p_actor, p_cred, v_principal), 'revoking this credential');
  UPDATE credentials SET revoked_at = now() WHERE id = p_credential;
  SELECT owner_org_id INTO v_org FROM principals WHERE id = v_principal;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'credential.revoke',
                      jsonb_build_object('credential', p_credential, 'principal', v_principal));
END
$$;

ALTER FUNCTION gitdb.admin_revoke_token(p_actor bigint, p_cred bigint, p_credential bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_act_as(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'act_as needs a site admin');
  SELECT id INTO v_id FROM principals WHERE name = p_name AND kind = 'service' AND erased_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no service account %', p_name USING ERRCODE = 'no_data_found';
  END IF;
  UPDATE principals SET act_as = p_enabled WHERE id = v_id;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'principal.act_as',
                      jsonb_build_object('principal', v_id, 'enabled', p_enabled));
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.admin_set_act_as(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_issuer_fetch(p_actor bigint, p_cred bigint, p_issuer bigint, p_jwks_url text, p_ca_pem text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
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
$_$;

ALTER FUNCTION gitdb.admin_set_issuer_fetch(p_actor bigint, p_cred bigint, p_issuer bigint, p_jwks_url text, p_ca_pem text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_org_protection_default(p_actor bigint, p_cred bigint, p_org bigint, p_level text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_old text;
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'setting the default protection level needs an org admin');
  IF gitdb.level_rank(p_level) IS NULL THEN
    RAISE EXCEPTION 'unknown protection level %', p_level USING ERRCODE = 'check_violation';
  END IF;
  SELECT default_protection_level INTO v_old FROM orgs WHERE id = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', p_org USING ERRCODE = 'no_data_found';
  END IF;
  IF 'regulated' IN (p_level, v_old) THEN
    PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'regulated needs a site admin');
  END IF;
  UPDATE orgs SET default_protection_level = p_level WHERE id = p_org;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'org.protection_default.set',
                      jsonb_build_object('org', p_org, 'from', v_old, 'to', p_level));
END
$$;

ALTER FUNCTION gitdb.admin_set_org_protection_default(p_actor bigint, p_cred bigint, p_org bigint, p_level text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_org_signing_format(p_actor bigint, p_cred bigint, p_org bigint, p_format text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_set_org_signing_format(p_actor bigint, p_cred bigint, p_org bigint, p_format text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_org_signing_mode(p_actor bigint, p_cred bigint, p_org bigint, p_mode text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'setting an org''s signing mode needs an org admin');
  UPDATE orgs SET signing_mode = nullif(p_mode, '') WHERE id = p_org AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', p_org USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, 'org.signing_mode', jsonb_build_object('mode', nullif(p_mode, '')));
END
$$;

ALTER FUNCTION gitdb.admin_set_org_signing_mode(p_actor bigint, p_cred bigint, p_org bigint, p_mode text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_protection(p_actor bigint, p_cred bigint, p_repo bigint, p_level text) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_repo record;
  v_rank_old int;
  v_rank_new int;
BEGIN
  SELECT id, org_id, protection_level, public_read INTO v_repo FROM repos WHERE id = p_repo AND deleted_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_repo.org_id)
                        OR gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin', 'changing protection needs a repo admin');
  IF p_level = v_repo.protection_level THEN
    RETURN 'applied';
  END IF;
  IF 'regulated' IN (p_level, v_repo.protection_level) THEN
    PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'regulated needs a site admin');
  END IF;
  v_rank_old := array_position(ARRAY['standard','restricted','regulated'], v_repo.protection_level);
  v_rank_new := array_position(ARRAY['standard','restricted','regulated'], p_level);
  IF v_rank_new IS NULL THEN
    RAISE EXCEPTION 'unknown protection level %', p_level USING ERRCODE = 'check_violation';
  END IF;
  IF v_rank_new < v_rank_old AND NOT EXISTS (
       SELECT 1 FROM audit_log
        WHERE action = 'repo.protection.lower_requested' AND org_id = v_repo.org_id
          AND target = jsonb_build_object('repo', p_repo, 'from', v_repo.protection_level, 'to', p_level)
          AND actor_id <> p_actor AND at > now() - interval '1 day') THEN
    PERFORM gitdb.audit(v_repo.org_id, p_actor, p_cred, 'repo.protection.lower_requested',
                        jsonb_build_object('repo', p_repo, 'from', v_repo.protection_level, 'to', p_level));
    RETURN 'pending';
  END IF;
  UPDATE repos SET protection_level = p_level WHERE id = p_repo;
  PERFORM gitdb.audit(v_repo.org_id, p_actor, p_cred, 'repo.protection.set',
                      jsonb_build_object('repo', p_repo, 'from', v_repo.protection_level, 'to', p_level));
  RETURN 'applied';
END
$$;

ALTER FUNCTION gitdb.admin_set_protection(p_actor bigint, p_cred bigint, p_repo bigint, p_level text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_read_only(p_actor bigint, p_cred bigint, p_on boolean, p_reason text, p_source text, p_force boolean, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'read-only needs a site admin');
  SELECT s.read_only, s.reason, s.source, s.set_by, s.since INTO read_only, reason, source, set_by, since
    FROM gitdb.set_instance_read_only(p_on, p_reason, p_source,
      (SELECT name FROM principals WHERE id = p_actor), p_force, p_actor, p_cred) s;
END
$$;

ALTER FUNCTION gitdb.admin_set_read_only(p_actor bigint, p_cred bigint, p_on boolean, p_reason text, p_source text, p_force boolean, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_service_site_admin(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.admin_set_service_site_admin(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_team_member(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_principal bigint, p_member boolean) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_team record;
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, p_org), 'changing a team needs an org admin');
  SELECT * INTO v_team FROM teams WHERE org_id = p_org AND name = p_team;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no team %', p_team USING ERRCODE = 'no_data_found';
  END IF;
  IF v_team.idp_group IS NOT NULL THEN
    RAISE EXCEPTION 'team % takes its members from IdP group %', p_team, v_team.idp_group USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF p_member THEN
    INSERT INTO team_members (team_id, principal_id, source) VALUES (v_team.id, p_principal, 'manual')
    ON CONFLICT DO NOTHING;
  ELSE
    DELETE FROM team_members WHERE team_id = v_team.id AND principal_id = p_principal;
  END IF;
  PERFORM gitdb.audit(p_org, p_actor, p_cred, CASE WHEN p_member THEN 'team_member.add' ELSE 'team_member.remove' END,
                      jsonb_build_object('team', v_team.id, 'principal', p_principal));
END
$$;

ALTER FUNCTION gitdb.admin_set_team_member(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_principal bigint, p_member boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_set_write_quorum(p_actor bigint, p_cred bigint, p_repo bigint, p_quorum integer) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v record;
  v_replicas int;
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  SELECT id, org_id, write_quorum INTO v FROM repos WHERE id = p_repo AND deleted_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v.org_id)
                        OR gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin', 'setting the write quorum needs a repo admin');
  SELECT count(*) INTO v_replicas FROM replicas WHERE repo_id = p_repo AND state <> 'removing';
  IF p_quorum IS NOT NULL AND (p_quorum < 1 OR p_quorum > v_replicas) THEN
    RAISE EXCEPTION 'write quorum % is outside 1..% (the repo''s replicas)', p_quorum, v_replicas
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  UPDATE repos SET write_quorum = p_quorum WHERE id = p_repo;
  PERFORM gitdb.audit(v.org_id, p_actor, p_cred, 'repo.write_quorum.set',
                      jsonb_build_object('repo', p_repo, 'from', v.write_quorum, 'to', p_quorum));
END
$$;

ALTER FUNCTION gitdb.admin_set_write_quorum(p_actor bigint, p_cred bigint, p_repo bigint, p_quorum integer) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_unlink_identity(p_actor bigint, p_cred bigint, p_issuer bigint, p_subject text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_principal bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'unlinking identities needs a site admin');
  DELETE FROM oidc_identities i USING trusted_issuers t
   WHERE t.id = p_issuer AND i.issuer = t.issuer AND i.subject = p_subject
  RETURNING i.principal_id INTO v_principal;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no such identity' USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'identity.unlink',
                      jsonb_build_object('principal', v_principal, 'issuer', p_issuer, 'subject', p_subject));
END
$$;

ALTER FUNCTION gitdb.admin_unlink_identity(p_actor bigint, p_cred bigint, p_issuer bigint, p_subject text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.admin_wal_archive(p_actor bigint, p_cred bigint, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint, OUT current_wal_file text, OUT now_ timestamptz)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'WAL archiving''s state needs a site admin');
  archiving := current_setting('archive_mode') <> 'off';
  SELECT a.last_archived_wal, a.last_archived_time, a.failed_count
    INTO last_archived_wal, last_archived_at, archive_failed
    FROM pg_stat_archiver a;
  current_wal_file := CASE WHEN pg_is_in_recovery() THEN NULL ELSE pg_walfile_name(pg_current_wal_lsn()) END;
  now_ := clock_timestamp();
END
$$;

ALTER FUNCTION gitdb.admin_wal_archive(p_actor bigint, p_cred bigint, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint, OUT current_wal_file text, OUT now_ timestamptz) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.audit(p_org bigint, p_actor bigint, p_cred bigint, p_action text, p_target jsonb) RETURNS void
    LANGUAGE sql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  INSERT INTO audit_log (org_id, actor_id, credential_id, action, target)
  VALUES (p_org, p_actor, p_cred, p_action, p_target)
$$;

ALTER FUNCTION gitdb.audit(p_org bigint, p_actor bigint, p_cred bigint, p_action text, p_target jsonb) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.authz_payload(p_table text, p_row jsonb) RETURNS text
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog'
    AS $$
  SELECT jsonb_strip_nulls(jsonb_build_object('t', p_table) || CASE p_table
    WHEN 'principals'  THEN jsonb_build_object('p', p_row->'id')
    WHEN 'credentials' THEN jsonb_build_object('c', p_row->'id', 'p', p_row->'principal_id')
    WHEN 'repos'       THEN jsonb_build_object('r', p_row->'id')
    ELSE jsonb_build_object('p', p_row->'principal_id', 'tm', p_row->'team_id')
  END)::text
$$;

ALTER FUNCTION gitdb.authz_payload(p_table text, p_row jsonb) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.current_org() RETURNS bigint
    LANGUAGE plpgsql STABLE PARALLEL SAFE
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
  v text := current_setting('gitdb.org_id', true);
BEGIN
  IF v IS NULL OR v = '' THEN
    RAISE EXCEPTION 'gitdb.org_id is not set: open the transaction with SecureTx'
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  RETURN v::bigint;
END
$$;

ALTER FUNCTION gitdb.current_org() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.ensure_member(p_org bigint, p_principal bigint, p_source text) RETURNS void
    LANGUAGE sql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  INSERT INTO org_members (org_id, principal_id, source)
  SELECT p_org, p_principal, p_source
    FROM principals WHERE id = p_principal AND kind = 'user'
  ON CONFLICT DO NOTHING
$$;

ALTER FUNCTION gitdb.ensure_member(p_org bigint, p_principal bigint, p_source text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.erase_principal(p_principal bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_kind text;
  v_personal bigint;
  v_prev text;
BEGIN
  SELECT kind INTO v_kind FROM principals WHERE id = p_principal AND erased_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no principal % to erase', p_principal USING ERRCODE = 'no_data_found';
  END IF;
  IF v_kind = 'system' THEN
    RAISE EXCEPTION 'principal % is a system principal', p_principal USING ERRCODE = 'insufficient_privilege';
  END IF;
  DELETE FROM oidc_identities WHERE principal_id = p_principal;
  DELETE FROM credentials WHERE principal_id = p_principal;
  UPDATE principals SET name = 'erased-' || id, erased_at = now(), disabled_at = coalesce(disabled_at, now())
   WHERE id = p_principal;
  -- The personal org is named after the login, and so are its repos' paths.
  SELECT id INTO v_personal FROM orgs WHERE personal_principal_id = p_principal;
  IF FOUND THEN
    v_prev := current_setting('gitdb.org_id', true);
    PERFORM set_config('gitdb.org_id', v_personal::text, true);  -- the fence on repos
    UPDATE repos SET path = 'erased-' || p_principal || substr(path, strpos(path, '/'))
     WHERE org_id = v_personal AND strpos(path, '/') > 0;
    PERFORM set_config('gitdb.org_id', coalesce(v_prev, ''), true);
    UPDATE orgs SET name = 'erased-' || p_principal WHERE id = v_personal;
  END IF;
  INSERT INTO audit_log (org_id, actor_id, action, target)
  VALUES (NULL, NULL, 'principal.erase', jsonb_build_object('principal', p_principal));
END
$$;

ALTER FUNCTION gitdb.erase_principal(p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.finish_org_erasure(p_org bigint) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  UPDATE orgs SET name = 'erased-org-' || id, kek_ref = NULL WHERE id = p_org AND erased_at IS NOT NULL;
  UPDATE org_erasures SET completed_at = now() WHERE org_id = p_org AND completed_at IS NULL;
  INSERT INTO audit_log (org_id, actor_id, action, target)
  VALUES (p_org, NULL, 'org.erased', jsonb_build_object('org', p_org));
END
$$;

ALTER FUNCTION gitdb.finish_org_erasure(p_org bigint) OWNER TO gitdb_owner;

SET LOCAL default_tablespace = '';

SET LOCAL default_table_access_method = heap;

CREATE TABLE public.git_access (
    id bigint NOT NULL,
    xid xid8 DEFAULT pg_current_xact_id() NOT NULL,
    at timestamptz NOT NULL,
    org_id bigint,
    repo_id bigint,
    repo_path text DEFAULT ''::text NOT NULL,
    principal_id bigint,
    credential_id bigint,
    auth_method text DEFAULT ''::text NOT NULL,
    acting_for_principal_id bigint,
    transport text NOT NULL,
    service text NOT NULL,
    kind text NOT NULL,
    wants integer DEFAULT 0 NOT NULL,
    haves integer DEFAULT 0 NOT NULL,
    shallow boolean DEFAULT false NOT NULL,
    filter boolean DEFAULT false NOT NULL,
    bytes_in bigint DEFAULT 0 NOT NULL,
    bytes_out bigint DEFAULT 0 NOT NULL,
    duration_us bigint DEFAULT 0 NOT NULL,
    outcome text NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    detail text DEFAULT ''::text NOT NULL,
    ref text DEFAULT ''::text NOT NULL,
    client_ip text DEFAULT ''::text NOT NULL,
    user_agent text DEFAULT ''::text NOT NULL,
    git_protocol text DEFAULT ''::text NOT NULL,
    node text DEFAULT ''::text NOT NULL,
    trace_id text DEFAULT ''::text NOT NULL,
    CONSTRAINT git_access_check CHECK (((org_id IS NULL) = (repo_id IS NULL))),
    CONSTRAINT git_access_kind_check CHECK ((kind = ANY (ARRAY['clone'::text, 'fetch'::text, 'ls-refs'::text, 'advertise'::text, 'push'::text, 'auth'::text]))),
    CONSTRAINT git_access_outcome_check CHECK ((outcome = ANY (ARRAY['ok'::text, 'refused'::text, 'unavailable'::text, 'error'::text]))),
    CONSTRAINT git_access_service_check CHECK ((service = ANY (ARRAY['upload-pack'::text, 'receive-pack'::text]))),
    CONSTRAINT git_access_transport_check CHECK ((transport = ANY (ARRAY['http'::text, 'ssh'::text])))
);

ALTER TABLE ONLY public.git_access FORCE ROW LEVEL SECURITY;

ALTER TABLE public.git_access OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.git_access_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) RETURNS SETOF public.git_access
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s git access needs a site admin');
  PERFORM set_config('gitdb.git_access', 'on', true);
  RETURN QUERY
    SELECT * FROM git_access a
     WHERE a.xid >= p_lo AND a.xid < p_hi AND a.id > p_after
     ORDER BY a.id
     LIMIT p_limit;
  PERFORM set_config('gitdb.git_access', '', true);
END
$$;

ALTER FUNCTION gitdb.git_access_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.git_access_list(p_actor bigint, p_cred bigint, p_principal bigint, p_since timestamptz, p_until timestamptz, p_outcome text, p_before bigint, p_limit integer) RETURNS SETOF public.git_access
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s git access needs a site admin');
  PERFORM set_config('gitdb.git_access', 'on', true);
  RETURN QUERY
    SELECT * FROM git_access a
     WHERE (p_principal IS NULL OR a.principal_id = p_principal)
       AND (p_since IS NULL OR a.at >= p_since)
       AND (p_until IS NULL OR a.at < p_until)
       AND (p_outcome IS NULL OR a.outcome = p_outcome)
       AND (p_before IS NULL OR a.id < p_before)
     ORDER BY a.id DESC
     LIMIT p_limit;
  PERFORM set_config('gitdb.git_access', '', true);
END
$$;

ALTER FUNCTION gitdb.git_access_list(p_actor bigint, p_cred bigint, p_principal bigint, p_since timestamptz, p_until timestamptz, p_outcome text, p_before bigint, p_limit integer) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.git_access_notify() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
  PERFORM pg_notify('gitdb_git_access', '');
  RETURN NULL;
END
$$;

ALTER FUNCTION gitdb.git_access_notify() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.grants_membership() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF NEW.org_id IS NOT NULL AND NEW.principal_id IS NOT NULL THEN
    PERFORM gitdb.ensure_member(NEW.org_id, NEW.principal_id, 'grant');
  END IF;
  RETURN NEW;
END
$$;

ALTER FUNCTION gitdb.grants_membership() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.has_act_as(p_principal bigint) RETURNS boolean
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT coalesce((SELECT act_as FROM principals
                    WHERE id = p_principal AND disabled_at IS NULL AND erased_at IS NULL), false)
$$;

ALTER FUNCTION gitdb.has_act_as(p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.import_scan(p_repo bigint, OUT jobs bigint, OUT pending bigint, OUT attempts integer, OUT last_error text, OUT next_at timestamptz, OUT live_tokens bigint, OUT rules jsonb)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
#variable_conflict use_column
DECLARE
  v_txids uuid[];
BEGIN
  SELECT count(*), count(*) FILTER (WHERE q.done_at IS NULL), array_agg(q.txid)
    INTO jobs, pending, v_txids
    FROM secret_scan_queue q WHERE q.repo_id = p_repo AND q.reason = 'import';
  SELECT q.attempts, q.last_error, q.next_at INTO attempts, last_error, next_at
    FROM secret_scan_queue q WHERE q.repo_id = p_repo AND q.reason = 'import' AND q.done_at IS NULL
   ORDER BY q.attempts DESC, q.id LIMIT 1;
  SELECT coalesce(jsonb_agg(jsonb_build_object('rule', x.rule_id, 'category', x.category, 'findings', x.n) ORDER BY x.n DESC, x.rule_id), '[]')
    INTO rules
    FROM (SELECT f.rule_id, f.category, count(*) AS n FROM secret_findings f
           WHERE f.repo_id = p_repo AND f.txid = ANY(v_txids) GROUP BY f.rule_id, f.category) x;
  -- Whatever scan found them; a blocked push's never landed.
  SELECT count(DISTINCT c.id) INTO live_tokens
    FROM secret_findings f JOIN credentials c ON c.id = f.credential_id JOIN principals p ON p.id = c.principal_id
   WHERE f.repo_id = p_repo AND f.state <> 'blocked' AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at > now())
     AND p.disabled_at IS NULL;
END
$$;

ALTER FUNCTION gitdb.import_scan(p_repo bigint, OUT jobs bigint, OUT pending bigint, OUT attempts integer, OUT last_error text, OUT next_at timestamptz, OUT live_tokens bigint, OUT rules jsonb) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.instance_mode(OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT read_only, reason, source, set_by, since FROM instance_mode
$$;

ALTER FUNCTION gitdb.instance_mode(OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.instance_read_only() RETURNS text
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT CASE WHEN read_only THEN reason END FROM instance_mode
$$;

ALTER FUNCTION gitdb.instance_read_only() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.is_org_admin(p_actor bigint, p_cred bigint, p_org bigint) RETURNS boolean
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF gitdb.is_site_admin(p_actor, p_cred) THEN
    RETURN true;
  END IF;
  RETURN EXISTS (
    SELECT 1 FROM grants g
     WHERE g.org_id = p_org AND g.role = 'admin'
       AND (g.principal_id = p_actor
            OR g.team_id IN (SELECT tm.team_id FROM team_members tm WHERE tm.principal_id = p_actor)));
END
$$;

ALTER FUNCTION gitdb.is_org_admin(p_actor bigint, p_cred bigint, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.is_site_admin(p_actor bigint, p_cred bigint) RETURNS boolean
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  RETURN coalesce((SELECT is_site_admin FROM principals WHERE id = p_actor), false);
END
$$;

ALTER FUNCTION gitdb.is_site_admin(p_actor bigint, p_cred bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.issuer_token_user(p_issuer bigint, p_subject text, p_username text) RETURNS TABLE(principal_id bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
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
$_$;

ALTER FUNCTION gitdb.issuer_token_user(p_issuer bigint, p_subject text, p_username text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.level_rank(p_level text) RETURNS integer
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog'
    AS $$ SELECT array_position(ARRAY['standard','restricted','regulated'], p_level) $$;

ALTER FUNCTION gitdb.level_rank(p_level text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.login_session(p_issuer bigint, p_subject text, p_username text, p_groups text[], p_lookup bytea, p_expires timestamptz) RETURNS TABLE(principal_id bigint, principal_name text, credential_id bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
#variable_conflict use_column
DECLARE
  v_iss  record;
  v_user bigint;
  v_name text;
  v_cred bigint;
  v_new  boolean := false;
BEGIN
  SELECT * INTO v_iss FROM trusted_issuers
   WHERE id = p_issuer AND kind = 'oidc' AND login AND disabled_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'issuer % is not a login issuer', p_issuer USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF p_subject IS NULL OR p_subject = '' THEN
    RAISE EXCEPTION 'the ID token has no subject' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  SELECT i.principal_id INTO v_user FROM oidc_identities i WHERE i.issuer = v_iss.issuer AND i.subject = p_subject;
  IF NOT FOUND THEN
    IF NOT v_iss.auto_provision THEN
      RAISE EXCEPTION 'this identity is not linked to a GitDB user; ask an admin to link it' USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF p_username IS NULL OR p_username !~ '^[a-z0-9][a-z0-9._-]{0,99}$' OR p_username ~ '\.\.|\.$|\.git$' THEN
      RAISE EXCEPTION 'the IdP username % is not a valid login', p_username USING ERRCODE = 'invalid_parameter_value';
    END IF;
    v_user := gitdb.new_user(p_username, false);
    INSERT INTO oidc_identities (issuer, subject, principal_id) VALUES (v_iss.issuer, p_subject, v_user);
    v_new := true;
  END IF;
  SELECT p.name INTO v_name FROM principals p
   WHERE p.id = v_user AND p.kind = 'user' AND p.disabled_at IS NULL AND p.erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'user is disabled' USING ERRCODE = 'insufficient_privilege';
  END IF;

  -- Team sync: IdP-managed places follow the token's groups.
  DELETE FROM team_members tm
   USING teams t
   WHERE tm.team_id = t.id AND tm.principal_id = v_user AND tm.source = 'idp'
     AND (t.idp_group IS NULL OR NOT t.idp_group = ANY (coalesce(p_groups, '{}')));
  INSERT INTO team_members (team_id, principal_id, source)
  SELECT t.id, v_user, 'idp' FROM teams t
    JOIN orgs o ON o.id = t.org_id AND o.erased_at IS NULL
   WHERE t.idp_group = ANY (coalesce(p_groups, '{}'))
  ON CONFLICT (team_id, principal_id) DO NOTHING;

  INSERT INTO credentials (principal_id, kind, lookup, expires_at, description)
  VALUES (v_user, 'token', p_lookup, p_expires, 'gitdb login session')
  RETURNING id INTO v_cred;
  PERFORM gitdb.audit(NULL, v_user, v_cred, 'session.create',
                      jsonb_build_object('issuer', p_issuer, 'subject', p_subject, 'provisioned', v_new,
                                         'groups', to_jsonb(coalesce(p_groups, '{}'))));
  RETURN QUERY SELECT v_user, v_name, v_cred;
END
$_$;

ALTER FUNCTION gitdb.login_session(p_issuer bigint, p_subject text, p_username text, p_groups text[], p_lookup bytea, p_expires timestamptz) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.lookup_credential(p_lookup bytea) RETURNS TABLE(credential_id bigint, principal_id bigint, principal_kind text, kind text, scope jsonb, expires_at timestamptz)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT c.id, c.principal_id, p.kind, c.kind, c.scope, c.expires_at
    FROM credentials c JOIN principals p ON p.id = c.principal_id
   WHERE c.lookup = p_lookup
     AND c.revoked_at IS NULL
     AND (c.expires_at IS NULL OR c.expires_at > now())
     AND p.disabled_at IS NULL AND p.erased_at IS NULL
$$;

ALTER FUNCTION gitdb.lookup_credential(p_lookup bytea) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.lookup_leaked_credential(p_lookup bytea) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT c.id FROM credentials c JOIN principals p ON p.id = c.principal_id
   WHERE c.lookup = p_lookup AND c.kind = 'token' AND c.revoked_at IS NULL
     AND (c.expires_at IS NULL OR c.expires_at > now()) AND p.disabled_at IS NULL
$$;

ALTER FUNCTION gitdb.lookup_leaked_credential(p_lookup bytea) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.lookup_login_issuers() RETURNS TABLE(issuer_id bigint, issuer text, audience text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT id, issuer, audience FROM trusted_issuers
   WHERE kind = 'oidc' AND login AND disabled_at IS NULL ORDER BY id
$$;

ALTER FUNCTION gitdb.lookup_login_issuers() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.lookup_oidc_issuer(p_issuer text) RETURNS TABLE(issuer_id bigint, audience text, owner_org_id bigint, login boolean, auto_provision boolean, user_tokens boolean, jwks_url text, ca_pem text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT i.id, i.audience, i.owner_org_id, i.login, i.auto_provision, i.user_tokens, i.jwks_url, i.ca_pem
    FROM trusted_issuers i
    LEFT JOIN orgs o ON o.id = i.owner_org_id
   WHERE i.kind = 'oidc' AND i.issuer = p_issuer AND i.disabled_at IS NULL
     AND (i.owner_org_id IS NULL OR o.erased_at IS NULL)
$$;

ALTER FUNCTION gitdb.lookup_oidc_issuer(p_issuer text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.lookup_ssh_ca(p_fingerprint text) RETURNS TABLE(issuer_id bigint, ca_public_key bytea, principal_pattern text, owner_org_id bigint)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT i.id, i.ca_public_key, i.principal_pattern, i.owner_org_id
    FROM trusted_issuers i
    LEFT JOIN orgs o ON o.id = i.owner_org_id
   WHERE i.kind = 'ssh_ca' AND i.issuer = p_fingerprint AND i.disabled_at IS NULL
     AND (i.owner_org_id IS NULL OR o.erased_at IS NULL)
$$;

ALTER FUNCTION gitdb.lookup_ssh_ca(p_fingerprint text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.lookup_ssh_cert_user(p_issuer bigint, p_name text, p_key_id text, p_serial bigint) RETURNS TABLE(principal_id bigint, revoked boolean)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT p.id,
         EXISTS (SELECT 1 FROM ssh_revocations r
                  WHERE r.issuer_id = p_issuer
                    AND (r.key_id = p_key_id OR r.serial = p_serial))
    FROM principals p
    JOIN trusted_issuers i ON i.id = p_issuer
   WHERE p.name = p_name AND p.kind = 'user'
     AND p.disabled_at IS NULL AND p.erased_at IS NULL
     AND (i.owner_org_id IS NULL
          OR EXISTS (SELECT 1 FROM org_members m WHERE m.org_id = i.owner_org_id AND m.principal_id = p.id))
$$;

ALTER FUNCTION gitdb.lookup_ssh_cert_user(p_issuer bigint, p_name text, p_key_id text, p_serial bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.lookup_trust_policies(p_issuer bigint) RETURNS TABLE(policy_id bigint, claims jsonb, principal_id bigint, scope jsonb)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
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

ALTER FUNCTION gitdb.lookup_trust_policies(p_issuer bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.may_manage_issuer(p_actor bigint, p_cred bigint, p_org bigint) RETURNS boolean
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF p_org IS NULL THEN
    RETURN gitdb.is_site_admin(p_actor, p_cred);
  END IF;
  RETURN gitdb.is_org_admin(p_actor, p_cred, p_org);
END
$$;

ALTER FUNCTION gitdb.may_manage_issuer(p_actor bigint, p_cred bigint, p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.may_manage_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint) RETURNS boolean
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF gitdb.is_org_admin(p_actor, p_cred, p_org) THEN
    RETURN true;
  END IF;
  RETURN p_repo IS NOT NULL AND gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin';
END
$$;

ALTER FUNCTION gitdb.may_manage_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.may_manage_tokens(p_actor bigint, p_cred bigint, p_principal bigint) RETURNS boolean
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_owner bigint;
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  IF p_actor = p_principal OR gitdb.is_site_admin(p_actor, p_cred) THEN
    RETURN true;
  END IF;
  SELECT owner_org_id INTO v_owner FROM principals WHERE id = p_principal AND kind = 'service';
  RETURN v_owner IS NOT NULL AND gitdb.is_org_admin(p_actor, p_cred, v_owner);
END
$$;

ALTER FUNCTION gitdb.may_manage_tokens(p_actor bigint, p_cred bigint, p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.new_user(p_name text, p_site_admin boolean) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_id  bigint;
  v_org bigint;
BEGIN
  INSERT INTO principals (kind, name, is_site_admin) VALUES ('user', p_name, coalesce(p_site_admin, false))
  RETURNING id INTO v_id;
  -- Users and orgs share one namespace (both are the first segment of a repo path), so an org
  -- with this name already makes the login unavailable.
  INSERT INTO orgs (name, personal_principal_id) VALUES (p_name, v_id) RETURNING id INTO v_org;
  INSERT INTO org_members (org_id, principal_id, source) VALUES (v_org, v_id, 'personal');
  INSERT INTO grants (principal_id, org_id, role) VALUES (v_id, v_org, 'admin');
  RETURN v_id;
END
$$;

ALTER FUNCTION gitdb.new_user(p_name text, p_site_admin boolean) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.notify_authz() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  -- Using a credential stamps last_used_at (at most hourly); that changes no answer.
  IF TG_OP = 'UPDATE' AND TG_TABLE_NAME = 'credentials'
     AND to_jsonb(OLD) - 'last_used_at' = to_jsonb(NEW) - 'last_used_at' THEN
    RETURN NULL;
  END IF;
  IF TG_OP IN ('UPDATE', 'DELETE') THEN
    PERFORM pg_notify('gitdb_authz', gitdb.authz_payload(TG_TABLE_NAME, to_jsonb(OLD)));
  END IF;
  IF TG_OP IN ('INSERT', 'UPDATE') THEN
    PERFORM pg_notify('gitdb_authz', gitdb.authz_payload(TG_TABLE_NAME, to_jsonb(NEW)));
  END IF;
  RETURN NULL;
END
$$;

ALTER FUNCTION gitdb.notify_authz() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.org_erased_transfers() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  t      record;
  v_prev text := current_setting('gitdb.org_id', true);
BEGIN
  FOR t IN DELETE FROM repo_transfers WHERE NEW.id IN (from_org_id, to_org_id)
           RETURNING repo_id, from_org_id, was_read_only LOOP
    PERFORM set_config('gitdb.org_id', t.from_org_id::text, true);
    UPDATE repos SET read_only = t.was_read_only WHERE id = t.repo_id;
  END LOOP;
  PERFORM set_config('gitdb.org_id', coalesce(v_prev, ''), true);
  RETURN NULL;
END
$$;

ALTER FUNCTION gitdb.org_erased_transfers() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.org_members_leave() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM 1 FROM orgs WHERE id = OLD.org_id AND personal_principal_id = OLD.principal_id;
  IF FOUND THEN
    RAISE EXCEPTION 'a user can''t leave their personal org' USING ERRCODE = 'check_violation';
  END IF;
  DELETE FROM grants WHERE org_id = OLD.org_id AND principal_id = OLD.principal_id;
  DELETE FROM team_members tm USING teams t
   WHERE tm.team_id = t.id AND t.org_id = OLD.org_id AND tm.principal_id = OLD.principal_id;
  RETURN OLD;
END
$$;

ALTER FUNCTION gitdb.org_members_leave() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.org_members_users_only() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM 1 FROM principals WHERE id = NEW.principal_id AND kind = 'user';
  IF NOT FOUND THEN
    RAISE EXCEPTION 'only users are org members; service accounts belong to their owner org'
      USING ERRCODE = 'check_violation';
  END IF;
  PERFORM 1 FROM orgs WHERE id = NEW.org_id AND personal_principal_id IS NOT NULL
                        AND personal_principal_id <> NEW.principal_id;
  IF FOUND THEN
    RAISE EXCEPTION 'a personal org has no other members; grant on its repos instead'
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END
$$;

ALTER FUNCTION gitdb.org_members_users_only() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.org_repo_transfers(p_actor bigint, p_cred bigint) RETURNS TABLE(repo_id bigint, from_org text, to_org text, from_path text, to_path text, offered_at timestamptz, expires_at timestamptz, accepted_at timestamptz, last_error text)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_ctx bigint := gitdb.current_org();
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_ctx), 'listing transfers needs an org admin');
  RETURN QUERY
    SELECT t.repo_id, fo.name, tor.name, gitdb.repo_path_any(t.repo_id), t.to_path,
           t.offered_at, t.expires_at, t.accepted_at, t.last_error
      FROM repo_transfers t
      JOIN orgs fo ON fo.id = t.from_org_id
      JOIN orgs tor ON tor.id = t.to_org_id
     WHERE v_ctx IN (t.from_org_id, t.to_org_id)
     ORDER BY t.offered_at, t.repo_id;
END
$$;

ALTER FUNCTION gitdb.org_repo_transfers(p_actor bigint, p_cred bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.org_signing_format(p_org bigint) RETURNS text
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT signing_format FROM orgs WHERE id = p_org
$$;

ALTER FUNCTION gitdb.org_signing_format(p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.org_signing_mode(p_org bigint) RETURNS text
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT signing_mode FROM orgs WHERE id = p_org
$$;

ALTER FUNCTION gitdb.org_signing_mode(p_org bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.principal_name(p_principal bigint) RETURNS text
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  SELECT name FROM principals WHERE id = p_principal
$$;

ALTER FUNCTION gitdb.principal_name(p_principal bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.ref_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) RETURNS TABLE(seq bigint, repo_id bigint, org_id bigint, generation bigint, txid uuid, updates jsonb, principal_id bigint, auth_method text, committed_at timestamptz, via text, idempotency_key text, acting_for_principal_id bigint)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s ref events need a site admin');
  PERFORM set_config('gitdb.ref_events', 'on', true);
  RETURN QUERY
    SELECT l.seq, l.repo_id, l.org_id, l.generation, l.txid, l.updates, l.principal_id, l.auth_method, l.committed_at,
           l.via, l.idempotency_key, l.acting_for_principal_id
      FROM ref_log l
     WHERE l.xid >= p_lo AND l.xid < p_hi AND l.seq > p_after
     ORDER BY l.seq
     LIMIT p_limit;
  PERFORM set_config('gitdb.ref_events', '', true);
END
$$;

ALTER FUNCTION gitdb.ref_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.ref_log_notify() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
  PERFORM pg_notify('gitdb_ref_log', '');
  RETURN NULL;
END
$$;

ALTER FUNCTION gitdb.ref_log_notify() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.repo_org(p_repo bigint) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v bigint;
BEGIN
  PERFORM set_config('gitdb.repo_lookup', 'on', true);
  SELECT org_id INTO v FROM repos WHERE id = p_repo AND deleted_at IS NULL;
  PERFORM set_config('gitdb.repo_lookup', '', true);
  RETURN v;
END
$$;

ALTER FUNCTION gitdb.repo_org(p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.repo_path_any(p_repo bigint) RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_ctx  text := current_setting('gitdb.org_id', true);
  v_path text;
BEGIN
  PERFORM set_config('gitdb.org_id', (SELECT from_org_id FROM repo_transfers WHERE repo_id = p_repo)::text, true);
  SELECT path INTO v_path FROM repos WHERE id = p_repo;
  PERFORM set_config('gitdb.org_id', coalesce(v_ctx, ''), true);
  RETURN v_path;
END
$$;

ALTER FUNCTION gitdb.repo_path_any(p_repo bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.repo_path_taken() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  DELETE FROM repo_redirects WHERE path = NEW.path;
  RETURN NULL;
END
$$;

ALTER FUNCTION gitdb.repo_path_taken() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.repo_transfer_freeze() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM repo_transfers WHERE repo_id = NEW.id) THEN
    RAISE EXCEPTION 'repo % is being transferred to another org: cancel the transfer first', NEW.id
      USING ERRCODE = 'object_in_use';
  END IF;
  RETURN NEW;
END
$$;

ALTER FUNCTION gitdb.repo_transfer_freeze() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.request_org_erasure(p_org bigint, p_by text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_prev text;
BEGIN
  PERFORM 1 FROM orgs WHERE id = p_org AND erased_at IS NULL AND personal_principal_id IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org % to erase (a personal org goes with its user)', p_org USING ERRCODE = 'no_data_found';
  END IF;
  -- Close everything at once: no repo is reachable, no service account can act.
  UPDATE orgs SET erased_at = now() WHERE id = p_org;
  v_prev := current_setting('gitdb.org_id', true);
  PERFORM set_config('gitdb.org_id', p_org::text, true);  -- the fence on repos
  UPDATE repos SET deleted_at = now(), path = path || '.deleted-' || id
   WHERE org_id = p_org AND deleted_at IS NULL;
  -- Who belonged to the tenant is the tenant's data too.
  DELETE FROM grants WHERE org_id = p_org OR repo_id IN (SELECT id FROM repos WHERE org_id = p_org)
     OR team_id IN (SELECT id FROM teams WHERE org_id = p_org);
  DELETE FROM team_members WHERE team_id IN (SELECT id FROM teams WHERE org_id = p_org);
  DELETE FROM teams WHERE org_id = p_org;
  DELETE FROM org_members WHERE org_id = p_org;
  PERFORM set_config('gitdb.org_id', coalesce(v_prev, ''), true);
  UPDATE credentials SET revoked_at = now()
   WHERE revoked_at IS NULL AND principal_id IN (SELECT id FROM principals WHERE owner_org_id = p_org);
  UPDATE principals SET disabled_at = now() WHERE owner_org_id = p_org AND disabled_at IS NULL;
  INSERT INTO org_erasures (org_id, requested_by, repos_closed_at) VALUES (p_org, p_by, now());
  INSERT INTO audit_log (org_id, actor_id, action, target)
  VALUES (p_org, NULL, 'org.erase_requested', jsonb_build_object('org', p_org));
END
$$;

ALTER FUNCTION gitdb.request_org_erasure(p_org bigint, p_by text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.require(p_ok boolean, p_what text) RETURNS void
    LANGUAGE plpgsql IMMUTABLE
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
  IF NOT coalesce(p_ok, false) THEN
    RAISE EXCEPTION 'not allowed: %', p_what USING ERRCODE = 'insufficient_privilege';
  END IF;
END
$$;

ALTER FUNCTION gitdb.require(p_ok boolean, p_what text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.restore_transfer_freeze() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM repo_transfers WHERE repo_id = NEW.repo_id) THEN
    RAISE EXCEPTION 'repo % is being transferred to another org: cancel the transfer first', NEW.repo_id
      USING ERRCODE = 'object_in_use';
  END IF;
  RETURN NEW;
END
$$;

ALTER FUNCTION gitdb.restore_transfer_freeze() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.revoke_leaked_credential(p_finding bigint) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  f record;
BEGIN
  SELECT * INTO f FROM secret_findings WHERE id = p_finding AND category = 'gitdb_token' AND credential_id IS NOT NULL;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  UPDATE credentials SET revoked_at = now() WHERE id = f.credential_id AND revoked_at IS NULL;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  UPDATE secret_findings SET state = 'revoked' WHERE id = p_finding;
  PERFORM gitdb.audit(f.org_id, NULL, NULL, 'credential.revoke_leaked',
                      jsonb_build_object('credential', f.credential_id, 'finding', p_finding, 'repo', f.repo_id));
  RETURN true;
END
$$;

ALTER FUNCTION gitdb.revoke_leaked_credential(p_finding bigint) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.role_rank(role text) RETURNS integer
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    SET search_path TO 'pg_catalog'
    AS $$
  SELECT CASE role WHEN 'read' THEN 1 WHEN 'write' THEN 2 WHEN 'admin' THEN 3 ELSE 0 END
$$;

ALTER FUNCTION gitdb.role_rank(role text) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.session_node() RETURNS text
    LANGUAGE plpgsql STABLE PARALLEL SAFE
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
  IF session_user::text NOT LIKE 'node\_%' THEN
    RAISE EXCEPTION 'session user % is not a node login (node_<id>)', session_user
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  RETURN substr(session_user::text, 6);
END
$$;

ALTER FUNCTION gitdb.session_node() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.set_instance_read_only(p_on boolean, p_reason text, p_source text, p_by text, p_force boolean, p_actor bigint DEFAULT NULL::bigint, p_cred bigint DEFAULT NULL::bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  m instance_mode;
BEGIN
  SELECT * INTO m FROM instance_mode FOR UPDATE;
  IF p_on THEN
    IF coalesce(btrim(p_reason), '') = '' THEN
      RAISE EXCEPTION 'read-only needs a reason' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF NOT m.read_only THEN
      UPDATE instance_mode SET read_only = true, reason = p_reason, source = coalesce(p_source, ''),
        set_by = coalesce(p_by, ''), since = clock_timestamp()
        RETURNING * INTO m;
      PERFORM gitdb.audit(NULL, p_actor, p_cred, 'instance.read_only',
        jsonb_build_object('reason', p_reason, 'source', m.source, 'by', m.set_by));
    END IF;
  ELSIF m.read_only AND (p_force OR m.source = coalesce(p_source, '')) THEN
    UPDATE instance_mode SET read_only = false, reason = '', source = '', set_by = '', since = clock_timestamp()
      RETURNING * INTO m;
    PERFORM gitdb.audit(NULL, p_actor, p_cred, 'instance.writable',
      jsonb_build_object('source', coalesce(p_source, ''), 'by', coalesce(p_by, ''), 'forced', p_force));
  END IF;
  read_only := m.read_only; reason := m.reason; source := m.source; set_by := m.set_by; since := m.since;
END
$$;

ALTER FUNCTION gitdb.set_instance_read_only(p_on boolean, p_reason text, p_source text, p_by text, p_force boolean, p_actor bigint, p_cred bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.team_members_membership() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
BEGIN
  PERFORM gitdb.ensure_member((SELECT org_id FROM teams WHERE id = NEW.team_id), NEW.principal_id,
                              CASE NEW.source WHEN 'idp' THEN 'idp' ELSE 'team' END);
  RETURN NEW;
END
$$;

ALTER FUNCTION gitdb.team_members_membership() OWNER TO gitdb_owner;

CREATE FUNCTION gitdb.touch_credential(p_credential bigint) RETURNS void
    LANGUAGE sql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
  UPDATE credentials SET last_used_at = now()
   WHERE id = p_credential
     AND (last_used_at IS NULL OR last_used_at < now() - interval '1 hour')
$$;

ALTER FUNCTION gitdb.touch_credential(p_credential bigint) OWNER TO gitdb_owner;

CREATE FUNCTION public.gitdb_effective_role(p_principal bigint, p_credential bigint, p_repo bigint) RETURNS text
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
DECLARE
  v_repo      record;
  v_scope     jsonb := '{}';
  v_rank      int := 0;
  v_max       int := 3;
BEGIN
  -- The principal must exist and be active.
  PERFORM 1 FROM principals
   WHERE id = p_principal AND disabled_at IS NULL AND erased_at IS NULL;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;

  -- The credential, when there is one, must belong to the principal and be live.
  IF p_credential IS NOT NULL THEN
    SELECT c.scope INTO v_scope FROM credentials c
     WHERE c.id = p_credential AND c.principal_id = p_principal
       AND c.revoked_at IS NULL
       AND (c.expires_at IS NULL OR c.expires_at > now());
    IF NOT FOUND THEN
      RETURN NULL;
    END IF;
  END IF;

  -- A wiki (0038) has its repo's access: the repo's grants and visibility, and a credential
  -- scoped to the repo reaches its wiki.
  SELECT coalesce(p.id, r.id) AS id, r.org_id, coalesce(p.public_read, r.public_read) AS public_read INTO v_repo
    FROM repos r JOIN orgs o ON o.id = r.org_id
    LEFT JOIN repos p ON p.id = r.wiki_of
   WHERE r.id = p_repo AND r.deleted_at IS NULL AND o.erased_at IS NULL
     AND (r.wiki_of IS NULL OR p.deleted_at IS NULL);
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;

  -- Scope: a repo list narrows which repos; max_role caps the role.
  IF v_scope ? 'repos' AND NOT (v_scope->'repos' @> to_jsonb(p_repo)) AND NOT (v_scope->'repos' @> to_jsonb(v_repo.id)) THEN
    RETURN NULL;
  END IF;
  IF v_scope ? 'max_role' THEN
    v_max := gitdb.role_rank(v_scope->>'max_role');
  END IF;

  SELECT coalesce(max(gitdb.role_rank(g.role)), 0) INTO v_rank
    FROM grants g
   WHERE (g.repo_id = v_repo.id OR g.org_id = v_repo.org_id)
     AND (g.principal_id = p_principal
          OR g.team_id IN (SELECT tm.team_id FROM team_members tm WHERE tm.principal_id = p_principal));

  IF v_repo.public_read THEN
    v_rank := greatest(v_rank, 1);
  END IF;

  v_rank := least(v_rank, v_max);
  RETURN CASE v_rank WHEN 1 THEN 'read' WHEN 2 THEN 'write' WHEN 3 THEN 'admin' END;
END
$$;

ALTER FUNCTION public.gitdb_effective_role(p_principal bigint, p_credential bigint, p_repo bigint) OWNER TO gitdb_owner;

CREATE TABLE gitdb.schema_version (
    singleton boolean DEFAULT true NOT NULL,
    version integer NOT NULL,
    applied_at timestamptz DEFAULT now() NOT NULL,
    min_binary integer DEFAULT 19 NOT NULL,
    CONSTRAINT schema_version_singleton_check CHECK (singleton)
);

ALTER TABLE gitdb.schema_version OWNER TO gitdb_owner;

CREATE TABLE public.audit_log (
    id bigint NOT NULL,
    org_id bigint,
    at timestamptz DEFAULT now() NOT NULL,
    actor_id bigint,
    credential_id bigint,
    action text NOT NULL,
    target jsonb NOT NULL,
    acting_for_id bigint
);

ALTER TABLE ONLY public.audit_log FORCE ROW LEVEL SECURITY;

ALTER TABLE public.audit_log OWNER TO gitdb_owner;

CREATE SEQUENCE public.audit_log_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.audit_log_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.audit_log_id_seq OWNED BY public.audit_log.id;

CREATE TABLE public.backup_jobs (
    repo_id bigint NOT NULL,
    org_id bigint NOT NULL,
    started_at timestamptz,
    failures integer DEFAULT 0 NOT NULL,
    retry_at timestamptz DEFAULT '-infinity'::timestamptz NOT NULL,
    last_error text,
    sweep boolean DEFAULT false NOT NULL
);

ALTER TABLE ONLY public.backup_jobs FORCE ROW LEVEL SECURITY;

ALTER TABLE public.backup_jobs OWNER TO gitdb_owner;

CREATE TABLE public.backups (
    repo_id bigint NOT NULL,
    org_id bigint NOT NULL,
    generation bigint NOT NULL,
    kind text NOT NULL,
    base_generation bigint,
    object_key text NOT NULL,
    sha256 bytea NOT NULL,
    bytes bigint NOT NULL,
    wrapped_dek bytea NOT NULL,
    kek_version integer NOT NULL,
    cipher text DEFAULT 'aes-256-gcm-stream-v1'::text NOT NULL,
    verified_at timestamptz,
    created_at timestamptz DEFAULT now() NOT NULL,
    tips bytea[] DEFAULT '{}'::bytea[] NOT NULL,
    kek_ref text DEFAULT ''::text NOT NULL,
    aad_org_id bigint,
    CONSTRAINT backups_check CHECK (((kind = 'incremental'::text) = (base_generation IS NOT NULL))),
    CONSTRAINT backups_kind_check CHECK ((kind = ANY (ARRAY['full'::text, 'incremental'::text]))),
    CONSTRAINT backups_sha256_check CHECK ((length(sha256) = 32))
);

ALTER TABLE ONLY public.backups FORCE ROW LEVEL SECURITY;

ALTER TABLE public.backups OWNER TO gitdb_owner;

CREATE TABLE public.credentials (
    id bigint NOT NULL,
    principal_id bigint NOT NULL,
    kind text NOT NULL,
    lookup bytea NOT NULL,
    public_key bytea,
    scope jsonb DEFAULT '{}'::jsonb NOT NULL,
    description text,
    expires_at timestamptz,
    last_used_at timestamptz,
    revoked_at timestamptz,
    created_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT credentials_check CHECK (((kind <> 'token'::text) OR (expires_at IS NOT NULL))),
    CONSTRAINT credentials_check1 CHECK (((kind = 'ssh_key'::text) = (public_key IS NOT NULL))),
    CONSTRAINT credentials_kind_check CHECK ((kind = ANY (ARRAY['token'::text, 'ssh_key'::text])))
);

ALTER TABLE public.credentials OWNER TO gitdb_owner;

CREATE SEQUENCE public.credentials_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.credentials_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.credentials_id_seq OWNED BY public.credentials.id;

CREATE SEQUENCE public.git_access_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.git_access_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.git_access_id_seq OWNED BY public.git_access.id;

CREATE TABLE public.git_access_pruned (
    one boolean DEFAULT true NOT NULL,
    xid xid8 NOT NULL,
    CONSTRAINT git_access_pruned_one_check CHECK (one)
);

ALTER TABLE public.git_access_pruned OWNER TO gitdb_owner;

CREATE TABLE public.grants (
    id bigint NOT NULL,
    principal_id bigint,
    team_id bigint,
    org_id bigint,
    repo_id bigint,
    role text NOT NULL,
    CONSTRAINT grants_check CHECK ((num_nonnulls(principal_id, team_id) = 1)),
    CONSTRAINT grants_check1 CHECK ((num_nonnulls(org_id, repo_id) = 1)),
    CONSTRAINT grants_role_check CHECK ((role = ANY (ARRAY['read'::text, 'write'::text, 'admin'::text])))
);

ALTER TABLE public.grants OWNER TO gitdb_owner;

CREATE SEQUENCE public.grants_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.grants_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.grants_id_seq OWNED BY public.grants.id;

CREATE TABLE public.instance_mode (
    id boolean DEFAULT true NOT NULL,
    read_only boolean DEFAULT false NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    source text DEFAULT ''::text NOT NULL,
    set_by text DEFAULT ''::text NOT NULL,
    since timestamptz,
    CONSTRAINT instance_mode_id_check CHECK (id)
);

ALTER TABLE public.instance_mode OWNER TO gitdb_owner;

CREATE TABLE public.nodes (
    id text NOT NULL,
    control_addr text NOT NULL,
    bulk_addr text NOT NULL,
    state text NOT NULL,
    last_heartbeat timestamptz NOT NULL,
    capacity_bytes bigint NOT NULL,
    used_bytes bigint DEFAULT 0 NOT NULL,
    active_upload_packs integer DEFAULT 0 NOT NULL,
    bulk_queue_depth integer DEFAULT 0 NOT NULL,
    zone text DEFAULT ''::text NOT NULL,
    host text DEFAULT ''::text NOT NULL,
    read_addr text DEFAULT ''::text NOT NULL,
    CONSTRAINT nodes_state_check CHECK ((state = ANY (ARRAY['active'::text, 'draining'::text, 'dead'::text])))
);

ALTER TABLE ONLY public.nodes FORCE ROW LEVEL SECURITY;

ALTER TABLE public.nodes OWNER TO gitdb_owner;

CREATE TABLE public.oidc_identities (
    issuer text NOT NULL,
    subject text NOT NULL,
    principal_id bigint NOT NULL
);

ALTER TABLE public.oidc_identities OWNER TO gitdb_owner;

CREATE TABLE public.org_erasures (
    org_id bigint NOT NULL,
    requested_at timestamptz DEFAULT now() NOT NULL,
    requested_by text NOT NULL,
    repos_closed_at timestamptz,
    replicas_purged_at timestamptz,
    pools_released_at timestamptz,
    backups_dropped_at timestamptz,
    kek_destroyed_at timestamptz,
    completed_at timestamptz,
    last_error text
);

ALTER TABLE ONLY public.org_erasures FORCE ROW LEVEL SECURITY;

ALTER TABLE public.org_erasures OWNER TO gitdb_owner;

CREATE TABLE public.org_keks (
    org_id bigint NOT NULL,
    kek_ref text NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    rotated_at timestamptz DEFAULT now() NOT NULL,
    destroyed_at timestamptz
);

ALTER TABLE ONLY public.org_keks FORCE ROW LEVEL SECURITY;

ALTER TABLE public.org_keks OWNER TO gitdb_owner;

CREATE TABLE public.org_members (
    org_id bigint NOT NULL,
    principal_id bigint NOT NULL,
    source text NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT org_members_source_check CHECK ((source = ANY (ARRAY['personal'::text, 'manual'::text, 'grant'::text, 'team'::text, 'idp'::text])))
);

ALTER TABLE public.org_members OWNER TO gitdb_owner;

CREATE TABLE public.orgs (
    id bigint NOT NULL,
    name text NOT NULL,
    default_protection_level text DEFAULT 'standard'::text NOT NULL,
    kek_ref text,
    erased_at timestamptz,
    created_at timestamptz DEFAULT now() NOT NULL,
    personal_principal_id bigint,
    signing_mode text,
    signing_format text,
    CONSTRAINT orgs_default_protection_level_check CHECK ((default_protection_level = ANY (ARRAY['standard'::text, 'restricted'::text, 'regulated'::text]))),
    CONSTRAINT orgs_signing_format_check CHECK ((signing_format = ANY (ARRAY['ssh'::text, 'openpgp'::text]))),
    CONSTRAINT orgs_signing_mode_check CHECK ((signing_mode = ANY (ARRAY['required'::text, 'best_effort'::text, 'off'::text])))
);

ALTER TABLE public.orgs OWNER TO gitdb_owner;

CREATE SEQUENCE public.orgs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.orgs_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.orgs_id_seq OWNED BY public.orgs.id;

CREATE TABLE public.pool_replicas (
    pool_id bigint NOT NULL,
    node_id text NOT NULL,
    synced_at timestamptz,
    maintained_at timestamptz DEFAULT now() NOT NULL
);

ALTER TABLE public.pool_replicas OWNER TO gitdb_owner;

CREATE TABLE public.pools (
    id bigint NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    object_format text DEFAULT 'sha1'::text NOT NULL,
    CONSTRAINT pools_object_format_check CHECK ((object_format = ANY (ARRAY['sha1'::text, 'sha256'::text])))
);

ALTER TABLE public.pools OWNER TO gitdb_owner;

CREATE SEQUENCE public.pools_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.pools_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.pools_id_seq OWNED BY public.pools.id;

CREATE TABLE public.principals (
    id bigint NOT NULL,
    kind text NOT NULL,
    name text NOT NULL,
    owner_org_id bigint,
    is_site_admin boolean DEFAULT false NOT NULL,
    disabled_at timestamptz,
    erased_at timestamptz,
    created_at timestamptz DEFAULT now() NOT NULL,
    act_as boolean DEFAULT false NOT NULL,
    CONSTRAINT principals_act_as_service CHECK (((NOT act_as) OR (kind = 'service'::text))),
    CONSTRAINT principals_check CHECK (((kind <> 'service'::text) OR (owner_org_id IS NOT NULL))),
    CONSTRAINT principals_kind_check CHECK ((kind = ANY (ARRAY['user'::text, 'service'::text, 'system'::text])))
);

ALTER TABLE public.principals OWNER TO gitdb_owner;

CREATE SEQUENCE public.principals_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.principals_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.principals_id_seq OWNED BY public.principals.id;

CREATE TABLE public.ref_log (
    repo_id bigint NOT NULL,
    org_id bigint NOT NULL,
    generation bigint NOT NULL,
    txid uuid NOT NULL,
    updates jsonb NOT NULL,
    principal_id bigint NOT NULL,
    credential_id bigint,
    auth_method text NOT NULL,
    committed_at timestamptz DEFAULT now() NOT NULL,
    seq bigint NOT NULL,
    xid xid8 DEFAULT pg_current_xact_id() NOT NULL,
    via text DEFAULT 'git'::text NOT NULL,
    idempotency_key text,
    acting_for_principal_id bigint,
    pull_request jsonb,
    CONSTRAINT ref_log_auth_method_check CHECK ((auth_method = ANY (ARRAY['token'::text, 'ssh_key'::text, 'ssh_cert'::text, 'oidc_session'::text, 'federated'::text, 'restore'::text, 'issuer_token'::text]))),
    CONSTRAINT ref_log_idempotency_key_check CHECK (((length(idempotency_key) >= 1) AND (length(idempotency_key) <= 128))),
    CONSTRAINT ref_log_pull_request_check CHECK (((pull_request IS NULL) OR ((jsonb_typeof(pull_request) = 'object'::text) AND (((pull_request ->> 'number'::text))::bigint > 0)))),
    CONSTRAINT ref_log_via_check CHECK ((via = ANY (ARRAY['git'::text, 'api'::text])))
);

ALTER TABLE ONLY public.ref_log FORCE ROW LEVEL SECURITY;

ALTER TABLE public.ref_log OWNER TO gitdb_owner;

CREATE SEQUENCE public.ref_log_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.ref_log_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.ref_log_seq OWNED BY public.ref_log.seq;

CREATE TABLE public.ref_rules (
    id bigint NOT NULL,
    org_id bigint NOT NULL,
    repo_id bigint,
    pattern text NOT NULL,
    block_force boolean DEFAULT true NOT NULL,
    block_delete boolean DEFAULT true NOT NULL,
    min_role text DEFAULT 'write'::text NOT NULL,
    admin_bypass boolean DEFAULT false NOT NULL,
    CONSTRAINT ref_rules_min_role_check CHECK ((min_role = ANY (ARRAY['write'::text, 'admin'::text])))
);

ALTER TABLE ONLY public.ref_rules FORCE ROW LEVEL SECURITY;

ALTER TABLE public.ref_rules OWNER TO gitdb_owner;

CREATE SEQUENCE public.ref_rules_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.ref_rules_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.ref_rules_id_seq OWNED BY public.ref_rules.id;

CREATE TABLE public.refs (
    repo_id bigint NOT NULL,
    org_id bigint NOT NULL,
    name text NOT NULL,
    target bytea NOT NULL,
    CONSTRAINT refs_target_check CHECK ((length(target) = ANY (ARRAY[20, 32])))
);

ALTER TABLE ONLY public.refs FORCE ROW LEVEL SECURITY;

ALTER TABLE public.refs OWNER TO gitdb_owner;

CREATE TABLE public.replicas (
    repo_id bigint NOT NULL,
    node_id text NOT NULL,
    state text NOT NULL,
    applied_generation bigint DEFAULT 0 NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    maintained_at timestamptz DEFAULT now() NOT NULL,
    maint_started_at timestamptz,
    lost_at timestamptz,
    bytes bigint,
    move_from text,
    CONSTRAINT replicas_bytes_check CHECK ((bytes >= 0)),
    CONSTRAINT replicas_state_check CHECK ((state = ANY (ARRAY['healthy'::text, 'healing'::text, 'removing'::text])))
);

ALTER TABLE ONLY public.replicas FORCE ROW LEVEL SECURITY;

ALTER TABLE public.replicas OWNER TO gitdb_owner;

CREATE TABLE public.repo_redirects (
    path text NOT NULL,
    org_id bigint NOT NULL,
    repo_id bigint NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    expires_at timestamptz NOT NULL
);

ALTER TABLE ONLY public.repo_redirects FORCE ROW LEVEL SECURITY;

ALTER TABLE public.repo_redirects OWNER TO gitdb_owner;

CREATE TABLE public.repo_transfers (
    repo_id bigint NOT NULL,
    from_org_id bigint NOT NULL,
    to_org_id bigint NOT NULL,
    to_path text NOT NULL,
    was_read_only boolean NOT NULL,
    offered_by bigint NOT NULL,
    offered_at timestamptz DEFAULT now() NOT NULL,
    expires_at timestamptz NOT NULL,
    accepted_by bigint,
    accepted_at timestamptz,
    attempts integer DEFAULT 0 NOT NULL,
    retry_at timestamptz DEFAULT '-infinity'::timestamptz NOT NULL,
    last_error text,
    CONSTRAINT repo_transfers_check CHECK ((from_org_id <> to_org_id)),
    CONSTRAINT repo_transfers_check1 CHECK (((accepted_by IS NULL) = (accepted_at IS NULL)))
);

ALTER TABLE public.repo_transfers OWNER TO gitdb_owner;

CREATE TABLE public.repos (
    id bigint NOT NULL,
    org_id bigint NOT NULL,
    path text NOT NULL,
    object_format text DEFAULT 'sha1'::text NOT NULL,
    pool_id bigint,
    generation bigint DEFAULT 0 NOT NULL,
    head text DEFAULT 'refs/heads/main'::text NOT NULL,
    read_only boolean DEFAULT false NOT NULL,
    tier text DEFAULT 'hot'::text NOT NULL,
    archived_generation bigint,
    archive_key text,
    last_access_at timestamptz DEFAULT now() NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    public_read boolean DEFAULT false NOT NULL,
    protection_level text DEFAULT 'standard'::text NOT NULL,
    deleted_at timestamptz,
    forked_from bigint,
    write_quorum smallint,
    purge_now boolean DEFAULT false NOT NULL,
    purge_started_at timestamptz,
    wiki_of bigint,
    incarnation uuid DEFAULT gen_random_uuid() NOT NULL,
    CONSTRAINT repos_check CHECK (((protection_level = 'standard'::text) OR (NOT public_read))),
    CONSTRAINT repos_check1 CHECK (((wiki_of IS NULL) OR (wiki_of <> id))),
    CONSTRAINT repos_generation_check CHECK ((generation >= 0)),
    CONSTRAINT repos_object_format_check CHECK ((object_format = ANY (ARRAY['sha1'::text, 'sha256'::text]))),
    CONSTRAINT repos_protection_level_check CHECK ((protection_level = ANY (ARRAY['standard'::text, 'restricted'::text, 'regulated'::text]))),
    CONSTRAINT repos_tier_check CHECK ((tier = ANY (ARRAY['hot'::text, 'archiving'::text, 'archived'::text, 'rehydrating'::text]))),
    CONSTRAINT repos_write_quorum_check CHECK (((write_quorum >= 1) AND (write_quorum <= 7)))
);

ALTER TABLE ONLY public.repos FORCE ROW LEVEL SECURITY;

ALTER TABLE public.repos OWNER TO gitdb_owner;

CREATE SEQUENCE public.repos_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.repos_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.repos_id_seq OWNED BY public.repos.id;

CREATE TABLE public.restore_jobs (
    id bigint NOT NULL,
    repo_id bigint NOT NULL,
    org_id bigint NOT NULL,
    backup_generation bigint NOT NULL,
    prune_newer_refs boolean DEFAULT false NOT NULL,
    requested_by text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    started_at timestamptz,
    attempts integer DEFAULT 0 NOT NULL,
    result_generation bigint,
    error text,
    created_at timestamptz DEFAULT now() NOT NULL,
    finished_at timestamptz,
    rebuild boolean DEFAULT false NOT NULL,
    CONSTRAINT restore_jobs_check CHECK (((state = 'done'::text) = (result_generation IS NOT NULL))),
    CONSTRAINT restore_jobs_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'running'::text, 'done'::text, 'failed'::text])))
);

ALTER TABLE ONLY public.restore_jobs FORCE ROW LEVEL SECURITY;

ALTER TABLE public.restore_jobs OWNER TO gitdb_owner;

CREATE SEQUENCE public.restore_jobs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.restore_jobs_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.restore_jobs_id_seq OWNED BY public.restore_jobs.id;

CREATE TABLE public.router_keys (
    kid text NOT NULL,
    secret_wrapped bytea NOT NULL,
    not_before timestamptz NOT NULL,
    not_after timestamptz NOT NULL,
    CONSTRAINT router_keys_check CHECK ((not_before < not_after))
);

ALTER TABLE public.router_keys OWNER TO gitdb_owner;

CREATE TABLE public.secret_bypass_approvals (
    id text NOT NULL,
    org_id bigint NOT NULL,
    repo_id bigint NOT NULL,
    approved_by bigint NOT NULL,
    note text,
    created_at timestamptz DEFAULT now() NOT NULL,
    expires_at timestamptz NOT NULL,
    used_txid uuid,
    used_at timestamptz
);

ALTER TABLE ONLY public.secret_bypass_approvals FORCE ROW LEVEL SECURITY;

ALTER TABLE public.secret_bypass_approvals OWNER TO gitdb_owner;

CREATE TABLE public.secret_findings (
    id bigint NOT NULL,
    org_id bigint NOT NULL,
    repo_id bigint NOT NULL,
    txid uuid,
    generation bigint,
    rule_id text NOT NULL,
    fingerprint bytea NOT NULL,
    blob_oid bytea NOT NULL,
    commit_oid bytea,
    path text,
    state text NOT NULL,
    bypass_reason text,
    principal_id bigint,
    created_at timestamptz DEFAULT now() NOT NULL,
    category text DEFAULT 'credential'::text NOT NULL,
    line integer,
    credential_id bigint,
    resolved_by bigint,
    resolved_at timestamptz,
    CONSTRAINT secret_findings_category_check CHECK ((category = ANY (ARRAY['credential'::text, 'generic'::text, 'pii'::text, 'export_marker'::text, 'gitdb_token'::text]))),
    CONSTRAINT secret_findings_state_check CHECK ((state = ANY (ARRAY['blocked'::text, 'bypassed'::text, 'open'::text, 'resolved'::text, 'false_positive'::text, 'used_in_tests'::text, 'revoked'::text])))
);

ALTER TABLE ONLY public.secret_findings FORCE ROW LEVEL SECURITY;

ALTER TABLE public.secret_findings OWNER TO gitdb_owner;

CREATE SEQUENCE public.secret_findings_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.secret_findings_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.secret_findings_id_seq OWNED BY public.secret_findings.id;

CREATE TABLE public.secret_scan_baselines (
    repo_id bigint NOT NULL,
    org_id bigint NOT NULL,
    rules_version text NOT NULL,
    queued_at timestamptz DEFAULT now() NOT NULL
);

ALTER TABLE ONLY public.secret_scan_baselines FORCE ROW LEVEL SECURITY;

ALTER TABLE public.secret_scan_baselines OWNER TO gitdb_owner;

CREATE TABLE public.secret_scan_queue (
    id bigint NOT NULL,
    org_id bigint NOT NULL,
    repo_id bigint NOT NULL,
    reason text NOT NULL,
    generation bigint NOT NULL,
    tips bytea[] NOT NULL,
    "exclude" bytea[],
    txid uuid,
    principal_id bigint,
    rules_version text,
    attempts integer DEFAULT 0 NOT NULL,
    next_at timestamptz DEFAULT now() NOT NULL,
    last_error text,
    created_at timestamptz DEFAULT now() NOT NULL,
    done_at timestamptz,
    CONSTRAINT secret_scan_queue_reason_check CHECK ((reason = ANY (ARRAY['skipped'::text, 'baseline'::text, 'import'::text])))
);

ALTER TABLE ONLY public.secret_scan_queue FORCE ROW LEVEL SECURITY;

ALTER TABLE public.secret_scan_queue OWNER TO gitdb_owner;

CREATE SEQUENCE public.secret_scan_queue_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.secret_scan_queue_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.secret_scan_queue_id_seq OWNED BY public.secret_scan_queue.id;

CREATE TABLE public.ssh_revocations (
    issuer_id bigint NOT NULL,
    key_id text,
    serial bigint,
    CONSTRAINT ssh_revocations_check CHECK ((num_nonnulls(key_id, serial) >= 1))
);

ALTER TABLE public.ssh_revocations OWNER TO gitdb_owner;

CREATE TABLE public.team_members (
    team_id bigint NOT NULL,
    principal_id bigint NOT NULL,
    source text NOT NULL,
    CONSTRAINT team_members_source_check CHECK ((source = ANY (ARRAY['manual'::text, 'idp'::text])))
);

ALTER TABLE public.team_members OWNER TO gitdb_owner;

CREATE TABLE public.teams (
    id bigint NOT NULL,
    org_id bigint NOT NULL,
    name text NOT NULL,
    idp_group text
);

ALTER TABLE public.teams OWNER TO gitdb_owner;

CREATE SEQUENCE public.teams_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.teams_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.teams_id_seq OWNED BY public.teams.id;

CREATE TABLE public.trust_policies (
    id bigint NOT NULL,
    issuer_id bigint NOT NULL,
    claims jsonb NOT NULL,
    principal_id bigint NOT NULL,
    scope jsonb DEFAULT '{}'::jsonb NOT NULL,
    disabled_at timestamptz,
    description text,
    created_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT trust_policies_claims_object CHECK (((jsonb_typeof(claims) = 'object'::text) AND (claims <> '{}'::jsonb)))
);

ALTER TABLE public.trust_policies OWNER TO gitdb_owner;

CREATE SEQUENCE public.trust_policies_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.trust_policies_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.trust_policies_id_seq OWNED BY public.trust_policies.id;

CREATE TABLE public.trusted_issuers (
    id bigint NOT NULL,
    kind text NOT NULL,
    issuer text NOT NULL,
    audience text,
    ca_public_key bytea,
    principal_pattern text,
    owner_org_id bigint,
    login boolean DEFAULT false NOT NULL,
    auto_provision boolean DEFAULT false NOT NULL,
    disabled_at timestamptz,
    user_tokens boolean DEFAULT false NOT NULL,
    jwks_url text,
    ca_pem text,
    CONSTRAINT trusted_issuers_ca_pem CHECK (((ca_pem IS NULL) OR (ca_pem ~~ '%-----BEGIN CERTIFICATE-----%'::text))),
    CONSTRAINT trusted_issuers_check CHECK (((kind <> 'oidc'::text) OR (audience IS NOT NULL))),
    CONSTRAINT trusted_issuers_check1 CHECK (((kind <> 'ssh_ca'::text) OR (ca_public_key IS NOT NULL))),
    CONSTRAINT trusted_issuers_fetch_oidc CHECK (((kind = 'oidc'::text) OR ((jwks_url IS NULL) AND (ca_pem IS NULL)))),
    CONSTRAINT trusted_issuers_jwks_url CHECK (((jwks_url IS NULL) OR (jwks_url ~ '^https://'::text) OR (jwks_url ~ '^http://(localhost|127\.0\.0\.1)(:[0-9]+)?(/|$)'::text))),
    CONSTRAINT trusted_issuers_kind_check CHECK ((kind = ANY (ARRAY['oidc'::text, 'ssh_ca'::text]))),
    CONSTRAINT trusted_issuers_provision_login CHECK (((NOT auto_provision) OR login OR user_tokens)),
    CONSTRAINT trusted_issuers_user_tokens CHECK (((NOT user_tokens) OR ((kind = 'oidc'::text) AND (owner_org_id IS NULL))))
);

ALTER TABLE public.trusted_issuers OWNER TO gitdb_owner;

CREATE SEQUENCE public.trusted_issuers_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE public.trusted_issuers_id_seq OWNER TO gitdb_owner;

ALTER SEQUENCE public.trusted_issuers_id_seq OWNED BY public.trusted_issuers.id;

CREATE TABLE public.txns (
    id uuid NOT NULL,
    repo_id bigint NOT NULL,
    org_id bigint NOT NULL,
    router_id text NOT NULL,
    state text NOT NULL,
    base_generation bigint NOT NULL,
    commit_generation bigint,
    promoted_nodes text[] DEFAULT '{}'::text[] NOT NULL,
    started_at timestamptz DEFAULT now() NOT NULL,
    finished_at timestamptz,
    open_for interval DEFAULT '00:00:00'::interval NOT NULL,
    CONSTRAINT txns_check CHECK (((state = 'committed'::text) = (commit_generation IS NOT NULL))),
    CONSTRAINT txns_check1 CHECK (((state = ANY (ARRAY['preparing'::text, 'promoted'::text])) = (finished_at IS NULL))),
    CONSTRAINT txns_open_for_check CHECK (((open_for >= '00:00:00'::interval) AND (open_for <= '24:00:00'::interval))),
    CONSTRAINT txns_state_check CHECK ((state = ANY (ARRAY['preparing'::text, 'promoted'::text, 'committed'::text, 'rejected'::text, 'aborted'::text])))
);

ALTER TABLE ONLY public.txns FORCE ROW LEVEL SECURITY;

ALTER TABLE public.txns OWNER TO gitdb_owner;

ALTER TABLE ONLY public.audit_log ALTER COLUMN id SET DEFAULT nextval('public.audit_log_id_seq'::regclass);

ALTER TABLE ONLY public.credentials ALTER COLUMN id SET DEFAULT nextval('public.credentials_id_seq'::regclass);

ALTER TABLE ONLY public.git_access ALTER COLUMN id SET DEFAULT nextval('public.git_access_id_seq'::regclass);

ALTER TABLE ONLY public.grants ALTER COLUMN id SET DEFAULT nextval('public.grants_id_seq'::regclass);

ALTER TABLE ONLY public.orgs ALTER COLUMN id SET DEFAULT nextval('public.orgs_id_seq'::regclass);

ALTER TABLE ONLY public.pools ALTER COLUMN id SET DEFAULT nextval('public.pools_id_seq'::regclass);

ALTER TABLE ONLY public.principals ALTER COLUMN id SET DEFAULT nextval('public.principals_id_seq'::regclass);

ALTER TABLE ONLY public.ref_log ALTER COLUMN seq SET DEFAULT nextval('public.ref_log_seq'::regclass);

ALTER TABLE ONLY public.ref_rules ALTER COLUMN id SET DEFAULT nextval('public.ref_rules_id_seq'::regclass);

ALTER TABLE ONLY public.repos ALTER COLUMN id SET DEFAULT nextval('public.repos_id_seq'::regclass);

ALTER TABLE ONLY public.restore_jobs ALTER COLUMN id SET DEFAULT nextval('public.restore_jobs_id_seq'::regclass);

ALTER TABLE ONLY public.secret_findings ALTER COLUMN id SET DEFAULT nextval('public.secret_findings_id_seq'::regclass);

ALTER TABLE ONLY public.secret_scan_queue ALTER COLUMN id SET DEFAULT nextval('public.secret_scan_queue_id_seq'::regclass);

ALTER TABLE ONLY public.teams ALTER COLUMN id SET DEFAULT nextval('public.teams_id_seq'::regclass);

ALTER TABLE ONLY public.trust_policies ALTER COLUMN id SET DEFAULT nextval('public.trust_policies_id_seq'::regclass);

ALTER TABLE ONLY public.trusted_issuers ALTER COLUMN id SET DEFAULT nextval('public.trusted_issuers_id_seq'::regclass);

ALTER TABLE ONLY gitdb.schema_version
    ADD CONSTRAINT schema_version_pkey PRIMARY KEY (singleton);

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.backup_jobs
    ADD CONSTRAINT backup_jobs_pkey PRIMARY KEY (repo_id);

ALTER TABLE ONLY public.backups
    ADD CONSTRAINT backups_pkey PRIMARY KEY (repo_id, generation, kind);

ALTER TABLE ONLY public.credentials
    ADD CONSTRAINT credentials_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.git_access
    ADD CONSTRAINT git_access_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.git_access_pruned
    ADD CONSTRAINT git_access_pruned_pkey PRIMARY KEY (one);

ALTER TABLE ONLY public.grants
    ADD CONSTRAINT grants_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.instance_mode
    ADD CONSTRAINT instance_mode_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.nodes
    ADD CONSTRAINT nodes_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.oidc_identities
    ADD CONSTRAINT oidc_identities_pkey PRIMARY KEY (issuer, subject);

ALTER TABLE ONLY public.org_erasures
    ADD CONSTRAINT org_erasures_pkey PRIMARY KEY (org_id);

ALTER TABLE ONLY public.org_keks
    ADD CONSTRAINT org_keks_pkey PRIMARY KEY (org_id);

ALTER TABLE ONLY public.org_members
    ADD CONSTRAINT org_members_pkey PRIMARY KEY (org_id, principal_id);

ALTER TABLE ONLY public.orgs
    ADD CONSTRAINT orgs_name_key UNIQUE (name);

ALTER TABLE ONLY public.orgs
    ADD CONSTRAINT orgs_personal_principal_id_key UNIQUE (personal_principal_id);

ALTER TABLE ONLY public.orgs
    ADD CONSTRAINT orgs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.pool_replicas
    ADD CONSTRAINT pool_replicas_pkey PRIMARY KEY (pool_id, node_id);

ALTER TABLE ONLY public.pools
    ADD CONSTRAINT pools_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.principals
    ADD CONSTRAINT principals_name_key UNIQUE (name);

ALTER TABLE ONLY public.principals
    ADD CONSTRAINT principals_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.ref_log
    ADD CONSTRAINT ref_log_pkey PRIMARY KEY (repo_id, generation);

ALTER TABLE ONLY public.ref_rules
    ADD CONSTRAINT ref_rules_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.refs
    ADD CONSTRAINT refs_pkey PRIMARY KEY (repo_id, name);

ALTER TABLE ONLY public.replicas
    ADD CONSTRAINT replicas_pkey PRIMARY KEY (repo_id, node_id);

ALTER TABLE ONLY public.repo_redirects
    ADD CONSTRAINT repo_redirects_pkey PRIMARY KEY (path);

ALTER TABLE ONLY public.repo_transfers
    ADD CONSTRAINT repo_transfers_pkey PRIMARY KEY (repo_id);

ALTER TABLE ONLY public.repos
    ADD CONSTRAINT repos_id_org_id_key UNIQUE (id, org_id);

ALTER TABLE ONLY public.repos
    ADD CONSTRAINT repos_path_key UNIQUE (path);

ALTER TABLE ONLY public.repos
    ADD CONSTRAINT repos_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.restore_jobs
    ADD CONSTRAINT restore_jobs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.router_keys
    ADD CONSTRAINT router_keys_pkey PRIMARY KEY (kid);

ALTER TABLE ONLY public.secret_bypass_approvals
    ADD CONSTRAINT secret_bypass_approvals_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.secret_findings
    ADD CONSTRAINT secret_findings_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.secret_scan_baselines
    ADD CONSTRAINT secret_scan_baselines_pkey PRIMARY KEY (repo_id);

ALTER TABLE ONLY public.secret_scan_queue
    ADD CONSTRAINT secret_scan_queue_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.team_members
    ADD CONSTRAINT team_members_pkey PRIMARY KEY (team_id, principal_id);

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_org_id_name_key UNIQUE (org_id, name);

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.trust_policies
    ADD CONSTRAINT trust_policies_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.trusted_issuers
    ADD CONSTRAINT trusted_issuers_issuer_key UNIQUE (issuer);

ALTER TABLE ONLY public.trusted_issuers
    ADD CONSTRAINT trusted_issuers_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.txns
    ADD CONSTRAINT txns_pkey PRIMARY KEY (id);

CREATE INDEX audit_log_org_at ON public.audit_log USING btree (org_id, at);

CREATE INDEX backups_org ON public.backups USING btree (org_id);

CREATE INDEX backups_repo_latest ON public.backups USING btree (repo_id, generation DESC);

CREATE UNIQUE INDEX credentials_live_lookup ON public.credentials USING btree (lookup) WHERE (revoked_at IS NULL);

CREATE INDEX credentials_principal ON public.credentials USING btree (principal_id);

CREATE INDEX git_access_at ON public.git_access USING btree (at);

CREATE INDEX git_access_org_id ON public.git_access USING btree (org_id, id);

CREATE INDEX git_access_principal_id ON public.git_access USING btree (principal_id, id);

CREATE INDEX git_access_repo_id ON public.git_access USING btree (repo_id, id);

CREATE INDEX grants_org ON public.grants USING btree (org_id) WHERE (org_id IS NOT NULL);

CREATE INDEX grants_principal ON public.grants USING btree (principal_id) WHERE (principal_id IS NOT NULL);

CREATE INDEX grants_repo ON public.grants USING btree (repo_id) WHERE (repo_id IS NOT NULL);

CREATE INDEX grants_team ON public.grants USING btree (team_id) WHERE (team_id IS NOT NULL);

CREATE INDEX oidc_identities_principal ON public.oidc_identities USING btree (principal_id);

CREATE INDEX org_members_principal ON public.org_members USING btree (principal_id);

CREATE INDEX ref_log_idempotency ON public.ref_log USING btree (repo_id, idempotency_key) WHERE (idempotency_key IS NOT NULL);

CREATE INDEX ref_log_org ON public.ref_log USING btree (org_id);

CREATE INDEX ref_log_org_seq ON public.ref_log USING btree (org_id, seq);

CREATE INDEX ref_log_repo_seq ON public.ref_log USING btree (repo_id, seq);

CREATE UNIQUE INDEX ref_log_seq_key ON public.ref_log USING btree (seq);

CREATE INDEX ref_rules_org ON public.ref_rules USING btree (org_id);

CREATE INDEX ref_rules_repo ON public.ref_rules USING btree (repo_id) WHERE (repo_id IS NOT NULL);

CREATE INDEX replicas_lagging ON public.replicas USING btree (node_id) WHERE (state <> 'removing'::text);

CREATE INDEX repo_redirects_repo ON public.repo_redirects USING btree (repo_id);

CREATE INDEX repo_transfers_to ON public.repo_transfers USING btree (to_org_id);

CREATE INDEX repos_deleted ON public.repos USING btree (deleted_at) WHERE ((deleted_at IS NOT NULL) AND (purge_started_at IS NULL));

CREATE INDEX repos_org ON public.repos USING btree (org_id);

CREATE INDEX repos_pool ON public.repos USING btree (pool_id) WHERE (pool_id IS NOT NULL);

CREATE UNIQUE INDEX repos_wiki_of ON public.repos USING btree (wiki_of) WHERE ((wiki_of IS NOT NULL) AND (deleted_at IS NULL));

CREATE UNIQUE INDEX restore_jobs_one ON public.restore_jobs USING btree (repo_id) WHERE (state = ANY (ARRAY['pending'::text, 'running'::text]));

CREATE INDEX restore_jobs_open ON public.restore_jobs USING btree (created_at) WHERE (state = ANY (ARRAY['pending'::text, 'running'::text]));

CREATE INDEX secret_findings_dedupe ON public.secret_findings USING btree (repo_id, blob_oid, fingerprint);

CREATE INDEX secret_findings_org ON public.secret_findings USING btree (org_id);

CREATE INDEX secret_findings_repo_state ON public.secret_findings USING btree (repo_id, state);

CREATE INDEX secret_scan_queue_imports ON public.secret_scan_queue USING btree (repo_id) WHERE (reason = 'import'::text);

CREATE INDEX secret_scan_queue_pending ON public.secret_scan_queue USING btree (next_at) WHERE (done_at IS NULL);

CREATE INDEX ssh_revocations_issuer ON public.ssh_revocations USING btree (issuer_id);

CREATE INDEX team_members_principal ON public.team_members USING btree (principal_id);

CREATE UNIQUE INDEX teams_idp_group ON public.teams USING btree (org_id, idp_group) WHERE (idp_group IS NOT NULL);

CREATE INDEX trust_policies_issuer ON public.trust_policies USING btree (issuer_id) WHERE (disabled_at IS NULL);

CREATE INDEX txns_open_age ON public.txns USING btree (started_at) WHERE (finished_at IS NULL);

CREATE INDEX txns_org ON public.txns USING btree (org_id);

CREATE INDEX txns_repo_open ON public.txns USING btree (repo_id) WHERE (finished_at IS NULL);

CREATE TRIGGER credentials_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.credentials FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER git_access_notify AFTER INSERT ON public.git_access FOR EACH STATEMENT EXECUTE FUNCTION gitdb.git_access_notify();

CREATE TRIGGER grants_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.grants FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER leave AFTER DELETE ON public.org_members FOR EACH ROW EXECUTE FUNCTION gitdb.org_members_leave();

CREATE TRIGGER membership AFTER INSERT ON public.grants FOR EACH ROW EXECUTE FUNCTION gitdb.grants_membership();

CREATE TRIGGER membership AFTER INSERT ON public.team_members FOR EACH ROW EXECUTE FUNCTION gitdb.team_members_membership();

CREATE TRIGGER oidc_identities_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.oidc_identities FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER org_members_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.org_members FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER orgs_erased_transfers AFTER UPDATE OF erased_at ON public.orgs FOR EACH ROW WHEN (((old.erased_at IS NULL) AND (new.erased_at IS NOT NULL))) EXECUTE FUNCTION gitdb.org_erased_transfers();

CREATE TRIGGER principals_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.principals FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER ref_log_notify AFTER INSERT ON public.ref_log FOR EACH STATEMENT EXECUTE FUNCTION gitdb.ref_log_notify();

CREATE TRIGGER repos_move_notify_authz AFTER UPDATE OF org_id ON public.repos FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER repos_notify_authz AFTER DELETE OR UPDATE OF public_read, deleted_at ON public.repos FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER repos_path_taken AFTER INSERT OR UPDATE OF path ON public.repos FOR EACH ROW EXECUTE FUNCTION gitdb.repo_path_taken();

CREATE TRIGGER repos_transfer_freeze BEFORE UPDATE OF org_id, path, generation, head, deleted_at, tier ON public.repos FOR EACH ROW EXECUTE FUNCTION gitdb.repo_transfer_freeze();

CREATE TRIGGER restore_jobs_transfer_freeze BEFORE INSERT ON public.restore_jobs FOR EACH ROW EXECUTE FUNCTION gitdb.restore_transfer_freeze();

CREATE TRIGGER ssh_revocations_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.ssh_revocations FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER team_members_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.team_members FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER trust_policies_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.trust_policies FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER trusted_issuers_notify_authz AFTER INSERT OR DELETE OR UPDATE ON public.trusted_issuers FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER users_only BEFORE INSERT OR UPDATE ON public.org_members FOR EACH ROW EXECUTE FUNCTION gitdb.org_members_users_only();

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_acting_for_id_fkey FOREIGN KEY (acting_for_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_actor_id_fkey FOREIGN KEY (actor_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES public.credentials(id) ON DELETE SET NULL NOT VALID;

ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.backup_jobs
    ADD CONSTRAINT backup_jobs_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.backups
    ADD CONSTRAINT backups_aad_org_id_fkey FOREIGN KEY (aad_org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.backups
    ADD CONSTRAINT backups_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.credentials
    ADD CONSTRAINT credentials_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.grants
    ADD CONSTRAINT grants_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.grants
    ADD CONSTRAINT grants_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.grants
    ADD CONSTRAINT grants_repo_id_fkey FOREIGN KEY (repo_id) REFERENCES public.repos(id);

ALTER TABLE ONLY public.grants
    ADD CONSTRAINT grants_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id);

ALTER TABLE ONLY public.oidc_identities
    ADD CONSTRAINT oidc_identities_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.org_erasures
    ADD CONSTRAINT org_erasures_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.org_keks
    ADD CONSTRAINT org_keks_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.org_members
    ADD CONSTRAINT org_members_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.org_members
    ADD CONSTRAINT org_members_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.orgs
    ADD CONSTRAINT orgs_personal_principal_id_fkey FOREIGN KEY (personal_principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.pool_replicas
    ADD CONSTRAINT pool_replicas_node_id_fkey FOREIGN KEY (node_id) REFERENCES public.nodes(id);

ALTER TABLE ONLY public.pool_replicas
    ADD CONSTRAINT pool_replicas_pool_id_fkey FOREIGN KEY (pool_id) REFERENCES public.pools(id);

ALTER TABLE ONLY public.principals
    ADD CONSTRAINT principals_owner_org_id_fkey FOREIGN KEY (owner_org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.ref_log
    ADD CONSTRAINT ref_log_acting_for_principal_id_fkey FOREIGN KEY (acting_for_principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.ref_log
    ADD CONSTRAINT ref_log_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES public.credentials(id) ON DELETE SET NULL NOT VALID;

ALTER TABLE ONLY public.ref_log
    ADD CONSTRAINT ref_log_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.ref_log
    ADD CONSTRAINT ref_log_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.ref_rules
    ADD CONSTRAINT ref_rules_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.ref_rules
    ADD CONSTRAINT ref_rules_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.refs
    ADD CONSTRAINT refs_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.replicas
    ADD CONSTRAINT replicas_node_id_fkey FOREIGN KEY (node_id) REFERENCES public.nodes(id);

ALTER TABLE ONLY public.replicas
    ADD CONSTRAINT replicas_repo_id_fkey FOREIGN KEY (repo_id) REFERENCES public.repos(id);

ALTER TABLE ONLY public.repo_redirects
    ADD CONSTRAINT repo_redirects_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.repo_redirects
    ADD CONSTRAINT repo_redirects_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.repo_transfers
    ADD CONSTRAINT repo_transfers_accepted_by_fkey FOREIGN KEY (accepted_by) REFERENCES public.principals(id);

ALTER TABLE ONLY public.repo_transfers
    ADD CONSTRAINT repo_transfers_from_org_id_fkey FOREIGN KEY (from_org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.repo_transfers
    ADD CONSTRAINT repo_transfers_offered_by_fkey FOREIGN KEY (offered_by) REFERENCES public.principals(id);

ALTER TABLE ONLY public.repo_transfers
    ADD CONSTRAINT repo_transfers_repo_id_fkey FOREIGN KEY (repo_id) REFERENCES public.repos(id);

ALTER TABLE ONLY public.repo_transfers
    ADD CONSTRAINT repo_transfers_to_org_id_fkey FOREIGN KEY (to_org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.repos
    ADD CONSTRAINT repos_forked_from_fkey FOREIGN KEY (forked_from) REFERENCES public.repos(id);

ALTER TABLE ONLY public.repos
    ADD CONSTRAINT repos_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.repos
    ADD CONSTRAINT repos_pool_id_fkey FOREIGN KEY (pool_id) REFERENCES public.pools(id);

ALTER TABLE ONLY public.repos
    ADD CONSTRAINT repos_wiki_of_fkey FOREIGN KEY (wiki_of) REFERENCES public.repos(id) ON DELETE SET NULL;

ALTER TABLE ONLY public.restore_jobs
    ADD CONSTRAINT restore_jobs_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.secret_bypass_approvals
    ADD CONSTRAINT secret_bypass_approvals_approved_by_fkey FOREIGN KEY (approved_by) REFERENCES public.principals(id);

ALTER TABLE ONLY public.secret_bypass_approvals
    ADD CONSTRAINT secret_bypass_approvals_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.secret_findings
    ADD CONSTRAINT secret_findings_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES public.credentials(id) ON DELETE SET NULL NOT VALID;

ALTER TABLE ONLY public.secret_findings
    ADD CONSTRAINT secret_findings_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.secret_findings
    ADD CONSTRAINT secret_findings_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.secret_findings
    ADD CONSTRAINT secret_findings_resolved_by_fkey FOREIGN KEY (resolved_by) REFERENCES public.principals(id);

ALTER TABLE ONLY public.secret_scan_baselines
    ADD CONSTRAINT secret_scan_baselines_repo_id_fkey FOREIGN KEY (repo_id) REFERENCES public.repos(id);

ALTER TABLE ONLY public.secret_scan_queue
    ADD CONSTRAINT secret_scan_queue_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.secret_scan_queue
    ADD CONSTRAINT secret_scan_queue_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE ONLY public.ssh_revocations
    ADD CONSTRAINT ssh_revocations_issuer_id_fkey FOREIGN KEY (issuer_id) REFERENCES public.trusted_issuers(id);

ALTER TABLE ONLY public.team_members
    ADD CONSTRAINT team_members_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.team_members
    ADD CONSTRAINT team_members_team_id_fkey FOREIGN KEY (team_id) REFERENCES public.teams(id);

ALTER TABLE ONLY public.teams
    ADD CONSTRAINT teams_org_id_fkey FOREIGN KEY (org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.trust_policies
    ADD CONSTRAINT trust_policies_issuer_id_fkey FOREIGN KEY (issuer_id) REFERENCES public.trusted_issuers(id);

ALTER TABLE ONLY public.trust_policies
    ADD CONSTRAINT trust_policies_principal_id_fkey FOREIGN KEY (principal_id) REFERENCES public.principals(id);

ALTER TABLE ONLY public.trusted_issuers
    ADD CONSTRAINT trusted_issuers_owner_org_id_fkey FOREIGN KEY (owner_org_id) REFERENCES public.orgs(id);

ALTER TABLE ONLY public.txns
    ADD CONSTRAINT txns_repo_id_org_id_fkey FOREIGN KEY (repo_id, org_id) REFERENCES public.repos(id, org_id) ON UPDATE CASCADE NOT VALID;

ALTER TABLE public.audit_log ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.backup_jobs ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.backups ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.git_access ENABLE ROW LEVEL SECURITY;

CREATE POLICY node_hosted ON public.refs FOR SELECT TO gitdb_node USING ((EXISTS ( SELECT 1
   FROM public.replicas x
  WHERE ((x.repo_id = refs.repo_id) AND (x.node_id = ( SELECT gitdb.session_node() AS session_node)) AND (x.state <> 'removing'::text)))));

CREATE POLICY node_live ON public.txns FOR SELECT TO gitdb_node USING ((state = ANY (ARRAY['preparing'::text, 'promoted'::text])));

CREATE POLICY node_read ON public.nodes FOR SELECT TO gitdb_node USING (true);

CREATE POLICY node_read ON public.ref_log FOR SELECT TO gitdb_node USING (true);

CREATE POLICY node_read ON public.replicas FOR SELECT TO gitdb_node USING (true);

CREATE POLICY node_read ON public.repos FOR SELECT TO gitdb_node USING (true);

CREATE POLICY node_self_insert ON public.nodes FOR INSERT TO gitdb_node WITH CHECK ((id = ( SELECT gitdb.session_node() AS session_node)));

CREATE POLICY node_self_update ON public.nodes FOR UPDATE TO gitdb_node USING ((id = ( SELECT gitdb.session_node() AS session_node))) WITH CHECK ((id = ( SELECT gitdb.session_node() AS session_node)));

CREATE POLICY node_self_update ON public.replicas FOR UPDATE TO gitdb_node USING ((node_id = ( SELECT gitdb.session_node() AS session_node))) WITH CHECK ((node_id = ( SELECT gitdb.session_node() AS session_node)));

ALTER TABLE public.nodes ENABLE ROW LEVEL SECURITY;

CREATE POLICY operator_insert ON public.audit_log FOR INSERT TO gitdb_operator WITH CHECK (((org_id IS NULL) AND (actor_id IS NULL) AND (credential_id IS NULL)));

CREATE POLICY operator_read ON public.nodes FOR SELECT TO gitdb_operator USING (true);

CREATE POLICY operator_read ON public.replicas FOR SELECT TO gitdb_operator USING (true);

CREATE POLICY operator_read ON public.repos FOR SELECT TO gitdb_operator USING (true);

CREATE POLICY operator_update ON public.nodes FOR UPDATE TO gitdb_operator USING (true) WITH CHECK (true);

ALTER TABLE public.org_erasures ENABLE ROW LEVEL SECURITY;

CREATE POLICY org_fence ON public.audit_log FOR INSERT TO gitdb_router WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.backups TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.git_access FOR SELECT TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.ref_log TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.ref_rules TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.refs TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.repo_redirects TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.repos TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.secret_bypass_approvals TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.secret_findings TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.secret_scan_queue FOR INSERT TO gitdb_router WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

CREATE POLICY org_fence ON public.txns TO gitdb_owner, gitdb_router USING ((org_id = ( SELECT gitdb.current_org() AS current_org))) WITH CHECK ((org_id = ( SELECT gitdb.current_org() AS current_org)));

ALTER TABLE public.org_keks ENABLE ROW LEVEL SECURITY;

CREATE POLICY owner_all ON public.org_erasures TO gitdb_owner USING (true) WITH CHECK (true);

CREATE POLICY owner_git_access ON public.git_access FOR SELECT TO gitdb_owner USING ((current_setting('gitdb.git_access'::text, true) = 'on'::text));

CREATE POLICY owner_imports ON public.secret_scan_queue FOR SELECT TO gitdb_owner USING (((reason = 'import'::text) AND (org_id = ( SELECT gitdb.current_org() AS current_org))));

CREATE POLICY owner_insert ON public.audit_log FOR INSERT TO gitdb_owner WITH CHECK (true);

CREATE POLICY owner_read ON public.audit_log FOR SELECT TO gitdb_owner USING (true);

CREATE POLICY owner_read ON public.nodes FOR SELECT TO gitdb_owner USING (true);

CREATE POLICY owner_read ON public.replicas FOR SELECT TO gitdb_owner USING (true);

CREATE POLICY owner_ref_events ON public.ref_log FOR SELECT TO gitdb_owner USING ((current_setting('gitdb.ref_events'::text, true) = 'on'::text));

CREATE POLICY owner_repo_lookup ON public.repos FOR SELECT TO gitdb_owner USING ((current_setting('gitdb.repo_lookup'::text, true) = 'on'::text));

CREATE POLICY reconciler_all ON public.backup_jobs TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.backups TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.git_access TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.nodes TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.org_erasures TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.org_keks TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.ref_log TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.replicas TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.repo_redirects TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.repos TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.restore_jobs TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.secret_findings TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.secret_scan_baselines TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.secret_scan_queue TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_all ON public.txns TO gitdb_reconciler USING (true) WITH CHECK (true);

CREATE POLICY reconciler_insert ON public.audit_log FOR INSERT TO gitdb_reconciler WITH CHECK (true);

CREATE POLICY reconciler_read ON public.ref_rules FOR SELECT TO gitdb_reconciler USING (true);

CREATE POLICY reconciler_read ON public.refs FOR SELECT TO gitdb_reconciler USING (true);

CREATE POLICY reconciler_read ON public.secret_bypass_approvals FOR SELECT TO gitdb_reconciler USING (true);

CREATE POLICY reconciler_restore ON public.refs TO gitdb_reconciler USING (true) WITH CHECK (true);

ALTER TABLE public.ref_log ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.ref_rules ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.refs ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.replicas ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.repo_redirects ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.repos ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.restore_jobs ENABLE ROW LEVEL SECURITY;

CREATE POLICY router_all ON public.replicas TO gitdb_router USING (true) WITH CHECK (true);

CREATE POLICY router_insert ON public.git_access FOR INSERT TO gitdb_router WITH CHECK (true);

CREATE POLICY router_read ON public.nodes FOR SELECT TO gitdb_router USING (true);

ALTER TABLE public.secret_bypass_approvals ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.secret_findings ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.secret_scan_baselines ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.secret_scan_queue ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.txns ENABLE ROW LEVEL SECURITY;

GRANT USAGE ON SCHEMA gitdb TO gitdb_router;
GRANT USAGE ON SCHEMA gitdb TO gitdb_node;
GRANT USAGE ON SCHEMA gitdb TO gitdb_reconciler;
GRANT USAGE ON SCHEMA gitdb TO gitdb_backup;
GRANT USAGE ON SCHEMA gitdb TO gitdb_operator;

REVOKE ALL ON FUNCTION gitdb.acting_for(p_actor bigint, p_name text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.acting_for(p_actor bigint, p_name text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.actor_scope(p_actor bigint, p_cred bigint) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.actor_unscoped(p_actor bigint, p_cred bigint) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.admin_accept_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_accept_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_add_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_add_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_add_oidc_issuer(p_actor bigint, p_cred bigint, p_issuer text, p_audience text, p_org bigint, p_login boolean, p_auto_provision boolean, p_user_tokens boolean, p_jwks_url text, p_ca_pem text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_add_oidc_issuer(p_actor bigint, p_cred bigint, p_issuer text, p_audience text, p_org bigint, p_login boolean, p_auto_provision boolean, p_user_tokens boolean, p_jwks_url text, p_ca_pem text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_add_ssh_ca(p_actor bigint, p_cred bigint, p_fingerprint text, p_key bytea, p_pattern text, p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_add_ssh_ca(p_actor bigint, p_cred bigint, p_fingerprint text, p_key bytea, p_pattern text, p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_add_ssh_key(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_public_key bytea, p_scope jsonb, p_description text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_add_ssh_key(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_public_key bytea, p_scope jsonb, p_description text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_add_trust_policy(p_actor bigint, p_cred bigint, p_issuer bigint, p_claims jsonb, p_principal bigint, p_scope jsonb, p_description text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_add_trust_policy(p_actor bigint, p_cred bigint, p_issuer bigint, p_claims jsonb, p_principal bigint, p_scope jsonb, p_description text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_authorize_signing_key(p_actor bigint, p_cred bigint, p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_authorize_signing_key(p_actor bigint, p_cred bigint, p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_cancel_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_cancel_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_bypass_approval(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_id text, p_note text, p_expires timestamptz) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_bypass_approval(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_id text, p_note text, p_expires timestamptz) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_fork(p_actor bigint, p_cred bigint, p_method text, p_src_org bigint, p_src_repo bigint, p_org bigint, p_path text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_fork(p_actor bigint, p_cred bigint, p_method text, p_src_org bigint, p_src_repo bigint, p_org bigint, p_path text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_grant(p_actor bigint, p_cred bigint, p_principal bigint, p_org bigint, p_repo bigint, p_role text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_grant(p_actor bigint, p_cred bigint, p_principal bigint, p_org bigint, p_repo bigint, p_role text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_org(p_actor bigint, p_cred bigint, p_name text, p_level text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_org(p_actor bigint, p_cred bigint, p_name text, p_level text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_pattern text, p_block_force boolean, p_block_delete boolean, p_min_role text, p_admin_bypass boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_pattern text, p_block_force boolean, p_block_delete boolean, p_min_role text, p_admin_bypass boolean) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_repo(p_actor bigint, p_cred bigint, p_org bigint, p_path text, p_public_read boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_repo(p_actor bigint, p_cred bigint, p_org bigint, p_path text, p_public_read boolean) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_restore_point(p_actor bigint, p_cred bigint, p_name text, OUT lsn text, OUT timeline integer, OUT wal_file text, OUT created_at timestamptz, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_restore_point(p_actor bigint, p_cred bigint, p_name text, OUT lsn text, OUT timeline integer, OUT wal_file text, OUT created_at timestamptz, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_service_account(p_actor bigint, p_cred bigint, p_org bigint, p_name text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_service_account(p_actor bigint, p_cred bigint, p_org bigint, p_name text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_team(p_actor bigint, p_cred bigint, p_org bigint, p_name text, p_idp_group text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_team(p_actor bigint, p_cred bigint, p_org bigint, p_name text, p_idp_group text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_team_grant(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_repo bigint, p_role text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_team_grant(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_repo bigint, p_role text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_token(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_expires timestamptz, p_scope jsonb, p_description text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_token(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea, p_expires timestamptz, p_scope jsonb, p_description text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_create_user(p_actor bigint, p_cred bigint, p_name text, p_site_admin boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_create_user(p_actor bigint, p_cred bigint, p_name text, p_site_admin boolean) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_delete_grant(p_actor bigint, p_cred bigint, p_grant bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_delete_grant(p_actor bigint, p_cred bigint, p_grant bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_delete_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_rule bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_delete_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_rule bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_now boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_now boolean) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_detach_fork(p_actor bigint, p_cred bigint, p_repo bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_detach_fork(p_actor bigint, p_cred bigint, p_repo bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_disable_issuer(p_actor bigint, p_cred bigint, p_issuer bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_disable_issuer(p_actor bigint, p_cred bigint, p_issuer bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_disable_trust_policy(p_actor bigint, p_cred bigint, p_policy bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_disable_trust_policy(p_actor bigint, p_cred bigint, p_policy bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_erase_org(p_actor bigint, p_cred bigint, p_org text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_erase_org(p_actor bigint, p_cred bigint, p_org text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_erase_principal(p_actor bigint, p_cred bigint, p_principal bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_erase_principal(p_actor bigint, p_cred bigint, p_principal bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_get_user(p_actor bigint, p_cred bigint, p_name text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_get_user(p_actor bigint, p_cred bigint, p_name text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_instance(p_actor bigint, p_cred bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz, OUT schema_version integer, OUT min_binary integer) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_instance(p_actor bigint, p_cred bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz, OUT schema_version integer, OUT min_binary integer) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_link_identity(p_actor bigint, p_cred bigint, p_principal bigint, p_issuer bigint, p_subject text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_link_identity(p_actor bigint, p_cred bigint, p_principal bigint, p_issuer bigint, p_subject text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_link_wiki(p_actor bigint, p_cred bigint, p_repo bigint, p_wiki bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_link_wiki(p_actor bigint, p_cred bigint, p_repo bigint, p_wiki bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_deleted_repos(p_actor bigint, p_cred bigint, p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_deleted_repos(p_actor bigint, p_cred bigint, p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_issuers(p_actor bigint, p_cred bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_issuers(p_actor bigint, p_cred bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_members(p_actor bigint, p_cred bigint, p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_members(p_actor bigint, p_cred bigint, p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_orgs(p_actor bigint, p_cred bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_orgs(p_actor bigint, p_cred bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_secret_findings(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_state text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_secret_findings(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_state text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_ssh_keys(p_actor bigint, p_cred bigint, p_principal bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_ssh_keys(p_actor bigint, p_cred bigint, p_principal bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_teams(p_actor bigint, p_cred bigint, p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_teams(p_actor bigint, p_cred bigint, p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_list_trust_policies(p_actor bigint, p_cred bigint, p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_list_trust_policies(p_actor bigint, p_cred bigint, p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_offer_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint, p_to_path text, p_ttl interval) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_offer_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint, p_to_path text, p_ttl interval) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_principal_id(p_actor bigint, p_cred bigint, p_name text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_principal_id(p_actor bigint, p_cred bigint, p_name text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_remove_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_remove_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_rename_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text, p_redirect interval) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_rename_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text, p_redirect interval) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_resolve_secret_finding(p_actor bigint, p_cred bigint, p_org bigint, p_finding bigint, p_state text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_resolve_secret_finding(p_actor bigint, p_cred bigint, p_org bigint, p_finding bigint, p_state text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_restore_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_restore_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_revoke_ssh_cert(p_actor bigint, p_cred bigint, p_issuer bigint, p_key_id text, p_serial bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_revoke_ssh_cert(p_actor bigint, p_cred bigint, p_issuer bigint, p_key_id text, p_serial bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_revoke_token(p_actor bigint, p_cred bigint, p_credential bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_revoke_token(p_actor bigint, p_cred bigint, p_credential bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_act_as(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_act_as(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_issuer_fetch(p_actor bigint, p_cred bigint, p_issuer bigint, p_jwks_url text, p_ca_pem text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_issuer_fetch(p_actor bigint, p_cred bigint, p_issuer bigint, p_jwks_url text, p_ca_pem text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_org_protection_default(p_actor bigint, p_cred bigint, p_org bigint, p_level text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_org_protection_default(p_actor bigint, p_cred bigint, p_org bigint, p_level text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_org_signing_format(p_actor bigint, p_cred bigint, p_org bigint, p_format text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_org_signing_format(p_actor bigint, p_cred bigint, p_org bigint, p_format text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_org_signing_mode(p_actor bigint, p_cred bigint, p_org bigint, p_mode text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_org_signing_mode(p_actor bigint, p_cred bigint, p_org bigint, p_mode text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_protection(p_actor bigint, p_cred bigint, p_repo bigint, p_level text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_protection(p_actor bigint, p_cred bigint, p_repo bigint, p_level text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_read_only(p_actor bigint, p_cred bigint, p_on boolean, p_reason text, p_source text, p_force boolean, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_read_only(p_actor bigint, p_cred bigint, p_on boolean, p_reason text, p_source text, p_force boolean, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_service_site_admin(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_service_site_admin(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_team_member(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_principal bigint, p_member boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_team_member(p_actor bigint, p_cred bigint, p_org bigint, p_team text, p_principal bigint, p_member boolean) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_set_write_quorum(p_actor bigint, p_cred bigint, p_repo bigint, p_quorum integer) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_set_write_quorum(p_actor bigint, p_cred bigint, p_repo bigint, p_quorum integer) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_unlink_identity(p_actor bigint, p_cred bigint, p_issuer bigint, p_subject text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_unlink_identity(p_actor bigint, p_cred bigint, p_issuer bigint, p_subject text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.admin_wal_archive(p_actor bigint, p_cred bigint, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint, OUT current_wal_file text, OUT now_ timestamptz) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.admin_wal_archive(p_actor bigint, p_cred bigint, OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz, OUT archive_failed bigint, OUT current_wal_file text, OUT now_ timestamptz) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.audit(p_org bigint, p_actor bigint, p_cred bigint, p_action text, p_target jsonb) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.authz_payload(p_table text, p_row jsonb) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.ensure_member(p_org bigint, p_principal bigint, p_source text) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.erase_principal(p_principal bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.erase_principal(p_principal bigint) TO gitdb_migrator;

REVOKE ALL ON FUNCTION gitdb.finish_org_erasure(p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.finish_org_erasure(p_org bigint) TO gitdb_reconciler;

GRANT SELECT,INSERT ON TABLE public.git_access TO gitdb_router;
GRANT SELECT,DELETE ON TABLE public.git_access TO gitdb_reconciler;
GRANT SELECT ON TABLE public.git_access TO gitdb_backup;

REVOKE ALL ON FUNCTION gitdb.git_access_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.git_access_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.git_access_list(p_actor bigint, p_cred bigint, p_principal bigint, p_since timestamptz, p_until timestamptz, p_outcome text, p_before bigint, p_limit integer) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.git_access_list(p_actor bigint, p_cred bigint, p_principal bigint, p_since timestamptz, p_until timestamptz, p_outcome text, p_before bigint, p_limit integer) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.grants_membership() FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.has_act_as(p_principal bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.has_act_as(p_principal bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.import_scan(p_repo bigint, OUT jobs bigint, OUT pending bigint, OUT attempts integer, OUT last_error text, OUT next_at timestamptz, OUT live_tokens bigint, OUT rules jsonb) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.import_scan(p_repo bigint, OUT jobs bigint, OUT pending bigint, OUT attempts integer, OUT last_error text, OUT next_at timestamptz, OUT live_tokens bigint, OUT rules jsonb) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.instance_mode(OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.instance_mode(OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) TO gitdb_migrator;

REVOKE ALL ON FUNCTION gitdb.instance_read_only() FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.instance_read_only() TO gitdb_router;
GRANT ALL ON FUNCTION gitdb.instance_read_only() TO gitdb_reconciler;
GRANT ALL ON FUNCTION gitdb.instance_read_only() TO gitdb_migrator;

REVOKE ALL ON FUNCTION gitdb.is_org_admin(p_actor bigint, p_cred bigint, p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.is_org_admin(p_actor bigint, p_cred bigint, p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.is_site_admin(p_actor bigint, p_cred bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.is_site_admin(p_actor bigint, p_cred bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.issuer_token_user(p_issuer bigint, p_subject text, p_username text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.issuer_token_user(p_issuer bigint, p_subject text, p_username text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.login_session(p_issuer bigint, p_subject text, p_username text, p_groups text[], p_lookup bytea, p_expires timestamptz) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.login_session(p_issuer bigint, p_subject text, p_username text, p_groups text[], p_lookup bytea, p_expires timestamptz) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.lookup_credential(p_lookup bytea) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.lookup_credential(p_lookup bytea) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.lookup_leaked_credential(p_lookup bytea) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.lookup_leaked_credential(p_lookup bytea) TO gitdb_router;
GRANT ALL ON FUNCTION gitdb.lookup_leaked_credential(p_lookup bytea) TO gitdb_reconciler;

REVOKE ALL ON FUNCTION gitdb.lookup_login_issuers() FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.lookup_login_issuers() TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.lookup_oidc_issuer(p_issuer text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.lookup_oidc_issuer(p_issuer text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.lookup_ssh_ca(p_fingerprint text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.lookup_ssh_ca(p_fingerprint text) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.lookup_ssh_cert_user(p_issuer bigint, p_name text, p_key_id text, p_serial bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.lookup_ssh_cert_user(p_issuer bigint, p_name text, p_key_id text, p_serial bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.lookup_trust_policies(p_issuer bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.lookup_trust_policies(p_issuer bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.may_manage_issuer(p_actor bigint, p_cred bigint, p_org bigint) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.may_manage_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.may_manage_tokens(p_actor bigint, p_cred bigint, p_principal bigint) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.new_user(p_name text, p_site_admin boolean) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.notify_authz() FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.org_members_leave() FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.org_members_users_only() FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.org_repo_transfers(p_actor bigint, p_cred bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.org_repo_transfers(p_actor bigint, p_cred bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.org_signing_format(p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.org_signing_format(p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.org_signing_mode(p_org bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.org_signing_mode(p_org bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.principal_name(p_principal bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.principal_name(p_principal bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.ref_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.ref_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit integer) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.repo_org(p_repo bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.repo_org(p_repo bigint) TO gitdb_router;

REVOKE ALL ON FUNCTION gitdb.repo_path_any(p_repo bigint) FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.request_org_erasure(p_org bigint, p_by text) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.request_org_erasure(p_org bigint, p_by text) TO gitdb_migrator;

REVOKE ALL ON FUNCTION gitdb.revoke_leaked_credential(p_finding bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.revoke_leaked_credential(p_finding bigint) TO gitdb_reconciler;

REVOKE ALL ON FUNCTION gitdb.set_instance_read_only(p_on boolean, p_reason text, p_source text, p_by text, p_force boolean, p_actor bigint, p_cred bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.set_instance_read_only(p_on boolean, p_reason text, p_source text, p_by text, p_force boolean, p_actor bigint, p_cred bigint, OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz) TO gitdb_migrator;

REVOKE ALL ON FUNCTION gitdb.team_members_membership() FROM PUBLIC;

REVOKE ALL ON FUNCTION gitdb.touch_credential(p_credential bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION gitdb.touch_credential(p_credential bigint) TO gitdb_router;


REVOKE ALL ON FUNCTION public.gitdb_effective_role(p_principal bigint, p_credential bigint, p_repo bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION public.gitdb_effective_role(p_principal bigint, p_credential bigint, p_repo bigint) TO gitdb_router;
GRANT ALL ON FUNCTION public.gitdb_effective_role(p_principal bigint, p_credential bigint, p_repo bigint) TO gitdb_reconciler;

GRANT SELECT ON TABLE gitdb.schema_version TO gitdb_router;
GRANT SELECT ON TABLE gitdb.schema_version TO gitdb_node;
GRANT SELECT ON TABLE gitdb.schema_version TO gitdb_reconciler;
GRANT SELECT ON TABLE gitdb.schema_version TO gitdb_backup;
GRANT SELECT ON TABLE gitdb.schema_version TO gitdb_operator;

GRANT INSERT ON TABLE public.audit_log TO gitdb_router;
GRANT SELECT,INSERT ON TABLE public.audit_log TO gitdb_reconciler;
GRANT SELECT ON TABLE public.audit_log TO gitdb_backup;
GRANT INSERT ON TABLE public.audit_log TO gitdb_operator;

GRANT USAGE ON SEQUENCE public.audit_log_id_seq TO gitdb_router;
GRANT USAGE ON SEQUENCE public.audit_log_id_seq TO gitdb_reconciler;
GRANT USAGE ON SEQUENCE public.audit_log_id_seq TO gitdb_operator;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.backup_jobs TO gitdb_reconciler;
GRANT SELECT ON TABLE public.backup_jobs TO gitdb_backup;

GRANT SELECT ON TABLE public.backups TO gitdb_router;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.backups TO gitdb_reconciler;
GRANT SELECT ON TABLE public.backups TO gitdb_backup;

GRANT SELECT ON TABLE public.credentials TO gitdb_backup;
GRANT SELECT ON TABLE public.credentials TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.credentials_id_seq TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.git_access_id_seq TO gitdb_router;

GRANT SELECT ON TABLE public.git_access_pruned TO gitdb_router;
GRANT SELECT,UPDATE ON TABLE public.git_access_pruned TO gitdb_reconciler;
GRANT SELECT ON TABLE public.git_access_pruned TO gitdb_backup;

GRANT SELECT ON TABLE public.grants TO gitdb_backup;
GRANT SELECT,DELETE ON TABLE public.grants TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.grants_id_seq TO gitdb_reconciler;

GRANT SELECT ON TABLE public.nodes TO gitdb_router;
GRANT SELECT ON TABLE public.nodes TO gitdb_node;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.nodes TO gitdb_reconciler;
GRANT SELECT ON TABLE public.nodes TO gitdb_backup;
GRANT SELECT ON TABLE public.nodes TO gitdb_operator;

GRANT INSERT(id) ON TABLE public.nodes TO gitdb_node;

GRANT INSERT(control_addr),UPDATE(control_addr) ON TABLE public.nodes TO gitdb_node;

GRANT INSERT(bulk_addr),UPDATE(bulk_addr) ON TABLE public.nodes TO gitdb_node;

GRANT INSERT(state) ON TABLE public.nodes TO gitdb_node;
GRANT UPDATE(state) ON TABLE public.nodes TO gitdb_operator;

GRANT INSERT(last_heartbeat),UPDATE(last_heartbeat) ON TABLE public.nodes TO gitdb_node;

GRANT INSERT(capacity_bytes),UPDATE(capacity_bytes) ON TABLE public.nodes TO gitdb_node;

GRANT UPDATE(used_bytes) ON TABLE public.nodes TO gitdb_node;

GRANT UPDATE(active_upload_packs) ON TABLE public.nodes TO gitdb_node;

GRANT UPDATE(bulk_queue_depth) ON TABLE public.nodes TO gitdb_node;

GRANT INSERT(zone),UPDATE(zone) ON TABLE public.nodes TO gitdb_node;
GRANT UPDATE(zone) ON TABLE public.nodes TO gitdb_operator;

GRANT INSERT(host),UPDATE(host) ON TABLE public.nodes TO gitdb_node;
GRANT UPDATE(host) ON TABLE public.nodes TO gitdb_operator;

GRANT INSERT(read_addr),UPDATE(read_addr) ON TABLE public.nodes TO gitdb_node;

GRANT SELECT ON TABLE public.oidc_identities TO gitdb_backup;
GRANT SELECT ON TABLE public.oidc_identities TO gitdb_reconciler;

GRANT SELECT,INSERT,UPDATE ON TABLE public.org_erasures TO gitdb_reconciler;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.org_keks TO gitdb_reconciler;
GRANT SELECT ON TABLE public.org_keks TO gitdb_backup;

GRANT SELECT ON TABLE public.orgs TO gitdb_router;
GRANT SELECT ON TABLE public.orgs TO gitdb_backup;
GRANT SELECT ON TABLE public.orgs TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.orgs_id_seq TO gitdb_reconciler;

GRANT SELECT ON TABLE public.pool_replicas TO gitdb_router;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.pool_replicas TO gitdb_reconciler;

GRANT SELECT ON TABLE public.pools TO gitdb_router;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.pools TO gitdb_reconciler;
GRANT SELECT ON TABLE public.pools TO gitdb_backup;

GRANT USAGE ON SEQUENCE public.pools_id_seq TO gitdb_reconciler;

GRANT SELECT ON TABLE public.principals TO gitdb_backup;
GRANT SELECT ON TABLE public.principals TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.principals_id_seq TO gitdb_reconciler;

GRANT SELECT,INSERT ON TABLE public.ref_log TO gitdb_router;
GRANT SELECT ON TABLE public.ref_log TO gitdb_node;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.ref_log TO gitdb_reconciler;
GRANT SELECT ON TABLE public.ref_log TO gitdb_backup;

GRANT USAGE ON SEQUENCE public.ref_log_seq TO gitdb_router;
GRANT USAGE ON SEQUENCE public.ref_log_seq TO gitdb_reconciler;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.ref_rules TO gitdb_router;
GRANT SELECT ON TABLE public.ref_rules TO gitdb_backup;
GRANT SELECT ON TABLE public.ref_rules TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.ref_rules_id_seq TO gitdb_router;
GRANT USAGE ON SEQUENCE public.ref_rules_id_seq TO gitdb_reconciler;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.refs TO gitdb_router;
GRANT SELECT ON TABLE public.refs TO gitdb_backup;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.refs TO gitdb_reconciler;
GRANT SELECT ON TABLE public.refs TO gitdb_node;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.replicas TO gitdb_router;
GRANT SELECT ON TABLE public.replicas TO gitdb_node;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.replicas TO gitdb_reconciler;
GRANT SELECT ON TABLE public.replicas TO gitdb_backup;

GRANT SELECT(repo_id) ON TABLE public.replicas TO gitdb_operator;

GRANT SELECT(node_id) ON TABLE public.replicas TO gitdb_operator;

GRANT SELECT(state) ON TABLE public.replicas TO gitdb_operator;

GRANT UPDATE(applied_generation) ON TABLE public.replicas TO gitdb_node;
GRANT SELECT(applied_generation) ON TABLE public.replicas TO gitdb_operator;

GRANT UPDATE(updated_at) ON TABLE public.replicas TO gitdb_node;

GRANT UPDATE(lost_at) ON TABLE public.replicas TO gitdb_node;
GRANT SELECT(lost_at) ON TABLE public.replicas TO gitdb_operator;

GRANT UPDATE(bytes) ON TABLE public.replicas TO gitdb_node;

GRANT SELECT ON TABLE public.repo_redirects TO gitdb_router;
GRANT SELECT,DELETE ON TABLE public.repo_redirects TO gitdb_reconciler;
GRANT SELECT ON TABLE public.repo_redirects TO gitdb_backup;

GRANT SELECT,DELETE,UPDATE ON TABLE public.repo_transfers TO gitdb_reconciler;
GRANT SELECT ON TABLE public.repo_transfers TO gitdb_backup;

GRANT SELECT,INSERT,UPDATE ON TABLE public.repos TO gitdb_router;
GRANT SELECT ON TABLE public.repos TO gitdb_node;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.repos TO gitdb_reconciler;
GRANT SELECT ON TABLE public.repos TO gitdb_backup;

GRANT SELECT(id) ON TABLE public.repos TO gitdb_operator;

GRANT SELECT(generation) ON TABLE public.repos TO gitdb_operator;

GRANT SELECT(tier) ON TABLE public.repos TO gitdb_operator;

GRANT SELECT(deleted_at) ON TABLE public.repos TO gitdb_operator;

GRANT USAGE ON SEQUENCE public.repos_id_seq TO gitdb_router;
GRANT USAGE ON SEQUENCE public.repos_id_seq TO gitdb_reconciler;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.restore_jobs TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.restore_jobs_id_seq TO gitdb_reconciler;

GRANT SELECT ON TABLE public.router_keys TO gitdb_router;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.router_keys TO gitdb_reconciler;
GRANT SELECT ON TABLE public.router_keys TO gitdb_backup;

GRANT SELECT ON TABLE public.secret_bypass_approvals TO gitdb_router;
GRANT SELECT ON TABLE public.secret_bypass_approvals TO gitdb_reconciler;
GRANT SELECT ON TABLE public.secret_bypass_approvals TO gitdb_backup;

GRANT UPDATE(used_txid) ON TABLE public.secret_bypass_approvals TO gitdb_router;

GRANT UPDATE(used_at) ON TABLE public.secret_bypass_approvals TO gitdb_router;

GRANT SELECT,INSERT,UPDATE ON TABLE public.secret_findings TO gitdb_router;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.secret_findings TO gitdb_reconciler;
GRANT SELECT ON TABLE public.secret_findings TO gitdb_backup;

GRANT USAGE ON SEQUENCE public.secret_findings_id_seq TO gitdb_router;
GRANT USAGE ON SEQUENCE public.secret_findings_id_seq TO gitdb_reconciler;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.secret_scan_baselines TO gitdb_reconciler;
GRANT SELECT ON TABLE public.secret_scan_baselines TO gitdb_backup;

GRANT INSERT ON TABLE public.secret_scan_queue TO gitdb_router;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.secret_scan_queue TO gitdb_reconciler;
GRANT SELECT ON TABLE public.secret_scan_queue TO gitdb_backup;

GRANT USAGE ON SEQUENCE public.secret_scan_queue_id_seq TO gitdb_router;
GRANT USAGE ON SEQUENCE public.secret_scan_queue_id_seq TO gitdb_reconciler;

GRANT SELECT ON TABLE public.ssh_revocations TO gitdb_backup;
GRANT SELECT ON TABLE public.ssh_revocations TO gitdb_reconciler;

GRANT SELECT ON TABLE public.team_members TO gitdb_backup;
GRANT SELECT ON TABLE public.team_members TO gitdb_reconciler;

GRANT SELECT ON TABLE public.teams TO gitdb_backup;
GRANT SELECT ON TABLE public.teams TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.teams_id_seq TO gitdb_reconciler;

GRANT SELECT ON TABLE public.trust_policies TO gitdb_backup;
GRANT SELECT ON TABLE public.trust_policies TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.trust_policies_id_seq TO gitdb_reconciler;

GRANT SELECT ON TABLE public.trusted_issuers TO gitdb_backup;
GRANT SELECT ON TABLE public.trusted_issuers TO gitdb_reconciler;

GRANT USAGE ON SEQUENCE public.trusted_issuers_id_seq TO gitdb_reconciler;

GRANT SELECT,INSERT,UPDATE ON TABLE public.txns TO gitdb_router;
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.txns TO gitdb_reconciler;
GRANT SELECT ON TABLE public.txns TO gitdb_backup;

GRANT SELECT(id) ON TABLE public.txns TO gitdb_node;

GRANT SELECT(state) ON TABLE public.txns TO gitdb_node;

-- pg_create_restore_point is a superuser's unless EXECUTE is granted.
DO $$
BEGIN
  GRANT EXECUTE ON FUNCTION pg_catalog.pg_create_restore_point(text) TO gitdb_owner;
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'run as a superuser: GRANT EXECUTE ON FUNCTION pg_catalog.pg_create_restore_point(text) TO gitdb_owner';
END
$$;

-- The rows the schema starts with. min_binary is 1: every binary since the
-- squash knows this schema. Written as the migrator, which bypasses RLS.
INSERT INTO gitdb.schema_version (version, min_binary) VALUES (1, 1);
INSERT INTO public.instance_mode DEFAULT VALUES;
INSERT INTO public.git_access_pruned (xid) VALUES ('0');
-- A fixed negative id keeps it out of the sequence and out of every test's way.
INSERT INTO public.principals (id, kind, name) VALUES (-1, 'system', 'system:restore');
-- +goose StatementEnd
