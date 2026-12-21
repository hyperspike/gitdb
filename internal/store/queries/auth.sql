-- Repo resolution for the router (design §11.7). The org is the path's first segment and
-- `orgs` is not fenced, so the router finds the org first, then reads the repo inside
-- SecureTx with that org. The SECURITY DEFINER calls (lookup_credential, touch_credential,
-- gitdb_effective_role) are in auth.go: sqlc can't see a table function's columns.

-- name: GetOrgByName :one
SELECT id FROM orgs WHERE name = @name AND erased_at IS NULL;

-- name: RepoOrg :one
-- The org of a repo named by id (migration 0025), before opening its org context.
SELECT coalesce(gitdb.repo_org(@id::bigint), 0)::bigint AS org_id;

-- name: GetRepoByID :one
SELECT id, org_id, path, object_format, generation, head, read_only, public_read, tier, protection_level, write_quorum, pool_id,
       coalesce(gitdb.org_signing_mode(org_id), '')::text AS signing_mode,
       coalesce(gitdb.org_signing_format(org_id), '')::text AS signing_format
  FROM repos
 WHERE id = @id AND deleted_at IS NULL;

-- name: GetRepoByPath :one
SELECT id, org_id, path, object_format, generation, head, read_only, public_read, tier, protection_level, write_quorum, pool_id,
       coalesce(gitdb.org_signing_mode(org_id), '')::text AS signing_mode,
       coalesce(gitdb.org_signing_format(org_id), '')::text AS signing_format
  FROM repos
 WHERE path = @path AND deleted_at IS NULL;
