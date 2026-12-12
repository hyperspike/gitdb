-- ---------------------------------------------------------------------------------------------
-- 0012_protection: the admin side of protection levels (M3.A4, design §11.6).
--
-- Already in place: repos inherit the org's default level (0003), public_read is impossible
-- above standard (CHECK in 0001), lowering a level needs a second admin and regulated a site
-- admin (gitdb.admin_set_protection, 0003). This adds the org default's setter, bypass
-- approvals for restricted repos, and listing and resolving secret findings.
--
-- The functions that touch fenced tables run inside SecureTx with the org.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.level_rank(p_level text) RETURNS int
LANGUAGE sql IMMUTABLE
SET search_path = pg_catalog
AS $$ SELECT array_position(ARRAY['standard','restricted','regulated'], p_level) $$;
-- +goose StatementEnd

-- The level new repos in the org start at. Existing repos keep theirs.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_org_protection_default(p_actor bigint, p_cred bigint, p_org bigint, p_level text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- A repo admin approves one secret-scan bypass on a restricted or regulated repo (§11.6). The
-- caller generates the random id. The pusher who uses it must be someone else (checked at
-- push time).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_bypass_approval(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint,
                                                   p_id text, p_note text, p_expires timestamptz)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- An org admin sees the org's findings; a repo admin those of the repo (p_repo set).
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_secret_findings(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint, p_state text)
RETURNS TABLE (id bigint, repo text, rule_id text, category text, path text, line int, commit_oid bytea,
               state text, bypass_reason text, pusher text, generation bigint, created_at timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- A repo admin closes an open or bypassed finding.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_resolve_secret_finding(p_actor bigint, p_cred bigint, p_org bigint, p_finding bigint, p_state text)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.admin_set_org_protection_default(bigint,bigint,bigint,text)',
      'gitdb.admin_create_bypass_approval(bigint,bigint,bigint,bigint,text,text,timestamptz)',
      'gitdb.admin_list_secret_findings(bigint,bigint,bigint,bigint,text)',
      'gitdb.admin_resolve_secret_finding(bigint,bigint,bigint,bigint,text)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 12, applied_at = now();

RESET ROLE;
