# PostgreSQL backups and point-in-time recovery

**What is backed up.** WAL-G archives every WAL segment to the bucket's `pg/` prefix as soon as it closes; `archive_timeout` (60s in compose) bounds how long a quiet segment stays open. It also takes a base backup every night on whichever member leads (`PG_BACKUP_EVERY`) and deletes those older than `pg_backup_retention` (30d) together with the WAL they need. Everything is encrypted client-side with libsodium (design §11.8), compressed first. The key is a 32-byte hex file (`WALG_LIBSODIUM_KEY_PATH`; `pg-backup.key` in compose). Production keeps it in OpenBao/Vault or KMS and gives WAL-G credentials limited to `pg/`.

Checks:

- `wal-g backup-list` lists the base backups.
- In `pg_stat_archiver`, `failed_count` must stay flat and `last_archived_time` must stay recent. The reconciler exports both (`gitdb_pg_wal_archive_failed_count`, `gitdb_pg_wal_archive_age_seconds`), and GitDBPGWALArchiveStale and GitDBPGWALArchiveFailing alert on them ([Monitoring](monitoring.md)).
- `TestPGBackupsEncrypted` (test/e2e) reads a WAL segment and a base-backup partition back from the bucket. It checks that neither is a compressed stream, a tar or a WAL page, and that both have about 8 bits of entropy per byte.

**Named restore points.** A forge with databases of its own (Hagane) restores them and gitdb to one moment by naming it in each. It calls `AdminService.CreateRestorePoint` as a site admin, every hour by default (and `GetWALArchive` to see when the point is archived); that runs `pg_create_restore_point(name)`, audits `restore_point.create`, and returns the point's LSN, timeline and WAL segment with `pg_stat_archiver`'s state, so the forge knows when the point is archived. Recovering to one is the runbook below with `recovery_target_name = '<name>'` in place of `recovery_target_time`. Migration 0045 grants `pg_create_restore_point` to `gitdb_owner` when the migrator is a superuser; otherwise it leaves a notice, and an operator runs `GRANT EXECUTE ON FUNCTION pg_catalog.pg_create_restore_point(text) TO gitdb_owner` in gitdb's database.

**When to recover to a point in time.** Only when PostgreSQL itself is wrong: a bad migration, a mistaken bulk change, or corruption that replicated to the standby. A lost member is Patroni's job (F12). A bad push to one repo is a repo restore (`gitdb-admin restore`, [backup-restore.md](backup-restore.md)), which keeps the rest of the cluster's history.

**The drill.** `make pg-pitr-test` runs the recovery below against the compose cluster, but into a throwaway container, so the cluster keeps running. It writes probe row 1, notes the time T and writes probe row 2. It then fetches the latest base backup and replays WAL to T, and checks that the recovered database has row 1 and not row 2.

## Failover (F12)

Patroni runs PostgreSQL with a synchronous standby (`synchronous_mode: true`, `synchronous_commit: on`), so an acknowledged commit is on both members. When the primary dies, Patroni promotes the standby. Every service reaches PostgreSQL through a multi-host DSN with `target_session_attrs=read-write`, and reconnects to the new primary by itself.

- **During it**, pushes in their commit step fail or wait. A router whose COMMIT failed reads the txn back and either carries on (it committed) or fences it to `aborted` (F5, F6, F7). Reads keep working from the replicas. Routers stay ready through blips shorter than `ready_pg_grace`. Past that, every router reports unready, which is correct: without PostgreSQL a router can't resolve repos.
- **Planned switchover**: run `patronictl switchover`, preferably outside peak push hours. It is the same event, shorter.
- **Afterwards**, reinitialise the old primary as a standby if Patroni hasn't (`patronictl reinit`). Until a standby is streaming, GitDBPGNoStandby fires and commits can't be acknowledged by two members. Run `gitdb-admin check` to confirm the invariants.
- **Drill**: `make failover` kills the primary under a push workload, then checks that no acknowledged push was lost.

## Runbook

1. **Stop writes.** Scale the routers to zero, or put the front door into maintenance. Stop the reconciler. Nodes may stay up; they act only when asked.
2. **Pick the target.** A time T (UTC) just before the damage. `wal-g backup-list` shows which base backups are old enough.
3. **Recover PostgreSQL** to T with Patroni's help:
   - `patronictl pause`, then stop PostgreSQL on every member.
   - On one member, move the data directory aside and run `wal-g backup-fetch <data_dir> LATEST`. Use the latest base backup taken before T, by name if LATEST is newer.
   - Touch `recovery.signal`, and set `restore_command = 'wal-g wal-fetch %f %p'`, `recovery_target_time = 'T'` and `recovery_target_action = 'promote'`.
   - Start it and wait until `pg_is_in_recovery()` is false. Recovery switches to a new timeline.
   - Remove the recovery settings. `patronictl remove` the old cluster state if the new timeline confuses it, then `patronictl resume`.
   - Re-create each standby from the new primary (`patronictl reinit`).
4. **Check PostgreSQL.** Run `gitdb-admin migrate status`; the schema must still be at the binaries' version. Look at a few `repos.generation` values.
5. **Bring the reconciler back, then resync the replicas.** PostgreSQL has gone back in time, but the replicas haven't. A replica PostgreSQL now calls current may hold refs from the lost history, and the invariant checker reports it as I2:

   ```sh
   gitdb-admin check --full      # I2-local-refs violations: replicas ahead of PostgreSQL
   gitdb-admin pitr-resync --dry-run
   gitdb-admin pitr-resync
   ```

   For each repo with a diverged replica, `pitr-resync` commits one new generation. That generation names the diverged refs at PostgreSQL's values, and `ref_log` records it under `system:restore` with a `repo.pitr_resync` audit row. Apply refuses it on a diverged replica, so the heal loop converges that replica to PostgreSQL's refs within `heal_after`. **Never set a generation back by hand.** Generations only move forward (I4), and the routers' read path depends on it.
6. **Check again.** When `gitdb-admin check --full` is clean, start the routers.
7. **What was lost.** Pushes after T are gone from PostgreSQL. Their objects are still on the nodes until pruned, and repo backups taken after T are still in the bucket: their keys carry a nonce, so new backups don't overwrite them. The `backups` rows for them were lost with the rest, so `gitdb-admin restore` doesn't see them. They can be fetched by key and decrypted with the org's KEK if the lost pushes matter.

Generations after the recovery are numbered again from the recovered one. Logs, metrics and the old bundles may show the same generation number for two different states. The timeline (from `pg_control`) says which one.
