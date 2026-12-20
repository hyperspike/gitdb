-- Node registration and heartbeats (design §7.1). The node runs these as its own login
-- node_<id>; RLS limits it to its own row.

-- name: RegisterNode :one
-- A node (re)registers at startup. A node already marked dead stays dead: re-replication has
-- started and only an operator brings it back (design §7.1). An empty zone or host leaves the
-- row's alone: on Kubernetes gitdb-operator writes them (migration 0023).
INSERT INTO nodes (id, control_addr, bulk_addr, read_addr, state, last_heartbeat, capacity_bytes, zone, host)
VALUES (@id, @control_addr, @bulk_addr, @read_addr, 'active', now(), @capacity_bytes, @zone, @host)
ON CONFLICT (id) DO UPDATE
   SET control_addr   = EXCLUDED.control_addr,
       bulk_addr      = EXCLUDED.bulk_addr,
       read_addr      = EXCLUDED.read_addr,
       capacity_bytes = EXCLUDED.capacity_bytes,
       zone           = CASE WHEN EXCLUDED.zone = '' THEN nodes.zone ELSE EXCLUDED.zone END,
       host           = CASE WHEN EXCLUDED.host = '' THEN nodes.host ELSE EXCLUDED.host END,
       last_heartbeat = now()
RETURNING state;

-- name: Heartbeat :one
-- Every heartbeat_interval, on the node's control plane.
UPDATE nodes
   SET last_heartbeat      = now(),
       used_bytes          = @used_bytes,
       active_upload_packs = @active_upload_packs,
       bulk_queue_depth    = @bulk_queue_depth
 WHERE id = @id
RETURNING state;

-- name: ListNodes :many
-- For the router's transport registry and the reconciler.
SELECT id, control_addr, bulk_addr, read_addr, state, last_heartbeat, capacity_bytes, used_bytes,
       active_upload_packs, bulk_queue_depth
  FROM nodes
 ORDER BY id;
