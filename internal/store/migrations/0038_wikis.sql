-- ---------------------------------------------------------------------------------------------
-- 0038_wikis: a repo's wiki is a sibling repo, "<path>.wiki", linked by wiki_of (M6.A1).
--
-- CreateRepo with with_wiki makes both, in one transaction, on the same nodes. The wiki has
-- its repo's access: gitdb_effective_role reads the repo's grants and visibility for it, so
-- granting on the repo grants on its wiki, and a wiki whose repo is deleted can't be reached.
-- The store keeps the pair together: rename, delete, restore and transfers of the repo carry
-- its wiki along, and a wiki can't be renamed or transferred on its own. Deleting the wiki
-- alone turns it off.
--
-- ON DELETE SET NULL: the purge removes the two rows in either order.
--
-- Forward-only (plan §3): there is no Down section. The previous release's routers never
-- set wiki_of, and its gitdb_effective_role is this one's for repos without a wiki.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE repos ADD COLUMN wiki_of bigint REFERENCES repos(id) ON DELETE SET NULL
  CHECK (wiki_of IS NULL OR wiki_of <> id);
CREATE UNIQUE INDEX repos_wiki_of ON repos (wiki_of) WHERE wiki_of IS NOT NULL AND deleted_at IS NULL;

-- gitdb.admin_link_wiki marks wiki as repo's wiki: both in the caller's org, just created by
-- it (no refs yet), repo not itself a wiki and without one.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_link_wiki(p_actor bigint, p_cred bigint, p_repo bigint, p_wiki bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd
REVOKE ALL ON FUNCTION gitdb.admin_link_wiki(bigint, bigint, bigint, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_link_wiki(bigint, bigint, bigint, bigint) TO gitdb_router;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gitdb_effective_role(p_principal bigint, p_credential bigint, p_repo bigint)
RETURNS text
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

UPDATE gitdb.schema_version SET version = 38, applied_at = now();

RESET ROLE;
