# M4 — Production readiness

Status: **In progress** — B1 code-complete 2026-12-12 against compose versitygw (open question 5 still open; write-only node credentials and object lock not yet enforced) · Plan: [plan.md §5](../plan.md#m4--production-readiness) · Previous: [M3](m3-protocol-identity-maintenance.md)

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

#### M4.B3 PostgreSQL backups

**Deps:** M2.P1

- pgBackRest (`repo-cipher-type=aes-256-cbc`) or WAL-G with libsodium, with continuous WAL archiving and nightly base backups to `pg/` (design §9.2, §11.8), retained for `pg_backup_retention`. A test reads a WAL segment and a base-backup file from the bucket and checks they are ciphertext.
- A tested point-in-time recovery runbook. Includes what to do afterwards: replicas that are now ahead of PG's generation must be detected (the invariant checker reports them) and healed back to PG's state through forward pushes of PG's refs, never by rewinding the generation.

#### M4.B5 Erasure procedures

**Deps:** M4.B1

- **Tenant erasure** in the reconciler (design §11.10): mark the org erased, delete its repos on every replica and drop their pool memberships, destroy the org KEK, and record the completion time of each step. A report shows the published windows against what actually happened.
- **Principal erasure:** `gitdb-admin principal erase <id>` sets the name to `erased-<id>`, sets `erased_at`, and deletes the principal's `oidc_identities` and `credentials`. A test checks that `audit_log`, `ref_log` and `secret_findings` keep only the surrogate id.
- **History-rewrite erasure:** a test that force-pushes a rewrite and checks the old objects are gone from every replica after `prune_grace` (fake clock), and from backups after retention.
- KEK-store snapshot retention is checked to be shorter than the published erasure window.

#### M4.B4 Fault rows

F32 (KEK store unavailable: backups wait, the hot path is unaffected), F17, F21 (object store blackholed: the hot path is unaffected and the RPO alert fires), F23 (node credentials can't delete, and object lock holds) and F24.

### Front door and deployment

#### M4.D1 Front door

**Deps:** open question 6

- The router side, for every target: `/livez`, `/readyz` with `ready_pg_grace`, the full drain sequence with `drain_timeout`, PROXY protocol v2 on a listener restricted to the front door's source ranges, and `min_routers` checks in the deploy tooling.
- **Bare metal:** a reference keepalived + HAProxy config (TCP mode, `leastconn`, `send-proxy-v2`, health checks on `/readyz`, server `drain` hooked into the router's drain). Compose runs the keepalived pair for F27.
- **Kubernetes:** a Service of type LoadBalancer through MetalLB in BGP mode, kube-proxy in nftables mode. Verify the open item from design §10.3: drain a router pod during long clones and check that in-flight connections survive. If they don't, ship HAProxy in front as the supported setup.
- **Cloud:** NLB settings (deregistration delay = `drain_timeout`, PROXY v2, health check path).

#### M4.D2 Fault rows

F27 and F28.

### Packaging

#### M4.K1 Packaging

**Deps:** open question 6

- Signed, multi-arch container images (amd64, arm64) with an SBOM, plus a FIPS variant built with `GOFIPS140` (design §11.8). Check the validation status of Go's FIPS 140-3 module before advertising it.
- Disk encryption in host provisioning: LUKS2 with the settings in design §13 for node and PG volumes, unlocked with Clevis (Tang and/or TPM2).
- **Kubernetes:** a Helm chart (router Deployment, reconciler Deployment with 2 replicas, node StatefulSet on local PVs, PodDisruptionBudgets, NetworkPolicies). An operator only if node lifecycle work (drain, replace, rebalance) proves too manual. That decision is made here, not assumed.
- **Bare metal:** systemd units with hardening (`ProtectSystem`, `NoNewPrivileges`, cgroup delegation for the node), an `/etc/gitdb/` layout, and a package (deb and rpm).
- **Upgrades:** run `gitdb-admin migrate` before the rollout. Binaries work with the schema one version back (plan §8). The order is reconciler, nodes, then routers, and the runbook says why.

### Operations

#### M4.O1 Metrics, alerts and dashboards

**Deps:** M3

- Every metric in design §13 exists, with consistent names (`gitdb_<service>_<thing>_<unit>`).
- Alerts: repos below Q, replicas behind longer than X, backup age above the RPO target, restore-test failures, freshness violations, admission errors, heartbeats going stale, PG replication lag, and cert or host-key expiry.
- Grafana dashboards: overview, write path by phase, read path, nodes, reconciler loops, identity (auth failures, cache hit rate).

#### M4.O2 Runbooks

**Deps:** M4.O1

- One runbook for each alert, and one for each failure mode an operator acts on. That covers node loss and disk replacement, PG failover and PITR, restoring a repo, rotating host keys, rotating the CA and mTLS certificates, draining and adding routers and nodes, a stuck reconciler, the F14 documented limit (how to find out which pushes were lost), tenant erasure, principal erasure, KEK rotation, and responding to a leaked secret (rotate, revoke, rewrite history, purge).

#### M4.O3 Tracing and logs

**Deps:** M0.3

- End-to-end trace of a push (router → nodes → PG), sampled. Access logs for reads with principal, repo, bytes, duration and replica.

### Security

#### M4.X1 mTLS and secrets

**Deps:** M0.6

- Automated certificate issuance for services (cert-manager on Kubernetes, an internal ACME or Vault PKI on bare metal), rotation without restarts, and SAN checks on both ends (routers accept only node identities from nodes, and the reverse).
- Secrets: host keys, TLS keys and bucket credentials come only from the secret store. Startup refuses world-readable secret files.

#### M4.X2 Review

- A threat model document covering the router as the internet-facing parser (pkt-line, SSH, HTTP), multi-tenant authorization, node compromise (F23, F35), supply chain, the data classes (design §11.6), every role that bypasses RLS, and the erasure paths.
- Fuzzing in CI for `pktline`, the receive-pack command parser, the JWT and token parsers, and the path normaliser.
- A dependency audit: `govulncheck` clean, licences recorded (no AGPL dependencies, design §10.4).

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
