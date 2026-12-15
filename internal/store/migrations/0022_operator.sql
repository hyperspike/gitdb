-- ---------------------------------------------------------------------------------------------
-- 0022_operator: the Kubernetes operator's login (M4.K1).
--
-- gitdb-operator runs the node lifecycle on Kubernetes: it creates each node's login, drains
-- and retires nodes, and rolls them one at a time while no repo is below quorum. It needs:
--   * nodes: read, and change state (drain, undrain, dead), with a site-level audit_log row;
--   * replicas: which node holds how many, and whether they are healthy and current;
--   * repos: generation, tier and deletion only, to count repos below quorum. Never names.
--   * per-node logins: CREATEROLE, and ADMIN OPTION on gitdb_node without inheriting it
--     (INHERIT FALSE, SET FALSE: the operator can't act as a node). From PostgreSQL 16 a
--     CREATEROLE role manages only the roles it created, so it can't touch the service logins.
--     Before 16 the grant would make it a node, so it is skipped there and node logins are
--     provisioned outside the operator (the chart's operator.manageNodeLogins=false).
--
-- min_binary stays 19: nothing existing changes.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up

-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'gitdb_operator') THEN
    CREATE ROLE gitdb_operator LOGIN;
  END IF;
  IF current_setting('server_version_num')::int >= 160000 THEN
    ALTER ROLE gitdb_operator CREATEROLE;
    EXECUTE 'GRANT gitdb_node TO gitdb_operator WITH ADMIN OPTION, INHERIT FALSE, SET FALSE';
  ELSE
    RAISE NOTICE 'PostgreSQL before 16: gitdb_operator gets no CREATEROLE; provision node logins outside the operator';
  END IF;
END
$$;
-- +goose StatementEnd

GRANT USAGE ON SCHEMA public TO gitdb_operator;
GRANT USAGE ON SCHEMA gitdb TO gitdb_operator;

SET LOCAL ROLE gitdb_owner;

GRANT SELECT ON gitdb.schema_version TO gitdb_operator;

GRANT SELECT ON nodes TO gitdb_operator;
GRANT UPDATE (state) ON nodes TO gitdb_operator;
CREATE POLICY operator_read ON nodes FOR SELECT TO gitdb_operator USING (true);
CREATE POLICY operator_update ON nodes FOR UPDATE TO gitdb_operator USING (true) WITH CHECK (true);

GRANT SELECT (repo_id, node_id, state, applied_generation, lost_at) ON replicas TO gitdb_operator;
CREATE POLICY operator_read ON replicas FOR SELECT TO gitdb_operator USING (true);

GRANT SELECT (id, generation, tier, deleted_at) ON repos TO gitdb_operator;
CREATE POLICY operator_read ON repos FOR SELECT TO gitdb_operator USING (true);

-- Site-level rows only: node.drain, node.dead, ...
GRANT INSERT ON audit_log TO gitdb_operator;
GRANT USAGE ON SEQUENCE audit_log_id_seq TO gitdb_operator;
CREATE POLICY operator_insert ON audit_log FOR INSERT TO gitdb_operator
  WITH CHECK (org_id IS NULL AND actor_id IS NULL AND credential_id IS NULL);

UPDATE gitdb.schema_version SET version = 22, applied_at = now();

RESET ROLE;
