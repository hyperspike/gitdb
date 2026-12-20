-- 0029: the forge's repo model (M5.M1).
--
-- Renames: a repo's id is stable, so a rename only changes repos.path. The old path redirects
-- to the repo until the redirect expires: the grace period is the caller's (the forge's)
-- choice, 0 meaning none. Routers resolve an unknown path through repo_redirects, so git
-- remotes and API callers using the old name keep working. A repo created or renamed onto a
-- redirected path takes it over: the trigger drops the redirect. Renames stay within an org;
-- moving a repo between orgs would re-fence every row it owns and re-key its backups under
-- the new org's KEK, and is not built.
--
-- Reserved ref namespaces (refs/pull/*, refs/merge-queue/*) are written only by the forge.
-- Without an AuthzProvider, "the forge" is a service principal holding act_as (0028), and
-- gitdb.has_act_as answers that for the router.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

CREATE TABLE repo_redirects (
  path       text PRIMARY KEY,                      -- the old "org/name"
  org_id     bigint NOT NULL REFERENCES orgs(id),   -- org fence (§11.7); the path's org
  repo_id    bigint NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos (id, org_id)  -- the repo is in the same org
);
CREATE INDEX repo_redirects_repo ON repo_redirects (repo_id);
ALTER TABLE repo_redirects ENABLE ROW LEVEL SECURITY;
ALTER TABLE repo_redirects FORCE ROW LEVEL SECURITY;
CREATE POLICY org_fence ON repo_redirects FOR ALL TO gitdb_router, gitdb_owner
  USING (org_id = (SELECT gitdb.current_org()))
  WITH CHECK (org_id = (SELECT gitdb.current_org()));
GRANT SELECT ON repo_redirects TO gitdb_router;

-- +goose StatementBegin
CREATE FUNCTION gitdb.repo_path_taken() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  DELETE FROM repo_redirects WHERE path = NEW.path;
  RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER repos_path_taken AFTER INSERT OR UPDATE OF path ON repos
  FOR EACH ROW EXECUTE FUNCTION gitdb.repo_path_taken();

-- Renames a repo within its org; the old path redirects for p_redirect. The caller runs it in
-- SecureTx with the repo's org.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_rename_repo(p_actor bigint, p_cred bigint, p_repo bigint, p_path text, p_redirect interval)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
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
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_rename_repo(bigint, bigint, bigint, text, interval) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_rename_repo(bigint, bigint, bigint, text, interval) TO gitdb_router;

-- +goose StatementBegin
CREATE FUNCTION gitdb.has_act_as(p_principal bigint) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT coalesce((SELECT act_as FROM principals
                    WHERE id = p_principal AND disabled_at IS NULL AND erased_at IS NULL), false)
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.has_act_as(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.has_act_as(bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 29, applied_at = now();

RESET ROLE;
