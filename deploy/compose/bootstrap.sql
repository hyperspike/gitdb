-- Dev-only logins, run after migrations. Production provisions these with real secrets (M4).
ALTER ROLE gitdb_router     PASSWORD 'dev';
ALTER ROLE gitdb_reconciler PASSWORD 'dev';
-- The reconciler reports standby lag from pg_stat_replication (M4.O1), whose lag columns only
-- pg_read_all_stats members see. Production grants the same.
GRANT pg_read_all_stats TO gitdb_reconciler;
DO $$
DECLARE n text;
BEGIN
  FOREACH n IN ARRAY ARRAY['node1', 'node2', 'node3', 'node4', 'node5'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'node_' || n) THEN
      EXECUTE format('CREATE ROLE %I LOGIN PASSWORD %L IN ROLE gitdb_node', 'node_' || n, 'dev');
    END IF;
  END LOOP;
END $$;
