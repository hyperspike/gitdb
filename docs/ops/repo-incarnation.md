# Repo incarnations: a node never serves another repo's directory

**The bug (found on minikube, 2026-12-28).** A node keeps each replica at `repos/NN/<id>.git`, where `<id>` is `repos.id`. Nothing on disk said which repo a directory belonged to. In the incident, the volume provisioner names directories after the claim, so a reinstall gave a fresh database the old node's disk. The new database numbered its repos from 1 again, and a newly created repo 2 found the old install's `2.git`. Three steps let the old content out:

1. **Restart recovery skipped it.** At start, `Recover` walked the disk. `2.git` had no replica row yet, so it was an orphan. Recovery left it alone, which is right, but still marked repo 2 as checked for the rest of the process.
2. **`CreateRepo` adopted it.** `CreateRepo` is idempotent: a directory that exists with the right object format is taken as already created.
3. **The first push couldn't apply.** The disk's refs matched neither side of generation 1, so `Apply` failed with "needs heal". The router, finding no current replica, served the read anyway from the replica behind (`serving a read behind repos.generation`). That replica's refs were the old repo's, and upload-pack serves the disk's refs. About ten seconds later the heal loop converged the refs to PostgreSQL's, and reads were right again.

PostgreSQL itself can reuse an id too. A point-in-time recovery winds `repos_id_seq` back, so a repo created after the target time loses its row, and the next repo created gets its id. The nodes keep running through a PITR ([pg-pitr.md](pg-pitr.md)), so they still hold the lost repo's directory. A reattached or restored PVC is the minikube case on real hardware.

**What a node's disk is.** PostgreSQL is the source of truth for refs and generations (I2, I4). A node's directory holds the objects and a copy of the refs. That copy must equal PostgreSQL's refs at the replica's `applied_generation`, because upload-pack serves it. Objects alone can't leak: nodes refuse wants that no ref reaches, and a ref names an object by its hash. Refs are the leak. So the check belongs where refs are trusted: before a directory is first used.

## Decision

**Each repo row gets an incarnation, and each repo directory records it.** Migration 0048 adds `repos.incarnation uuid NOT NULL DEFAULT gen_random_uuid()`. Every row has one, including those that exist when the migration runs. A node writes the value to `<repo>.git/gitdb-incarnation` when it creates the directory, before the directory is renamed into place. Before the directory is used it is compared with `repos.incarnation`, read in the same statement as the snapshot.

| Directory's stamp | What the node does |
|---|---|
| equals `repos.incarnation` | Uses it, then runs the usual restart recovery. |
| another value | **Quarantines it**: renames it to `quarantine/repos/<id>-<unix-nanos>.git` and logs an error. The replica is then missing: an empty PostgreSQL repo is recreated at once; otherwise the heal loop reseeds it from a sibling, and `CheckReplicas` reports it lost until then. |
| none (a directory from before 0048) | **Adopted** if its refs equal PostgreSQL's refs either at the replica's `applied_generation` or at the repo's current generation (the F8 crash case). Otherwise quarantined, as above. |
| no replica row (an orphan) | Left alone and **not marked as checked**, so the repo is checked again once a row appears. |

`CreateRepo` and every path that creates a directory (heal seeding, a restore's rebuild) also compare the stamp of a directory that already exists. Restart recovery now gates every entry point that reads the disk's refs or objects for a repo: `Prepare`, `Promote`, hooks, scans, sibling fetches, pool syncs and `LeavePool`, as well as the reads, applies, heals and backups it gated already. A sibling's heal therefore never fetches from a foreign directory.

**Quarantine, not wipe.** Quarantined directories are never deleted automatically. An operator can inspect them, for instance to recover pushes lost in a PITR (that runbook's step 7 already says their objects are still on the nodes), and then remove them. `gitdb_node_quarantined_repos` counts them, and GitDBRepoQuarantined fires while there are any ([runbook](runbooks.md#gitdbrepoquarantined)). Refusing to start, as a lost disk does (F13), would be wrong here. A foreign directory says nothing about the node's other replicas, and the node can't heal anything while it is down.

**No database-wide identity.** A per-database id (an `instance` uuid, or PostgreSQL's system identifier) would catch the cross-database case in one comparison at start. Per-repo incarnations catch that case too, since a different database means different uuids. They also catch the one a database identity can't: id reuse within one database after a PITR. A database id would also have to survive a CNPG recovery from backup (same system identifier) while changing on a fresh install. That works, but it adds a second rule for no extra cases. Pools (`pools/<id>.git`) aren't stamped. A pool holds only objects, and its members' refs come from their own verified directories, so a foreign pool can't put content behind a ref. At worst its objects are reused under the hashes they already have.

## A restored database

- **Repo restore** (`gitdb-admin restore`) is a forward generation on the same row. The incarnation is unchanged and the directory is reused.
- **A deleted repo brought back** within `delete_grace` keeps its row and its directory, so it matches.
- **PostgreSQL PITR** keeps the incarnations of the repos that existed at the target time, so their directories match. Where a directory is ahead of PostgreSQL, that is I2, handled as before by `gitdb-admin pitr-resync` and the heal loop. Repos created after the target time lose their rows, so their directories become orphans. If the id is reused, the new row has a new incarnation and the orphan is quarantined, not adopted.
- **A fresh install or a new database on an old disk** never matches: every directory there is quarantined on first use. An unstamped directory survives only if its refs happen to equal the new repo's, for instance both empty, and then its content is what PostgreSQL says anyway.

## Other cases

- **Reattached PVC, a new node, a reused machine.** These behave as above. A new node's empty disk has nothing to check. A dead node is never revived under its id, as before (F13).
- **Upgrade path.** 0048 gives every existing repo an incarnation. On their first use after the upgrade, nodes adopt their existing directories by the refs check and stamp them. The adoption is logged once per repo. A directory that fails the check at the upgrade is quarantined and healed from a sibling. A single-replica repo in that state is reported lost, and `gitdb-admin restore --rebuild` is how it comes back, as for any lost replica.
- **Rollback.** The previous release ignores the column and the stamp file.

## Not covered

- An admin who copies a repo directory by hand between repos must copy the stamp too, or the copy is quarantined.
- A disk swapped under a running node isn't detected until the node restarts: the check runs once per repo per process.
