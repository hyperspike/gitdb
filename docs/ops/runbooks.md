# Runbooks

There is one entry per alert in `deploy/monitoring/alerts.yml` ([Monitoring](monitoring.md)). Each says what the alert means, what to look at first, and what to do.

The procedures they point to:

| Situation | Procedure |
|---|---|
| A node lost, a disk replaced (F13) | [Disk loss](disk-loss.md) |
| Pushes lost to two disk losses (F14) | [Disk loss](disk-loss.md): finding the pushes F14 lost |
| Adding, draining or removing nodes and routers | [Nodes, routers and the reconciler](nodes-and-routers.md) |
| A stuck reconciler | [Nodes, routers and the reconciler](nodes-and-routers.md#a-stuck-reconciler) |
| On Kubernetes: scaling, retiring or replacing nodes, upgrading, a NodeSet that won't roll | [Kubernetes](kubernetes.md) |
| Encrypting a new disk, rotating Tang keys, retiring a disk | [Disk encryption](disk-encryption.md) |
| PostgreSQL failover (F12) and point-in-time recovery | [PostgreSQL PITR](pg-pitr.md) |
| Restoring a repo, a bad force-push or deletion (F24) | [Backup and restore](backup-restore.md) |
| Rotating host keys, the CA, mTLS and HTTPS certificates, KEKs | [Keys and certificates](keys-and-certificates.md) |
| A service refuses to start: secret files readable by others | [Keys and certificates](keys-and-certificates.md#secret-files) |
| Tenant and principal erasure | [Erasure](erasure.md) |
| Mirrors: what nodes may reach, mirror credentials | [Mirrors](mirrors.md) |
| A leaked secret: rotate, revoke, rewrite history, purge | [Secret scanning](secret-scanning.md#responding-to-a-leaked-secret) |
| Maintenance falling behind | [Repository maintenance](maintenance.md) |

## GitDBReposBelowQuorum

**Meaning.** At least one repo has fewer healthy replicas on live, active nodes than `write_quorum`. Pushes to it fail with "no quorum". Reads keep working while any current replica is up.

**Look at.** The Nodes dashboard: which nodes have stale heartbeats or are dead. `gitdb_replicas_behind` and the heal results on the Reconciler dashboard.

**Act.**
- If a node is down, bring it back. Its replicas heal, and the alert clears.
- If the node can't come back soon, `gitdb-admin node dead <id>`. The reconciler then places replacements without waiting for `dead_after`, under-replicated repos first.
- If its disk is lost, follow [Disk loss](disk-loss.md).

## GitDBRepoQuarantined

**Meaning.** A node found a directory under `repos/` that was made for a different repo than the one PostgreSQL now gives that id, and moved it to `quarantine/repos/<id>-<unix-nanos>.git`. The causes are another database on this disk (a reinstall that reused the volume), an id handed out again after a PostgreSQL PITR, or a pre-0048 directory whose refs weren't PostgreSQL's at the upgrade. Nothing was served from it ([Repo incarnations](repo-incarnation.md)). If PostgreSQL's repo has refs, the replica is missing until the heal loop reseeds it, and GitDBRepoReplicasLost fires if no other replica has it.

**Look at.** The node's log line `quarantined a repo directory that isn't this repo's` names the repo, the reason and the new path. Its `gitdb-incarnation` file (if any) and its refs show what it was.

**Act.**
- After a PITR, its objects may hold pushes the recovery lost (step 7 of [PITR](pg-pitr.md)); fetch them from it before removing it.
- Otherwise remove it: `rm -rf <data_dir>/quarantine/repos/<id>-<…>.git`. The node never deletes quarantined directories itself.

## GitDBRepoReplicasLost

**Meaning.** At least one repo has no healthy replica left that is on disk and on a node that isn't dead. Each node checks every `replica_check_interval` (1m) that the repos PostgreSQL says it holds are in its data directory, and stamps `replicas.lost_at` on the missing ones. The repo's only copy is now its backups. Pushes to it fail ("temporarily unable to replicate") and reads fail.

**Look at.** Which repos, and since when:

```sql
SELECT p.path, rp.node_id, rp.lost_at, n.state
  FROM replicas rp JOIN repos p ON p.id = rp.repo_id JOIN nodes n ON n.id = rp.node_id
 WHERE rp.state <> 'removing' AND (rp.lost_at IS NOT NULL OR n.state = 'dead')
 ORDER BY p.path, rp.node_id;
```

`gitdb_node_replicas_missing` shows which nodes found replicas missing. Many repos on one node at once points at that node's disk or mount ([Disk loss](disk-loss.md)). The same repo missing on every node points at something that deleted it.

**Act.**
- First, make sure nothing is still deleting: stop the process or person removing repo directories, and check the nodes' mounts.
- Restore each repo from its backups: `gitdb-admin restore <repo> --rebuild --prune-newer-refs` ([Backup and restore](backup-restore.md)). Pushes made after the last backup are lost; `ref_log` names them and their pushers, who can push again from their clones.
- The alert clears once the rebuild commits (it clears the stamps on the rebuilt replicas).

A single lost replica, where other replicas of the repo are still on disk, doesn't fire this alert. It shows in `gitdb_node_replicas_missing`. `gitdb-admin check --full` reports it under I1. Heal does not yet repair it on its own.

## GitDBDeletedRepoPurgeStuck

**Means.** Repos deleted longer than `delete_grace` ago, or deleted with `--now`, still have replicas on nodes that aren't dead after an hour (M6.D1). The `purge-deleted` loop retries them every minute, so one node it can't reach, or a `DeleteRepo` failing on it, keeps them counted. Their bytes stay on that disk past the published retention.

**Look.** The reconciler's log names the repo and node of each failed purge. Which repos and where:

```sql
SELECT p.id, p.path, p.deleted_at, p.purge_started_at, rp.node_id, n.state
  FROM repos p JOIN replicas rp ON rp.repo_id = p.id JOIN nodes n ON n.id = rp.node_id
 WHERE p.deleted_at IS NOT NULL AND (p.purge_now OR p.purge_started_at IS NOT NULL) AND n.state <> 'dead'
 ORDER BY p.deleted_at, rp.node_id;
```

**Act.**
- A node that is down but will come back: nothing to do; the purge finishes when it returns.
- A node that won't come back: mark it dead ([Nodes, routers and the reconciler](nodes-and-routers.md)). Its rows go with the last live replica's purge, and its disk is retired as [Disk encryption](disk-encryption.md) describes.
- A `DeleteRepo` that fails on a live node: check the node's log and the repo directory's permissions, then let the next pass retry.

`gitdb_repos_deleted_pending{state="grace"}` is the count still restorable, for the record; it doesn't alert.

## GitDBReplicasBehind

**Meaning.** A replica has been missing a committed generation for over 10 minutes. Heal normally catches a replica up within seconds of `heal_after`.

**Look at.** The heal errors (`gitdb_reconciler_heals_total{result!="ok"}`) and the reconciler's logs for the repo and node ids. Check whether the node is up and has disk space.

**Act.** Fix what heal reports: a full disk, an unreachable sibling, or a node that refuses its mTLS identity. If one replica is beyond repair, drain its node or mark it dead, and the reconciler replaces it.

## GitDBReposMisplaced

**Meaning.** For over an hour, some repos have had two replicas on one host (`domain="host"`), or spanned fewer zones than they could (`domain="zone"`). A push is acknowledged once the write quorum of replicas has it, so if those replicas are the quorum, losing that host or zone loses the push. The reconciler moves a misplaced replica as soon as a node on another host or zone has room for it ([design §7, Placement](../design.md)); this alert means there is none.

**Look at.** Each node's failure domain, and which repos share one:

```sql
SELECT id, state, zone, host FROM nodes ORDER BY zone, host, id;
SELECT p.path, array_agg(n.id || '@' || n.zone || '/' || n.host ORDER BY n.id)
  FROM replicas r JOIN nodes n ON n.id = r.node_id AND n.state = 'active' JOIN repos p ON p.id = r.repo_id
 WHERE r.state <> 'removing' AND p.deleted_at IS NULL
 GROUP BY p.path HAVING count(DISTINCT n.zone || '/' || coalesce(nullif(n.host, ''), n.id)) < count(*)
 LIMIT 20;
```

**Act.** Add nodes on more hosts (or zones) than the replication factor, or move nodes so no two share a host. Check the domains are right: an empty `host` counts as a host of its own, so nodes that share a machine but don't say so look spread. On Kubernetes, keep the chart's required anti-affinity ([Kubernetes](kubernetes.md)). `gitdb_reconciler_replicas_moved_total` counts the moves the reconciler makes once there is room.

## GitDBSingleReplicaRepos

**Meaning.** For over an hour, some repos have had only one healthy replica while the cluster has more than one active node. One disk holds each of them, so losing it loses every push since the repo's last backup. Single-node mode ([M5.S1](../milestones/m5-public-api.md)) has one replica per repo by design, so this alert waits for a second node. Severity is info: nothing has failed yet.

**Look at.** The repos, and the replication factor the reconciler runs with:

```sql
SELECT p.path, array_agg(r.node_id || ':' || r.state ORDER BY r.node_id)
  FROM repos p JOIN replicas r ON r.repo_id = p.id AND r.state <> 'removing'
 WHERE p.deleted_at IS NULL AND p.tier = 'hot'
 GROUP BY p.path
HAVING count(*) FILTER (WHERE r.state = 'healthy' AND r.lost_at IS NULL) = 1
 LIMIT 20;
```

**Act.** If the cluster is leaving single-node mode, check that the reconciler and the routers no longer set `profile: single-node` or `replication_factor: 1`. Once a minute the reconciler adds replicas to repos below `replication_factor`, up to the free nodes (`gitdb_reconciler_replicas_moved_total{reason="replication"}`), and healing seeds them. A repo it can't raise either has its replicas on a dead or draining node (the replacement loop handles that, see [GitDBReposBelowQuorum](#gitdbreposbelowquorum)), or the cluster has fewer active nodes than the replication factor: add nodes.

## GitDBBackupRPO

**Meaning.** Some pushed change has been in no backup for over twice `backup_interval`. Losing every replica of that repo now would lose more than the RPO.

**Look at.** The Reconciler dashboard: backup results by kind, KEK errors, and the `backup` loop's lag. Also check object storage reachability (F21) and the KEK store (F32).

**Act.** Restore access to the object store or the KEK store. Backups catch up by themselves, oldest first. If one repo keeps failing, its `backup_jobs` row has `last_error`. See [Backup and restore](backup-restore.md).

## GitDBRestoreTestFailed

**Meaning.** The daily restore test of a sampled backup failed. The bundle may be corrupt or undecryptable, or the restore path may be broken.

**Look at.** The reconciler's log for `restore test`, with the repo, generation and error.

**Act.** Treat it as a backup failure until it is explained. Restore the same backup by hand with `gitdb-admin restore <id> --dry-run`, then for real into a scratch repo. If the bundle is bad, force a fresh full backup of that repo. See [Backup and restore](backup-restore.md).

## GitDBKEKErrors

**Meaning.** The KEK store (OpenBao/Vault Transit, KMS, or file) is failing. Backups and restores wait. The push and read paths are unaffected (F32).

**Act.** Check the KEK store's health and the reconciler's credentials for it. If backups are falling behind, GitDBBackupRPO follows.

## GitDBReadFreshnessViolations

**Meaning.** A read waited `read_wait` and still found no replica at the repo's generation, so a client was served refs older than its last push (design §6).

**Act.** Look for replicas behind, nodes down, or slow applies. This usually comes with GitDBReplicasBehind or a node problem, so fix that first.

## GitDBAdmissionErrors

**Meaning.** Routers refuse new pushes because `tee_buffer_budget` stays exhausted past `admission_wait`. Either replicas are slow to accept tee chunks, or a burst of large pushes arrived.

**Look at.** The Write path dashboard: tee buffer in use, admission wait, and prepare p99. Also the Nodes dashboard's prepare queue depth.

**Act.** If one node is slow, drain it. If load is simply high, add routers or raise `tee_buffer_budget`. A rejected push fails with a "retry later" error, so nothing is lost; the user pushes again.

## GitDBPushFailures

**Meaning.** Over 5% of pushes fail for server-side reasons (no quorum, prepare, promote, commit, or hooks unavailable). Client errors such as bad packs and rejected hooks don't count.

**Act.** Check the Write path dashboard for the failing outcome, then the matching alert: quorum, nodes, or PostgreSQL.

## GitDBNodeHeartbeatStale

**Meaning.** A node hasn't written a heartbeat for over `heartbeat_ttl`. Routers and the reconciler treat it as down, so it counts toward neither quorum nor reads.

**Act.** Check that the process is running, its PostgreSQL connectivity, and its logs. Once its last heartbeat is older than `heartbeat_ttl` + `dead_after` (about 15.5m by default), the reconciler marks it dead and re-replicates.

## GitDBNodeDead

**Meaning.** A node is marked dead. The reconciler is replacing its replicas. A dead node can't rejoin under its id.

**Act.** Watch the replicas-placed rate until GitDBReposBelowQuorum is clear. Decommission the machine, or wipe it and add it back under a new id.

## GitDBNodeIdentityViolation

**Meaning.** A node tried to change replicas rows that belong to another node, and row-level security refused it (F35). Either a node's database login is misassigned, or a credential is being misused.

**Act.** Treat it as a security incident. Find the instance from the alert, compare its `node_id` and database login, and rotate that login's credentials.

## GitDBMaintenanceBacklog

**Meaning.** Replicas have been overdue for weekly maintenance for a day. Repack and prune are falling behind, so disk use and read latency will grow.

**Act.** Check the `maintenance` loop's errors and the nodes' `maint_workers_per_disk`. See [Repository maintenance](maintenance.md).

## GitDBNoReconcilerLeader

**Meaning.** No reconciler holds the advisory lock. Healing, placement, backups, erasure and expiry have stopped. Pushes and reads continue.

**Act.** Start a reconciler, or find out why the running ones can't reach PostgreSQL. Any instance takes the lock once one can.

## GitDBReconcilerLoopStale

**Meaning.** One reconciler loop hasn't finished a pass without error for 3 hours.

**Act.** Read the reconciler's logs for that loop's error. The Reconciler dashboard shows its error rate and duration.

## GitDBPGReplicationLag

**Meaning.** A PostgreSQL standby is more than 30s behind in replay. A failover now loses the ref updates it hasn't replayed. Their packs are still on the nodes, and the [PITR](pg-pitr.md) procedure reconciles them.

**Act.** Check the standby's I/O and network. With Patroni, `patronictl list` shows the lag.

## GitDBPGNoStandby

**Meaning.** The primary has no streaming standby, so losing it loses PostgreSQL until a restore.

**Act.** Bring a standby back (with Patroni, reinitialise it). Until then the backups and WAL archive are the only copy. See [PostgreSQL PITR](pg-pitr.md).

## GitDBPGWALArchiveStale

**Meaning.** PostgreSQL hasn't archived a WAL segment for over 15 minutes, or its `archive_command` is failing (GitDBPGWALArchiveFailing). A point-in-time recovery could only reach the last archived segment.

**Look at.** `pg_stat_archiver` on the primary (`last_failed_wal`, `last_failed_time`), and the PostgreSQL log for WAL-G's error. Also check the object store and the WAL-G key.

**Act.** Fix the archive target. PostgreSQL retries and catches up by itself, keeping unarchived WAL until then, so watch the primary's disk. Make sure `archive_timeout` is well under 15m, or a quiet cluster fires this alert. See [PostgreSQL PITR](pg-pitr.md).

## GitDBCertExpiringSoon

**Meaning.** A certificate a service loads (its mTLS certificate, the CA bundle, or the router's HTTPS certificate) expires soon. GitDBCertExpired covers one that expires within two days, has already expired, or can't be read.

**Act.** The issuer (an OpenBao agent, cert-manager) should have renewed it: check that it is running and can reach the CA. Otherwise issue a new certificate and replace the files. Services reload them within seconds, without a restart (M4.X1); the metric reads the files on every scrape, so the alert clears as soon as they change. If it doesn't clear, see GitDBTLSReloadFailing. When rotating the CA, follow [the three passes](keys-and-certificates.md#the-cluster-ca).

## GitDBTLSReloadFailing

**Meaning.** A service noticed that its certificate, key or CA bundle changed on disk but couldn't load the new files: a certificate without its matching key, a bad PEM block, a file it can't read. It keeps the previous certificate. The expiry alerts read the files, not what the service holds, so they won't warn when that old certificate runs out.

**Act.** The service logs `could not be loaded; keeping the previous certificate` with the error. Fix the files (cert and key from the same issuance; for a combined file, certificate then key). The next change is picked up within 5 seconds and `gitdb_tls_reloads_total{outcome="ok"}` counts it. A restart also loads the files, but fails to start if they're still bad.

## GitDBRPCRefused

**Meaning.** A node refused calls because the caller's certificate names a role that may not make them (`PermissionDenied`), or names no GitDB identity (`Unauthenticated`). Routers may call only the push, read and admin-API RPCs, the reconciler the maintenance, backup and erasure ones, nodes only `InternalFetch` for themselves ([design §10.2](../design.md#102-transport)). Healthy services never trigger it.

**Act.** Treat it as a security incident until shown otherwise. The alert names the node and the method. Find the caller in that node's log (`may not call`, with the caller's identity) and check the certificate it presents: a certificate issued with the wrong `spiffe://` URI is a misconfiguration; a correct identity calling an RPC its role doesn't use means the service is compromised or running unexpected code. Revoke its certificate (remove it from the issuer, or rotate the CA if the issuer can't revoke) and rotate its other credentials.

## GitDBOpenSecretFindings

**Meaning.** Secret findings have been open or bypassed for a day.

**Act.** Triage them as [Secret scanning](secret-scanning.md) describes: rotate the credential, then resolve the finding or mark it a false positive.
