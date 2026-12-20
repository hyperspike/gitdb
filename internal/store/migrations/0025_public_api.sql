-- ---------------------------------------------------------------------------------------------
-- 0025_public_api: the public git API's read path (M5.R1).
--
-- nodes.read_addr is the node's third listener, which serves the API's reads with a resource
-- budget of its own; '' means the node has none (an older binary), and the router skips it
-- for API reads.
--
-- gitdb.repo_org finds the org of a repo named by id, so the router can open the repo's org
-- context (design §11.7) for an API request that names it by id: ids are stable across
-- renames (M5.M1). It reveals no more than resolving "org/name" does: whether the repo exists
-- and its org's id. The router still reads the repo itself under the fence. The function runs
-- as gitdb_owner, which the fence covers too; the owner_repo_lookup policy opens repos to it
-- only while gitdb.repo_lookup is 'on', which the function sets around its one SELECT.
-- (PostgreSQL lets only a superuser put a custom parameter in a function's SET clause.) A
-- caller that set the flag itself would gain nothing: the router already picks the org
-- context its transactions run under (gitdb.org_id), and the flag widens only gitdb_owner.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE nodes ADD COLUMN read_addr text NOT NULL DEFAULT '';
GRANT INSERT (read_addr), UPDATE (read_addr) ON nodes TO gitdb_node;

CREATE POLICY owner_repo_lookup ON repos FOR SELECT TO gitdb_owner
  USING (current_setting('gitdb.repo_lookup', true) = 'on');

-- +goose StatementBegin
CREATE FUNCTION gitdb.repo_org(p_repo bigint)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v bigint;
BEGIN
  PERFORM set_config('gitdb.repo_lookup', 'on', true);
  SELECT org_id INTO v FROM repos WHERE id = p_repo AND deleted_at IS NULL;
  PERFORM set_config('gitdb.repo_lookup', '', true);
  RETURN v;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.repo_org(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.repo_org(bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 25, applied_at = now();

RESET ROLE;

RESET ROLE;
