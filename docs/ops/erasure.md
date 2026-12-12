# Erasure

Design §11.10 publishes three bounded erasure paths. All three are break-glass `gitdb-admin` commands, run with the migrator's DSN (`GITDB_ADMIN_DSN`). They cannot be undone.

## A principal

```sh
gitdb-admin principal erase 4182 --yes
```

In one transaction:

- The principal is renamed `erased-<id>`, and `erased_at` and `disabled_at` are set.
- Its OIDC identities and credentials (tokens, SSH keys) are deleted.
- A personal org is renamed with it, and so are that org's repo paths, since both carry the login.

`ref_log`, `audit_log` and `secret_findings` keep the surrogate id. Their references to the deleted credentials become NULL. The `principal.erase` audit row names only the id. The data stays in PostgreSQL backups until they age out (`pg_backup_retention`, 30d).

## History inside a repo

The tenant rewrites the history and force-pushes. GitDB then removes the objects nothing reaches:

- **Replicas.** The weekly maintenance (cruft repack and prune) deletes them from every replica once they have been unreachable for `prune_grace` (14d). Fork pools also hold them until the pool's own repack has passed `prune_grace`.
- **Backups.** Once the chain ends in incrementals on a full older than `backup_full_interval` (7d), the reconciler takes a new full bundle, a *consolidating full*, even with no new push. When that full is older than `backup_retention` (30d), the `backup-expire` loop deletes the chain before it: each bundle, its manifest, then the row. `gitdb_backups_expired_total` counts these deletions.

The published bound is about 44 days after the force-push. Forks in other orgs keep their own copies, as on any git host.

## A tenant

```sh
gitdb-admin org erase acme --yes --by "ticket 1234"
gitdb-admin org erasure acme        # or the id; the name changes when it completes
```

**At the request**, in one transaction:

- The org is marked erased, and every repo is deleted (soft) and renamed, so nothing is served from that moment.
- The org's service accounts are disabled and their credentials revoked.
- Its memberships, teams and grants are deleted.
- `org_erasures` gets the `repos_closed_at` time, and `audit_log` gets `org.erase_requested`.

**The reconciler** (the `erasure` loop, every minute) then runs these steps in order, retrying a failed step on the next pass. `gitdb_org_erasures_total{result}` counts the passes, and `org_erasures.last_error` holds the latest failure.

| Step | What | Recorded in |
|---|---|---|
| Replicas | `DeleteRepo` on every node that isn't dead, then the `replicas` rows. A dead node's disk is wiped before it serves again. | `replicas_purged_at` |
| Pools | A pool only this org's repos used is deleted on its nodes (`DeletePool`). A pool shared with another org's fork syncs without the erased members and repacks: their refs go at once, and the objects only they reached go after `prune_grace`. | `pools_released_at` |
| Backups | Every object under `repos/<id>/` of the org's repos is deleted, then the `backups`, `backup_jobs` and `restore_jobs` rows. Under object lock a delete only hides the version until retention ends. | `backups_dropped_at` |
| KEK | Every version of the org's KEK is destroyed, and `org_keks.destroyed_at` is set. A bundle that survives (object lock, versioning, a copy) can't be decrypted again. | `kek_destroyed_at` |
| Finish | The org is renamed `erased-org-<id>`, and `audit_log` gets `org.erased`. | `completed_at` |

`gitdb-admin org erasure` prints each step's time against `erasure_window` (7d) and marks a late step `LATE`. It also prints the date by which PostgreSQL backups no longer hold the org (`pg_backup_retention`). With KMS, add the key's pending-deletion window (7–30 days on AWS).

## Settings that keep the bounds

The reconciler refuses to start unless both of these hold:

- `kek_snapshot_retention` (1d) is shorter than `erasure_window` (7d). This is the declared retention of the KEK store's own snapshots: OpenBao/Vault Raft snapshots, KMS backups. A destroyed KEK lives on in a snapshot, so configure the store to match.
- `kek_rotation` (90d) exceeds `backup_retention` (30d), so at most two KEK versions are live.

The telemetry ban (design §11.8) matters here too: crypto-shredding works only if no plaintext survives elsewhere.

**Not yet:** cross-org fork pools keep the erased org's unshared objects as cruft for `prune_grace` (14d), which is longer than `erasure_window`. Pruning a shared pool early would race the other members' pushes (F15).
