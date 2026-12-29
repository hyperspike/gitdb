# Nodes, routers and the reconciler

These are the procedures for changing the cluster's shape, and for a reconciler that has stopped making progress. For a lost disk, see [Disk loss](disk-loss.md).

On Kubernetes, gitdb-operator does the node procedures below (adding, draining and removing, marking a lost node dead, upgrading in order) when the chart's values change; see [Kubernetes](kubernetes.md#node-lifecycle). The steps here are what it does, and what to do by hand elsewhere or when it can't.

## Adding a node

A node needs four things, all named after its id (say `n4`):

1. **A PostgreSQL login.** Create `node_n4` in role `gitdb_node`: `CREATE ROLE node_n4 LOGIN IN ROLE gitdb_node`, or `gitdb-admin node login n4` as `gitdb_operator` (what gitdb-operator does; safe to run again). Production authenticates it with a client certificate whose CN is `node_n4` (pg_hba `cert`). The per-node row-level security policies key on this login. If the login doesn't match `node_id`, the node refuses to start (M2.L4). A row written under another node's login is refused and alerts (F35, GitDBNodeIdentityViolation).
2. **An mTLS certificate** from the cluster CA, with `serverAuth` and `clientAuth` and the URI SAN `spiffe://gitdb/node/<node id>` ([service identities](keys-and-certificates.md#service-identities)). Routers, the reconciler and other nodes check it against the id they dial.
3. **Object store credentials:** the nodes' write-only user, which can only put under `repos/` and `pools/` (design §9.1). See [Backup and restore](backup-restore.md).
4. **Settings:** `node_id`, `data_dir` on its own disk, `control_advertise` and `bulk_advertise` (the addresses peers dial), and the common `tls.*`, `pg.dsn` and `object_store.*`. Set `zone` (rack, room or cloud zone) and `host` (the machine) so a repo's replicas spread across them ([design §7, Placement](../design.md)); `host` matters most when several nodes share a machine. A node that sets neither counts as a host of its own.

Start it. It registers on its first heartbeat and is `active` at once. New repos and replacement replicas can land on it. Existing replicas move to it to spread a repo that has two replicas on one host, or fewer zones than it could span, and to take load off nodes more than `rebalance_threshold` (0.1) above the cluster's mean share of disk in use. Space moves start once a minute, at most `replace_concurrency` seeds per node, so a new node fills over a while; watch `gitdb_reconciler_replicas_moved_total{reason="space"}`. A repo moves only once it has a recorded size, after its first weekly maintenance.

## Draining and removing a node

```sh
gitdb-admin node drain n2     # stop placing on n2 and move its replicas away
```

While a node is `draining`, the reconciler adds a replacement replica elsewhere for each of its repos and seeds it from a current sibling. Only then is the draining replica retired. The node keeps serving reads and taking pushes until its replicas are moved, so quorum never drops. Watch `gitdb_reconciler_replicas_placed_total` until the node holds no replica that isn't `removing` (a replica turns `removing` once its replacement is current; the row, and the node's copy, stay for `archive_grace`):

```sql
SELECT count(*) FROM replicas WHERE node_id = 'n2' AND state <> 'removing';
```

Then stop the process and mark it dead, so nothing waits for it:

```sh
gitdb-admin node dead n2
```

A dead node can't come back under its id. To reuse the machine, wipe `data_dir` and add it as a new node. `gitdb-admin node undrain n2` cancels a drain that hasn't finished.

**A node that is down and won't come back.** Mark it dead at once with `gitdb-admin node dead <id>`, rather than waiting for `heartbeat_ttl` + `dead_after` (30s + 15m) without a heartbeat. Its repos are re-replicated, under-replicated ones first, at most `replace_concurrency` seeds per target node at a time. Watch GitDBReposBelowQuorum clear.

## Adding a router

Routers are stateless. A new one needs:

- the `gitdb_router` PostgreSQL login;
- an mTLS certificate with `spiffe://gitdb/router/<instance>` (for dialling nodes);
- the HTTPS certificate and the SSH host keys every router shares (see [Keys and certificates](keys-and-certificates.md));
- the platform KEK settings that unwrap `router_keys`.

Start it, wait for `/readyz`, and add it to the front door's backend set. Health checks decide when it gets traffic. Keep at least `min_routers` (3) ready, spread across failure domains.

## Draining a router

Send SIGTERM. The router drains (design §10.3):

1. `/readyz` fails at once, so the front door stops sending it new connections. Its listeners stay open for `drain_delay` (10s), so connections sent before the front door notices still land.
2. It closes its listeners. HTTP requests in flight finish, and their connections close after the response. A protocol v2 fetch continues on another router, because session tokens verify on every router. SSH commands in flight finish, and no new channels open; each SSH client then disconnects itself, as from sshd.
3. It waits until every client has read the last of what it was sent and closed its side. With a slow client, megabytes of a clone can still be in the kernel's send buffer when git is done; exiting then would reset the clone. The log says `drained` when this is over.
4. After `drain_timeout` (5m) it closes whatever is left. A push cut off before its commit leaves nothing committed (F1, F4, F5). One cut off after it is durable, but the client sees an error (F6, F7).

The orchestrator's grace period must cover the whole drain. Set `terminationGracePeriodSeconds`, or compose's `stop_grace_period`, to more than `drain_delay` + `drain_timeout`, or the drain is cut off. With HAProxy, put the server in `drain` state before the SIGTERM. Roll routers one at a time.

**On Kubernetes with Cilium** ([deploy/kubernetes/router.yaml](../../deploy/kubernetes/router.yaml)), `kubectl rollout restart deployment/gitdb-router`, `kubectl delete pod` and `kubectl drain` all drain this way. The pod's readiness probe on `/readyz` takes it out of the Service's endpoints, Cilium stops picking it for new connections, and its existing connections keep reaching it through Cilium's connection tracking from whichever node they enter by. The PodDisruptionBudget (`maxUnavailable: 1`) keeps a node drain from taking every router at once. Restarting the Cilium agents doesn't break connections either: the datapath keeps forwarding, and BGP graceful restart keeps the VIP announced. `scripts/frontdoor-k8s.sh test` checks all four under load.

    **A node that dies** (F27, `scripts/frontdoor-k8s.sh f27`) is different: its routers' connections are lost, and so are connections whose packets entered through it until the fabric stops using its route. For about `node-monitor-grace-period` (50s by default) Cilium still sends a share of new connections to the dead routers, until Kubernetes marks the node not ready. The fabric keeps the node's route for the BGP hold time plus graceful restart's `restartTimeSeconds` (120s in the rehearsal); check whether your fabric keeps hashing flows to a next hop whose neighbour is gone. When the node returns, the fabric rehashes some flows onto it, which can reset a few in-flight connections. Clients recover by retrying. A clone whose packets just stop waits until the client gives up: git has no timeout of its own unless `http.lowSpeedLimit` and `http.lowSpeedTime` (HTTPS) or `ServerAliveInterval` (SSH) are set, so recommend them to users with long clones.

## Read-only

`gitdb-admin readonly on --reason "…"` makes all of gitdb read-only, for an upgrade whose migration can't run under writes, or for a forge's maintenance window. A forge does the same with AdminService `SetReadOnly` (Hagane's `hagane maintenance on` does). While it's on:

- clones and fetches are served, and so are the API's and the admin API's reads;
- pushes are refused, each ref with `gitdb: read-only for maintenance: <reason>`, and the git API's writes with `UNAVAILABLE`. Every ref write checks the switch in its CAS, so a push that began before it is refused too;
- the admin API's writes are refused with 503 (REST) or `UNAVAILABLE` (gRPC), except revoking a token or SSH key, disabling an issuer or SSH CA, unlinking an identity and creating a restore point;
- the reconciler pauses the loops that change repos: transfer, erasure, purge-deleted, maintenance, pool-sync, import-scan, secret-rescan, restore and restore-test (`gitdb_reconciler_loop_runs_total{result="paused"}`). Heal, replace, mark-dead, backups and key rotation go on, so replicas stay safe.

Routers read the switch every 2 seconds and the reconciler every 5. Each change is audited as `instance.read_only` or `instance.writable`.

The switch records who turned it on. `gitdb-admin readonly off` clears only what gitdb-admin turned on, so it doesn't end a forge's window, and the forge's off doesn't end an upgrade started with gitdb-admin; `--force` clears it whoever did. `gitdb-admin readonly status` shows it, and AdminService `GetVersion` shows it with the router's build and the schema's version.

The previous release doesn't know the switch: turn it on after the rollout that brings it.

## A stuck reconciler

Every reconciler instance polls for the advisory lock `0x67697464625f7263` ("gitdb_rc"). The one holding it runs the loops. If several run, the others are hot spares (F16).

**No leader (GitDBNoReconcilerLeader).** No instance holds the lock. Check that at least one is running and can reach PostgreSQL.

**A leader that isn't making progress (GitDBReconcilerLoopStale).** The Reconciler dashboard shows which loops have stopped succeeding, and the logs carry each loop's error.

- If one loop fails, fix its cause: object store, KEK store, a node it can't dial.
- If every loop has stopped, the leader is wedged. Restart it, and another instance takes the lock.
- If the process is gone but its PostgreSQL session holds the lock, terminate that session. All loops are idempotent, so a new leader picks up where the old one stopped.

```sql
SELECT pid, application_name, backend_start FROM pg_locks JOIN pg_stat_activity USING (pid)
 WHERE locktype = 'advisory' AND ((classid::bigint << 32) | objid::bigint) = x'67697464625f7263'::bigint;
SELECT pg_terminate_backend(<pid>);
```

## Upgrading

A release is rolled one process at a time, under load, with no downtime beyond clients retrying (M4 exit criteria):

1. **Migrate first:** `gitdb-admin migrate up`. Migrations are forward-only and never break the previous release's binaries (plan §8). Each records `min_binary` in `gitdb.schema_version`, the oldest build that still runs against it. Running processes don't notice. One of the previous release that restarts mid-rollout starts too, because its version meets `min_binary`. A build older than `min_binary` refuses to start with "database schema version N is newer than this build knows".
2. **The reconciler.** Only one runs its loops at a time (it holds the reconciler lock), so restarting it pauses healing, backups and the rest for a few seconds and nothing else. Roll the standby first, then the active one.
3. **Nodes, one at a time.** Wait for each to pass `/readyz` and for `gitdb_repos_below_quorum` to return to 0 before the next. A node restarting is a short F6: pushes still reach a quorum on the other two replicas, and the node is healed when it comes back.
4. **Routers last,** each drained as in [Draining a router](#draining-a-router). Routers are the callers of every node RPC, so any new field they send reaches nodes that already understand it. The reconciler is a caller too: a release whose reconciler starts using new node behaviour (as `restore --rebuild` does) says so, and that feature waits until every node runs the release.

The game-day rehearsal runs this order under load: [gameday-2026-12-13.md](../gameday-2026-12-13.md). On Kubernetes, `helm upgrade` runs it: a pre-upgrade hook migrates, the operator rolls the nodes once the reconciler has rolled out and unpauses the routers last ([Kubernetes](kubernetes.md#upgrading)).
