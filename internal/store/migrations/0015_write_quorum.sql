-- ---------------------------------------------------------------------------------------------
-- 0015_write_quorum: a per-repo write quorum (design §12, F14).
--
-- With RF 3 and the default quorum of 2, losing both promoting nodes' disks before the third
-- heals loses the push. write_quorum = 3 on a repo closes that window: every push waits for all
-- three replicas, at the cost of write availability when one is down. NULL uses the cluster's
-- write_quorum; a repo can only raise it, never lower it.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE repos ADD COLUMN write_quorum smallint CHECK (write_quorum BETWEEN 1 AND 7);

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_write_quorum(p_actor bigint, p_cred bigint, p_repo bigint, p_quorum int)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_set_write_quorum(bigint,bigint,bigint,int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_set_write_quorum(bigint,bigint,bigint,int) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 15, applied_at = now();

RESET ROLE;
