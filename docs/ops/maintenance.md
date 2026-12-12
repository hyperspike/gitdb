# Repository maintenance

Each storage node maintains its own copies of repos (design §8.1). Maintenance never changes refs, so it never moves a generation, and its `git` processes run in the maintenance class: the maintenance cgroup when one is configured, otherwise under `nice -n 19` and `ionice -c 3` (idle), below pack transfer (`nice -n 10`, best-effort 7) so clones keep their latency. At most `maint_workers_per_disk` (default 2) run at once on a node, and each repack uses `maint_pack_threads` (default 1) threads; raise it on nodes with idle cores to finish repacks sooner. To check the effect on a cluster under load, see `make maint-load` (M3.T3).

| When | What |
|---|---|
| 10s after a repo's last write | `git multi-pack-index write --bitmap`; or, if the repo has more than 15 packs or 1,000 loose objects, a geometric repack |
| Hourly, for repos written since the last one | `git repack --geometric=2 -d -l --write-midx --write-bitmap-index` |
| Daily, for repos written since the last one | `git commit-graph write --reachable --changed-paths --split` |
| Weekly per replica, driven by the reconciler | `git repack -a -d -l --cruft --cruft-expiration=<prune_grace>`, then `git prune --expire=<prune_grace>`, then the index, commit-graph and reftable compaction |

The node tracks the light triggers in memory for repos written since it started; a repo nobody writes needs none of them. The weekly run is scheduled from PostgreSQL (`replicas.maintained_at`), so it survives restarts and leader changes.

**One replica at a time.** The reconciler picks at most one replica of a repo per pass and holds a lease (`replicas.maint_started_at`) while it runs, so a repo always has replicas that aren't repacking. A failed run keeps its lease until it expires (2h) and is then retried. `gitdb_maintenance_runs_total{result}` counts runs.

**Only current replicas prune (I5).** A lagging replica may hold promoted packs for generations it hasn't applied: its own refs don't reach those objects, but PostgreSQL's refs do. The weekly run checks `applied_generation = repos.generation` before the repack and again, under the repo lock that Promote and Apply take, immediately before `git prune`. A lagging replica is skipped and gets its turn once it has caught up.

**prune_grace** (default 14 days) is how long an unreachable object survives. It also covers a push racing the repack: its objects are either still in its quarantine or newer than the grace.

## Fork networks

`gitdb repo fork <org>/<repo> [--to <org>] [--name <name>]` forks a repo (design §8.2). The first fork creates an object pool, `pools/<shard>/<pool_id>.git`, on the upstream's nodes, and every fork in the network is placed on those nodes. A fork links to the pool through `objects/info/alternates`, so it stores only the objects pushed to it. The upstream keeps its own copy and never depends on the pool. Forks of `restricted` and `regulated` repos stay in the same org and are at least as protected as the source.

The reconciler syncs each pool replica every 10 minutes: it fetches every member's refs into `refs/members/<repo_id>/*` and drops the refs of members that were deleted or detached. Each pool replica gets the weekly cruft repack and prune after a sync, one replica at a time. Because every member's refs are in the pool, an object the pool drops is unreachable from every member and older than `prune_grace`. `gitdb_pool_syncs_total{result}` counts syncs.

`gitdb repo detach <org>/<repo>` takes a fork out of its network. Each replica copies the objects it borrows and unlinks; only then is the pool forgotten in PostgreSQL. If a node is down, the command fails and can be retried.
