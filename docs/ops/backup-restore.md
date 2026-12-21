# Backups and restore

**What is backed up.** Every repo whose refs changed gets an encrypted git bundle in the object store at most once per `backup_interval` (1h). The first bundle is full, and so is one every `backup_full_interval` (7d) or after 24 incrementals. The others are incrementals on top of the previous bundle. Bundles live under `repos/<id>/backups/`, each with a `.manifest.json` that is uploaded last. Manifests name no refs. Each bundle has its own data key, wrapped by its org's KEK (design §9.2, §11.8). PostgreSQL holds the bookkeeping: `backups` (wrapped keys, tips), `backup_jobs` (leases, failures) and `org_keks`.

**Settings.** Backups need both of these. Without either, they are off and the reconciler logs a warning at start.

| Service | Settings |
|---|---|
| node | `object_store.endpoint`, `object_store.region`, `object_store.bucket`, `object_store.access_key`, `object_store.secret_key_file` (credentials that can only put under `repos/` and `pools/`) |
| reconciler | the same `object_store.*` (read and delete credentials), `kek_store` (`file:<dir>`, `transit:<url>[#mount]` or `kms:<region>[#alias-prefix]`), and `kek_token_file` for Transit |

`kek_rotation` (90d) rotates each org's KEK and re-wraps its `backups` rows.

**Retention.** `backup_retention` (30d) applies to every repo:

- **What is kept.** The restore points inside retention, meaning every bundle made after the cutoff plus the last one made at or before it. So is every chain those points need.
- **What goes.** The `backup-expire` loop (hourly) deletes the bundles older than the last full at or before the cutoff: each object, its manifest, then its row.
- **Consolidating full.** A repo whose chain ends in incrementals on a full older than `backup_full_interval` gets a new full even without a push, so its old chain can expire. This is what makes a history rewrite leave the bucket ([erasure.md](erasure.md)).
- **Deleted repos.** A repo deleted for longer than `backup_retention` loses all its bundles. Until `delete_grace` (30d, at most `backup_retention`) has passed, a deleted repo's replicas are kept and it comes back whole with `gitdb repo deleted <org>` and `gitdb repo restore <org> <id> [--name <name>]`. `gitdb repo delete --now` skips the grace. After the grace, the backups are the only way back.

Set the bucket's object lock to the same retention.

**Setting the bucket up**, once, with the reconciler's credentials:

```sh
gitdb-admin bucket init --retention 30d --node-principal arn:aws:iam::…:role/gitdb-node
```

This turns on versioning and compliance-mode object lock, and installs a bucket policy under which the node principal can only put (and finish or abort multipart uploads) under `repos/` and `pools/`. The node can't read, list or delete, and even the reconciler can't remove a version before its retention ends (F23). It replaces any bucket policy already there. Also add a lifecycle rule that aborts incomplete multipart uploads after a day. A backup that dies after its bundle but before its manifest leaves an orphan, which readers ignore. The backup loop deletes it on its next pass (F17, `gitdb_backup_orphans_deleted_total`).

**Watching it.**

- `gitdb_backup_oldest_unbacked_seconds` is the age of the oldest pushed change that is in no backup. This is the RPO alert: page when it passes about twice `backup_interval`.
- `gitdb_backup_overdue_repos` counts repos in that state.
- `gitdb_backups_total{kind,result}` counts bundles, and `gitdb_backup_bytes_total` their bytes.
- A failing repo backs off up to an hour. `backup_jobs.last_error` says why.
- When the KEK store is down (F32), backups wait and pushes carry on.
- `gitdb_restore_tests_total{result="failed"}` must stay at zero. Every day the reconciler restores the latest backup of 1% of repos (at least 20) into a scratch repo on a node. There it runs `git fsck --connectivity-only`, compares the refs with `ref_log` at the backup's generation, and stamps `backups.verified_at`.

**Restoring a repo.** A restore is a push. The backup's refs are committed as a new generation, so clients and replicas move forward to them (I4). `ref_log` records it under the `system:restore` principal with `auth_method = 'restore'`, and `audit_log` gets a `repo.restore` row. The reconciler does the work: it unwraps each bundle's key and gives nodes short-lived download URLs. `gitdb-admin` only plans the restore and queues it:

```sh
export GITDB_ADMIN_DSN='postgres://gitdb_reconciler@…'
gitdb-admin restore acme/api --dry-run                       # the latest backup
gitdb-admin restore acme/api --generation 4180               # the latest backup at or before 4180
gitdb-admin restore acme/api --time 2026-12-12T09:00:00Z     # … at or before that time
```

The plan lists every ref it will create, update or delete. Refs created after the backup would be deleted, so the tool stops and lists them; rerun with `--prune-newer-refs` to go ahead. Pushes may land while a restore runs. In that case the restore's compare-and-swap fails, and the reconciler retries up to three times before it gives up. Only one restore of a repo can be queued at a time. `--no-wait` queues it and exits; `restore_jobs` holds the outcome.

Restores land on backup points only. Pushes after the last backup are not in any bundle, though `ref_log` still says which refs they moved.

**Restoring a repo whose replicas are all lost.** When every replica of a repo is gone (alert GitDBRepoReplicasLost: its directory is missing on every node that holds it; or the I1 checker reporting objects no replica has), add `--rebuild`:

```sh
gitdb-admin check --full                                     # I1 names the repo
gitdb-admin restore acme/api --rebuild --prune-newer-refs    # the latest backup
```

The reconciler stages the chain into a fresh repo on each of the repo's replicas, and promoting it there also sets the replica's refs to the backup's. The commit is a forward generation that names every ref of the backup, so each rebuilt replica applies it, and one that missed the rebuild is healed from the others. The pushes after the backup are lost: `ref_log` names them, and their pushers can push again from their clones (design §9.2, RPO). Refs created after the backup name objects nothing holds, so `--prune-newer-refs` is needed whenever there are any. A replica that still has other refs isn't lost; it refuses the rebuild and should be healed instead. Measured RTO in the game-day rehearsal: [gameday-2026-12-13.md](../gameday-2026-12-13.md).

**Crypto-shredding.** Destroying an org's KEK makes every bundle of that org unreadable for good: restores and restore tests of its repos fail with a KEK error, and other orgs are untouched. Org erasure (`gitdb-admin org erase`, [erasure.md](erasure.md)) does this. Never destroy a KEK by hand for any other reason.

PostgreSQL's own backups and point-in-time recovery are in [pg-pitr.md](pg-pitr.md).

**Not yet.** Restoring a deleted repo into a new row is still open. The production object-store provider is open question 5; compose runs versitygw set up by `bucket init`.
