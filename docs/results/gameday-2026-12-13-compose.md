# Game day rehearsal, 2026-12-13 (compose)

Raw output of `scripts/gameday.sh` (M4.G1); the write-up is [gameday-2026-12-13.md](../gameday-2026-12-13.md). The upgrade ran first, on a fresh cluster; the other scenarios ran on the cluster it left. "f60cb74-dirty" is f60cb74 plus the uncommitted G1 changes, committed afterwards.

Build f60cb74-dirty; load 4m per scenario; 10 CPUs, 8319438848 bytes for Docker.

## 6. Rolling upgrade from f60cb74 to f60cb74-dirty

Schema before: 19.

Migrated to schema 20 under load in 1s; the previous build kept running.

| Service | Rolled at | Ready after | Caught up after |
|---|---|---|---|
| reconciler | 11:50:06 | 3s | n/a |
| node1 | 11:50:39 | 2s | 28s |
| node2 | 11:50:47 | 3s | 3s |
| node3 | 11:50:55 | 3s | 3s |
| node4 | 11:51:03 | 3s | 3s |
| node5 | 11:51:12 | 3s | 4s |
| router | 11:51:21 | 4s | n/a |

Load: `{"clones_failed":5,"clones_ok":9558,"failed":false,"longest_push_gap_s":2,"push_p50_ms":133,"push_p99_ms":710,"pushes_failed":11,"pushes_ok":7274,"seconds":361}` (exit 0)

Invariants: clean.

Images now:  5 gitdb-node:dev, 1 gitdb-reconciler:dev, 1 gitdb-router:dev.

## 1. Kill a node (node3)

| | Seconds after the kill |
|---|---|
| node3 marked dead (dead_after = 2m) | 161 |
| every repo back to RF=3 | 222 |
| re-replication alone | 61 |

Repos re-replicated: 16 replicas on node4/node5.

Load: `{"clones_failed":0,"clones_ok":5747,"failed":false,"longest_push_gap_s":2,"push_p50_ms":180,"push_p99_ms":1103,"pushes_failed":14,"pushes_ok":3787,"seconds":241}` (exit 0)

Invariants: clean.

## 2. Kill the router

Restarted 5s after the kill (standing in for the front door moving traffic to another router); /readyz passed 7s after the kill.

Load: `{"clones_failed":24,"clones_ok":4746,"failed":false,"longest_push_gap_s":7,"push_p50_ms":212,"push_p99_ms":1213,"pushes_failed":54,"pushes_ok":3343,"seconds":241}` (exit 0)

Invariants: clean.

## 3. Fail over the PostgreSQL primary

Killed pg1; pg2 was primary 20s later. pg1 restarted 30s after that, as a replica.

Load: `{"clones_failed":76,"clones_ok":4804,"failed":false,"longest_push_gap_s":19,"push_p50_ms":189,"push_p99_ms":1124,"pushes_failed":152,"pushes_ok":3500,"seconds":241}` (exit 0)

Invariants: clean.

## 4. Wipe a node's disk (node2)

node2 held 20 replicas. Restarted on the wiped volume, it logged:

```
gitdb-node: node: data directory lost: PostgreSQL has 20 replicas on node node2 and none is in /var/lib/gitdb/data/repos; leave the node down until it is marked dead and its replicas move (F13)
```

| | Seconds after the wipe |
|---|---|
| node2 marked dead (dead_after = 2m) | 151 |
| every repo back to RF=3 | 221 |
| re-replication alone | 70 |

Load: `{"clones_failed":0,"clones_ok":5081,"failed":false,"longest_push_gap_s":2,"push_p50_ms":187,"push_p99_ms":1448,"pushes_failed":9,"pushes_ok":3838,"seconds":241}` (exit 0)

Invariants: clean.

## 5. Restore one repo from backup alone

```

repo 54 (id 54) is at generation 406
restoring the backup of generation 180, taken 2026-12-13T12:13:34Z (the latest at or before generation 406)
  update refs/heads/p0 c6d523aa1804 -> 91e8adb2ecee
  update refs/heads/p1 40ab0d73c0fa -> 5dbfec816245
rebuilding the replicas from the backup chain; pushes after generation 180 are lost (ref_log names them)
queued restore job 1
restored: the repo is at generation 407
```

| | |
|---|---|
| generation at the loss | 406 |
| latest backup | generation 180, 45s before the loss |
| RPO | 226 pushes, 45s (bound: backup_interval = 2m) |
| RTO: gitdb-admin restore --rebuild | 3s |
| RTO: three replicas applied | 8s |

Load: `{"clones_failed":54,"clones_ok":6253,"failed":false,"longest_push_gap_s":1,"push_p50_ms":173,"push_p99_ms":1237,"pushes_failed":18,"pushes_ok":4891,"seconds":300}` (exit 0)

Invariants: clean.

## 5b. Restore rerun with GitDBRepoReplicasLost (after the rehearsal)

```
repo 66 (id 66) is at generation 571
restoring the backup of generation 307, taken 2026-12-13T12:46:58Z (the latest at or before generation 571)
  update refs/heads/p0 133f076dccec -> 46c3f1a00b57
  update refs/heads/p1 140255836ba1 -> 6088a5657d77
rebuilding the replicas from the backup chain; pushes after generation 307 are lost (ref_log names them)
queued restore job 3
restored: the repo is at generation 572
```

| | |
|---|---|
| generation at the loss | 571 |
| latest backup | generation 307, 45s before the loss |
| RPO | 264 pushes, 45s (bound: backup_interval = 2m) |
| detected (gitdb_repos_lost > 0; the alert fires 2m later) | 14s after the loss |
| RTO: gitdb-admin restore --rebuild | 7s |
| RTO: three replicas applied | 11s |

Load: `{"clones_failed":57,"clones_ok":8316,"failed":false,"longest_push_gap_s":2,"push_mean_ms":168,"push_p50_ms":129,"push_p99_ms":834,"pushes_failed":38,"pushes_ok":5789,"seconds":302}` (exit 0)

Invariants: clean.
