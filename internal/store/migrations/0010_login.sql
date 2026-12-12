-- ---------------------------------------------------------------------------------------------
-- 0010_login: `gitdb login` sessions, IdP identities and teams (M3.O1, design §11.2).
--
-- The router verifies the IdP's ID token itself (as for federated JWTs, 0009) and then calls
-- gitdb.login_session, which maps (issuer, subject) to a user through oidc_identities, creates
-- the user on first login when the issuer allows it, syncs IdP-managed team places from the
-- token's groups, and stores a gdb_ses_ token valid for session_ttl. Like every SECURITY
-- DEFINER function the router may call, it trusts the router's authentication: the router is
-- the component that checks credentials.
--
-- Teams had no admin API before this: it adds team create/list/delete, manual membership, and
-- org or repo grants to a team.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- An IdP group maps to at most one team per org.
CREATE UNIQUE INDEX teams_idp_group ON teams (org_id, idp_group) WHERE idp_group IS NOT NULL;

-- p_issuer is a login issuer's id. Returns the user and the new session credential. Raises
-- no_data_found when the identity isn't linked and the issuer doesn't auto-provision, and
-- unique_violation when auto-provisioning finds the login taken.
-- +goose StatementBegin
CREATE FUNCTION gitdb.login_session(p_issuer bigint, p_subject text, p_username text, p_groups text[],
                                    p_lookup bytea, p_expires timestamptz)
RETURNS TABLE (principal_id bigint, principal_name text, credential_id bigint)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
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
$$;
-- +goose StatementEnd

-- The login issuers, for the CLI to find where to send the user (no authentication needed:
-- issuer URLs and client ids are public).
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_login_issuers()
RETURNS TABLE (issuer_id bigint, issuer text, audience text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT id, issuer, audience FROM trusted_issuers
   WHERE kind = 'oidc' AND login AND disabled_at IS NULL ORDER BY id
$$;
-- +goose StatementEnd

-- Link an IdP account to a user (site admins).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_link_identity(p_actor bigint, p_cred bigint, p_principal bigint, p_issuer bigint, p_subject text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_iss text;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'linking identities needs a site admin');
  SELECT issuer INTO v_iss FROM trusted_issuers WHERE id = p_issuer AND kind = 'oidc' AND login AND disabled_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no login issuer %', p_issuer USING ERRCODE = 'no_data_found';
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
CREATE FUNCTION gitdb.admin_unlink_identity(p_actor bigint, p_cred bigint, p_issuer bigint, p_subject text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Teams (design §11.3). Org admins manage them.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_team(p_actor bigint, p_cred bigint, p_org bigint, p_name text, p_idp_group text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_teams(p_actor bigint, p_cred bigint, p_org bigint)
RETURNS TABLE (id bigint, name text, idp_group text, members text[])
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Manual places only: an IdP-managed team takes its members from logins.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_team_member(p_actor bigint, p_cred bigint, p_org bigint, p_team text,
                                            p_principal bigint, p_member boolean)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- A grant to a team, on the org or one of its repos (inside SecureTx with the org).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_team_grant(p_actor bigint, p_cred bigint, p_org bigint, p_team text,
                                              p_repo bigint, p_role text)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.login_session(bigint,text,text,text[],bytea,timestamptz)', 'gitdb.lookup_login_issuers()',
      'gitdb.admin_link_identity(bigint,bigint,bigint,bigint,text)',
      'gitdb.admin_unlink_identity(bigint,bigint,bigint,text)',
      'gitdb.admin_create_team(bigint,bigint,bigint,text,text)',
      'gitdb.admin_list_teams(bigint,bigint,bigint)',
      'gitdb.admin_set_team_member(bigint,bigint,bigint,text,bigint,boolean)',
      'gitdb.admin_create_team_grant(bigint,bigint,bigint,text,bigint,text)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 10, applied_at = now();

RESET ROLE;
