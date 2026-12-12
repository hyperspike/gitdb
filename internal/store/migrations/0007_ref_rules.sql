-- ---------------------------------------------------------------------------------------------
-- 0007_ref_rules: administering ref rules (M3.A1, design §11.3).
--
-- ref_rules has existed since 0001; the router reads it at admission. These functions let org
-- admins manage rules on the org or any of its repos, and repo admins on their repo, with the
-- authority check and the audit row in the same transaction, like every other admin change.
-- Callers run them in SecureTx with the org, so ref_rules' org fence applies.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- A credential limited to some refs is scoped too: it may push, never administer.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb.actor_unscoped(p_actor bigint, p_cred bigint) RETURNS void
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_scope jsonb := gitdb.actor_scope(p_actor, p_cred);
BEGIN
  IF v_scope ? 'repos' OR v_scope ? 'ref_patterns' OR (v_scope ? 'max_role' AND v_scope->>'max_role' <> 'admin') THEN
    RAISE EXCEPTION 'a scoped credential cannot administer' USING ERRCODE = 'insufficient_privilege';
  END IF;
END
$$;
-- +goose StatementEnd

-- May the actor manage rules on p_repo (NULL: the whole org)? Org admins may; for one repo, so
-- may its admins. Either way the credential must be unscoped.
-- +goose StatementBegin
CREATE FUNCTION gitdb.may_manage_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint)
RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF gitdb.is_org_admin(p_actor, p_cred, p_org) THEN
    RETURN true;
  END IF;
  RETURN p_repo IS NOT NULL AND gitdb_effective_role(p_actor, p_cred, p_repo) = 'admin';
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint,
                                            p_pattern text, p_block_force boolean, p_block_delete boolean,
                                            p_min_role text, p_admin_bypass boolean)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Without p_repo, lists every rule in the org (org admins only). With it, the rules that apply
-- to that repo: its own and the org's, visible to anyone who can read it, so they can see why a
-- push was refused.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_ref_rules(p_actor bigint, p_cred bigint, p_org bigint, p_repo bigint)
RETURNS TABLE (id bigint, repo_id bigint, pattern text, block_force boolean, block_delete boolean,
               min_role text, admin_bypass boolean)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_delete_ref_rule(p_actor bigint, p_cred bigint, p_org bigint, p_rule bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.may_manage_ref_rules(bigint,bigint,bigint,bigint)',
      'gitdb.admin_create_ref_rule(bigint,bigint,bigint,bigint,text,boolean,boolean,text,boolean)',
      'gitdb.admin_list_ref_rules(bigint,bigint,bigint,bigint)',
      'gitdb.admin_delete_ref_rule(bigint,bigint,bigint,bigint)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
  FOREACH f IN ARRAY ARRAY[
      'gitdb.admin_create_ref_rule(bigint,bigint,bigint,bigint,text,boolean,boolean,text,boolean)',
      'gitdb.admin_list_ref_rules(bigint,bigint,bigint,bigint)',
      'gitdb.admin_delete_ref_rule(bigint,bigint,bigint,bigint)']
  LOOP
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 7, applied_at = now();

RESET ROLE;
