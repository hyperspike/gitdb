# Raw block storage and io_uring: parked until M1/M2 numbers exist

> Research note, 2026-12-06. Status: **Parked.** Context: [design.md](../../design.md), [language-evaluation.md §5](../../language-evaluation.md#5-what-would-change-the-decision), [plan.md](../../plan.md). Nothing here changes M0–M4. It records what we checked so the question can be reopened from evidence, not memory.

**Question.** Should gitdb-node store repositories directly on raw block devices (no filesystem), or use io_uring, the way some databases do? **Short answer:** not now. Neither git nor PostgreSQL does either thing. Both would mean replacing the `git` binary on the node, which only makes sense once a profile shows the filesystem, rather than the disk, is what limits us. We're willing to pay for a second language if a git replacement needs one; that trade-off is accepted in principle, but not yet triggered.

## Findings

**PostgreSQL does not use raw block devices.** It needs a filesystem for every storage location. Checked against the current (PG 19) docs:

- "In file system terms, a database cluster is a single directory under which all data will be stored." "Generally, any file system with POSIX semantics can be used for PostgreSQL." For SAN/iSCSI the docs say a filesystem is created on the block device ([creating-cluster](https://www.postgresql.org/docs/current/creating-cluster.html)).
- Tables and indexes are plain files under `PGDATA` ([storage-file-layout](https://www.postgresql.org/docs/current/storage-file-layout.html)). A tablespace location must be an existing empty directory ([CREATE TABLESPACE](https://www.postgresql.org/docs/current/sql-createtablespace.html)).
- PG 18 added asynchronous I/O: `io_method` = `worker` (default), `io_uring` or `sync` ([runtime-config-resource](https://www.postgresql.org/docs/current/runtime-config-resource.html)). `debug_io_direct` uses `O_DIRECT` and is "intended for developer testing only" ([runtime-config-developer](https://www.postgresql.org/docs/current/runtime-config-developer.html)). Both still go through files on a filesystem.
- Not checked: pgsql-hackers proposals for a raw-device storage manager.

Systems that do write to raw devices, if we need prior art: Oracle ASM, DB2 (raw containers), Aerospike, Ceph BlueStore.

**Git does not use io_uring or raw devices.** Its I/O is blocking system calls: `mmap` for pack reads, then `write`, `fsync` and `rename`. Its parallelism comes from threads (`pack-objects`, `index-pack`, parallel checkout). A GitHub code search of `git/git` on 2026-12-06 found no `io_uring` or `liburing`; the same search found 13 files for `fsyncMethod`, so the search itself worked. It only covers the default branch, and we didn't search the mailing list.

**Git's durability settings** (`Documentation/config/core.adoc`): `core.fsyncMethod` = `fsync`, `writeout-only` (default on macOS, may not survive a crash) or `batch` (loose objects only). The node pins `core.fsync=all` and `core.fsyncMethod=fsync` on every invocation ([M1.N1](../../milestones/m1-push-fetch.md#m1n1-gitexec)). We checked with git 2.54 that `GIT_CONFIG_COUNT` overrides repo config and shows as `command line:`, but that an explicit `git -c` beats it.

**Ways in, if we ever go below the filesystem:**

| Route | What it means | Cost |
|---|---|---|
| go-git `storage.Storer` (objects, refs, shallow, index, config, modules) | Our own on-disk format: extent allocator, WAL, ref updates by compare-and-swap | Replaces `index-pack`, `upload-pack`, `update-ref` and `repack` in-process. go-git is incomplete and slower than `git` for pack work, and has no reftable support. |
| go-git over a custom `billy.Filesystem` | Keep git's file layout, emulate a filesystem on a block device | Less code, but we inherit git's rename-and-lock atomicity and have to emulate it correctly. Usually the wrong choice for a database. |
| libgit2 custom object-store and ref backends (`git_odb_backend`, `git_refdb_backend`) | Same idea, in C | Needs cgo (git2go). Only worth it if a replacement for git justifies a second language anyway; Rust with gitoxide is the other candidate then. |

**Cheaper steps to take first**, in order: tune the filesystem (XFS or ext4 mount options, journal placement); batch writes into packs; use reftable; `O_DIRECT` and io_uring inside an in-process pack path that still writes files; only then a custom storage engine. PostgreSQL got its I/O gains (async I/O, `io_uring`) without leaving the filesystem.

## Why not now

- The [tee spike](../../spike-router-tee.md) showed the disk setting the pace under fsync, and `Apply` stalls caused by I/O starvation. A raw device has the same disk underneath, so it wouldn't help with either; cgroup `io.weight` (design §10.1) addresses the second.
- The node's correctness argument (I1) depends on filesystem semantics: quarantine in `incoming/<txid>/` on the same filesystem, pack-then-idx rename, directory fsync. Replacing those means re-proving durability from scratch.
- We don't yet know the deployment target (open question 6) or the production disk profile.

## Reopen when

1. M1/M2 profiles of a node under push load show time going to filesystem overhead (metadata updates, journaling, the cost of rename and fsync) rather than to device bandwidth. Measure on the M2 multi-host hardware (plan §6), not on the compose cluster.
2. **Or** pack handling has already moved in-process for another reason (language-evaluation §5 item 1). The marginal cost of io_uring there is then small.
3. **And** the cheaper steps above have been tried and measured.

If reopened, start with a spike like the router-tee one: ingest one 2 GiB pack plus 64 concurrent 16 MiB packs with fsync, comparing `git index-pack` on XFS, an in-process writer with io_uring and `O_DIRECT` on XFS, and a raw-device prototype. Decide by throughput, control-RPC p99 and the effort needed to prove I1 again.
