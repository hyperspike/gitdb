# Disk loss and write quorum

**A node loses its disk (F13).** When a node starts, it checks that the repos PostgreSQL says it holds are on its disk. If none of them are (the disk was lost or replaced), it refuses to start:

```
node: data directory lost: PostgreSQL has 812 replicas on node n3 and none is in /var/lib/gitdb/repos; leave the node down until it is marked dead and its replicas move (F13)
```

Leave it down. Once its last heartbeat is older than `heartbeat_ttl` + `dead_after` (30s + 15m by default) the reconciler marks it `dead` and re-replicates its repos onto other nodes, under-replicated repos first, at most `replace_concurrency` seeds per target node at a time. `gitdb-admin node dead <id>` skips the wait. Once it is dead the node starts again, but it stays `dead` and takes no replicas: a dead node never comes back under its id. To reuse the machine, add it as a new node with a new id ([Nodes and routers](nodes-and-routers.md#adding-a-node)). The game-day rehearsal measured this path: [gameday-2026-12-13.md](../gameday-2026-12-13.md). If only some repos are missing, the node starts and logs an error; the invariant checker (`gitdb-admin check --full`) lists them.

A disk that holds another database's repos (a reused volume) isn't lost: each directory is checked against its repo's incarnation on first use and quarantined if it isn't that repo's ([Repo incarnations](repo-incarnation.md)).

A node that served empty replicas instead would be worse than a dead one. PostgreSQL would still call them current, so the heal loop, which only heals replicas that are behind, would never repair them.

**Two disks lost before the third heals (F14).** A push is acknowledged once `write_quorum` replicas (default 2 of 3) have it. If both of those nodes lose their disks before the third replica has applied the push, the push is gone: PostgreSQL's refs name objects no replica holds, and the invariant checker reports it under I1. This is the documented cost of RF 3 with a quorum of 2.

A repo that can't accept that risk can raise its own quorum:

```sh
gitdb repo quorum acme/ledger 3        # every push waits for all three replicas
gitdb repo quorum acme/ledger default  # back to the cluster's write_quorum
```

With a quorum of 3, a push is refused while any replica can't take it, so the repo trades write availability for durability. A repo can raise the cluster's quorum but never lower it, and the quorum can't exceed the repo's replica count.

**Finding the pushes F14 lost.** The invariant checker shows which repos are affected:

```sh
gitdb-admin check --full    # I1: refs in PostgreSQL that name objects no quorum holds
```

For each repo it lists, find the newest generation any surviving replica applied. The pushes after it are the ones lost. `ref_log` names each one, who made it, and when:

```sql
SELECT l.generation, l.committed_at, p.name AS pusher, l.updates
  FROM ref_log l JOIN principals p ON p.id = l.principal_id
 WHERE l.repo_id = <id>
   AND l.generation > (SELECT max(applied_generation) FROM replicas WHERE repo_id = <id>)
 ORDER BY l.generation;
```

Then bring the repo back to a state that exists:

1. **Restore it** from its newest backup ([Backup and restore](backup-restore.md)) with `gitdb-admin restore <id>`. The restore commits a forward generation, so the repo is consistent again. If no replica of the repo survived at all, add `--rebuild`, which recreates the replicas from the backup chain.
2. **Tell the pushers** what was lost. Each listed push's `updates` give the refs and the commits they moved to. The pushers still have those commits locally and can push again.

The backup may predate the surviving replica's newest generation. In that case, also compare the restored refs with what that replica held.
