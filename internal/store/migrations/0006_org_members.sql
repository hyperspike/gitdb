-- ---------------------------------------------------------------------------------------------
-- 0006_org_members: users belong to orgs (design §11.1).
--
-- Every user belongs to at least one org: their personal org, named after their login and
-- created with them, which they administer. Other orgs add them as members explicitly, or
-- implicitly through an org-level grant or a team. Membership says who an org vouches for; it
-- grants no repo access on its own. Access stays with grants (§11.3), and a repo grant to a
-- non-member is an outside collaborator.
--
-- Membership is kept consistent by triggers: an org-level grant to a user or a place on one of
-- the org's teams makes the user a member, and removing a member removes those. A personal org
-- has exactly one member, its user, who can't be removed. A service account belongs to its
-- owner org (principals.owner_org_id) and needs no row here.
--
-- An org's SSH CA (0005) may certify only that org's members.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- A personal org names its user; NULL for an ordinary org.
ALTER TABLE orgs ADD COLUMN personal_principal_id bigint UNIQUE REFERENCES principals(id);

CREATE TABLE org_members (
  org_id        bigint NOT NULL REFERENCES orgs(id),
  principal_id  bigint NOT NULL REFERENCES principals(id),
  source        text   NOT NULL CHECK (source IN ('personal','manual','grant','team','idp')),
  created_at    timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (org_id, principal_id)
);
CREATE INDEX org_members_principal ON org_members (principal_id);

-- Users only: service accounts belong to their owner org by owner_org_id.
-- +goose StatementBegin
CREATE FUNCTION gitdb.org_members_users_only() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd
CREATE TRIGGER users_only BEFORE INSERT OR UPDATE ON org_members
  FOR EACH ROW EXECUTE FUNCTION gitdb.org_members_users_only();

-- Make p a member of org (no-op if it already is, or isn't a user).
-- +goose StatementBegin
CREATE FUNCTION gitdb.ensure_member(p_org bigint, p_principal bigint, p_source text) RETURNS void
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  INSERT INTO org_members (org_id, principal_id, source)
  SELECT p_org, p_principal, p_source
    FROM principals WHERE id = p_principal AND kind = 'user'
  ON CONFLICT DO NOTHING
$$;
-- +goose StatementEnd

-- An org-level grant to a user makes them a member.
-- +goose StatementBegin
CREATE FUNCTION gitdb.grants_membership() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF NEW.org_id IS NOT NULL AND NEW.principal_id IS NOT NULL THEN
    PERFORM gitdb.ensure_member(NEW.org_id, NEW.principal_id, 'grant');
  END IF;
  RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER membership AFTER INSERT ON grants
  FOR EACH ROW EXECUTE FUNCTION gitdb.grants_membership();

-- A place on a team makes the user a member of the team's org.
-- +goose StatementBegin
CREATE FUNCTION gitdb.team_members_membership() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.ensure_member((SELECT org_id FROM teams WHERE id = NEW.team_id), NEW.principal_id,
                              CASE NEW.source WHEN 'idp' THEN 'idp' ELSE 'team' END);
  RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER membership AFTER INSERT ON team_members
  FOR EACH ROW EXECUTE FUNCTION gitdb.team_members_membership();

-- Leaving an org takes the org's grants and team places with it. Repo grants stay: the user
-- becomes an outside collaborator on those repos.
-- +goose StatementBegin
CREATE FUNCTION gitdb.org_members_leave() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd
CREATE TRIGGER leave AFTER DELETE ON org_members
  FOR EACH ROW EXECUTE FUNCTION gitdb.org_members_leave();

-- Create a user with their personal org, a member and admin of it. The one way users are made:
-- the admin API, bootstrap and (M3.O1) OIDC auto-provisioning all call it.
-- +goose StatementBegin
CREATE FUNCTION gitdb.new_user(p_name text, p_site_admin boolean) RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb.admin_create_user(p_actor bigint, p_cred bigint, p_name text, p_site_admin boolean)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- An org's members. Who may: any member of the org, its admins, and site admins.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_members(p_actor bigint, p_cred bigint, p_org bigint)
RETURNS TABLE (principal_id bigint, name text, source text, created_at timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_add_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_remove_member(p_actor bigint, p_cred bigint, p_org bigint, p_principal bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Orgs a user sees: those they belong to, besides those they hold grants in (0003).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb.admin_list_orgs(p_actor bigint, p_cred bigint)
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
-- +goose StatementEnd

-- An org's SSH CA certifies only the org's members.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb.lookup_ssh_cert_user(p_issuer bigint, p_name text, p_key_id text, p_serial bigint)
RETURNS TABLE (principal_id bigint, revoked boolean)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Backfill. Existing users get a personal org where their login is free as an org name, and
-- membership wherever they already hold an org grant or a team place.
-- +goose StatementBegin
DO $$
DECLARE
  u   record;
  v_org bigint;
BEGIN
  FOR u IN SELECT id, name FROM principals
            WHERE kind = 'user' AND erased_at IS NULL
              AND NOT EXISTS (SELECT 1 FROM orgs o WHERE o.name = principals.name) LOOP
    INSERT INTO orgs (name, personal_principal_id) VALUES (u.name, u.id) RETURNING id INTO v_org;
    INSERT INTO org_members (org_id, principal_id, source) VALUES (v_org, u.id, 'personal');
    INSERT INTO grants (principal_id, org_id, role) VALUES (u.id, v_org, 'admin');
  END LOOP;
  INSERT INTO org_members (org_id, principal_id, source)
  SELECT DISTINCT g.org_id, g.principal_id, 'grant'
    FROM grants g JOIN principals p ON p.id = g.principal_id AND p.kind = 'user'
    JOIN orgs o ON o.id = g.org_id AND o.personal_principal_id IS NULL
   WHERE g.org_id IS NOT NULL
  ON CONFLICT DO NOTHING;
  INSERT INTO org_members (org_id, principal_id, source)
  SELECT DISTINCT t.org_id, tm.principal_id, CASE tm.source WHEN 'idp' THEN 'idp' ELSE 'team' END
    FROM team_members tm JOIN teams t ON t.id = tm.team_id
    JOIN principals p ON p.id = tm.principal_id AND p.kind = 'user'
    JOIN orgs o ON o.id = t.org_id AND o.personal_principal_id IS NULL
  ON CONFLICT DO NOTHING;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.org_members_users_only()', 'gitdb.ensure_member(bigint,bigint,text)',
      'gitdb.grants_membership()', 'gitdb.team_members_membership()', 'gitdb.org_members_leave()',
      'gitdb.new_user(text,boolean)',
      'gitdb.admin_list_members(bigint,bigint,bigint)', 'gitdb.admin_add_member(bigint,bigint,bigint,bigint)',
      'gitdb.admin_remove_member(bigint,bigint,bigint,bigint)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
  FOREACH f IN ARRAY ARRAY[
      'gitdb.admin_list_members(bigint,bigint,bigint)', 'gitdb.admin_add_member(bigint,bigint,bigint,bigint)',
      'gitdb.admin_remove_member(bigint,bigint,bigint,bigint)']
  LOOP
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 6, applied_at = now();

RESET ROLE;
