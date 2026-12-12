# Maintenance under load (M3.T3)

2026-12-12T20:44:13Z, 4 repos of 8 MiB, 4 pushers, 8 cloners, 1m0s phases over 8m0s.

| | idle | maintenance forced |
|---|---|---|
| clones (upload-pack) | 1156 | 899 |
| clone p50 | 1.488s | 1.981s |
| clone p90 | 2.229s | 2.46s |
| clone p99 | 4.154s | 3.494s |
| clone p100 | 4.649s | 4.237s |
| clone mean | 1.634s | 2.033s |
| clone cleanup mean, max | 46ms, 200ms | 68ms, 201ms |
| clone TempDir mean, max | 1ms, 15ms | 2ms, 18ms |
| pushes | 1409 | 1279 |
| push p50 | 655ms | 716ms |
| push p99 | 1.095s | 1.149s |

upload-pack p99 rise: 0.84x (limit 1.25x). Maintenance runs: 4408 (419 refused by the prune guard, errors 0). Clone errors: 0, push errors: 0.

## Second run

2026-12-12T20:52:50Z, 4 repos of 8 MiB, 4 pushers, 8 cloners, 1m0s phases over 8m0s.

| | idle | maintenance forced |
|---|---|---|
| clones (upload-pack) | 1170 | 877 |
| clone p50 | 1.521s | 2.048s |
| clone p90 | 2.187s | 2.546s |
| clone p99 | 2.607s | 3.193s |
| clone p100 | 3.279s | 3.419s |
| clone mean | 1.607s | 2.09s |
| clone cleanup mean, max | 48ms, 192ms | 71ms, 224ms |
| clone TempDir mean, max | 1ms, 51ms | 2ms, 38ms |
| pushes | 1379 | 1273 |
| push p50 | 681ms | 729ms |
| push p99 | 969ms | 1.134s |

upload-pack p99 rise: 1.22x (limit 1.25x). Maintenance runs: 3960 (321 refused by the prune guard, errors 0). Clone errors: 0, push errors: 0.

## Notes

- Both runs are on one laptop (Apple M-series, Docker Desktop for PostgreSQL), in testcluster:
  three nodes and two routers in one process, sharing every CPU and the one disk. A node's
  forced maintenance therefore also slows the other two nodes' upload-pack, which separate
  hosts don't do, and macOS has no ionice, so maintenance yields CPU (nice 19) but not IO.
- The first run's idle p99 (4.15s) is a noise spike; the second run, 1.22x, is the one to read.
  The median rises about 35% in both, and the gate is on p99 only (plan §5). Re-run on the M2
  benchmark hardware, one node per host, before treating the margin as real.
- "Forced" is far harsher than production: every replica runs maintenance back to back
  (about 8 runs a second across the cluster), including the weekly cruft repack and prune,
  which production runs once a week per replica.
- Earlier attempts that afternoon measured 1.41x and 1.53x. They ran the weekly job on all
  three replicas of a repo at once, which the reconciler never does, and the harness cut the
  last forced phase short. Without the weekly job, the light tasks alone gave 1.13x.
