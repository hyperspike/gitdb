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
| GitDBReplicasBehind | a replica has been behind for over 10m (the age of the first commit it lacks), for 5m | warning |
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
| Repos below Q | `gitdb_repos_below_quorum` | reconciler |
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
| Certificates | `gitdb_tls_cert_expiry_timestamp_seconds{cert}` | every service |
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
