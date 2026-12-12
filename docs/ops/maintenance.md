# Repository maintenance

Each storage node maintains its own copies of repos (design §8.1). Maintenance never changes refs, so it never moves a generation, and its `git` processes run in the maintenance class: the maintenance cgroup when one is configured, otherwise under `nice`/`ionice`. At most `maint_workers_per_disk` (default 2) run at once on a node.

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
