# M4 — Production readiness

Status: **In progress** — B1–B5 code-complete 2026-12-12 against compose versitygw, with write-only node credentials and object lock enforced there (open question 5, the production provider, still open; restoring a deleted repo moved to [M6.D1](m6-forge-followups.md#m6d1-restoring-deleted-repos)). O1 and O2 code-complete 2026-12-12 (metrics, 21 alerts, six dashboards, runbooks, router drain); O3 code-complete 2026-12-13 (push traces router → nodes → PG, read access logs); X1 and X2 code-complete 2026-12-13 (role identities checked per RPC, certificates rotating without restarts and issued by OpenBao in compose, secret files checked; threat model, fuzzing, dependency audit); G1 rehearsed on compose 2026-12-13 (all six scenarios pass; restore with every replica lost built; the game day on hardware still open); D1 built 2026-12-13 for Kubernetes with Cilium and rehearsed on minikube (drains under long clones lose nothing; two router drain bugs fixed); D2 done 2026-12-14 (F28 in testcluster, F27 on minikube); K1 done 2026-12-14 (Kubernetes only: Helm chart and gitdb-operator rehearsed on minikube, signed multi-arch images with SBOMs and a FIPS variant, LUKS2 and Clevis provisioning; replicas placed by zone and host; full nodes rebalanced for space; gitdb-operator refactored to kubebuilder conventions with per-NodeSet PostgreSQL logins, envtest and an OLM bundle and catalog 2027-01-01, [docs/operator.md](../operator.md)) · Plan: [plan.md §5](../plan.md#m4--production-readiness) · Previous: [M3](m3-protocol-identity-maintenance.md) · Next: [M5](m5-public-api.md)

**Goal:** something an operator can deploy, watch, back up, restore and upgrade, on the target chosen in open question 6.

**Gates:** open question 5 (object storage provider) must be settled before M4.B1. Open question 6 (deployment target) must be settled before M4.D1 and M4.K1. Until then, the work uses the compose object store (versitygw) and builds both front-door variants only as far as compose allows.

---

## Work items

### Backups and restore

#### M4.B1 Repo backups

**Deps:** M3, open question 5

- The reconciler schedules a backup for each repo every `backup_interval` if the repo changed, and a full bundle every `backup_full_interval` (design §9.2). The node does the work: from a current replica, take the lock briefly, read the tips, release the lock, run `git bundle create` (an incremental passes the previous tips as `^<oid>`), encrypt it client-side as a chunked AES-256-GCM stream under a fresh DEK, wrapped by the org's KEK, with `org_id ‖ repo_id ‖ generation ‖ kind` as associated data (design §11.8). Then upload to `repos/<repo_id>/…` with a manifest written last, and insert the `backups` row with the wrapped DEK.
- `internal/keys` gets its OpenBao/Vault Transit backend (one named key per org, created on the org's first backup) and its AWS KMS backend for tenants that bring their own key. The reconciler rotates KEKs every `kek_rotation` and re-wraps the `backups` rows.
- Bucket layout, write-only node credentials, and object lock, as in design §9.1. Uploads are multipart with checksums, and the manifest acts as the commit marker (F17).
- Metrics: backup age for each repo (the RPO alert), bytes, and failures.

*As built (B1):* **Store and keys.** `internal/objstore` is a small `Store` (Put/Get/List/Delete) over aws-sdk-go-v2 S3 with path-style endpoints. Put sends one PutObject under the part size (16 MiB) and otherwise a multipart upload with a SHA-256 checksum per part, aborting on any failure, and returns the whole object's SHA-256 and size. `s3test` runs versitygw for tests, as compose does. `keys.OrgKEKs` has three backends chosen by `kek_store`: `file:<dir>` (compose and tests), `transit:<url>[#mount]` (OpenBao/Vault, an aes256-gcm96 key `gitdb-org-<id>` per org, wrapping with `associated_data`; destroy sets `deletion_allowed` and then deletes), and `kms:<region>[#prefix]` (a key per org under `alias/<prefix><id>`, the AAD carried as encryption context; rotation is KMS on-demand rotation, which KMS resolves on decrypt, so the version stays 1). The token for Transit comes from `kek_token_file` or `BAO_TOKEN`/`VAULT_TOKEN`. **Split of duties.** The reconciler holds the KEK and never touches git; the node holds the git data and never sees a KEK. Per bundle, the reconciler makes a DEK, seals the envelope header with the DEK wrapped under the org's KEK (`keys.Seal`, AAD `gitdb-bundle-v1‖org‖repo‖generation‖kind`), and sends the DEK and header in `Backup`, a new node RPC. **Node.** The node checks that its replica is at exactly the claimed generation under the repo lock (anything else is `ErrConflict`, and the reconciler retries a second later without counting a failure), reads the refs, and releases the lock. It then writes the v2 bundle header itself and streams `pack-objects --revs` behind it. An incremental lists the previous backup's tips, peeled to commits, as prerequisites and excludes them. Nothing is written to the repo, so no temporary refs exist (I2). The stream is encrypted with the DEK (`keys.EncryptWith`, the chunked GCM stream of §11.8) and uploaded to `repos/<id>/backups/<gen>-full.bundle` or `<gen>-incr-<base>.bundle`. The manifest (`<key>.manifest.json`: generation, kind, base, SHA-256, size, ref count; no ref names) is put last, as the commit marker. **Reconciler.** The `backup` loop runs each minute and drains the queue in batches of 4. A repo is due when its generation passed its last backup and that backup is `backup_interval` old (or it has none). The kind is full with no full bundle, one older than `backup_full_interval`, or 24 incrementals since. A current healthy replica on a live node must be available. Claims are leases in `backup_jobs` (lease = 2h bundle timeout), with exponential backoff to 1h on failure, so two reconcilers never take one repo. The `backups` row, with the tips (for the next incremental), wrapped DEK, KEK version and KEK ref, is inserted only after the upload. `org_keks` records each org's KEK. The `rotate-keks` loop rotates each org's KEK every `kek_rotation` and re-wraps the org's rows; bundle headers keep the wrapping they were written with, and the row's wrapping is the one restore uses. **Config.** Nodes and the reconciler take `object_store.{endpoint,region,bucket,access_key,secret_key_file}`. The reconciler takes `kek_store` and `kek_token_file`; with no `kek_store`, backups are off. The reconciler creates the bucket if it can, which is for compose; a production bucket exists already. Compose wires the `s3` service, bucket `gitdb-backups`, and a file KEK store on a volume. **Metrics:** `gitdb_backups_total{kind,result}`, `gitdb_backup_bytes_total`, `gitdb_backup_oldest_unbacked_seconds` (the age of the oldest change in no backup, from `ref_log` commit times: the RPO alert's input), `gitdb_backup_overdue_repos` (changes older than twice `backup_interval`), and `gitdb_kek_rotations_total`. **Tests:** `TestS3` (versitygw: single and multipart put, checksums, abort), `TestTransit` (OpenBao), `TestKMS` (a fake speaking the KMS JSON protocol), `TestFileOrgKEKs`, `TestSealEncryptWith`, and `TestBackup` in `internal/node` (git clones the decrypted full bundle and fetches the incremental, fsck passes, and no ref name is in the manifest or ciphertext). `TestBackups` in testcluster covers: a full bundle, then nothing until `backup_interval`, then one incremental covering two pushes; both decrypted from the bucket with the row's wrapping and checked with git; KEK rotation re-wrapping both rows, which still open; and F32 (the KEK store unreadable: pushes go on, the backup fails with backoff, the RPO gauge rises, and the backup lands once the store is back). On compose, an e2e run left about 190 repos, and one pass of the reconciler backed them all up. **Open:** write-only node credentials and object lock (§9.1) need the provider from open question 5. Compose nodes use versitygw's root credentials. F17 and F23 as fault rows are B4.

#### M4.B2 Restore and restore tests

**Deps:** M4.B1

- `gitdb-admin restore <repo> [--generation G | --time T]`:
  - download the chain and decrypt it (unwrap each DEK through the org's KEK);
  - `git bundle unbundle` into a scratch repo on a node;
  - push the restored refs as a **forward** push through the normal write path, so the generation moves forward and I4 holds (F24);
  - say when the push would delete refs created after the backup, and require `--prune-newer-refs` to go ahead.
- Restore tests: every day, sample `restore_test_sample` of repos, restore each into a scratch repo, run `git fsck`, compare the tips with `backups.generation`'s refs (from `ref_log`), and set `verified_at`. Failures alert.
- **Crypto-shred test:** destroy an org's KEK, then check that restore fails and that no bundle can be decrypted, while other orgs' restores still work.
- Restoring a repo whose three replicas are all gone: recreate the replicas from the bundle chain, then heal. This is the measured RTO in the game day.

*As built (B2):* **Restore is a push the reconciler runs.**
- `gitdb-admin restore <org/repo|id> [--generation G | --time T] [--prune-newer-refs] [--dry-run] [--no-wait]` runs as `gitdb_reconciler`. It resolves the target: a time maps to the last `ref_log` generation committed by then. It then picks the latest backup at or before the target and replays `ref_log` to that backup's generation for the refs.
- It prints every create, update and delete. If refs created after the backup would be deleted, it refuses without `--prune-newer-refs`. Otherwise it queues a `restore_jobs` row and waits for the outcome.
- Migration `0017_restore` adds:
  - `restore_jobs`, with one pending or running restore per repo;
  - a `system` principal kind, and `system:restore` with id −1;
  - `auth_method 'restore'`;
  - write access on `refs` for the reconciler.
- The reconciler's `restore` loop (every 5s) leases a job and builds the chain by walking `base_generation` back to a full bundle. It unwraps each DEK with the row's wrapping (current after any KEK rotation) and presigns a one-hour GET URL per bundle, so nodes need no read credentials (§9.1).
- It then follows a router's push step by step:
  1. a `txns` row (`router_id = 'reconciler'`);
  2. `Restore` (a new node RPC) on every current replica;
  3. Promote, with Q needed at each step;
  4. a commit that compare-and-swaps every ref at once, bumps the generation, writes `ref_log` and `audit_log` (`repo.restore`, ids only), and drops the repo's secret-scan baseline so the restored history is scanned again;
  5. Apply.
- On a failure before commit, it aborts the quarantines and the txn. A ref that moved meanwhile (`ErrRefsMoved`), an unavailable node or no quorum retries the job up to 3 times. Anything else fails it with the error on the row.
- **Node.** `Restore` downloads each bundle over the URL, decrypts it with the DEK under the bundle's AAD (another repo's bundle fails), reads the bundle header and indexes the pack into the txn's quarantine. There is one pack per bundle; `txRecord.Packs` holds the extra ones, and Promote moves all of them, tolerating a repeat after a partial move. The node then checks the connectivity of the last bundle's refs and returns them. The reconciler requires them to equal `ref_log` at the backup, or nothing commits.
- `Verify` instead unpacks into a scratch repo under `incoming/`, sets the refs, runs `git fsck --connectivity-only` and removes the scratch repo.
- **Restore tests.** The `restore-test` loop (hourly) picks the latest backup of each repo not verified in the last 24h: 1% of repos with backups, at least 20, oldest-verified first. It verifies each on a live replica, compares the refs with `ref_log`, and stamps `verified_at`.
- **Metrics:** `gitdb_restores_total{result}` and `gitdb_restore_tests_total{result}`; a failure is the alert.
- **Tests.**
  - `TestBackup` (node) now also covers: verify from served URLs, refusal of the wrong AAD, and a staged restore after a bad force-push that is promoted, committed and applied, plus a repeated `Restore` call.
  - `TestS3` covers presigned GETs.
  - `TestRestore` (testcluster) covers:
    - a bad force-push plus a tag delete plus a branch created after the backup;
    - the reconciler refusing without prune;
    - with prune, generation 6 under `system:restore`, a clone showing the backup's refs, and the invariant checker clean;
    - a second request refused while one is pending;
    - the restore test stamping `verified_at`;
    - **crypto-shred:** acme's KEK destroyed, then acme's restore fails on the KEK while another org's restore succeeds.
  - `gitdb-admin restore` was run against compose (plan, nothing to do, `--time` before any push, unknown repo).
- **Also fixed:** the I2 checker re-reads a mismatch twice, 250ms apart, before reporting it. A node moves its refs before recording `applied_generation`, which gave a false violation under load. `TestInvariantsOverRPC` now waits for every replica to apply.
- **Open:**
  - ~~restoring a repo whose replicas are all lost~~: done in G1 (`--rebuild`);
  - restoring a deleted repo into a new row;
  - a restore that lands between backup points (it restores the backup point at or before the target).
- Runbook: [docs/ops/backup-restore.md](../ops/backup-restore.md).

#### M4.B3 PostgreSQL backups

**Deps:** M2.P1

- pgBackRest (`repo-cipher-type=aes-256-cbc`) or WAL-G with libsodium, with continuous WAL archiving and nightly base backups to `pg/` (design §9.2, §11.8), retained for `pg_backup_retention`. A test reads a WAL segment and a base-backup file from the bucket and checks they are ciphertext.
- A tested point-in-time recovery runbook. Includes what to do afterwards: replicas that are now ahead of PG's generation must be detected (the invariant checker reports them) and healed back to PG's state through forward pushes of PG's refs, never by rewinding the generation.

*As built (B3):*
- **WAL-G rather than pgBackRest.** pgBackRest talks to S3 only over HTTPS; WAL-G works with the compose object store as it is and has the libsodium option the item names. WAL-G v3.0.10 (the Ubuntu 22.04 build, which runs on bookworm's glibc) is pinned by sha256 in the Patroni image.
- **Archiving and base backups.** `archive_command = 'gitdb-walg wal-push %p'` with `archive_timeout = 60s` archives every segment to `pg/`, compressed with lz4 and then encrypted under `pg-backup.key` (made by `scripts/dev-certs.sh`). `gitdb-pg-backup` runs beside Patroni on each member and acts only while that member leads (`/primary` on the Patroni API). It takes the first base backup at once and then one every `PG_BACKUP_EVERY` (1d), and deletes backups older than `PG_BACKUP_RETENTION` (30 days) along with the WAL they need. `gitdb-walg` wraps wal-g with the compose settings.
- **Ciphertext test.** `TestPGBackupsEncrypted` (e2e, every client image) reads a WAL segment and a base-backup partition from the bucket. Neither starts with an lz4, zstd or gzip magic, neither is a tar, and both measure 7.997–8.000 bits per byte.
- **PITR drill.** `make pg-pitr-test` (`scripts/pg-pitr-test.sh`) writes probe row 1, notes T, writes row 2 and switches WAL. In a throwaway container from the same image it fetches the latest base backup, replays to T and checks that only row 1 is there. The cluster is untouched. It passes on compose.
- **After a recovery.** The runbook is [docs/ops/pg-pitr.md](../ops/pg-pitr.md).
  - `gitdb-admin pitr-resync [--repo] [--dry-run]` (`internal/pitr`) dials the nodes like `check --full`. It compares every healthy replica at its repo's generation with PostgreSQL's refs.
  - For each repo that diverged, it commits generation G+1 naming the diverged refs at PostgreSQL's own values: old = new, or neither for a ref only the replicas have. It records this under `system:restore` with a `repo.pitr_resync` audit row.
  - Apply refuses that generation on a diverged replica, so the heal loop converges it to PostgreSQL's refs. `ref_log` stays exact both ways: replaying forward and walking back from the current refs give PostgreSQL's refs.
- **Backup keys carry a nonce** (`<gen>-full-<8 hex>.bundle`; design §9.1 updated). After a recovery, generations are numbered again from the recovered one, and a new backup must not overwrite a bundle of the lost history.
- **Test.** `TestPITRResync` (testcluster) pushes to generation 3, then rewinds the repo's rows in PostgreSQL to generation 1 as a recovery would. The checker reports 3 I2 violations, and `Find` names both refs on all three replicas. `Resync` commits generation 2, every replica heals to it, the checker is clean, the served refs are generation 1's, and the next push is generation 3.
- **Open:**
  - The runbook's full Patroni procedure (pause, fetch, recover, reinit) hasn't been rehearsed end to end; the drill covers the WAL-G recovery itself.
  - Production scheduling of base backups (a CronJob or timer on the primary) belongs to D1/K1.

#### M4.B5 Erasure procedures

**Deps:** M4.B1

- **Tenant erasure** in the reconciler (design §11.10): mark the org erased, delete its repos on every replica and drop their pool memberships, destroy the org KEK, and record the completion time of each step. A report shows the published windows against what actually happened.
- **Principal erasure:** `gitdb-admin principal erase <id>` sets the name to `erased-<id>`, sets `erased_at`, and deletes the principal's `oidc_identities` and `credentials`. A test checks that `audit_log`, `ref_log` and `secret_findings` keep only the surrogate id.
- **History-rewrite erasure:** a test that force-pushes a rewrite and checks the old objects are gone from every replica after `prune_grace` (fake clock), and from backups after retention.
- KEK-store snapshot retention is checked to be shorter than the published erasure window.

*As built (B5):* Runbook in [docs/ops/erasure.md](../ops/erasure.md). Migration 0018.
- **Principal erasure.** `gitdb-admin principal erase <id> --yes` calls `gitdb.erase_principal`, run as the migrator.
  - It renames the principal to `erased-<id>`, sets `erased_at` and `disabled_at`, and deletes its OIDC identities and credentials.
  - A personal org and its repo paths are renamed too, since they carry the login.
  - The credential foreign keys of `ref_log`, `audit_log` and `secret_findings` are now `ON DELETE SET NULL`. They are added `NOT VALID`: existing rows already satisfy them, and validating would scan fenced tables without an org context.
  - The system principal can't be erased.
  - `TestPrincipalErasure` (store) checks that the three history tables keep only the surrogate id, and that the login appears nowhere: principals, orgs, repo paths, audit targets, `ref_log` updates or OIDC subjects.
- **Tenant erasure.**
  - **The request.** `gitdb-admin org erase <org> --yes --by` calls `gitdb.request_org_erasure`. It closes everything in one transaction:
    - the org is marked erased;
    - repos are soft-deleted and renamed, so nothing is served from that moment;
    - service accounts are disabled and their credentials revoked;
    - memberships, teams and grants are deleted;
    - `org_erasures` gets the request.
  - **The `erasure` loop** in the reconciler then runs each step and records its time:
    - **Replicas.** A new node RPC `DeleteRepo` (rename aside, then remove, under the maintenance and repo locks) runs on every replica on a node that isn't dead; then the `replicas` rows go.
    - **Pools.** A new `DeletePool` RPC removes a pool that only the org used. A pool shared with another org's fork is synced without the erased members and repacked.
    - **Backups.** Every object under the repos' prefixes, then the `backups`, `backup_jobs` and `restore_jobs` rows.
    - **KEK.** `OrgKEKs.Destroy`, and `org_keks.destroyed_at` is set.
    - **Finish.** `gitdb.finish_org_erasure` renames the org `erased-org-<id>` and writes `org.erased`.
  - Each step is idempotent and retried every minute until it succeeds (`gitdb_org_erasures_total`, `org_erasures.last_error`).
  - `gitdb-admin org erasure <org>` prints each step's time against `erasure_window`, plus the date when PostgreSQL backups lose the org.
  - `TestOrgErasure` (testcluster) uses an org with a private fork pool and a fork shared with another org. It checks:
    - the repos are unreachable before any reconciler pass;
    - every repo directory, the private pool and acme's refs in the shared pool are gone from every node;
    - the other org's fork still clones and `check` is clean;
    - no acme object or row is left in the bucket or `backups`, while beta's bundles remain;
    - the KEK is gone, and an hour of backup passes doesn't re-create it;
    - the org is renamed, and both audit rows are present.
- **History-rewrite erasure needed bundle retention, which B1 hadn't built.**
  - `backup_retention` (30d) and a `backup-expire` loop delete the bundles no restore point inside retention needs: the object, its manifest, then the row. A repo deleted for longer than the retention loses every bundle (`gitdb_backups_expired_total`).
  - A chain that ends in incrementals on a full older than `backup_full_interval` gets a consolidating full even with no push, so the chain before it can expire.
  - `TestHistoryRewriteErasure` (testcluster) force-pushes away a commit. It checks that the commit is pruned from every replica after `prune_grace` and that the old chain leaves the bucket after retention. The test scales the bounds down (full 3h, retention 6h) because clockwork fires a 1s ticker once per fake second.
- **Bounds checked at start.** The reconciler refuses to start when `kek_snapshot_retention` (1d, the KEK store's declared snapshot retention) isn't shorter than `erasure_window` (7d), or when `kek_rotation` doesn't exceed `backup_retention`. Both settings are in design §13.
- **Deleted repos' bytes.** A `purge-deleted` loop now runs `DeleteRepo` on the replicas of repos deleted with `admin_delete_repo`, then drops their rows; the repo row stays for audit (`TestPurgeDeletedRepo`; since M6.D1, after `delete_grace`, in `TestDeleteGrace`).
- **Open.**
  - A shared cross-org pool keeps the erased org's unshared objects as cruft for `prune_grace` (14d), longer than `erasure_window`. Pruning sooner would race the other members' pushes (F15).
  - Replicas left `removing` after a drain or replacement still keep their data. Purging them needs a grace period that the drain tests can observe.

#### M4.B4 Fault rows

F32 (KEK store unavailable: backups wait, the hot path is unaffected), F17, F21 (object store blackholed: the hot path is unaffected and the RPO alert fires), F23 (node credentials can't delete, and object lock holds) and F24.

*As built (B4):* Tests are in `internal/testcluster/m4faults_integration_test.go` unless named otherwise.
- **F17.** A new failpoint, `node/backup-before-manifest`, fires after the bundle is uploaded and before its manifest. `TestF17BackupDiesBeforeManifest` arms it with `crash` on every node:
  - The backup dies, leaving a bundle with no manifest and no row. `PlanRestore` still answers `ErrNoBackup`, because readers only follow rows.
  - Once the node restarts, the retried backup lands, and the orphan is deleted.
  - The deletion is a new sweep (migration 0019, `backup_jobs.sweep`). A failed attempt, or a lease taken over from one that never finished, marks the repo. Each backup pass then takes the repo's backup lease and deletes every key under its backups prefix that no row names, so the sweep never races an upload (`gitdb_backup_orphans_deleted_total`).
  - Incomplete multipart uploads are left to the bucket's lifecycle rule.
- **F21.**
  - Testcluster services now reach versitygw through a per-cluster TCP proxy, and `ObjectStoreDown` resets every connection. That is a refused service rather than a silent blackhole: a hang would hold a backup pass for its 2h timeout.
  - `TestF21ObjectStoreDown` covers it. Pushes and a clone carry on. Backups fail and back off, and `gitdb_backup_overdue_repos` and `gitdb_backup_oldest_unbacked_seconds` cross the alert. Once the store is back, the backup lands and the gauges fall.
  - The gauges measure from `ref_log` commit times in PostgreSQL's clock, which the fake clock doesn't move, so the test ages those rows instead.
- **F23.**
  - `objstore.(*S3).InitBucket` and `gitdb-admin bucket init` set the bucket up as §9.1 asks: versioning, object lock in compliance mode with a default retention, and a bucket policy letting the node principals only put, and finish or abort multipart uploads, under `repos/` and `pools/`.
  - Denials surface as `objstore.ErrDenied`. `Versions`, `GetVersion` and `DeleteVersion` reach versions behind delete markers.
  - versitygw implements all of it, so the tests use the real thing.
    - `TestLockedBucket` (objstore) checks that the node user can put, single and multipart, and nothing else, and that a locked version can't be deleted even by root.
    - `TestF23NodeCantDeleteBackups` (testcluster, `Options.ObjectLock`) runs the cluster with write-only node credentials. Backups land; the node can't delete, read, list or write outside its prefixes; and the reconciler can't delete a locked version. After an org erasure, the version the lock keeps is still in the bucket, but its KEK is gone.
  - Compose now runs this way. `s3-users` creates `gitdb-node`, `s3-init` runs `bucket init` (1d lock), and the nodes use `gitdb-node`. The e2e test `TestF23NodeCredentials` checks it from every client image, and compose backups keep landing with those credentials.
- **F24 and F32** were already covered: `TestRestore` (a restore is a forward push and the generation never rewinds) and `TestBackups` (KEK store unreadable: pushes carry on, backups wait and recover).
- **Open.**
  - F24's "repo deletion" half needs restore into a deleted repo (B2 open item).
  - F32 against a real OpenBao outage, and F21 as a true blackhole, belong with the compose fault harness (toxiproxy).
  - The production bucket's provider is still open question 5. `bucket init` speaks plain S3 and takes AWS ARNs as principals.

### Front door and deployment

#### M4.D1 Front door

**Deps:** open question 6

- The router side, for every target: `/livez`, `/readyz` with `ready_pg_grace`, the full drain sequence with `drain_timeout`, PROXY protocol v2 on a listener restricted to the front door's source ranges, and `min_routers` checks in the deploy tooling.
- **Bare metal:** a reference keepalived + HAProxy config (TCP mode, `leastconn`, `send-proxy-v2`, health checks on `/readyz`, server `drain` hooked into the router's drain). Compose runs the keepalived pair for F27.
- **Kubernetes:** a Service of type LoadBalancer through MetalLB in BGP mode, kube-proxy in nftables mode. Verify the open item from design §10.3: drain a router pod during long clones and check that in-flight connections survive. If they don't, ship HAProxy in front as the supported setup.
- **Cloud:** NLB settings (deregistration delay = `drain_timeout`, PROXY v2, health check path).

**As built** (Kubernetes with Cilium, chosen 2026-12-13 in place of MetalLB; open question 6's front door):

- **Router manifests.** [deploy/kubernetes/router.yaml](../../deploy/kubernetes/router.yaml) has:
  - a LoadBalancer Service with `externalTrafficPolicy: Cluster`, dual-stack preferred;
  - a Deployment of 3, with `/readyz` as the readiness probe every 2s, rolling `maxSurge: 1, maxUnavailable: 0`, a grace period over `drain_delay` + `drain_timeout`, spread across nodes, non-root with a read-only root;
  - a PodDisruptionBudget with `maxUnavailable: 1`.

  An init container copies the Secret's files as `secrets.sh` does, because the services refuse keys other users can read. The rest of the chart is K1.
- **Cilium** as kube-proxy replacement, with Maglev and DSR. LB IPAM assigns the VIP, and the BGP control plane announces it from every node (graceful restart on). Every node announces the VIP whether or not it runs a router, so a drain never withdraws a route. Design §10.3 has the reasoning.
- **Rehearsal:** `scripts/frontdoor-k8s.sh up|test|down` (`make frontdoor`).
  - *Setup:* minikube (2 nodes, cri-o, no kube-proxy) with Cilium 1.20.5, plus an FRR container as the fabric (ECMP on the 5-tuple). The routers run against the compose cluster.
  - *Load:* `TestFrontDoorDrain` runs in a client on FRR's side of the fabric. Four cloners alternate HTTPS and SSH, fetching a 64 MiB repo at a policed 40 Mbit/s, so each clone lasts about a minute. Four pushers push small commits.
  - *Disruptions:* a rolling restart, a pod deletion, a node drain, and a restart of every Cilium agent.
  - *Pass condition:* no clone or push may fail. A backend "retry" rejection counts separately, since the connection carried it.
- **Results:** see [results/frontdoor-2026-12-13-minikube.md](../results/frontdoor-2026-12-13-minikube.md). Run 6 repeated the test on the router image rebuilt from the D1 commit and passed: 0 of 44 clones failed, and 0 of 8280 pushes.
- **Two router bugs found and fixed.** Neither is specific to Cilium; any front door would have shown them.
  - *Draining routers reset slow clones.* A router finished draining once git had handed its last byte to the kernel, then exited. With megabytes still in the send buffer, a close with unread input (an SSH window adjustment) reset the connection, and the pod's network namespace going away lost the rest. Four of the first run's failures matched a router's `drained` to the second.

    **Fixed:** the router's listeners close lingeringly. They shut the write side, read until the client closes, and the drain waits for that within `drain_timeout` (`internal/app/linger.go`, `TestLingerDeliversUnsentData`).
  - *SSH clones failed with "closed by remote host".* When draining, the SSH server closed each connection as soon as its last session ended. OpenSSH can still be handing output to git at that point. sshd lets the client disconnect.

    **Fixed:** `Shutdown` refuses new channels and then waits for clients to disconnect (`TestDrain`).
- **Client address:** read access records now carry `client_addr` (`TestReadAccessLog`). Every record in the rehearsal had the client's own address, through DSR.
- **Setup notes for minikube:**
  - Pods can't reach Docker Desktop's resolver, and without DNS the routers' gRPC dials to nodes outlasted `control_rpc_timeout`. The script points CoreDNS at public resolvers.
  - LB IPAM hands out a pool's network address unless `allowFirstLastIPs: "No"`.
- **Open:**
  - `leastconn` (requirement 4): Maglev balances by hash. Measure on hardware whether admission control is enough, or whether an L4 proxy tier is needed.
  - The PROXY v2 listener isn't built. DSR makes it unnecessary on this target.
  - Bare metal (keepalived + HAProxy) and cloud NLB configs, if those targets are supported.
  - IPv6 through DSR, which the docker network here doesn't carry.

#### M4.D2 Fault rows

F27 and F28.

**As built** (2026-12-14):

- **F28, a drain that exceeds `drain_timeout`:** `TestF28DrainTimeoutCuts` (testcluster, failpoints). Three routers with `drain_delay` 1s and `drain_timeout` 3s.
  - r1 is stopped holding a clone whose client stalls mid-request and a push held before promote. It waits out `drain_timeout`, then cuts both. The clone gets no pack, git doesn't report the push as done, `main` is unchanged, the txn is aborted and its quarantines swept, and the client's retry through r3 lands.
  - r2 is stopped holding a push held after its commit. It is cut the same way, but the push is durable: `main` has it, the retry through r3 reports it up to date, and every replica applies it.
  - So a cut connection is F26 for that connection, as the row says. The router side needed no change; D1's lingering close already logged both kinds of cut.
- **F27 on Kubernetes:** `scripts/frontdoor-k8s.sh f27` (`make frontdoor-f27`) kills the worker node with `docker kill` under the drain test's load, plus a probe that opens a new connection every second. The load test's `GITDB_E2E_FRONTDOOR_TOLERATE` mode records failures and retries instead of failing; it fails only if a worker never succeeds again. The script samples, every second, FRR's next hops for the VIP, the node's Ready condition and the ready router endpoints. Results: [results/f27-2026-12-14-minikube.md](../results/f27-2026-12-14-minikube.md).
  - In-flight connections through the node, or to its routers, were lost and retried.
  - New connections failed for about 50s, until Kubernetes marked the node not ready (`node-monitor-grace-period`) and took its routers out of the Service.
  - FRR kept the dead node's route for graceful restart's 120s. It didn't matter here, because Linux skips a next hop whose neighbour fails ARP.
  - The node's return reset two in-flight SSH clones as the fabric rehashed flows onto it.
  - No push failed. Every worker recovered.
- **Changes to the drain test found on the way:**
  - The client's rate limit is a `matchall` police filter on the fabric interface, since a `u32` source match stopped matching on Docker Desktop's 7.0 kernel. The limit also failed to take hold in one run for no reason found, so the test now fails when the median clone takes under `FRONTDOOR_MIN_CLONE` (20s): fast clones mean nothing was mid-transfer when the disruptions came.
  - The drain test runs the probe too, so a failed new connection fails it. The probe lists the cloned repo: a read of the pushed repo can wait for a replica to catch up, which once outlasted the probe's 5s.
  - The script builds the router and client images from the tree, captures router logs only from the run's start, and `down` removes the minikube network.
- **Open:**
  - Graceful restart's restart time against a dead node on a hardware fabric: if the fabric keeps hashing to a dead next hop, a shorter `restartTimeSeconds` (still longer than an agent restart, about 15s here) or BFD bounds it. Measure with the hardware game day.
  - `node-monitor-grace-period` is the cluster's, not ours; shortening it is a cluster decision. The runbook says what it costs.
  - The bare-metal keepalived pair, if that target is supported.

### Packaging

#### M4.K1 Packaging

**Deps:** open question 6

- Signed, multi-arch container images (amd64, arm64) with an SBOM, plus a FIPS variant built with `GOFIPS140` (design §11.8). Check the validation status of Go's FIPS 140-3 module before advertising it.
- Disk encryption in host provisioning: LUKS2 with the settings in design §13 for node and PG volumes, unlocked with Clevis (Tang and/or TPM2).
- **Kubernetes:** a Helm chart (router Deployment, reconciler Deployment with 2 replicas, node StatefulSet on local PVs, PodDisruptionBudgets, NetworkPolicies). An operator only if node lifecycle work (drain, replace, rebalance) proves too manual. That decision is made here, not assumed.
- **Bare metal:** systemd units with hardening (`ProtectSystem`, `NoNewPrivileges`, cgroup delegation for the node), an `/etc/gitdb/` layout, and a package (deb and rpm).
- **Upgrades:** run `gitdb-admin migrate` before the rollout. Binaries start against a newer schema whose `min_binary` they meet (migration 0020, G1), and migrations don't break the previous release (plan §8). The order is reconciler, nodes, then routers, and the runbook says why.

**As built** (2026-12-14). Decided: **Kubernetes only**, so bare metal (systemd units, deb and rpm) is not a supported target; **a chart and an operator**, since node lifecycle on a StatefulSet would be manual at every step (below). Operators read [Kubernetes](../ops/kubernetes.md) and [Disk encryption](../ops/disk-encryption.md); the rehearsal is [results/k1-2026-12-14-minikube.md](../results/k1-2026-12-14-minikube.md).

- **Images.** `scripts/images.sh` (`make images`) builds router, node, reconciler, admin and operator for linux/amd64 and linux/arm64 with buildx, each with an SPDX SBOM and SLSA provenance (`mode=max`) as attestations, pushes them, signs every digest with cosign (keyless by default, a key with `COSIGN_KEY`) and verifies the signature. Base images are pinned by digest. Rehearsed against a local registry with a throwaway key: all ten images built, carried an SBOM per platform, signed and verified.
- **FIPS.** The `-fips` variant is built with `GOFIPS140=v1.0.0`: Go's FIPS 140-3 module v1.0.0 holds CMVP certificate #5247, and `go version -m` shows the module and `DefaultGODEBUG=fips140=on`. The docs advertise exactly that module; v1.26.0 is still in process. The SSH server's key exchange and ciphers come from `golang.org/x/crypto`, outside the module, and the guide says so.
- **Disk encryption.** `deploy/host/luks-provision.sh` formats a disk LUKS2 with design §13's settings (aes-xts-plain64, 512-bit key, 4K sectors, argon2id), stores the no-workqueue flags in the header (`cryptsetup open --persistent`; `luksFormat` alone doesn't), binds Clevis `sss` over Tang servers and/or the TPM2, makes XFS, and with `--mount` writes crypttab and fstab for local-static-provisioner. Rehearsed in a privileged Fedora 43 container against a loop device and a Tang server: the header carries the settings, Clevis unlocks while Tang answers and refuses once it is stopped.
- **The chart** (`deploy/helm/gitdb`): routers (Deployment, LoadBalancer Service, PDB, the drain's grace period), the reconciler (2 replicas, PDB), a `NodeSet` with its headless Service and PDB, the operator, a pre-install and pre-upgrade hook Job that migrates, cert-manager Certificates for every mTLS identity, PostgreSQL client certificates and the HTTPS certificate, ingress NetworkPolicies, and an optional PodMonitor. Secrets are mounted 0440 under `fsGroup` 10001 with read-only root filesystems. `make chart-check` lints, renders and checks the generated CRD is current.
- **gitdb-operator** (`cmd/gitdb-operator`, `internal/operator`): controller-runtime, one `NodeSet` controller, PostgreSQL as `gitdb_operator` (migration 0022: read nodes, replicas and repos; set a node's state with an audit row; on PostgreSQL 16+, create `node_*` logins through an `ADMIN` grant of `gitdb_node` that it can't use itself).
  - Nodes are `<set>-<serial>`, never reusing a serial found in a PVC or in `nodes`. Each gets a PVC (no owner, so data outlives the `NodeSet`), a login, an mTLS certificate for `spiffe://<td>/node/<id>`, a PostgreSQL certificate for `node_<id>`, and a pod with a stable DNS name.
  - Scale down and `spec.retire` drain first: the node is `draining` until it holds no replica that isn't `removing`, then its pod goes, then it is marked dead, its login disabled and its certificates and disk deleted.
  - A node is lost, marked dead and replaced when PostgreSQL says it is dead, its PersistentVolume or the Kubernetes Node its disk is pinned to is gone, or (with `replaceAfter`) its pod stays unschedulable.
  - Upgrades: the operator rolls one outdated node at a time, only once the reconciler's Deployment has rolled out at the new version, every node is ready and no repo is below quorum; the router Deployment is created paused and the operator unpauses it when every node runs the version. Status carries each node's phase, PostgreSQL state, replica count and host, and conditions saying what a roll waits for.
  - Unit tests on a fake client (`internal/operator`) and `TestOperatorStore` against PostgreSQL.
- **The rehearsal** (`scripts/k8s-chart.sh`, `make k8s-chart`): minikube with Cilium, cert-manager, local-path-provisioner and a certificate-authenticating PostgreSQL, the `-fips` images, and four steps under the game-day load: scale 3 → 4, retire, upgrade 0.1.0 → 0.1.1, and a node's disk lost. All pass, with no acknowledged push lost; the upgrade rolled in order. It found three bugs, all fixed: an invalid NetworkPolicy render, the KEK loader refusing a Secret mounted 0440, and a drain that could never finish because `removing` replicas were counted (the manual runbook had the same query).
- **Upgrades** follow [the order](../ops/nodes-and-routers.md#upgrading); `helm upgrade` does it with the hook and the operator's gates.
- **Placement by failure domain** (built after the rehearsal showed the need: with two nodes per host, losing a host lost pushes only its two replicas had acknowledged). Design §7, "Placement"; migration 0023 adds `nodes.zone` and `nodes.host`, set by the node's `zone` and `host` settings or, on Kubernetes, by gitdb-operator from the pod's Kubernetes node and its `topology.kubernetes.io/zone` label.
  - `internal/placement` chooses every replica's node (a new repo's, a fork's among its pool's, a replacement's): the zone holding fewest of the repo's replicas, then the host, then free space. A host is unknown until set, and then counts as a host of its own, so clusters that set nothing behave as before.
  - The reconciler's Replace step, at most once a minute, adds a replica where it would spread a misplaced repo further; once it is current, FinishSeed retires the worst-placed of the others, so a repo never drops below RF. A cluster with every node on its own host and one zone skips the search with one small query.
  - `gitdb_repos_misplaced{domain}` and `gitdb_reconciler_replicas_moved_total`; alert GitDBReposMisplaced (warning, 1h) for what can't be fixed.
  - Tests: placement unit tests, `TestPlacementByFailureDomain` (store: moves, replacements avoiding the survivors' host, zone moves, counts), `TestSpreadMovesReplica` (testcluster: a replica moved off a shared host under pushes), `TestPublishDomain` (operator). Not rehearsed on minikube: two hosts can't show a move, and three don't fit the laptop.
- **Rebalancing for space** (design §7; migration 0024 adds `replicas.bytes` and `replicas.move_from`, setting `rebalance_threshold`, default 0.1).
  - Each node writes its replica's size on disk after the weekly maintenance; a repo's size is its largest replica's.
  - Replace's once-a-minute pass, after the spread moves, calls `AddSpaceMoves`: nodes more than the threshold above the cluster's mean share of disk in use give up repos (fullest node, largest repo first, down to the mean at most) to nodes that stay at or below the mean, only where `placement.Swap` says the spread stays as wide. In-flight seeds and removals count in each node's use. The seed names the full node in `move_from`, and FinishSeed retires that replica.
  - `gitdb_reconciler_replicas_moved_total` gains `reason` (`spread`, `space`).
  - Tests: `TestSwap` (placement), `TestSpaceMoves` (store: threshold off, no move onto a shared host, size limits, in-flight accounting, FinishSeed retiring the source), `TestMaintenance` checks every replica gets a size. Not run end to end: testcluster and compose nodes share one disk, so their shares are equal.
- **Open:**
  - **Keyless signing** needs the release workflow in CI (threat model TM-10); only key signing has run.
  - **Restricting who may claim an identity:** cert-manager's approver-policy, one policy per role (TM-7).
  - **Unlocking at boot** through `clevis-luks-askpass`, and the whole chart, on the hardware game day.

### Operations

#### M4.O1 Metrics, alerts and dashboards

**Deps:** M3

- Every metric in design §13 exists, with consistent names (`gitdb_<service>_<thing>_<unit>`).
- Alerts: repos below Q, replicas behind longer than X, backup age above the RPO target, restore-test failures, freshness violations, admission errors, heartbeats going stale, PG replication lag, and cert or host-key expiry.
- Grafana dashboards: overview, write path by phase, read path, nodes, reconciler loops, identity (auth failures, cache hit rate).

*As built (O1):* The operator's guide is [docs/ops/monitoring.md](../ops/monitoring.md). Each alert has an entry in [docs/ops/runbooks.md](../ops/runbooks.md), which O2 extends with the failure-mode procedures.
- **Names.** Every metric is `gitdb_<thing>_<unit>`, and the service comes from the scrape's `job`, not from a name prefix. The names that shipped in M1–M3 (`gitdb_pushes_total`, `gitdb_replicas_behind`, …) were kept rather than renamed, since a rename would break any rules already built on them. `TestMetricsLintAndPresence` scrapes every service of a testcluster after a push, a backup and a status pass. It checks that each metric passes `promlint`, carries the `gitdb_` prefix, has no `path`, `ref` or `repo` label (§11.6), and that each service exports what design §13 and the alerts need.
- **New metrics.**
  - *Reconciler `status` loop*, every 15s, from PostgreSQL's clock:
    - `gitdb_repos_below_quorum` counts healthy replicas on live active nodes.
    - `gitdb_replicas_behind_max_age_seconds` is the age of the oldest commit a replica lacks.
    - `gitdb_maintenance_due_replicas` is the maintenance queue depth.
    - `gitdb_node_heartbeat_age_seconds{node_id}` and `gitdb_nodes{state}`.
    - `gitdb_secret_findings{state}`.
    - `gitdb_pg_standbys` and `gitdb_pg_replication_lag_{seconds,bytes}{standby}` come from `pg_stat_replication`. The lag needs `pg_read_all_stats`, which compose's bootstrap grants.
  - *Router:*
    - `gitdb_tee_admissions_total`, `gitdb_tee_admission_rejections_total` and `gitdb_tee_admission_wait_seconds_total`, kept by `tee.Budget`.
    - `gitdb_reads_total{kind,outcome}`, `gitdb_read_seconds{kind}` and `gitdb_read_replica_retries_total`. SSH v2 command rounds on the pinned replica count as fetches.
    - `gitdb_authn_cache_{hits,misses}_total` and `gitdb_authz_cache_{hits,misses}_total`.
  - *Node:*
    - `gitdb_node_quarantine_bytes`, a walk of `incoming/`.
    - `gitdb_node_prepare_queue_depth` and `gitdb_node_upload_packs_active`.
    - `gitdb_secret_scan_seconds`, `gitdb_secret_scan_skips_total{reason}` and `gitdb_secret_scan_findings_total`, through a `node.Config.OnScan` hook that keeps Prometheus out of the node package.
    - `gitdb_grpc_server_control_duration_seconds{bulk_in_flight}` with `gitdb_grpc_server_bulk_streams`. The server interceptors count open bulk streams, and each control call records whether any were open when it started. That is the §10.2 transport criterion as a metric.
  - *Reconciler:* `gitdb_kek_errors_total{op}`, from a counting wrapper around `OrgKEKs` (get, wrap, unwrap, rotate, destroy; `ErrNoKEK` isn't a failure).
  - *Every service:* `gitdb_tls_cert_expiry_timestamp_seconds{cert}` for the mTLS cert, the CA bundle and the router's HTTPS cert. It reads the files on each scrape and reports 0 when one can't be read.
  - *Not yet:* rehydrations wait for archiving.
- **Alerts.** `deploy/monitoring/alerts.yml` has 19 rules:
  - the nine the item names;
  - plus dead nodes, node identity violations (F35), KEK errors, the server-side push failure ratio, maintenance backlog, no reconciler leader, a stale reconciler loop, no PostgreSQL standby, and open secret findings.

  SSH host keys don't expire, so host-key "expiry" has no alert. Their rotation is an O2 runbook. `make monitoring-check` runs `promtool check rules` and `promtool test rules` on `alerts_test.yml`, which covers firing and not-firing cases for ten rules. `TestMonitoringReferencesExist` (in `internal/telemetry`) checks that every metric a rule or dashboard panel uses is defined in the code, and that every alert has a runbook link.
- **Dashboards.** `deploy/monitoring/dashboards/` holds overview, write path, read path, nodes, reconciler and identity. They are Grafana JSON with a `datasource` variable.
- **Compose.** `--profile monitoring` adds Prometheus (`:9091`, the production rules) and Grafana (`:3000`, the dashboards provisioned). On a rebuilt compose cluster after an e2e run:
  - all five targets were up and all 19 rules evaluated healthy, with none firing;
  - standby lag read 0.4ms for `pg1`;
  - every panel query ran, and the ones that came back empty were counters with no events yet;
  - stopping node3 fired GitDBNodeHeartbeatStale after about 2m20s (30s TTL, `for: 1m`, and the 15s scrape and evaluation intervals).
- **Tests.** `TestClusterStatus` checks the status query directly: two stale heartbeats put a repo below Q=2, a rolled-back replica shows a ten-minute lag, and an aged `maintained_at` counts as due. Also `TestCertExpiry`.

#### M4.O2 Runbooks

**Deps:** M4.O1

- One runbook for each alert, and one for each failure mode an operator acts on. That covers node loss and disk replacement, PG failover and PITR, restoring a repo, rotating host keys, rotating the CA and mTLS certificates, draining and adding routers and nodes, a stuck reconciler, the F14 documented limit (how to find out which pushes were lost), tenant erasure, principal erasure, KEK rotation, and responding to a leaked secret (rotate, revoke, rewrite history, purge).

*As built (O2):* [docs/ops/runbooks.md](../ops/runbooks.md) has one entry per alert: what it means, what to look at, and what to do. It opens with a table mapping each operator situation to its procedure.
- **New pages:**
  - [nodes-and-routers.md](../ops/nodes-and-routers.md): adding a node (login, mTLS SAN, object store user, settings), draining and removing a node, marking a lost one dead, adding and draining routers, and a stuck reconciler, including the `pg_locks` query that finds the advisory-lock holder.
  - [keys-and-certificates.md](../ops/keys-and-certificates.md): mTLS renewal, the three-pass CA rotation, the HTTPS certificate, the announce, wait and switch rotation of SSH host keys through `ssh_announce_key_files`, session keys, org KEKs, and credential revocation.
- **Additions to existing pages:**
  - [disk-loss.md](../ops/disk-loss.md): how to find the pushes F14 lost. `check --full` shows the repos, a `ref_log` query lists the pushes past the newest applied generation with their pushers, then restore and tell the pushers.
  - [pg-pitr.md](../ops/pg-pitr.md): a failover section (F12).
  - [secret-scanning.md](../ops/secret-scanning.md): responding to a leaked secret.
  - Restoring a repo, PITR and both erasures were already covered by the B2, B3 and B5 pages.
- **Router drain, built because the router runbook needs it.** The router side of design §10.3 doesn't depend on open question 6, so it is done here rather than in D1:
  - `/readyz` now also fails while the router is draining, or when PostgreSQL hasn't answered a ping within `ready_pg_grace`.
  - On SIGTERM the router fails `/readyz` and keeps accepting for a new `drain_delay` (10s, added to design §10.3 and §13), so connections the front door sends before it notices still land. It then shuts HTTP down (requests in flight finish, their connections close) and SSH (commands in flight finish, no new channels) within `drain_timeout`, and closes the rest.
  - Metrics, PostgreSQL and the background loops run until the drain ends. A kill (`ErrKilled`) or a failure elsewhere closes everything at once.
  - Before this, shutdown closed the listeners at once and cut everything at 5s, and `drain_timeout` and `ready_pg_grace` were unused.
  - Compose's router uses a 2s delay, a 30s timeout and `stop_grace_period: 40s`, and `docker compose stop router` drains in about 2s. `TestRouterDrain` holds an upload-pack request open across the stop. It checks that `/readyz` turns 503, that a new connection during `drain_delay` is served, that the listener closes afterwards, and that the request in flight completes with `Connection: close`. `TestDrainReady` covers the readiness rule.
- **A gap closed:** the PITR page asked for an alert on stale WAL archiving that didn't exist. The status loop now reads `pg_stat_archiver` into `gitdb_pg_wal_archive_age_seconds` and `gitdb_pg_wal_archive_failed_count`, and the new alerts GitDBPGWALArchiveStale and GitDBPGWALArchiveFailing (21 rules now) use them. Compose shows the archive about 7s old.
- **Still open:** the K1 and D1 parts of the router runbook (Kubernetes grace periods, the HAProxy `drain` hook) wait on open question 6.

#### M4.O3 Tracing and logs

**Deps:** M0.3

- End-to-end trace of a push (router → nodes → PG), sampled. Access logs for reads with principal, repo, bytes, duration and replica.

*As built (O3):* [monitoring.md](../ops/monitoring.md#traces) describes both for operators.
- **Push trace.** The router starts `git.push` (repo and org ids, txid, command counts, accepted and rejected) with one child per phase of design §5.1: `push.admit`, `push.prepare`, `push.hooks`, `push.secret_verdict`, `push.promote`, `push.commit` and `push.apply`. Each phase's node RPCs run under it, and the otelgrpc handlers M0.3 installed carry the context to the nodes' server spans. A new pgx `QueryTracer` in `store.Open` makes every query a `pg <sqlc name>` span, on the router and on the nodes. It adds a span only under a recording parent, so the reconciler's loops and heartbeats start no traces. Spans carry ids, counts and outcomes only: no path, ref name, SQL text, arguments or server message (a failed query records its SQLSTATE), so a trace backend stays Internal (§11.6). Reads get a `git.upload-pack` span per exchange.
- **Sampling.** `telemetry.trace_sample_ratio` (0.1) feeds a parent-based ratio sampler: the router decides, and nodes and PostgreSQL follow the `traceparent`. `telemetry.otlp_insecure` is new, for a collector without TLS; the config loader learned float settings, and validation keeps the ratio within 0–1.
- **Access log.** The router writes one JSON record per upload-pack exchange (an HTTP advertisement or fetch, each SSH v2 command, a whole SSH v0 session) to `access_log`: `stdout` by default, `stderr`, a 0600 file, or `off`. Records carry `log: access`, transport, op, org and repo ids, the replica's node, generation, bytes in and out, duration, outcome, principal id and kind, credential id, auth method, and the trace id when sampled. Access logs are Confidential and the service log Internal (§11.6), so they get their own stream. Retention (`access_log_retention`) is the shipper's job. Pushes stay in `ref_log`.
- **Compose.** The monitoring profile adds Jaeger 2 (UI on `127.0.0.1:16686`, a Grafana datasource). Services export to it when `GITDB_OTLP_ENDPOINT=jaeger:4317` is set, sampling everything. On compose, the e2e `TestGit` and `TestSSH` runs gave single push traces spanning the router, all three nodes and PostgreSQL: the seven phases, 3 Prepare, 3 Promote, 3 Apply and 1 RunHooks on both sides of the hop, and 51 query spans. No attribute held a path or ref. The router wrote 85 access records to stdout, each with a trace id.
- **Tests.** `TestPushTrace` (testcluster, in-memory exporter) checks that the seven phases hang off one root, three Prepare and three Promote server spans and at least one Apply sit under their phases, PostgreSQL spans sit under admit, commit and the nodes' Apply, and that no attribute holds the repo path or the pushed ref name. `TestReadAccessLog` checks the records of an HTTP v2 clone and SSH v0 and v2 clones: principal, repo, node, bytes, duration and outcome, and no path. `TestAccessLogger`, `TestQueryName` and two config rejections cover the pieces.

### Security

#### M4.X1 mTLS and secrets

**Deps:** M0.6

- Automated certificate issuance for services (cert-manager on Kubernetes, an internal ACME or Vault PKI on bare metal), rotation without restarts, and SAN checks on both ends (routers accept only node identities from nodes, and the reverse).
- Secrets: host keys, TLS keys and bucket credentials come only from the secret store. Startup refuses world-readable secret files.

*As built (X1):* operators read [keys-and-certificates.md](../ops/keys-and-certificates.md); design §10.2 and §10.3 describe identities and the new secrets row.
- **Identities.** Each service's certificate names it with a URI SAN, `spiffe://<tls.trust_domain>/<role>/<name>`, for the roles `node`, `router`, `reconciler` and `admin` (`internal/certs`). cert-manager, OpenBao/Vault PKI and step-ca all issue URI SANs, so no GitDB-specific issuer is needed. DNS SANs are no longer checked.
- **Checks on both ends.**
  - *Callers check the node.* A client verifies the chain against the CA bundle and requires `node/<id>`, with the id it dialled as the TLS server name.
  - *Nodes check the caller per RPC.* An interceptor on both node servers maps every RPC to the roles that may call it:
    - routers: the push and read RPCs, plus `CreateRepo`, `Heal`, `SyncPool`, `LeavePool` and `DeleteRepo` for the admin API they serve;
    - the reconciler: commit, heal, maintenance, scan, backup, restore and erasure RPCs;
    - `gitdb-admin`: `UploadPack`, for `check --full`;
    - a node: `InternalFetch`, and only with itself as the requester.

    So a compromised node can't apply, promote or delete on its peers, which "accept only node identities" alone wouldn't stop. An RPC missing from the map is refused, and `TestMethodRolesCoverEveryRPC` keeps the map complete. Refusals count under the existing gRPC metrics as `PermissionDenied`, and the new GitDBRPCRefused alert fires on any.
- **Rotation without restarts.** `certs.Source` checks the files every 5s, both on a timer and when a handshake asks, and reloads them when they change. The timer is there because gRPC connections live long: a compose run first relied on handshakes alone and logged no reload, although certificates were being renewed. A pair that doesn't load (a certificate without its new key) keeps the old material and is reported once. Three things reload:
  - the gRPC server and client credentials (`GetCertificate`, `GetClientCertificate`, and `VerifyConnection` against the bundle as it is now);
  - the router's HTTPS certificate, which design §10.3 already promised;
  - PostgreSQL's `sslrootcert` under `verify-full`. pgx 5.13 already re-reads `sslcert` and `sslkey` per connection.

  `gitdb_tls_reloads_total{cert,outcome}` and the GitDBTLSReloadFailing alert cover a reload that failed. The expiry metric reads the files, so without this alert it would miss a service still holding the old certificate. `TestRotationWithoutRestart` runs the three-pass CA rotation against a live node and a client whose credentials were built once; `TestReloadRootCA` does the same for PostgreSQL's bundle.
- **Automated issuance.** Two routes:
  - *Compose:* `deploy/compose/docker-compose.pki.yml` adds OpenBao as the cluster CA. A PKI role per GitDB role may sign only `spiffe://gitdb/<role>/*`, and an OpenBao agent renders each service's `tls.pem` (certificate then key; `cert_file` and `key_file` may name the same file) and `ca.pem` with `pkiCert`, renewing before expiry. With `PKI_TTL=2m`, every service logged reloads as the agent renewed (none failed and no RPC was refused), and the git-latest e2e client passed across the renewals.
  - *Kubernetes and bare metal:* the runbook has a cert-manager `Certificate`, and the agent and role setup for bare metal. The Helm chart that templates them is K1.
- **Secret files.** Every setting that names a key, password or credential file is tagged `secretfile` in `config`, plus the `sslkey` and `passfile` of `pg.dsn`. Each service checks them before it opens anything: a file with any permission bit for others, or one that isn't a regular file, stops the start with the setting and path named. Group-readable files pass, since Kubernetes Secrets with `defaultMode: 0440` need that. A password inline in the DSN logs a warning. `TestCheckSecretFiles` and `TestServicesRefuseWorldReadableSecrets` cover it.
- **Compose.** The dev keys had been bind-mounted at 0644 so uid 10001 could read them, which the check now refuses. A `secrets` one-shot copies them into a volume owned by 10001 (keys 0400, the CA key left out), and rerunning it rotates them. The router and reconciler read their PostgreSQL passwords from a `passfile` in that volume. `scripts/dev-certs.sh` adds the URI SANs and reissues certificates made before them.
- **testcluster** runs internal gRPC over mTLS with a certificate per service, so every integration test goes through the role checks. Tests that call reconciler RPCs by hand use `ClientAs(certs.RoleReconciler, …)`.
- **On compose:** all five e2e clients pass on the secrets volume with role certificates.
- **Still open:**
  - one shared AppRole issues every role's certificate in compose (threat model TM-7);
  - the cert-manager wiring ships with the Helm chart (K1);
  - SSH host keys, KEK files and the bucket secret are still read once at start;
  - a connection opened before a rotation keeps its certificate until it closes, since TLS doesn't re-verify. Bounding connection age is threat model TM-9.

#### M4.X2 Review

- A threat model document covering the router as the internet-facing parser (pkt-line, SSH, HTTP), multi-tenant authorization, node compromise (F23, F35), supply chain, the data classes (design §11.6), every role that bypasses RLS, and the erasure paths.
- Fuzzing in CI for `pktline`, the receive-pack command parser, the JWT and token parsers, and the path normaliser.
- A dependency audit: `govulncheck` clean, licences recorded (no AGPL dependencies, design §10.4).

*As built (X2):* the pages are [threat-model.md](../security/threat-model.md) and [audit.md](../security/audit.md).
- **Threat model.** It covers assets, actors and trust boundaries, then the router's parsers, multi-tenant authorization, node compromise (F23, F35, and X1's role checks), supply chain, the data classes, every role that bypasses RLS and the erasure paths. Each threat names its control and the test that shows it. It lists nine open items with owner milestones:
  - TM-1: a compromised node can advertise false ref tips on reads, because the upload-pack advertisement passes through;
  - TM-2: the policy hook can be dialled in plaintext over TCP;
  - TM-3, TM-4: slow-body clients, and PROXY v2, which are D1's;
  - TM-5: images pinned by tag, and no signatures or SBOM yet (K1);
  - TM-6: git CVEs;
  - TM-7: compose's shared AppRole;
  - TM-8: reconciler privilege;
  - TM-9: connections that outlive a rotation.
- **Fuzzing.** `make fuzz` (`scripts/fuzz.sh`) runs nine targets for `FUZZTIME` each:
  - `pktline`'s reader and capabilities;
  - receive-pack commands, and a new `FuzzCheckRefName`, both checking accepted ref names against an independent restatement of check-ref-format;
  - the repo path normaliser (idempotent, and agreeing with `parseGitPath`);
  - SSH exec commands;
  - `gdb_` tokens, session tokens, and federated JWTs against a live test issuer.

  The script fails if a `Fuzz` function isn't listed. A 15s run of each found one bug, in the new capabilities check's own invariant, and its input is kept as a seed.
- **Dependency audit.** `make audit` (`scripts/audit.sh`) has three steps:
  - `govulncheck`, failing on imported and required findings, not only reachable ones;
  - `go-licenses check` over `./cmd/...` for linux/amd64, refusing forbidden, restricted and unknown licences;
  - a comparison with [licences.csv](../security/licences.csv), which needs `UPDATE=1` to change.

  The first run found GO-2026-7051 (`x/net`, reachable), GO-2025-3922 (`ulikunitz/xz`, reachable through the secret scanner) and GO-2025-4020 (`rardecode`, imported). Upgrades fixed all three: `x/net` 0.64.0, `xz` 0.5.15, and `rardecode` 2.2.0 with `mholt/archives` 0.1.5. 134 modules are recorded, and none is AGPL or GPL. The three MPL-2.0 modules are HashiCorp libraries used unmodified. govulncheck and go-licenses are pinned in `tools/go.mod`.

### Game day

#### M4.G1 Game day

**Deps:** everything above

On production-shaped hardware, under the M2 load mix:

1. Kill a node; watch heal and replace; measure time back to RF=3.
2. Kill a router; check that clients retry and nothing is lost.
3. Fail over the PG primary; check that no acknowledged push is lost.
4. Wipe a node's disk; measure re-replication time.
5. Restore one repo from backup alone (all replicas removed); measure RPO and RTO against design §9.2.
6. A rolling upgrade from the previous build.

The write-up goes in `docs/gameday-<date>.md`. Any surprise becomes a test or a runbook change before M4 closes.

*As built (G1, rehearsal):* **No production-shaped hardware yet, so the game day was rehearsed on compose.** The harness will run unchanged on the hardware. Write-up: [gameday-2026-12-13.md](../gameday-2026-12-13.md); raw output: [results/gameday-2026-12-13-compose.md](../results/gameday-2026-12-13-compose.md).
- **Harness.**
  - `make gameday` (`scripts/gameday.sh [scenario...]`) runs upgrade, node-kill, router-kill, pg-failover, disk-wipe and restore. Each runs under `TestGameDayLoad` (test/e2e: pushers on their own branches plus cloners, with the F12 acknowledged-push check and fsck). Each measures its recovery from PostgreSQL and the health endpoints, then runs the invariant checker.
  - `deploy/compose/docker-compose.gameday.yml` adds spare nodes node4 and node5 (certs, PG roles and toxiproxy routes for them are in the base setup). It also scales `dead_after` and `backup_interval` to 2m, and takes `GITDB_TAG` for the images.
  - The upgrade builds `gitdb-*:prev` from `GAMEDAY_PREV` in a worktree, recreates the cluster on it, migrates under load, and then rolls the services in the runbook's order.
- **Restore with every replica lost** (B2 open item): `gitdb-admin restore --rebuild`.
  - Migration 0020 adds `restore_jobs.rebuild`. `RestoreRequest.rebuild` is proto field 6.
  - The node stages the chain into a fresh repo (created if missing). Promote then sets the refs to the chain's. A replica holding other refs refuses (ErrConflict) and is healed instead.
  - The reconciler targets every healthy replica on a live node, whatever its applied generation. The commit names every ref of the backup (unchanged ones with old = new), so Apply finds the rebuilt refs already in place.
  - Tests: `TestRestoreRebuild` (testcluster) and `TestBackup` (node).
- **Schema compatibility.** Migration 0020 also adds `schema_version.min_binary`. `CheckSchema` accepts a newer schema whose `min_binary` is at most the binary's `SchemaVersion`, so the previous release can restart after `migrate up`.
- **Fixed from the rehearsal:**
  - the router's node registry refreshes on a miss (a repo placed on a node that had just joined got 503);
  - reads during a PostgreSQL outage answer 503 "temporarily unavailable, retry" instead of 500 (`internal/pgerr`).
- **Alert for a repo with every replica lost** (follow-up).
  - Migration 0021 adds `replicas.lost_at`, which a node may update on its own rows.
  - Every `replica_check_interval` (1m), each node stamps `lost_at` on the replicas it should hold but doesn't have on disk, and clears the stamp on those that are back. It also exports `gitdb_node_replicas_missing`.
  - The reconciler's status loop exports `gitdb_repos_lost`: live repos with no healthy replica that is unstamped and on a node that isn't dead.
  - Alert GitDBRepoReplicasLost fires after 2m and points at `restore --rebuild`, whose commit clears the stamps.
  - Tests: `TestCheckReplicas` (node), `TestClusterStatus`, `TestRestoreRebuild` (the gauge rises, then clears), and alerts_test.yml.
  - The first rerun on compose never detected the loss: a heal with no sibling to fetch from left an empty repo directory where the lost one had been. Now a failed heal removes a directory it created, and the check counts an empty repo as lost when PostgreSQL has refs for it. The second rerun raised `gitdb_repos_lost` 14s after the loss.
  - A single lost replica still isn't repaired by heal; the gauge and `check --full` show it.
- **Also fixed:** a data race found by `TestLinearizableNemesis`. When ctx ended just as git exited 0, `gitexec.Run` abandoned its stdin copier yet reported success, so `Prepare` read the stream concurrently. Run now returns the ctx error then (`TestRunAbandonedStdinIsAnError`).
- **Runbooks:**
  - an Upgrading section in nodes-and-routers.md (order, catch-up between nodes, `min_binary`);
  - dead means `heartbeat_ttl` + `dead_after`;
  - a node that lost its disk stays `dead`;
  - `--rebuild` in backup-restore.md and disk-loss.md.
- **Measured (compose, scaled timers):**
  - no acknowledged push lost in any scenario;
  - node death to RF=3 in 222s (161s of that is detection);
  - router back in 7s;
  - PG failover 20s;
  - disk wipe to RF=3 in 221s;
  - restore RPO 45s (226 pushes) with RTO 3s (8s to three replicas) on a small repo;
  - rolling upgrade with 11 retried pushes and no gap over 2s.
- **Open:**
  - the run on hardware with production timers, real repo sizes and the 2 GiB push;
  - router kill behind a front door (D1);
  - purging `removing` replica rows on dead nodes (B5).

---

## Exit criteria

- Fault rows F17, F21, F23, F24, F27, F28 and F32 pass.
- The crypto-shred test and the erasure-procedure tests pass. Retention defaults (open question 7) are confirmed.
- The game day's measured RPO and RTO match design §9.2.
- A rolling upgrade from the previous build, under load, with no failed pushes beyond clients retrying.
- Every alert has a runbook, and every runbook has been followed at least once (in the game day or in compose).

## After M4

v2: cold-repo archival and rehydration (design §9.3, F18–F20, F22) and bundle URIs (§9.4), planned separately with M4's numbers in hand. Archives of pools need a key scoped to the fork network (design §11.10).

Also after M4: the `regulated` protection level (design §11.11: placement labels, in-jurisdiction DR, just-in-time operator access, tenant audit streaming), an async third-party validity-check worker, customer-owned KEKs for live data in dedicated deployments, and a tamper-evident audit chain exported to an object-locked prefix.

## Risks for this milestone

- **Open questions 5 and 6 decided late.** M4.B1 and M4.D1 can start against versitygw and compose, but the exit criteria need the real target.
- **PITR leaving replicas ahead of PG.** That's a scenario the design handles only through healing forward. Rehearse it in compose well before the game day.
