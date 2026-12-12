-- ---------------------------------------------------------------------------------------------
-- 0014_forks: fork networks and object pools (M3.M2, design §8.2).
--
-- The first fork of a repo creates a pool on the upstream's replica set (pool_replicas); every
-- fork is placed on the pool's nodes. Pools span orgs (a standard repo may be forked into
-- another org), so like pools they carry no org_id and no RLS; nothing in them names a repo.
--
-- A fork starts at generation 1 with the upstream's refs, recorded in ref_log like a push.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE pools
  ADD COLUMN object_format text NOT NULL DEFAULT 'sha1' CHECK (object_format IN ('sha1','sha256'));

ALTER TABLE repos ADD COLUMN forked_from bigint REFERENCES repos(id);

-- A pool's copy on a node. synced_at is the last pool sync; maintained_at the last cruft
-- repack and prune (weekly, like repos).
CREATE TABLE pool_replicas (
  pool_id       bigint NOT NULL REFERENCES pools(id),
  node_id       text   NOT NULL REFERENCES nodes(id),
  synced_at     timestamptz,
  maintained_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (pool_id, node_id)
);

GRANT SELECT ON pool_replicas TO gitdb_router;

-- admin_create_fork reads the upstream's replica set; replicas is cluster data, not org data.
CREATE POLICY owner_read ON replicas FOR SELECT TO gitdb_owner USING (true);
GRANT SELECT, INSERT, UPDATE, DELETE ON pool_replicas TO gitdb_reconciler;

-- Fork p_src_repo (in p_src_org) to p_path in p_org. The caller runs it under p_org's
-- context; the source is read under its own, which is switched back before returning.
--
-- Rules (§11.6): the actor reads the source and is an org admin of p_org; a restricted or
-- regulated source is forked only within its org, and the fork is at least as protected as
-- the source and the org default. Returns the fork, its pool and the pool's nodes, on which
-- the caller places the fork's replicas.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_fork(p_actor bigint, p_cred bigint, p_method text, p_src_org bigint, p_src_repo bigint,
                                        p_org bigint, p_path text)
RETURNS TABLE (repo_id bigint, pool_id bigint, pool_nodes text[], protection_level text, object_format text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- Detach a fork from its pool, after every replica has copied what it borrowed (the caller
-- ran LeavePool on each). The next pool sync drops its refs from the pool.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_detach_fork(p_actor bigint, p_cred bigint, p_repo bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  f text;
BEGIN
  FOREACH f IN ARRAY ARRAY[
      'gitdb.admin_create_fork(bigint,bigint,text,bigint,bigint,bigint,text)',
      'gitdb.admin_detach_fork(bigint,bigint,bigint)']
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO gitdb_router', f);
  END LOOP;
END
$$;
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 14, applied_at = now();

RESET ROLE;
