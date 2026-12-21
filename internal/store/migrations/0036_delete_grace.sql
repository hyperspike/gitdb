-- ---------------------------------------------------------------------------------------------
-- 0036_delete_grace: a deleted repo is kept whole for delete_grace and can be restored until
-- then (M6.D1).
--
-- Deleting stays a soft delete that frees the path (0003). The reconciler now purges a deleted
-- repo's replicas only once it has been deleted for delete_grace, or at once when the delete
-- asked for it (purge_now: a forge's rollback, or "delete now"). It claims a repo before
-- touching any replica by setting purge_started_at, under the row lock that restore also
-- takes, so a repo is either restored whole or purged, never both. Repos deleted before this
-- migration need no backfill: the previous reconciler purged them within a minute, so they
-- have no healthy replica left, and restore refuses them.
--
-- admin_restore_repo brings a repo back under its id, with its refs, history, grants and
-- replicas, at its old path or a new one in the same org. It needs a healthy replica on a node
-- that isn't dead; otherwise restoring from backup is the way back. admin_list_deleted_repos
-- lists an org's deleted repos with when they were deleted and whether they can be restored.
--
-- Forward-only (plan §3): there is no Down section. The 3-argument admin_delete_repo stays, so
-- the previous release's routers keep working; it now means "delete with the grace".
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE repos
  ADD COLUMN purge_now boolean NOT NULL DEFAULT false,
  ADD COLUMN purge_started_at timestamptz;

-- admin_restore_repo and admin_list_deleted_repos check for a replica on a node that isn't
-- dead, so the definer functions read nodes as they already read replicas (0014).
CREATE POLICY owner_read ON nodes FOR SELECT TO gitdb_owner USING (true);

CREATE INDEX repos_deleted ON repos (deleted_at) WHERE deleted_at IS NOT NULL AND purge_started_at IS NULL;

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_delete_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_now boolean)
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
  UPDATE repos SET deleted_at = now(), path = path || '.deleted-' || id, purge_now = coalesce(p_now, false)
   WHERE id = p_repo;
  PERFORM gitdb.audit(v_org, p_actor, p_cred, 'repo.delete',
                      jsonb_build_object('repo', p_repo, 'now', coalesce(p_now, false)));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_restore_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text)
RETURNS text
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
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
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_list_deleted_repos(p_actor bigint, p_cred bigint, p_org bigint)
RETURNS TABLE (id bigint, path text, deleted_at timestamptz, restorable boolean)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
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
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_delete_repo(bigint, bigint, bigint, boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.admin_restore_repo(bigint, bigint, bigint, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.admin_list_deleted_repos(bigint, bigint, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_delete_repo(bigint, bigint, bigint, boolean) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.admin_restore_repo(bigint, bigint, bigint, text) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.admin_list_deleted_repos(bigint, bigint, bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 36, applied_at = now();

RESET ROLE;
