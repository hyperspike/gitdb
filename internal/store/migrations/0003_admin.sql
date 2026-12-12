-- ---------------------------------------------------------------------------------------------
-- 0003_admin: the admin API's writes (M1.I3, design §11.4).
--
-- The router serves /api/v1 but holds no grant on orgs, principals, credentials or grants. Every
-- admin change goes through a SECURITY DEFINER function here that checks the acting principal's
-- authority itself and writes audit_log in the same transaction, so a bug in the router can't
-- widen what an admin may do. Functions that touch fenced tables (repos) run inside SecureTx
-- and check that the org context matches the org they act on.
--
-- Errors: insufficient_privilege (42501) for "not allowed", no_data_found (P0002) for a missing
-- target, unique_violation (23505) for a duplicate name. The router maps them to 403/404/409.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up

-- gitdb_migrator acts as the owner (0001 says so, but grants it only to whoever ran 0001, and
-- that is usually a superuser). `gitdb-admin bootstrap` relies on it.
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT pg_has_role('gitdb_migrator', 'gitdb_owner', 'MEMBER') THEN
    GRANT gitdb_owner TO gitdb_migrator;
  END IF;
END
$$;
-- +goose StatementEnd

SET LOCAL ROLE gitdb_owner;

-- The definer functions run as gitdb_owner, which FORCE ROW LEVEL SECURITY binds too.
CREATE POLICY owner_insert ON audit_log FOR INSERT TO gitdb_owner WITH CHECK (true);
-- admin_set_protection reads the pending request a first admin left.
CREATE POLICY owner_read ON audit_log FOR SELECT TO gitdb_owner USING (true);

-- The acting credential's scope, after checking that the principal is active and the credential
-- (when there is one) is live and theirs. Raises otherwise.
-- +goose StatementBegin
CREATE FUNCTION gitdb.actor_scope(p_actor bigint, p_cred bigint) RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Administration needs an unscoped credential: a token narrowed to some repos or capped below
-- admin can push and fetch, but never manage.
-- +goose StatementBegin
CREATE FUNCTION gitdb.actor_unscoped(p_actor bigint, p_cred bigint) RETURNS void
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_scope jsonb := gitdb.actor_scope(p_actor, p_cred);
BEGIN
  IF v_scope ? 'repos' OR (v_scope ? 'max_role' AND v_scope->>'max_role' <> 'admin') THEN
    RAISE EXCEPTION 'a scoped credential cannot administer' USING ERRCODE = 'insufficient_privilege';
  END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.is_site_admin(p_actor bigint, p_cred bigint) RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.actor_unscoped(p_actor, p_cred);
  RETURN coalesce((SELECT is_site_admin FROM principals WHERE id = p_actor), false);
END
$$;
-- +goose StatementEnd

-- Org admin: a site admin, or an admin grant on the org to the principal or one of its teams.
-- +goose StatementBegin
CREATE FUNCTION gitdb.is_org_admin(p_actor bigint, p_cred bigint, p_org bigint) RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.require(p_ok boolean, p_what text) RETURNS void
LANGUAGE plpgsql IMMUTABLE
SET search_path = pg_catalog
AS $$
BEGIN
  IF NOT coalesce(p_ok, false) THEN
    RAISE EXCEPTION 'not allowed: %', p_what USING ERRCODE = 'insufficient_privilege';
  END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.audit(p_org bigint, p_actor bigint, p_cred bigint, p_action text, p_target jsonb)
RETURNS void
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  INSERT INTO audit_log (org_id, actor_id, credential_id, action, target)
  VALUES (p_org, p_actor, p_cred, p_action, p_target)
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_org(p_actor bigint, p_cred bigint, p_name text, p_level text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_user(p_actor bigint, p_cred bigint, p_name text, p_site_admin boolean)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'creating a user needs a site admin');
  INSERT INTO principals (kind, name, is_site_admin) VALUES ('user', p_name, coalesce(p_site_admin, false))
  RETURNING id INTO v_id;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'user.create',
                      jsonb_build_object('principal', v_id, 'site_admin', coalesce(p_site_admin, false)));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_service_account(p_actor bigint, p_cred bigint, p_org bigint, p_name text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Who may manage a principal's tokens: the principal itself, a site admin, or for a service
-- account an admin of its org.
-- +goose StatementBegin
CREATE FUNCTION gitdb.may_manage_tokens(p_actor bigint, p_cred bigint, p_principal bigint) RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_token(p_actor bigint, p_cred bigint, p_principal bigint, p_lookup bytea,
                                         p_expires timestamptz, p_scope jsonb, p_description text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_revoke_token(p_actor bigint, p_cred bigint, p_credential bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- A grant on an org, or on one repo (inside SecureTx with the repo's org).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_grant(p_actor bigint, p_cred bigint, p_principal bigint, p_org bigint,
                                         p_repo bigint, p_role text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_delete_grant(p_actor bigint, p_cred bigint, p_grant bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Creates the repos row at the org's default protection level. The caller runs it in SecureTx
-- with p_org and inserts the replicas rows in the same transaction.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_repo(p_actor bigint, p_cred bigint, p_org bigint, p_path text,
                                        p_public_read boolean)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Soft delete: the row stays for audit and the path is freed. Removing the replicas' data is
-- maintenance work (M2).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Protection level changes (design §11.6): a repo admin may raise standard → restricted;
-- lowering needs a second, different admin to ask for the same change within a day; anything
-- to or from regulated needs a site admin. Returns 'applied' or 'pending'.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_protection(p_actor bigint, p_cred bigint, p_repo bigint, p_level text)
RETURNS text
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- The orgs a principal can see: every org for a site admin, else those it holds a grant in,
-- on the org or on one of its repos. repos is fenced, so repo grants are checked org by org
-- under that org's context, which is cleared again before returning.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_orgs(p_actor bigint, p_cred bigint)
RETURNS TABLE (id bigint, name text, default_protection_level text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
    IF v_site OR EXISTS (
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
-- +goose StatementEnd

-- A principal's id by name, for admins naming whom to grant to or mint a token for: any site
-- admin or org admin may resolve names. NULL when there is no such principal.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_principal_id(p_actor bigint, p_cred bigint, p_name text) RETURNS bigint
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred) OR EXISTS (
      SELECT 1 FROM grants g WHERE g.principal_id = p_actor AND g.org_id IS NOT NULL AND g.role = 'admin'),
    'resolving principals needs an admin');
  RETURN (SELECT id FROM principals WHERE name = p_name AND erased_at IS NULL);
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.actor_scope(bigint,bigint)', 'gitdb.actor_unscoped(bigint,bigint)',
      'gitdb.is_site_admin(bigint,bigint)', 'gitdb.is_org_admin(bigint,bigint,bigint)',
      'gitdb.audit(bigint,bigint,bigint,text,jsonb)', 'gitdb.may_manage_tokens(bigint,bigint,bigint)',
      'gitdb.admin_create_org(bigint,bigint,text,text)', 'gitdb.admin_create_user(bigint,bigint,text,boolean)',
      'gitdb.admin_create_service_account(bigint,bigint,bigint,text)',
      'gitdb.admin_create_token(bigint,bigint,bigint,bytea,timestamptz,jsonb,text)',
      'gitdb.admin_revoke_token(bigint,bigint,bigint)',
      'gitdb.admin_create_grant(bigint,bigint,bigint,bigint,bigint,text)',
      'gitdb.admin_delete_grant(bigint,bigint,bigint)',
      'gitdb.admin_create_repo(bigint,bigint,bigint,text,boolean)',
      'gitdb.admin_delete_repo(bigint,bigint,bigint)',
      'gitdb.admin_set_protection(bigint,bigint,bigint,text)',
      'gitdb.admin_list_orgs(bigint,bigint)', 'gitdb.admin_principal_id(bigint,bigint,text)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
  -- Only the entry points are the router's; the helpers stay internal.
  FOREACH f IN ARRAY ARRAY[
      'gitdb.is_site_admin(bigint,bigint)', 'gitdb.is_org_admin(bigint,bigint,bigint)',
      'gitdb.admin_create_org(bigint,bigint,text,text)', 'gitdb.admin_create_user(bigint,bigint,text,boolean)',
      'gitdb.admin_create_service_account(bigint,bigint,bigint,text)',
      'gitdb.admin_create_token(bigint,bigint,bigint,bytea,timestamptz,jsonb,text)',
      'gitdb.admin_revoke_token(bigint,bigint,bigint)',
      'gitdb.admin_create_grant(bigint,bigint,bigint,bigint,bigint,text)',
      'gitdb.admin_delete_grant(bigint,bigint,bigint)',
      'gitdb.admin_create_repo(bigint,bigint,bigint,text,boolean)',
      'gitdb.admin_delete_repo(bigint,bigint,bigint)',
      'gitdb.admin_set_protection(bigint,bigint,bigint,text)',
      'gitdb.admin_list_orgs(bigint,bigint)', 'gitdb.admin_principal_id(bigint,bigint,text)']
  LOOP
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 3, applied_at = now();

RESET ROLE;
