-- Dev-only logins, run after migrations. Production provisions these with real secrets (M4).
ALTER ROLE gitdb_router     PASSWORD 'dev';
ALTER ROLE gitdb_reconciler PASSWORD 'dev';
DO $$
DECLARE n text;
BEGIN
  FOREACH n IN ARRAY ARRAY['node1', 'node2', 'node3'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'node_' || n) THEN
      EXECUTE format('CREATE ROLE %I LOGIN PASSWORD %L IN ROLE gitdb_node', 'node_' || n, 'dev');
    END IF;
  END LOOP;
END $$;
