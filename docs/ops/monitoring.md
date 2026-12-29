# Monitoring

Every service serves Prometheus metrics on `telemetry.metrics_addr` (`/metrics`), next to `/healthz` and `/readyz`. The alert rules are in `deploy/monitoring/alerts.yml` and the Grafana dashboards in `deploy/monitoring/dashboards/`. Each alert links to its entry in the [runbooks](runbooks.md).

**Setup.**

- Scrape every node, router and reconciler. Keep the `instance` label. The reconciler's cluster-wide gauges come only from the leader: followers export nothing for them, so the rules take `max` over instances.
- Grant `pg_read_all_stats` to the reconciler's login (`GRANT pg_read_all_stats TO gitdb_reconciler`), or the PostgreSQL standby lag isn't visible to it. Without the grant, `gitdb_pg_standbys` still counts the standbys, but `gitdb_pg_replication_lag_*` stays empty and the lag alert can't fire.
- Load `alerts.yml` into Prometheus and import the dashboards. They pick the datasource through a `datasource` variable.
- `make monitoring-check` runs `promtool check rules` and the rule unit tests in `alerts_test.yml`. `go test ./internal/telemetry` checks that every metric the rules and dashboards use is defined somewhere in the code, so a rename can't silently blind an alert.

In compose, `docker compose -f deploy/compose/docker-compose.yml --profile monitoring up -d` starts Prometheus on `127.0.0.1:9091` with these rules, and Grafana on `127.0.0.1:3000` (anonymous admin) with the dashboards provisioned.

## Alerts

| Alert | Fires when | Severity |
|---|---|---|
| GitDBReposBelowQuorum | a repo has fewer healthy replicas on live active nodes than the write quorum, for 2m | critical |
| GitDBRepoReplicasLost | a repo has no healthy replica left that is on disk and on a node that isn't dead, for 2m | critical |
| GitDBRepoQuarantined | a node holds repo directories made for another repo (another database, or an id reused after PITR), quarantined and never served | warning |
| GitDBReplicasBehind | a replica has been behind for over 10m (the age of the first commit it lacks), for 5m | warning |
| GitDBReposMisplaced | a repo has two replicas on one host, or spans fewer zones than it could, for 1h | warning |
| GitDBBackupRPO | a pushed change has been in no backup for over 2h (twice `backup_interval`), for 10m | critical |
| GitDBRestoreTestFailed | a daily restore test failed in the last day | critical |
| GitDBKEKErrors | the KEK store failed a get, wrap, unwrap, rotate or destroy, for 15m | warning |
| GitDBReadFreshnessViolations | a read was served stale after `read_wait` in the last 10m | warning |
| GitDBAdmissionErrors | routers refused pushes for lack of tee buffer, for 5m | warning |
| GitDBPushFailures | over 5% of pushes fail for server-side reasons, for 10m | warning |
| GitDBNodeHeartbeatStale | a node that isn't dead hasn't sent a heartbeat for over 30s (`heartbeat_ttl`), for 1m | warning |
| GitDBNodeDead | a node is marked dead | warning |
| GitDBNodeIdentityViolation | row-level security refused a node writing as another node (F35) | critical |
| GitDBMaintenanceBacklog | replicas have been overdue for weekly maintenance for a day | warning |
| GitDBNoReconcilerLeader | no reconciler holds the advisory lock, for 2m | critical |
| GitDBReconcilerLoopStale | a reconciler loop hasn't succeeded in 3h | warning |
| GitDBPGReplicationLag | a PostgreSQL standby's replay lag is over 30s, for 5m | warning |
| GitDBPGNoStandby | the primary has no streaming standby, for 5m | critical |
| GitDBPGWALArchiveStale | PostgreSQL hasn't archived a WAL segment for 15m, for 5m | critical |
| GitDBPGWALArchiveFailing | `archive_command` failed in the last 15m, for 15m | warning |
| GitDBCertExpiringSoon | an mTLS, CA or HTTPS certificate expires within 14 days | warning |
| GitDBCertExpired | a certificate expires within 2 days, has expired, or can't be read | critical |
| GitDBTLSReloadFailing | a service couldn't load rewritten TLS files in the last 15m and kept its old certificate | warning |
| GitDBRPCRefused | a node refused an RPC because of the caller's role or identity in the last 10m (M4.X1) | critical |
| GitDBOpenSecretFindings | secret findings have been open or bypassed for a day | info |

SSH host keys don't expire (design §10.3), so there's no alert for them. Rotate them as the [runbooks](runbooks.md) describe.

## Metrics

Here are the key metrics of design §13 and the names they export under. All carry ids only, never repo paths or ref names (§11.6). The integration test `TestMetricsLintAndPresence` checks that each service exports them, that they pass `promlint`, and that no label could hold a path.

| Design §13 | Metric | From |
|---|---|---|
| Push latency by phase | `gitdb_push_phase_seconds{phase}` | router |
| Pushes by outcome | `gitdb_pushes_total{outcome}` | router |
| Replicas behind (count, age) | `gitdb_replicas_behind`, `gitdb_replicas_behind_max_age_seconds` | reconciler |
| Reads served stale | `gitdb_read_freshness_violations_total` | router |
| Reads | `gitdb_reads_total{kind,outcome}`, `gitdb_read_seconds{kind}`, `gitdb_read_replica_retries_total` | router |
| Public git API (M5) | `gitdb_api_requests_total{method,code}`, `gitdb_api_seconds{method}`, `gitdb_api_replica_retries_total`, `gitdb_api_event_streams` | router |
| Repos below Q | `gitdb_repos_below_quorum` | reconciler |
| Repos lost (no replica on disk) | `gitdb_repos_lost` | reconciler |
| Repos with replicas sharing a host or short of a zone | `gitdb_repos_misplaced{domain}`, `gitdb_reconciler_replicas_moved_total{reason="spread"}` | reconciler |
| Replicas moved off full nodes | `gitdb_reconciler_replicas_moved_total{reason="space"}` | reconciler |
| Repos with one healthy replica, and replicas added to reach `replication_factor` (M5.S1) | `gitdb_single_replica_repos`, `gitdb_reconciler_replicas_moved_total{reason="replication"}` | reconciler |
| Deleted repos kept inside `delete_grace`, and those past it not yet purged (M6.D1) | `gitdb_repos_deleted_pending{state="grace"\|"purging"}` | reconciler |
| Replicas missing from a node's disk | `gitdb_node_replicas_missing` | node |
| Quarantine bytes | `gitdb_node_quarantine_bytes` | node |
| Maintenance queue depth | `gitdb_maintenance_due_replicas` | reconciler |
| Backup age (RPO) | `gitdb_backup_oldest_unbacked_seconds`, `gitdb_backup_overdue_repos` | reconciler |
| Restore-test failures | `gitdb_restore_tests_total{result}` | reconciler |
| Tee buffer and admission | `gitdb_tee_buffer_bytes_in_use`, `gitdb_tee_admissions_total`, `gitdb_tee_admission_rejections_total`, `gitdb_tee_admission_wait_seconds_total` | router |
| Node bulk-queue depth | `gitdb_node_prepare_queue_depth`, `gitdb_node_upload_packs_active` | node |
| Control-RPC latency split by bulk in flight | `gitdb_grpc_server_control_duration_seconds{bulk_in_flight}`, `gitdb_grpc_server_bulk_streams` | node |
| Secret scan duration, skips, findings | `gitdb_secret_scan_seconds`, `gitdb_secret_scan_skips_total{reason}`, `gitdb_secret_scan_findings_total`, `gitdb_secret_findings{state}` | node, reconciler |
| KEK wrap/unwrap errors | `gitdb_kek_errors_total{op}` | reconciler |
| Heartbeats | `gitdb_node_heartbeat_age_seconds{node_id}`, `gitdb_nodes{state}` | reconciler |
| PostgreSQL replication | `gitdb_pg_standbys`, `gitdb_pg_replication_lag_seconds{standby}`, `gitdb_pg_replication_lag_bytes{standby}` | reconciler |
| WAL archiving (PITR) | `gitdb_pg_wal_archive_age_seconds`, `gitdb_pg_wal_archive_failed_count` | reconciler |
| Certificates | `gitdb_tls_cert_expiry_timestamp_seconds{cert}`, `gitdb_tls_reloads_total{cert,outcome}` | every service |
| Refused RPCs | `gitdb_grpc_server_calls_total{code="PermissionDenied"}` (and `Unauthenticated`), by `method` | node |
| Auth cache | `gitdb_authn_cache_{hits,misses}_total`, `gitdb_authz_cache_{hits,misses}_total` | router |
| Rehydrations | not yet: archiving and rehydration aren't built | |

The reconciler's `status` loop computes the cluster-wide gauges from PostgreSQL every 15s. Their ages use PostgreSQL's clock, as heartbeats and commit times do.

## Dashboards

| Dashboard | Shows |
|---|---|
| Overview | the inputs to every critical alert, push and read rates, and latency |
| Write path | push outcomes, p50 and p99 by phase, tee buffer and admission, secret scan |
| Read path | reads by kind and outcome, latency, stale reads, replica retries, breakers, SSH sessions |
| Nodes | heartbeat age, prepare queue, upload-packs, quarantine, and control-RPC p99 with and without bulk in flight |
| Reconciler | loop lag, errors and duration; heals, placement, maintenance, backups, restore tests, KEK errors, erasure |
| Identity | token and role cache hit rates, invalidations, SSH auth failures, revoked leaked credentials, certificate expiry |

## Traces

Every service exports OpenTelemetry spans over OTLP/gRPC to `telemetry.otlp_endpoint` (`host:port`; empty, the default, turns tracing off; `telemetry.otlp_insecure` skips TLS for a collector on localhost). Trace context travels in the W3C `traceparent` across the gRPC hop, so one push is one trace:

```
git.push                      router; repo_id, org_id, txid, commands, accepted, rejected
├─ push.admit                 ref rules, refs and replicas read under read_wait
│  └─ pg <query>              every PostgreSQL query is a span, named by its sqlc name
├─ push.prepare               pack bytes, prepared, replicas
│  └─ …/BulkService/Prepare   one server span on each node
├─ push.hooks                 RunHooks on the first prepared node
├─ push.secret_verdict
├─ push.promote               Promote on each prepared node, then MarkPromoted
├─ push.commit                the commit transaction; generation
│  └─ pg <query>
└─ push.apply                 Apply on each promoted node, and the node's own PostgreSQL reads
```

Reads are `git.upload-pack` spans (kind, node, generation, bytes in and out, outcome), one per exchange.

**Sampling.** `telemetry.trace_sample_ratio` (default 0.1) is the share of traces a service starts itself. A span with a parent follows the parent, so a push the router samples is sampled on every node and in PostgreSQL too, and a push it drops costs the nodes nothing. A PostgreSQL query outside a sampled trace (the reconciler's loops, heartbeats) gets no span.

**What spans carry.** Ids, counts and outcomes only: no repo path, ref name, SQL text, query arguments or PostgreSQL error message (design §11.6). A failed query records only its SQLSTATE. `TestPushTrace` pushes to a branch and checks the trace's shape, and that no span or event attribute holds the path or the ref name. A trace backend is therefore Internal, like the metrics.

In compose, start the monitoring profile with `GITDB_OTLP_ENDPOINT=jaeger:4317`. Jaeger's UI is on `127.0.0.1:16686`, and Grafana has it as a datasource. Compose samples every trace (`GITDB_TRACE_SAMPLE_RATIO`, default 1 there).

## Access logs

Each router writes one JSON record per read exchange, that is per upload-pack advertisement or fetch over HTTP, and per protocol v2 command over SSH (a v0 SSH session is one record), to `access_log`:

```json
{"time":"…","level":"INFO","msg":"read","service":"gitdb-router","instance":"router1","log":"access",
 "transport":"http","op":"fetch","org_id":3,"node":"node2","generation":41,"bytes_in":312,"bytes_out":48211,
 "duration_ms":18.4,"outcome":"ok","principal_id":17,"principal_kind":"user","credential_id":52,
 "auth_method":"token","client_addr":"203.0.113.7","trace_id":"4bf9…","repo_id":9}
```

- `access_log` is `stdout` (the default), `stderr`, a file path, or `off`. The service log goes to stderr, so the default keeps the two apart. A file is opened for append with mode 0600, and the router refuses one readable by group or others. Rotate it with `copytruncate`.
- Access logs are **Confidential** (design §11.6): they tie principals to the repos they read. The service log and metrics are Internal. Ship them to a separate index, keep them `access_log_retention` (90d by default, open question 7), and let the shipper delete older ones. GitDB doesn't prune them. Each record has `log: access` so a pipeline that merges stdout and stderr can still route them.
- Principals and repos appear by id, never by name or path. An anonymous read of a `public_read` repo has `anonymous: true` and no principal fields. Erasing a principal (B5) therefore leaves only an id that no longer resolves.
- `client_addr` is the client's address as the router saw it, without the port. It is only the client's own address when the front door keeps it (design §10.3, requirement 3: DSR on Kubernetes with Cilium). Behind a proxy that doesn't, it is the proxy's. A client address is personal data, which is one more reason these logs are Confidential.
- `trace_id` is present when the read was sampled, to join the record to its trace.
- Pushes aren't in the access log. They are in `ref_log` (principal, credential and auth method of every committed push) and in traces.

### Git access records (M5.E2)

The same exchanges also go to the `git_access` table, with the refusals the access log doesn't have: requests refused at the git front door, and pushes with a ref refused. `EventService.StreamGitAccess` streams them and `ListGitAccess` lists them, for org and site admins.

- An anonymous request over HTTPS answered with a challenge is held for `git_access_challenge_hold` (router, default 30s) and recorded, reason `anonymous`, only if no request with credentials follows from the same address for the same path. That is a probe; git's own retry isn't. A retry that reaches another router counts as a probe there. At most 10,000 are held; a full table writes the oldest early, and a drain writes all of them.
- `git_access` (router, default on) turns them on; `git_access_retention` (reconciler, default 7d) is how long they are kept. The reconciler's `git-access-prune` loop deletes older ones every 10 minutes and counts them in `gitdb_git_access_pruned_total`.
- The router writes them in batches, at most each second, from a queue of 10,000. A fetch never waits for the write: a full queue drops records, and so does a failed write. Both count in `gitdb_git_access_dropped_total` (`reason` is `queue_full` or `write_failed`); `gitdb_git_access_written_total` counts the rest. Any drop means the audit trail has a hole: alert on a non-zero rate.
- Unlike the access log, records name the repo path (and the path asked for, when it didn't resolve), the refused ref, the client address and its user agent. The table is Confidential, like the access log.
