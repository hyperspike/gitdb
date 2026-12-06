# GitDB Design

Status: **Draft** · Last updated: 2026-12-06 · Build plan: [plan.md](plan.md)

GitDB is a distributed Git storage service for a single region holding tens of thousands of repositories. Repositories are stored as ordinary Git repositories on local NVMe, with three replicas each. Refs and replica state are kept in PostgreSQL, which is the only source of truth for what each repository contains.

![Architecture](architecture.drawio.png)

> Diagram source: [`architecture.drawio`](architecture.drawio). Open it in draw.io Desktop, the VS Code draw.io extension, or app.diagrams.net. The PNGs embed their diagram, so they open in draw.io too. Re-render with `make diagrams` (see [Diagrams](#diagrams)).

---

## 1. Goals and non-goals

**Goals**

- Every acknowledged push survives the loss of any single storage node.
- Ref updates are linearizable per repository. Two concurrent pushes can never both win against the same old value.
- Every fetch after a push sees that push (read-your-writes).
- Reads are served by unmodified `git upload-pack` against a local repository, so upstream Git performance work (multi-pack-index, commit-graph, bitmaps, protocol v2) comes for free.
- Few moving parts to operate: stateless Go services, one HA PostgreSQL cluster, and storage nodes.
- Point-in-time recovery of any repository, independent of the replicas, from backups in object storage (§9.2).

**Non-goals (v1)**

- Running across regions or availability zones with locality-aware placement.
- Serving millions of repositories. That scale changes the metadata design (see §14).
- Git LFS and a server-side merge or edit API.
- Cold-repo archival and bundle-URI clone offload. These are designed in §9.3–§9.4 but ship in v2.
- Moving individual packs of a hot repository to object storage (§9.5).
- Replacing `git` with a library for pack handling.

---

## 2. Components

| Component | Language / tech | State | Responsibility |
|---|---|---|---|
| **gitdb-router** | Go | stateless | Terminates SSH/HTTPS Git traffic, authenticates and authorizes, acts as the server side of `receive-pack`, tees pack streams to replicas, runs the ref CAS transaction, and routes reads. |
| **gitdb-node** | Go + `git` binary | local NVMe | gRPC daemon on each storage node. Stages and indexes packs, checks connectivity, moves objects into the repo, applies ref updates locally, serves `upload-pack`, and runs maintenance. |
| **Front door** | L4 LB: cloud NLB, HAProxy + keepalived, or MetalLB (§10.3) | per-deployment config only | Forwards SSH and HTTPS TCP to healthy routers, drains routers without breaking their connections, and preserves the client address. |
| **gitdb-reconciler** | Go | stateless (leader-elected through a PG advisory lock) | Heals lagging replicas, places new replicas, and schedules maintenance, pool syncs, backups and archival. |
| **PostgreSQL** | PG 16+, Patroni | primary + synchronous standby | Holds refs, the ref log, the repository generation, replica sets, transactions and node membership. |
| **Object storage** | S3-compatible (S3, R2, MinIO) | versioned bucket, object lock | Holds repo backup bundles, PG base backups and WAL, cold-repo archives (v2), and bundle-URI bundles (v2). Never on the hot read or write path. |

All three services are written in Go. See [language-evaluation.md](language-evaluation.md) for the comparison with Rust and V. Storage nodes use XFS on local NVMe. Repositories use the **reftable** ref backend (Git ≥ 2.45), so a multi-ref update is atomic on disk.

```
/var/lib/gitdb/
  repos/<shard>/<repo_id>.git      # bare repo, extensions.refStorage=reftable
  pools/<shard>/<pool_id>.git      # object pool for a fork network
  incoming/<txid>/                 # quarantine, same filesystem as repos/
```

---

## 3. Invariants

The whole design exists to keep these true. Every failure case in §12 has to preserve them.

- **I1 (objects before refs).** PostgreSQL commits a ref update to commit `C` only after a quorum of replicas has durably moved every object reachable from `C` into the live object store. For an archived repo (§9.3), the verified archive at `archived_generation` takes the place of the replica quorum.
- **I2 (no premature advertisement).** A replica reports `applied_generation = N` only once its local refs exactly match PostgreSQL's refs at generation `N` and it holds every object those refs reach.
- **I3 (fresh reads only).** Reads are routed only to replicas whose `applied_generation` is at least the generation the client has already seen. By default that means `= repos.generation`.
- **I4 (monotonic, ordered apply).** A replica's `applied_generation` only ever increases, one step at a time (`N-1 → N`) or by an explicit heal jump. Each step is a compare-and-swap in PostgreSQL.
- **I5 (safe pruning).** An object is pruned only on a replica that is current (`applied_generation = repos.generation`), and only once it has been unreachable for longer than `prune_grace` (default 14 days, and always longer than the maximum transaction lifetime).
- **I6 (two copies before one).** A repo's local replicas are only dropped for archival after a verified backup *and* a verified archive both exist at the same generation. Every committed generation therefore exists in at least two independent places.

Objects that exist but nothing references are always safe. Refs that point at missing objects are corruption. Every ordering decision in this document follows from that asymmetry.

---

## 4. Data model (PostgreSQL)

```sql
CREATE TABLE nodes (
  id              text PRIMARY KEY,
  grpc_addr       text NOT NULL,
  state           text NOT NULL CHECK (state IN ('active','draining','dead')),
  last_heartbeat  timestamptz NOT NULL,
  capacity_bytes  bigint NOT NULL,
  used_bytes      bigint NOT NULL DEFAULT 0,
  -- Advisory load, written with each heartbeat (§7.1). Used only to rank read replicas.
  active_upload_packs  int NOT NULL DEFAULT 0,
  bulk_queue_depth     int NOT NULL DEFAULT 0
);

-- HMAC keys for protocol v2 session tokens (§6, §10.3). Rotated by the reconciler.
CREATE TABLE router_keys (
  kid         text PRIMARY KEY,
  secret      bytea NOT NULL,
  not_before  timestamptz NOT NULL,
  not_after   timestamptz NOT NULL
);

CREATE TABLE pools (
  id          bigserial PRIMARY KEY,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE repos (
  id             bigserial PRIMARY KEY,
  path           text NOT NULL UNIQUE,              -- e.g. "org/project"
  object_format  text NOT NULL DEFAULT 'sha1' CHECK (object_format IN ('sha1','sha256')),
  pool_id        bigint REFERENCES pools(id),
  generation     bigint NOT NULL DEFAULT 0,         -- bumped on every committed ref change
  head           text NOT NULL DEFAULT 'refs/heads/main',
  read_only      boolean NOT NULL DEFAULT false,
  tier           text NOT NULL DEFAULT 'hot'
                 CHECK (tier IN ('hot','archiving','archived','rehydrating')),  -- §9.3
  archived_generation bigint,                      -- set while tier = 'archived'
  archive_key    text,                             -- s3 prefix of the committed archive
  last_access_at timestamptz NOT NULL DEFAULT now(),  -- updated lazily (at most hourly) by routers
  created_at     timestamptz NOT NULL DEFAULT now(),
  deleted_at     timestamptz
);

CREATE TABLE refs (
  repo_id  bigint NOT NULL REFERENCES repos(id),
  name     text   NOT NULL,                         -- "refs/heads/main"
  target   bytea  NOT NULL,                         -- raw object id (20 or 32 bytes)
  PRIMARY KEY (repo_id, name)
);

-- One row per committed generation. Replicas replay this to apply refs locally.
CREATE TABLE ref_log (
  repo_id       bigint NOT NULL REFERENCES repos(id),
  generation    bigint NOT NULL,
  txid          uuid   NOT NULL,
  updates       jsonb  NOT NULL,                    -- [{"name":..,"old":"hex","new":"hex"}]
  principal_id  bigint NOT NULL REFERENCES principals(id),  -- who pushed (§11)
  credential_id bigint REFERENCES credentials(id),           -- NULL for SSH certificates and federated JWTs
  auth_method   text   NOT NULL,                            -- 'token','ssh_key','ssh_cert','oidc_session','federated'
  committed_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (repo_id, generation)
);

-- Backup bundles in object storage (§9.2). A chain is one full bundle plus the incrementals on top of it.
CREATE TABLE backups (
  repo_id          bigint NOT NULL REFERENCES repos(id),
  generation       bigint NOT NULL,                -- refs in the bundle = PG refs at this generation
  kind             text   NOT NULL CHECK (kind IN ('full','incremental')),
  base_generation  bigint,                         -- incremental only
  object_key       text   NOT NULL,
  sha256           bytea  NOT NULL,
  bytes            bigint NOT NULL,
  verified_at      timestamptz,                    -- last successful restore test
  created_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (repo_id, generation, kind)
);

CREATE TABLE replicas (
  repo_id             bigint NOT NULL REFERENCES repos(id),
  node_id             text   NOT NULL REFERENCES nodes(id),
  state               text   NOT NULL CHECK (state IN ('healthy','healing','removing')),
  applied_generation  bigint NOT NULL DEFAULT 0,
  updated_at          timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (repo_id, node_id)
);
CREATE INDEX replicas_lagging ON replicas (node_id) WHERE state <> 'removing';

CREATE TABLE txns (
  id            uuid PRIMARY KEY,
  repo_id       bigint NOT NULL REFERENCES repos(id),
  router_id     text   NOT NULL,
  state         text   NOT NULL CHECK (state IN ('preparing','promoted','committed','rejected','aborted')),
  base_generation   bigint NOT NULL,
  commit_generation bigint,
  promoted_nodes    text[] NOT NULL DEFAULT '{}',
  started_at    timestamptz NOT NULL DEFAULT now(),
  finished_at   timestamptz
);
```

`ref_log` is pruned by generation once every replica of a repo has applied past it. Keep a configurable tail for audit.

### 4.1 Ref CAS transaction

This runs under `READ COMMITTED`. The `FOR UPDATE` lock on the repo row serializes ref changes per repository, so the CAS checks cannot race. The lock is taken only at commit time, never while a pack is streaming.

```sql
BEGIN;
SELECT generation, read_only FROM repos WHERE id = $repo FOR UPDATE;
-- abort if read_only
SELECT gitdb_effective_role($principal, $credential, $repo);  -- re-check access (§11.4); abort unless >= 'write'

-- For each command (old, new, name). Zero OID means "absent".
-- update:  UPDATE refs SET target=$new WHERE repo_id=$repo AND name=$name AND target=$old;  -- expect 1 row
-- create:  INSERT INTO refs VALUES ($repo,$name,$new) ON CONFLICT DO NOTHING;             -- expect 1 row
-- delete:  DELETE FROM refs WHERE repo_id=$repo AND name=$name AND target=$old;           -- expect 1 row
-- A row count of 0 marks that command "ng stale info".

UPDATE repos SET generation = generation + 1 WHERE id = $repo RETURNING generation;   -- = N
INSERT INTO ref_log (repo_id, generation, txid, updates, principal_id, credential_id, auth_method)
  VALUES ($repo, N, $txid, $accepted, $principal, $credential, $method);
UPDATE txns SET state='committed', commit_generation=N, finished_at=now() WHERE id=$txid;
COMMIT;
```

For **atomic pushes** (`git push --atomic`), any `ng` rolls back the whole transaction. For **non-atomic pushes**, the router runs each command as a savepoint, commits the ones that pass, and reports per-ref `ok`/`ng` exactly as `receive-pack` would. If nothing is accepted, the generation is not bumped.

PostgreSQL must run with `synchronous_commit = on` and a non-empty `synchronous_standby_names`. Otherwise a failover can lose pushes that were already acknowledged.

---

## 5. Write path (`git push`)

The pack moves outside the database. PostgreSQL only ever sees ref commands.

![Write path](diagrams/write-path.drawio.png)

<details>
<summary>Mermaid source (generates <code>diagrams/write-path.drawio</code>)</summary>

```mermaid
sequenceDiagram
    %% drawio: write-path
    %% icon C laptop
    %% icon R go
    %% icon P postgresql
    %% icon A git
    %% icon B git
    %% icon X git
    autonumber
    participant C as git client
    participant R as gitdb-router
    participant P as PostgreSQL
    participant A as node A (hook runner)
    participant B as node B
    participant X as node C

    C->>R: connect (ssh/https), receive-pack
    R->>P: lookup repo, replicas where applied_generation = generation
    R-->>C: ref advertisement (from PG refs)
    C->>R: commands + pack stream
    R->>P: INSERT txns (preparing, base_generation=G)
    par tee pack
        R->>A: Prepare(txid, cmds, pack…)
        R->>B: Prepare(txid, cmds, pack…)
        R->>X: Prepare(txid, cmds, pack…)
    end
    Note over A,X: quarantine: index-pack --strict --fix-thin,<br/>connectivity check, fsync
    A-->>R: PREPARED(input sha)
    B-->>R: PREPARED(input sha)
    R->>A: RunHooks(txid) — policy / pre-receive, in quarantine
    A-->>R: OK
    par promote
        R->>A: Promote(txid)
        R->>B: Promote(txid)
    end
    Note over A,B: move pack+idx into objects/pack, fsync dir
    A-->>R: PROMOTED
    B-->>R: PROMOTED
    R->>P: CAS ref txn → generation N
    par apply
        R->>A: Apply(N)
        R->>B: Apply(N)
    end
    A->>P: applied_generation N-1 → N
    B->>P: applied_generation N-1 → N
    R-->>C: report-status ok
    Note over X: lagging: reconciler heals node C later
```

</details>

### 5.1 Steps in detail

1. **Admission.** The router authenticates the client and authorizes `write` on the repo (§11), resolves `path → repo_id`, and loads the healthy replicas with `applied_generation = repos.generation`. If fewer than **Q** are current (Q = 2 of 3 by default), the push is rejected with a retryable error and the reconciler is nudged.
2. **Advertisement.** The router builds the `receive-pack` ref advertisement from the `refs` table, not from any replica. The router is the receive-pack server. It parses pkt-line commands, capabilities (`report-status`, `side-band-64k`, `atomic`, `push-options`, `quiet`, `object-format`), push options and push certificates. It then applies the ref rules and the credential's ref patterns that need only the commands (§11.3). Commands that fail get `ng` before any pack bytes are teed. For an atomic push, the whole push is rejected.
3. **Tee.** The router hashes the incoming pack stream and fans it out over gRPC client-streams to every current replica. Each chunk is read once and shared by all replicas (ref-counted, pooled). Buffering is bounded at two levels:
   - **Per replica** (`tee_replica_buffer`, default 8 MiB). A replica whose buffer stays full for `tee_drop_after` (default 5s) is dropped from the transaction without stalling the client, and healed later. If fewer than **Q** replicas remain, the push aborts with a retryable error.
   - **Router-wide** (`tee_buffer_budget`, default 1 GiB, counted once per chunk regardless of fan-out). Each chunk acquires budget before it is read from the client socket and releases it when the last replica has sent it. When the budget is exhausted the router simply stops reading, and TCP backpressure slows the clients. A new push waits up to `admission_wait` (default 10s) for its first chunk of budget, then is rejected with a retryable error.

   The per-replica limit alone does not bound memory: it scales with concurrent pushes × replicas. In the [tee spike](spike-router-tee.md), 64 concurrent pushes with 64 MiB per-replica buffers took the router to 1.5–1.8 GiB RSS. Larger buffers only let the router read further ahead of the disks. They do not raise sustained throughput.
4. **Prepare (on each node), inside `incoming/<txid>/`:**
   - `GIT_OBJECT_DIRECTORY=incoming/<txid>`, `GIT_ALTERNATE_OBJECT_DIRECTORIES=<repo>/objects`
   - `git index-pack --strict --fix-thin --stdin` (with a `--max-input-size` limit)
   - connectivity check: `git rev-list --objects --stdin --not --all --alternate-refs --quiet` over the new tips. This catches packs that are missing a tree or blob. `index-pack` alone does not.
   - fsync the pack, the idx and the directory, verify the input hash matches the router's, then reply `PREPARED`.
5. **Policy hooks.** The router asks one prepared node, the **hook runner**, to run policy checks against the quarantine: the force-push check from the ref rules (§11.3), and custom hooks such as file size limits and secret scanning. A rejection here means abort, and the quarantine is deleted. Hooks run **once**, never on every replica.

   The hook runner is not a leader and needs no election. Hooks only read the quarantine, and nothing they see takes effect until the PostgreSQL commit, so any prepared node gives the same answer. The router picks the first node to reply `PREPARED`. If the `RunHooks` call fails or times out, it retries once on another prepared node, then aborts with a retryable error. A hook *rejection* is final and is not retried elsewhere.
6. **Promote.** The router sends `Promote` to the prepared nodes. Each node renames `.pack` first and then `.idx` into `objects/pack/`, because readers discover packs through the `.idx`. It then fsyncs `objects/pack/` and replies `PROMOTED`. After this the objects are live but unreferenced, which is harmless.
7. **Commit.** Once **Q** nodes report `PROMOTED`, the router runs the CAS transaction (§4.1) and records the `promoted_nodes`. **This is the single commit point.**
8. **Apply.** The router sends `Apply(N)` to the promoted nodes. Under a per-repo local lock, each node reads `ref_log[N]`, checks that its local refs equal the `old` values, and runs `git update-ref --stdin` in one transaction (reftable makes this atomic). It then does a CAS in PostgreSQL: `UPDATE replicas SET applied_generation=N WHERE repo_id=$r AND node_id=$me AND applied_generation=N-1`.
9. **Reply.** The router waits for at least one `Apply` to finish (bounded by `apply_timeout`, default 5s) and then sends `report-status`. If the timeout fires, the push is still durable and is reported `ok`. Reads briefly wait for a replica to catch up (§6). Replicas that missed this generation are healed by the reconciler (§7).

### 5.2 Why this order

| If we committed in PG **before** promoting… | With this ordering instead… |
|---|---|
| A router crash after the commit leaves refs pointing at objects in `incoming/`. The sweeper deletes them and the repo is corrupt. | A router crash at any point before the commit leaves, at worst, unreferenced objects. A crash after it leaves a durable push that the reconciler finishes applying. |

---

## 6. Read path (`git fetch` / `clone`)

1. The router resolves the repo and picks a replica where `state='healthy'` and `applied_generation = repos.generation`. Among those it prefers the least loaded, with a stable hash on `repo_id` for page-cache locality. "Load" combines two advisory signals:
   - the router's own count of in-flight `UploadPack` streams to each node, which is exact and immediate but covers only this router;
   - `nodes.active_upload_packs` and `nodes.bulk_queue_depth` from the last heartbeat (§7.1), which cover the whole cluster but are up to `heartbeat_interval` old.

   The router ranks current replicas by the larger of the two upload-pack counts plus the bulk queue depth. It takes the `repo_id`-hash replica unless that replica's load exceeds the least loaded one's by more than `read_locality_slack`. It skips nodes with a stale heartbeat or an open circuit breaker (§7.1). Load never affects correctness. Only generation decides whether a replica may serve (I3).
2. If no replica is current, which happens only in the short window after a commit, the router waits up to `read_wait` (default 2s) for one to catch up. If none does, it serves from the replica with the highest generation and logs a freshness violation metric.
3. The router proxies the bytes to `git upload-pack` on that node (protocol v2). The node's local refs are, by I2, exactly PostgreSQL's refs at that generation.
4. **Stateless HTTP v2:** a single fetch can span several HTTP requests (`ls-refs`, then one or more `fetch` rounds). The router pins the session to one replica with a short-lived signed token, which verifies on any router (§10.3), and falls back to any replica with `applied_generation ≥` the generation it advertised. Objects only ever get added within `prune_grace`, so that fallback is safe.

Upload-pack configuration: `uploadpack.allowAnySHA1InWant=false` and `uploadpack.allowReachableSHA1InWant=false`, so objects that were promoted but rejected or orphaned can never be fetched. Also `pack.useBitmaps=true` and `repack.writeBitmaps=true`.

---

## 7. Reconciler

The reconciler is a single active instance, holding `pg_advisory_lock(gitdb_reconciler)`. It runs loops:

**Heal lagging replicas.** It selects `replicas` where `applied_generation < repos.generation` and `updated_at` is older than `heal_after` (default 10s, so in-flight Applies aren't raced). For each, it sends `Heal(repo, target=G)` to the lagging node, which:

1. Takes the per-repo local lock.
2. Picks a sibling with `applied_generation ≥ G` and fetches from it over the internal gRPC/`upload-pack` channel into a sync namespace: `git fetch <sibling> '+refs/*:refs/gitdb-sync/*'`. Healing is always object-level. Replicas repack independently, so their pack files are never byte-identical.
3. Reads PostgreSQL refs and the generation in a single snapshot (`REPEATABLE READ`), giving `(refs@G', G')` with `G' ≥ G`.
4. Applies `refs@G'` exactly. That means updating, creating and deleting refs to match, and dropping `refs/gitdb-sync/*`, all in one `update-ref --stdin` transaction.
5. Runs the CAS `applied_generation = g → G'`, where `g` is the value it read at the start. If the CAS fails, another Apply won the race, so it re-reads and retries.

**Replace replicas.** For a node marked `dead`, or past `heartbeat_ttl` plus `dead_after` (default 15m): for each affected repo, it inserts a new `replicas` row (`state='healing'`, `applied_generation=0`) on a node chosen by capacity and anti-affinity. It then heals that row, which seeds the repo by cloning from a sibling. When the new row is current it flips to `healthy`, and the dead row moves to `removing`. Repos with fewer than Q current replicas go first.

**Sweep transactions.** `txns` rows stuck in `preparing` or `promoted` longer than `txn_ttl` (default 1h) are marked `aborted`. Nodes delete `incoming/<txid>` for any txid that isn't live. Promoted but uncommitted objects are left for maintenance to prune once the grace period is up.

**Maintenance and pool scheduling.** See §8.

**Backups, archival and bundle publishing.** See §9. It schedules backups and restore tests (v1), and drives the archival and rehydration state machine and bundle-URI refreshes (v2).

### 7.1 Node liveness and coordination

**The storage layer has no leader and no gossip.** The router coordinates every push (§5), the three replicas are equal peers, and PostgreSQL arbitrates every state change through a CAS. So there is no per-repo primary to elect, no failover gap when a node dies (F2), and no split brain when a node is partitioned (F11). The consensus the system depends on is Patroni's, which keeps PostgreSQL itself available. This follows GitHub's Spokes, not Gitaly Cluster/Praefect, which elects a primary for each repo. Per-repo Raft is reconsidered only at the scale in open question 3.

**Heartbeats.** Each node updates its `nodes` row every `heartbeat_interval`: `last_heartbeat`, `used_bytes`, `active_upload_packs` and `bulk_queue_depth`. The heartbeat runs on the node's control plane, in the node process's own cgroup and off any bulk-plane lock or queue (§10.1). Otherwise a node busy with fsync-heavy Prepares would miss beats and look dead exactly when it is most loaded, as the [tee spike](spike-router-tee.md) showed for control RPCs.

The heartbeat drives two decisions with deliberately different speeds:

| Condition | Effect | Who acts | Reversible |
|---|---|---|---|
| `last_heartbeat` older than `heartbeat_ttl` | Not chosen for new reads or tees. Pushes continue with the other current replicas if at least Q remain. | each router, at admission | Yes, on the next heartbeat |
| `last_heartbeat` older than `heartbeat_ttl` + `dead_after` | Marked `dead`. Its replicas are re-placed (§7 "Replace replicas"). | the reconciler | No. Re-replication is expensive, so this stays slow. |

**Circuit breakers in the routers.** Each router keeps a breaker for each node. It opens after `breaker_failures` consecutive RPC failures or timeouts to that node, then lets one probe through after `breaker_cooldown` (half-open) and closes when the probe succeeds. While it is open, that router treats the node as if its heartbeat were stale. Breakers are local and advisory. They never write to PostgreSQL and never mark a node `dead`, so one router with a bad network path can't start re-replication.

**Why not gossip for liveness.** A SWIM failure detector (memberlist, §10.4) would notice a dead node in seconds. It would also flag nodes that are merely busy, which makes them flap under load. Fast avoidance is already covered by breakers and `heartbeat_ttl`. The slow, irreversible decision belongs in PostgreSQL, where a single reconciler makes it. Heartbeat writes are negligible load: hundreds of nodes × one row every 5s.

---

## 8. Maintenance and object pools

### 8.1 Per-node maintenance

Maintenance is scheduled per node and capped at `maint_workers_per_disk` (default 2), so `upload-pack` latency stays flat.

| Trigger | Action |
|---|---|
| After each Apply (async, debounced) | `git multi-pack-index write --bitmap` |
| More than 15 packs, or hourly | `git repack --geometric=2 -d --write-midx --write-bitmap-index` |
| Daily off-peak, or loose objects > 1000 | `git commit-graph write --reachable --changed-paths --split` |
| Weekly, on **current replicas only** (I5) | `git repack -a -d -l --cruft --cruft-expiration=<prune_grace>`, then `git prune --expire=<prune_grace>` |

Maintenance never changes refs, so it never bumps the generation. Each replica runs it independently.

A replica only prunes while holding the per-repo local lock and after confirming `applied_generation = repos.generation`. A lagging replica may hold promoted packs for generations it hasn't applied yet. Its local refs can't see those objects, but PostgreSQL's refs can.

### 8.2 Fork networks

- The first fork of a repo creates `pools/<pool_id>.git` on the **same replica set** as the upstream. Forks are always placed on the pool's replica set, which is a hard placement constraint.
- Members link to the pool through `objects/info/alternates`. Member repacks always pass `-l`, so they never copy objects out of the pool.
- **Pool sync:** the reconciler periodically has each pool replica fetch every member's refs into the pool under `refs/members/<repo_id>/*`. The pool's own ref namespace therefore covers everything any member can reach. That makes an ordinary `repack -a -d --cruft` on the pool safe: an object is unreachable in the pool only if it is unreachable in every member, and it is still protected by `prune_grace`.
- **Leaving a fork network** (on delete, or when a member's visibility changes): drop `refs/members/<repo_id>/*` from the pool. If the member still exists, run `git repack -a -d` in the member without `-l`, so it gets a full local copy before its alternates line is removed.

Pool replicas are not tracked by generation. Pool contents are a superset that's convenient to have, not a correctness boundary. Member repos still meet I1 and I2 on their own, because the connectivity check in §5 and healing in §7 both look through alternates.

---

## 9. Object storage

Object storage is never on git's hot path. Git reads packs randomly: it memory-maps `.idx` files and follows delta chains through `.pack` files, so a single clone turns into thousands of small reads that depend on each other. At 20–100 ms per S3 range request that ruins clone latency. A FUSE mount (s3fs, mountpoint-s3) under the repos is worse still: a page fault on a memory-mapped pack stalls `upload-pack` on S3, or kills it with SIGBUS. So object storage gets exactly three jobs, none of them in the request path:

| Use | Purpose | Ships |
|---|---|---|
| Backups (§9.2) | Disaster recovery and point-in-time restore of a repo | **v1** |
| Cold-repo archival (§9.3) | Cut NVMe cost for repos nobody touches | v2 |
| Bundle URIs (§9.4) | Move clone bandwidth off the storage nodes | v2 |

### 9.1 Bucket layout and access

```
s3://<bucket>/
  repos/<repo_id>/backups/<generation>-full.bundle
  repos/<repo_id>/backups/<generation>-incr-<base_generation>.bundle
  repos/<repo_id>/archive/<generation>/        # pack-*.pack, .idx, .bitmap, commit-graph, refs.json, manifest.json
  pools/<pool_id>/archive/<generation>/
  bundle-uri/<repo_id>/<generation>.bundle     # v2
  pg/                                           # managed by pgBackRest / WAL-G
```

- **Immutable keys.** Every key contains the generation and is written once. Nothing is updated in place.
- **The manifest is the commit marker.** `manifest.json` (refs, object format, generation, sha256 and size of every file) is uploaded last. A prefix without a manifest is garbage, and a lifecycle rule expires it after 7 days.
- **Least-privilege credentials.** Storage nodes get credentials that can only `PutObject` under `repos/` and `pools/`. Restore and rehydration use separate read credentials, and only the reconciler can delete. Bucket versioning plus object lock (compliance mode, set to the backup retention) means a compromised node, or a bug, cannot destroy backups.

### 9.2 Backups (v1)

Three replicas protect against losing a disk. They do not protect against a bad force-push, a deleted repo, or a bug that every replica faithfully applies. Backups do.

- **Scheduling.** The reconciler schedules an incremental bundle for any repo whose `generation` has moved since its last backup, at most once per `backup_interval` (default 1h). It schedules a full bundle every `backup_full_interval` (7d) or once an incremental chain gets longer than 24.
- **Consistent snapshots without a long lock.** A *current* replica (`applied_generation = repos.generation = G`) briefly takes the per-repo lock and reads its local refs. By I2 these equal PostgreSQL's refs at G. It releases the lock and then runs `git bundle create` from exactly those tips. Incrementals pass the previous backup's tips as negative refs (`^<oid>`). Objects are immutable, and I5 means nothing reachable can be pruned, so Applies that land while the bundle is being built don't matter.
- **Upload and record.** Upload with a checksum (S3 `x-amz-checksum-sha256`), then insert the `backups` row. The row is written only after the upload succeeds.
- **PostgreSQL.** Continuous WAL archiving plus nightly base backups (pgBackRest or WAL-G) to `pg/`, giving PITR for refs, `ref_log` and all metadata.
- **Restoring a repo** is an ordinary push:
  1. Pick the chain covering the target generation.
  2. Fetch the bundles into a fresh quarantine on Q nodes.
  3. Promote.
  4. Run a ref CAS transaction that sets refs to the bundle's refs.

  The generation therefore moves forward (`N+1`), never back, which keeps I4 intact, and the `ref_log` records the entry as `pusher = 'restore:<backup generation>'`. Restoring a deleted repo is the same, into a new `repos` row.
- **Verification.** A daily job restores a random sample (1% of repos, at least 20) into a scratch area, runs `git bundle verify` and `git fsck --connectivity-only`, compares refs with `backups.generation`, and stamps `verified_at`. An unverified backup does not count for I6.
- **RPO and RTO.** Losing all three replicas loses at most `backup_interval` of pushes for that repo, and the PG WAL still records which refs were lost. RTO for a single repo is bundle download time plus `index-pack`.

### 9.3 Cold-repo archival (v2)

Most repositories are cold. An archived repo keeps all of its metadata and refs in PostgreSQL, but its objects live only in object storage until someone touches it.

```
          last_access < now − archive_after                manifest + backup verified,
 hot ───────────────────────────────────────▶ archiving ──────────────────────────────▶ archived
  ▲                                              │       CAS generation unchanged          │
  │            push bumped generation / timeout  │                                        │ any fetch,
  └──────────────────────────────────────────────┘                                        │ push or admin op
  ▲                                                                                       ▼
  └──────────────────────────── replicas current, CAS tier ◀────────────────────── rehydrating
```

**Archiving (`hot → archiving → archived`):**

1. The reconciler picks repos with `last_access_at < now() − archive_after` (default 90d) and runs `UPDATE repos SET tier='archiving' WHERE id=$r AND tier='hot'`, recording `G = generation`. Fork networks are archived as a unit: the pool only after all its members (§8.2).
2. A current replica runs `git repack -a -d --write-bitmap-index` plus `git commit-graph write --reachable`, then uploads the pack, idx, bitmap, commit-graph and `refs.json` (refs at G) to `repos/<id>/archive/<G>/`, and the manifest last.
3. The reconciler checks I6: there must be a verified backup at generation G, and the manifest's checksums must match a `HEAD` of every object. If not, it takes a backup first.
4. Commit with a CAS: `UPDATE repos SET tier='archived', archived_generation=G, archive_key=$k WHERE id=$r AND tier='archiving' AND generation=G`. If a push landed in the meantime, `generation` has moved, the CAS fails, the repo goes back to `hot`, and the archive is orphaned and expired later.
5. Replicas move to `removing`. Nodes delete the local copies after `archive_grace` (7d), which keeps un-archiving cheap and gives a safety window.

Pushes are not blocked while a repo is `archiving`. They simply cancel the archival.

**Rehydrating (`archived → rehydrating → hot`):**

1. A fetch, push or admin call on an archived repo makes the router run `UPDATE repos SET tier='rehydrating' WHERE id=$r AND tier='archived'`. Exactly one router wins. The others just wait.
2. The reconciler places RF replicas. One node downloads the archive into `incoming/`, checks every file against the manifest, moves it into place and sets its local refs from `refs.json`. The other nodes `InternalFetch` from it. Each replica then sets `applied_generation = archived_generation`, which equals `repos.generation` because archived repos cannot change.
3. Once Q replicas are current: `UPDATE repos SET tier='hot' WHERE id=$r AND tier='rehydrating'`. The archive stays in S3. If the repo goes cold again with the generation unchanged, re-archiving is only a state flip, with no upload.
4. **Client experience.** The router holds the connection for up to `rehydrate_wait` (60s). If the repo still isn't hot, it answers with a git `ERR` pkt-line (`repository is being restored from archive, retry shortly`), which git clients print verbatim.
5. **Fork networks.** Rehydrating a member rehydrates its pool first. Member archives contain only the member's own objects (`repack -l`).

### 9.4 Bundle URIs for clone offload (v2)

For repos that are cloned often (over `bundle_uri_min_clones` per day), the reconciler publishes a full bundle at the current generation to `bundle-uri/<repo_id>/<G>.bundle`. The router then advertises it through protocol v2's `bundle-uri` command. The client downloads the bundle from object storage or a CDN, and then fetches only the recent changes from us.

- **Private repos** only get per-request presigned URLs with a short TTL (5 min). Bundle URLs are never public unless the repo is public.
- **Stale bundles are fine.** The client fetches the gap. Bundles are refreshed once the repo is more than `bundle_uri_max_lag` generations (default 500) or 1 day ahead of them.
- **Client opt-in.** Current git releases need clients to opt in to bundles that the server advertises (`transfer.bundleURI`). Treat this as a speed-up for CI fleets and power users that we configure, not as capacity planning.

### 9.5 Not supported: moving individual packs of a hot repo

Moving the old base pack of a *hot* repo to S3 while keeping its `.idx` local is not supported. Git has no remote-pack support, and FUSE puts S3 on the read path (see the top of this section). The only sound route would be to make object storage a git *promisor remote*, with lazy fetch of missing objects behind a gateway, the way partial clone works. That is a research item (§14), not a v2 feature.

---

## 10. Node API and transport

### 10.1 Node API (gitdb-node)

```proto
service Node {
  rpc Prepare(stream PrepareRequest) returns (PrepareResponse);  // header {txid, repo, cmds, input_sha} + pack chunks
  rpc RunHooks(RunHooksRequest) returns (RunHooksResponse);
  rpc Promote(PromoteRequest) returns (PromoteResponse);
  rpc Abort(AbortRequest) returns (AbortResponse);
  rpc Apply(ApplyRequest) returns (ApplyResponse);                // {repo, generation}
  rpc Heal(HealRequest) returns (HealResponse);                   // {repo, target_generation, sibling_hint}
  rpc UploadPack(stream PktLine) returns (stream PktLine);        // proxied reads
  rpc InternalFetch(stream PktLine) returns (stream PktLine);     // sibling-to-sibling heal
  rpc CreateRepo(CreateRepoRequest) returns (CreateRepoResponse);
  rpc RunMaintenance(MaintenanceRequest) returns (MaintenanceResponse);
}
```

**Two listeners.** A node serves the control RPCs (`Promote`, `Abort`, `Apply`, `Heal`, `RunHooks`, `CreateRepo`, `RunMaintenance`) and the bulk RPCs (`Prepare`, `UploadPack`, `InternalFetch`) on separate ports, each with its own gRPC server. Splitting connections on the client side (§10.2) is not enough. In the [tee spike](spike-router-tee.md), a no-op `Apply` on its own connection still saw p99 in the hundreds of milliseconds, and once seconds, while the node was busy with fsync-heavy Prepares. The node process itself was starved, not the transport. So on the node:

- Control handlers never wait on a bulk-plane lock, worker pool or queue. The per-repo lock that `Apply` takes (§5.1 step 8) is never held across a bulk operation.
- Bulk work is admission-controlled: at most `prepare_workers_per_disk` concurrent `index-pack`/connectivity checks per disk. Excess `Prepare` streams wait at the bulk listener, where the router's flow control absorbs them.
- `git` subprocesses for the bulk plane and maintenance run in a cgroup with a lower `io.weight` and `cpu.weight` than the node process, so the small fsyncs of `update-ref` and the PostgreSQL CAS are not queued behind multi-GiB pack writes on the same device.

All RPCs that change state are idempotent, keyed by `txid` or `(repo, generation)`. They carry a **fencing token**: the repo's `generation` or the txid. A late or duplicate message is a no-op, never a regression.

### 10.2 Transport

**Client-facing transport is fixed by git.** Clients speak SSH, smart HTTP (HTTP/1.1 or HTTP/2 through libcurl) and `git://`. Git's `http.version` setting doesn't offer HTTP/3, so QUIC is not an option toward clients. The router terminates SSH and HTTPS, and everything after that is internal.

**Internal traffic comes in two kinds** with opposite needs:

| Class | RPCs | Size | Sensitive to |
|---|---|---|---|
| Control | `Promote`, `Abort`, `Apply`, `Heal`, `RunHooks`, `CreateRepo`, `RunMaintenance` | bytes to KB | latency (p99) |
| Bulk | `Prepare` (pack tee), `UploadPack`, `InternalFetch` | up to GiB | throughput |

**v1: gRPC over HTTP/2 (TLS 1.3, mTLS between services).** It is mature in Go and comes with deadlines, cancellation, retries, health checks, interceptors for auth and metrics, and tooling such as `grpcurl`. Its known weaknesses for this mix, and the mitigations v1 ships with:

1. **TCP head-of-line blocking.** Every stream on a connection shares one TCP byte stream, so a lost packet stalls an `Apply` behind a multi-GiB tee. *Mitigation:* separate gRPC connections for control and bulk traffic to each peer (`ClientConn` per class), so control RPCs never queue behind bulk bytes. They connect to separate listeners on the node (§10.1), because a shared server process is the next place control can queue.
2. **Flow-control windows.** If the default windows aren't tuned, they cap per-stream throughput. grpc-go adjusts the window from measured bandwidth by default. *Mitigation:* set `InitialWindowSize` and `InitialConnWindowSize` explicitly on the bulk connections and benchmark them.
3. **Copies per message.** Packs carried as protobuf `bytes` chunks cost allocations and copies. *Mitigation:* 1 MiB chunks, pooled buffers, and a pass-through codec on the bulk services, so `UploadPack` and `InternalFetch` carry raw git pkt-line bytes without re-framing.

**Transport is hidden behind an interface.** Router, reconciler and node code depend on `transport.NodeClient`, never on gRPC types. Swapping the transport later changes one package.

```go
package transport

// NodeClient is everything callers need from a storage node.
// Implementations: grpc (v1), and possibly quic/http3 later.
type NodeClient interface {
    // Control plane: small, idempotent, fenced by txid or generation.
    Promote(ctx context.Context, repo RepoID, tx TxID) error
    Abort(ctx context.Context, repo RepoID, tx TxID) error
    Apply(ctx context.Context, repo RepoID, gen Generation) error
    Heal(ctx context.Context, repo RepoID, target Generation, sibling NodeID) error
    RunHooks(ctx context.Context, repo RepoID, tx TxID) (HookResult, error)

    // Bulk plane: raw byte streams, so the transport never re-frames packs.
    Prepare(ctx context.Context, hdr PrepareHeader) (PackWriter, error) // write pack, then Close() returns PREPARED
    UploadPack(ctx context.Context, repo RepoID) (io.ReadWriteCloser, error)
    InternalFetch(ctx context.Context, repo RepoID) (io.ReadWriteCloser, error)
}

type PackWriter interface {
    io.Writer
    // CloseAndVerify ends the stream and waits for the node's verdict.
    CloseAndVerify() (Prepared, error)
}
```

**Candidate later: QUIC.** If the benchmarks below show a need, the preferred route is **ConnectRPC (`connect-go`) over `quic-go`'s `http3` transport**. connect-go runs on any `net/http` transport, so the protobuf schemas, streaming and interceptors carry over. Bidirectional streaming over HTTP/3 must be verified end to end before committing to it. Hand-rolled framing on raw QUIC streams is out of scope. Git pkt-line already frames the bulk paths, and we'd be re-implementing gRPC's deadline, cancellation and retry behaviour.

| | gRPC / HTTP/2 / TCP | Connect / HTTP/3 / QUIC |
|---|---|---|
| Head-of-line blocking | per connection (mitigated by splitting control and bulk) | none across streams |
| Flow control | per stream + per connection (tune windows) | per stream + per connection |
| CPU per byte | lowest (kernel TCP, TSO, optional kTLS) | higher (userspace, GSO/GRO helps) |
| `sendfile` / zero-copy | possible | no |
| Ops | TCP everywhere, mature tooling | UDP through firewalls/LBs, weaker tooling |
| Go ecosystem | grpc-go (mature) | quic-go (mature), connect-go (mature), the combination less proven |

**Criteria for revisiting the transport.** Benchmark on production-shaped hardware: a 2 GiB tee to 3 replicas while running 500 concurrent small pushes and 200 concurrent clones. Switch to QUIC only if, after the v1 mitigations, at least one of these holds:

- `Apply` p99 latency during a large tee exceeds **2×** its idle p99, and the cause is traced to transport queueing, not to fsync or CPU. This needs routers and nodes on separate hosts. On a single shared VM the tee spike exceeded 2× for both Go and Rust purely from CPU and I/O contention ([spike-router-tee.md](spike-router-tee.md)).
- Per-stream bulk throughput stays below **70%** of link rate, and the bottleneck is the transport, not `index-pack` CPU or disk.
- The deployment grows across zones with measurable packet loss (≥ 0.1%), since TCP head-of-line blocking gets worse with loss.

Our expectation is that fsync, `index-pack` CPU and disk bandwidth bind long before the transport does. The point of the interface is to make that a measurement, not a debate.

### 10.3 Front door and router HA

Routers are stateless (§2), so router HA comes down to three things: getting client connections to a healthy router, taking a router out of service without breaking the connections it holds, and making every router look the same to a client.

**Shape.** The front door is **L4 only**. It forwards TCP and never terminates TLS or SSH, because the router has to own authentication, the `receive-pack` state machine and backpressure (§5.1 step 3). It runs no consensus and keeps no data. Routers serve SSH and HTTPS only. `git://` is not offered, because it has no authentication or encryption.

**Requirements, whatever the deployment target:**

1. **Connection-preserving drain.** Taking a router out of rotation stops *new* connections to it, while its existing connections keep flowing to it until they finish. Pushes and clones last seconds to minutes, so a front door that only stops sending new flows to a router once it has died is not enough.
2. **Health-checked membership.** The front door sends traffic only to routers whose `/readyz` passes.
3. **Client address preserved**, either because traffic arrives directly or through PROXY protocol v2. Rate limiting and audit logging need it. The PROXY-protocol listener accepts connections only from the front door's source ranges, so a client can't forge the header.
4. **Long-lived flows balanced by connection count** (`leastconn` or equivalent), not round robin. Pushes and clones vary in length by orders of magnitude.
5. **Dual-stack** VIPs (IPv4 and IPv6).

**Implementation for each target** (the deployment target itself is open question 6):

| Target | Front door | Notes |
|---|---|---|
| Cloud | Provider network LB (e.g. AWS NLB) in TCP mode | Deregistration delay of `drain_timeout` gives requirement 1. PROXY v2 or client-IP preservation gives requirement 3. |
| Bare metal (v1) | keepalived (VRRP) + HAProxy in TCP mode, active/passive pair | HAProxy's `drain` server state gives requirement 1, `send-proxy-v2` requirement 3, `balance leastconn` requirement 4. One active box has to carry peak clone bandwidth. When a VRRP failover happens, the connections through the old active box drop and clients retry (F27). |
| Bare metal (scale-out) | ECMP → stateless director tier → routers, in the style of GitHub's [GLB Director](https://github.com/github/glb-director) or Katran | Use this when one HAProxy box can't carry the bandwidth. GLB was built for git traffic: rendezvous hashing over a fixed forwarding table, plus "second chance" forwarding so that a draining router keeps its existing flows. |
| Kubernetes (on-prem) | MetalLB in BGP mode + kube-proxy in `nftables` mode (or Cilium) | Not IPVS mode, which kube-proxy deprecated in v1.35. **Needs verifying:** that draining a router pod (and the BGP withdrawal it may trigger) doesn't reset its in-flight connections. Until that's verified, run HAProxy in front as for bare metal. |

The front door doesn't need resilient hashing at the router tier, because the front door itself holds the per-flow state (HAProxy, the cloud LB, or GLB's second chance). Plain ECMP rehashing only matters when the front door's *own* nodes change, which is rare and is handled by clients retrying.

Routers don't announce the VIP themselves (for example by embedding a BGP speaker). That would be simpler, but withdrawing a route moves the router's existing flows to other routers along with the new ones, so it breaks requirement 1.

**State that every router or front-door node must share.** There is no runtime replicated state. What is shared is configuration and key material, fixed for each deployment:

| Shared item | Shared by | Source of truth | Rotation |
|---|---|---|---|
| SSH host keys (ed25519 + ECDSA) | all routers | secret store (Vault / Kubernetes Secret), mounted read-only | Rarely. Announce the new key first through OpenSSH's `hostkeys-00@openssh.com` (`UpdateHostKeys`) extension for `hostkey_overlap`, then switch. `x/crypto/ssh` doesn't send this global request by itself, so the router sends it. |
| TLS certificate and key for HTTPS | all routers | secret store / cert-manager / ACME | Automatic. Routers reload on change without restarting. |
| Session-token signing keys (§6 step 4) | all routers | PostgreSQL `router_keys` table: `(kid, secret, not_before, not_after)` | The reconciler adds a key every `session_key_rotation` and keeps the previous one valid. Routers cache keys and refresh them every minute. Tokens carry `kid`, bind `repo_id`, user and advertised generation, and expire after `session_token_ttl`. A forged token gains nothing, because authorization is checked again on every request. The worst a holder could do is pin their own read to an older replica. |
| Router backend set, VIP, BGP/VRRP settings | front-door nodes | deployment config (inventory or Kubernetes objects) | On scale events. Health checks decide which routers are live, not this list. |

**Health.** `/livez` passes while the process is serving. `/readyz` passes while the router is not draining *and* has reached PostgreSQL within the last `ready_pg_grace` (default 5s). The grace keeps a short PostgreSQL blip or a Patroni failover (F12) from pulling every router out of rotation at once. Losing PostgreSQL for longer does make all routers unready, which is correct: without it the router can neither resolve repos nor pick a current replica.

**Drain** (on SIGTERM, a rolling deploy, or scale-in):

1. Mark the router draining. `/readyz` fails, so the front door stops sending it new connections. Existing connections continue.
2. For HTTP, send `Connection: close` (HTTP/1.1) or `GOAWAY` (HTTP/2) after the current request. A protocol v2 fetch that continues on another router keeps working, because the session token verifies on every router.
3. For SSH, refuse new channels on existing connections and let the running `git-upload-pack` or `git-receive-pack` finish.
4. After `drain_timeout` (default 5m), close whatever is left. A push cut off before its PG commit leaves nothing committed (F1, F4, F5). A push cut off after it is F6/F7.
5. Rolling deploys replace one router at a time (`maxUnavailable: 1`), and keep at least `min_routers` ready.

**Sizing and admission.** Run at least `min_routers` = 3, spread across failure domains, so one router can be lost during a deploy. `tee_buffer_budget` and `admission_wait` (§5.1) apply to each router, so cluster-wide push capacity is roughly N × budget. Routers don't coordinate admission. `leastconn` keeps the load even enough. A router that is out of budget makes new pushes wait and then rejects them with a retryable error (F25). It stays in rotation, because pulling it would only push its load onto the others.

### 10.4 Gossip and leader election: what we take from Loki and Mimir

Grafana Loki and Mimir face a similar problem: stateless front ends, sharded stateful workers, and a strong preference not to run extra infrastructure. How they solve it:

- **The hash ring over memberlist.** Both use [dskit](https://pkg.go.dev/github.com/grafana/dskit/ring)'s ring with a memberlist (SWIM gossip) key-value store, and that is now the recommended default. Each instance keeps its own copy of the ring. It updates its own entry (tokens, state, heartbeat timestamp) and gossips only the changes. Incoming state is merged: ring `Desc` implements `memberlist.Mergeable`, including token-conflict resolution. Grafana moved off Consul to memberlist to drop a dependency, accepting that each instance sees a slightly different ring at any moment. An instance is treated as unhealthy only once its heartbeat is about a minute old, which leaves time for gossip to converge.
- **"Leader election" is ring ownership, not consensus.** Loki's compactor uses the ring to choose the single instance that runs compaction. Mimir's HA tracker, which picks one replica of each HA Prometheus pair as the leader, has run on memberlist since 2.17 and uses it by default since 3.0. Older Mimir docs said gossip was too slow for it, because distributors could briefly disagree about the leader. That's acceptable there because the only effect is deduplication.
- **The log is Kafka.** Mimir 3.0 made "ingest storage", with Kafka as the replicated, durable write log, the preferred architecture. The classic architecture (a quorum of ingesters) is still supported but is slated for deprecation. Loki's Kafka ingestion is experimental and optional.

**How this maps to GitDB:**

- **We don't need Kafka.** PostgreSQL already provides the replicated, ordered, durable log: `ref_log`, with synchronous replication to a standby (§4.1). Nodes replay `ref_log` (§5.1 step 8, §7) the way Mimir's ingesters consume a Kafka partition. Adding a second log would create a second source of truth.
- **Gossip is safe only where disagreement is harmless.** It is eventually consistent. Two instances can briefly both believe they own something. In GitDB that's acceptable only for work that a PostgreSQL CAS or a fencing token already arbitrates (§10.1: every state-changing RPC is idempotent and fenced). It must never decide ref order, generations, transaction state, or anything unfenced.
- **Candidate uses**, none of them in v1:
  1. *Sharding the reconciler.* Instead of a single leader holding an advisory lock (§2, F16), reconcilers would join a ring and each own a share of `repo_id`s, the way Mimir shards compactors. Two owners during convergence are harmless, because heals, maintenance and backups are idempotent and fenced. Trigger: one leader can't keep up, measured as reconciler loop lag above `heal_after` for a sustained period.
  2. *Fast node-failure hints for routers.* SWIM detects a dead node in seconds, much faster than `last_heartbeat` plus `dead_after`. A per-router circuit breaker on node RPC errors gives most of the same benefit with no gossip, so v1 uses circuit breakers (§7.1).
  3. *Not the front door.* It has no state to gossip (§10.3).
- **Libraries.** If we adopt a ring, use `hashicorp/memberlist` (MPL-2.0) directly or `grafana/dskit` (Apache-2.0). Don't copy code from Mimir or Loki, which are AGPLv3.

## 11. Identity and access

GitDB stands alone, but it uses the identity providers an organisation already has. **Who someone is** comes from outside: an OIDC provider, an SSH certificate authority, or a key or token registered with GitDB. **What they may do** lives in GitDB's PostgreSQL: orgs, teams, grants and ref rules. The router authenticates and authorizes every request itself (§2). There is no separate auth service on the hot path.

### 11.1 Principals

| Principal | Who | How it authenticates |
|---|---|---|
| **User** | A human using the git CLI | OIDC login through `gitdb login` (a session token), registered SSH keys, SSH certificates from a trusted CA, or personal access tokens |
| **Service account** | Long-lived automation, internal services such as a forge or code search, and deploy keys | Tokens and SSH keys registered to it, or federated workload tokens (below) |
| *Federated workload* | One CI job, or one Kubernetes pod | Presents a short-lived OIDC JWT from its own platform (GitHub Actions, GitLab CI, or a Kubernetes projected service-account token). A trust policy maps it to a service account. No row is stored per job. |

A **deploy key** is an SSH key on a service account, scoped to one repo. Federation gives CI jobs and in-cluster services one mechanism and no stored secrets: the platform issues the credential, and GitDB only stores the policy saying which claims it accepts.

### 11.2 Credentials

| Credential | Transport | Stored as | Lifetime | Revocation |
|---|---|---|---|---|
| Access token (`gdb_pat_…` personal, `gdb_svc_…` service, `gdb_ses_…` login session) | HTTPS | SHA-256 of the token. Tokens are 256-bit random, so a slow hash adds nothing, and lookup has to be one indexed read. | session `session_ttl` (12h). Others have a required expiry, at most `token_max_ttl`. | `revoked_at`, effective within `authz_cache_ttl` |
| SSH public key | SSH | SHA-256 fingerprint plus the key | until removed | delete the row |
| SSH certificate | SSH | nothing per certificate. The CA's public key is in `trusted_issuers`. | the certificate's `valid_before` | `ssh_revocations` (key ID or serial) |
| Federated OIDC JWT | HTTPS | nothing per token. The issuer and trust policies are in PG. | the token's `exp`, and at most `federated_token_max_ttl` | disable the trust policy |

Tokens carry a fixed prefix and a CRC32 suffix, so secret scanners can recognise a leaked GitDB token and the router can reject a mistyped one without a database lookup.

**On the wire.** Git over HTTPS sends HTTP Basic auth. The username is ignored and the password is the token or the JWT. `Authorization: Bearer` (through `http.extraHeader`) is also accepted. A request without credentials gets `401` with `WWW-Authenticate: Basic`, which makes git ask its credential helper. Over SSH the username is always `git`. The key or certificate identifies the principal. A certificate's valid principals must name a GitDB user, and the CA's `principal_pattern` must allow that name. An org's own CA can therefore be limited to that org's users.

**`gitdb login`** runs the OIDC device authorization grant against the configured IdP. GitDB is a public client, so there is no client secret to share between routers. On success the router issues a `gdb_ses_` token and `git-credential-gitdb` stores it in the user's credential helper. Teams marked `idp_group` take their membership from the token's `groups` claim at login. Group changes in the IdP therefore reach GitDB within `session_ttl`, and a removed user loses access when their session ends, or sooner if an admin disables the principal.

**Federated JWTs** are checked against the issuer's JWKS (cached, refreshed every `jwks_refresh`, and on an unknown `kid` at most once a minute). The checks: `iss` is a trusted issuer, `aud` equals that issuer's configured audience, `exp` and `nbf` within `clock_skew`, and a lifetime (`exp − iat`) no longer than `federated_token_max_ttl`. All of a trust policy's claim matchers must match (exact or glob, e.g. `repository = acme/api`, `ref = refs/heads/main`). If policies for more than one service account match, the request is rejected as ambiguous.

### 11.3 Authorization

Repos belong to an **org**, the first segment of `repos.path`. **Roles** on a repo are `read` (fetch, clone), `write` (push, subject to ref rules) and `admin` (manage grants and ref rules, delete the repo, bypass ref rules marked `admin_bypass`). A **grant** gives a role to a principal or a team, on an org (every repo in it) or on one repo.

```
effective(principal, credential, repo) =
    min( max(role of every grant to the principal or its teams, on the repo or its org,
             'read' if repo.public_read),
         credential scope.max_role )
    denied if the scope lists repos and doesn't include this one, or the principal is disabled
```

A credential's **scope** can only narrow what its principal may do: a repo list, a maximum role, and for writes a list of ref patterns. A CI token that may only push `refs/tags/v*` is a scope, not a separate role.

**Ref rules** are built in because they are policy every deployment needs. They are checked in two places:

- At admission (§5.1 step 2), from the commands alone, before any pack bytes are teed: which refs may be created, updated or deleted, the credential's ref patterns, and whether deletion is blocked.
- On the hook runner (§5.1 step 5), for the checks that need the object graph: blocking non-fast-forward updates (force pushes) on matching refs. That's `git merge-base --is-ancestor old new` against the quarantine.

Custom policy (file-size limits, secret scanning, and so on) stays a hook, and how hooks are packaged is still open question 1.

### 11.4 On the hot path

- **Caching.** Each router caches credential → principal and (principal, repo) → effective role, for `authz_cache_ttl`. Changes to grants, team membership, credentials and principals `NOTIFY gitdb_authz` with the affected ids, so routers usually drop entries within milliseconds. The TTL is the upper bound if a notification is missed, for example across a reconnect.
- **Checked when it matters.** Over HTTPS, every request is authorized. Over SSH, the check runs when the `git-upload-pack` or `git-receive-pack` command starts. A long clone finishes even if access is revoked partway through it. A push can't: the CAS transaction (§4.1) re-checks write access inside the same PostgreSQL transaction that moves the refs. A push started before a revocation commits only if it reaches PG before the revocation does.
- **Brute force.** Authentication failures are rate-limited per source address (from PROXY protocol, §10.3) and per presented key or token prefix, in each router.
- **Audit.** `ref_log` records the principal, the credential and the auth method of every committed push. Every change to an identity or access table is written to `audit_log` in the same transaction. Reads are logged to the router's access log, not to PG, because of their volume.

**Administration.** Admins use an HTTPS API on the routers (`/api/v1`), with the same authentication, and the `gitdb` CLI, which wraps it. The first admin is created by `gitdb-admin bootstrap`, which writes directly to PG, so a fresh cluster never has a default password.

### 11.5 Schema

```sql
CREATE TABLE orgs (
  id          bigserial PRIMARY KEY,
  name        text NOT NULL UNIQUE,
  created_at  timestamptz NOT NULL DEFAULT now()
);
-- repos gains: org_id bigint NOT NULL REFERENCES orgs(id), public_read boolean NOT NULL DEFAULT false

CREATE TABLE principals (
  id           bigserial PRIMARY KEY,
  kind         text NOT NULL CHECK (kind IN ('user','service')),
  name         text NOT NULL UNIQUE,              -- user login, or "org/name" for a service account
  owner_org_id bigint REFERENCES orgs(id),        -- service accounts belong to an org
  is_site_admin boolean NOT NULL DEFAULT false,
  disabled_at  timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE oidc_identities (                   -- links an IdP account to a user
  issuer        text   NOT NULL,
  subject       text   NOT NULL,
  principal_id  bigint NOT NULL REFERENCES principals(id),
  PRIMARY KEY (issuer, subject)
);

CREATE TABLE teams (
  id         bigserial PRIMARY KEY,
  org_id     bigint NOT NULL REFERENCES orgs(id),
  name       text   NOT NULL,
  idp_group  text,                                 -- membership synced from the OIDC groups claim
  UNIQUE (org_id, name)
);
CREATE TABLE team_members (
  team_id       bigint NOT NULL REFERENCES teams(id),
  principal_id  bigint NOT NULL REFERENCES principals(id),
  source        text   NOT NULL CHECK (source IN ('manual','idp')),
  PRIMARY KEY (team_id, principal_id)
);

CREATE TABLE grants (
  id            bigserial PRIMARY KEY,
  principal_id  bigint REFERENCES principals(id),
  team_id       bigint REFERENCES teams(id),
  org_id        bigint REFERENCES orgs(id),
  repo_id       bigint REFERENCES repos(id),
  role          text NOT NULL CHECK (role IN ('read','write','admin')),
  CHECK (num_nonnulls(principal_id, team_id) = 1),
  CHECK (num_nonnulls(org_id, repo_id) = 1)
);

CREATE TABLE credentials (
  id            bigserial PRIMARY KEY,
  principal_id  bigint NOT NULL REFERENCES principals(id),
  kind          text   NOT NULL CHECK (kind IN ('token','ssh_key')),
  lookup        bytea  NOT NULL UNIQUE,            -- sha256(token) or SSH key fingerprint
  public_key    bytea,                             -- ssh_key only
  scope         jsonb  NOT NULL DEFAULT '{}',      -- {"repos":[...], "max_role":"read", "ref_patterns":[...]}
  description   text,
  expires_at    timestamptz,                       -- required for tokens
  last_used_at  timestamptz,                       -- updated lazily, at most hourly
  revoked_at    timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE trusted_issuers (
  id                 bigserial PRIMARY KEY,
  kind               text NOT NULL CHECK (kind IN ('oidc','ssh_ca')),
  issuer             text NOT NULL UNIQUE,         -- OIDC issuer URL, or the CA key fingerprint
  audience           text,                         -- oidc: required aud
  ca_public_key      bytea,                        -- ssh_ca only
  principal_pattern  text,                         -- ssh_ca: which user names it may certify
  owner_org_id       bigint REFERENCES orgs(id),   -- NULL = site-wide (site admins only)
  login              boolean NOT NULL DEFAULT false -- oidc: used by `gitdb login`
);

CREATE TABLE trust_policies (                      -- federated workload → service account
  id            bigserial PRIMARY KEY,
  issuer_id     bigint NOT NULL REFERENCES trusted_issuers(id),
  claims        jsonb  NOT NULL,                   -- {"repository":"acme/api","ref":"refs/heads/*"}
  principal_id  bigint NOT NULL REFERENCES principals(id),
  scope         jsonb  NOT NULL DEFAULT '{}',
  disabled_at   timestamptz
);

CREATE TABLE ssh_revocations (
  issuer_id  bigint NOT NULL REFERENCES trusted_issuers(id),
  key_id     text,
  serial     bigint,
  CHECK (num_nonnulls(key_id, serial) >= 1)
);

CREATE TABLE ref_rules (
  id            bigserial PRIMARY KEY,
  org_id        bigint REFERENCES orgs(id),
  repo_id       bigint REFERENCES repos(id),
  pattern       text   NOT NULL,                   -- "refs/heads/main", "refs/tags/*"
  block_force   boolean NOT NULL DEFAULT true,
  block_delete  boolean NOT NULL DEFAULT true,
  min_role      text   NOT NULL DEFAULT 'write' CHECK (min_role IN ('write','admin')),
  admin_bypass  boolean NOT NULL DEFAULT false,
  CHECK (num_nonnulls(org_id, repo_id) = 1)
);

CREATE TABLE audit_log (
  id            bigserial PRIMARY KEY,
  at            timestamptz NOT NULL DEFAULT now(),
  actor_id      bigint REFERENCES principals(id),
  credential_id bigint REFERENCES credentials(id),
  action        text  NOT NULL,                    -- "grant.create", "credential.revoke", ...
  target        jsonb NOT NULL
);
```

An org admin can trust an issuer or CA only for their own org (`owner_org_id`). The policies it maps to can only name that org's service accounts, and a CA scoped to an org can only certify that org's users. Site-wide issuers, such as the IdP used for `gitdb login`, are managed by site admins.

---

## 12. Failure modes

Replication factor is 3 and Q = 2.

| # | Failure | State left behind | Recovery | Invariants |
|---|---|---|---|---|
| F1 | Client disconnects mid-stream | `txns` row in `preparing`, partial quarantines | Router sends `Abort`. The sweeper handles it if the router is also gone. | Nothing committed |
| F2 | One node dies during Prepare | 2 of 3 PREPARED | Continue with Q=2. The dead node is healed or replaced later. | I1 holds with 2 promoted |
| F3 | Two nodes die during Prepare | < Q PREPARED | Abort, and the client gets a retryable error | Nothing committed |
| F4 | Router dies after PREPARED, before Promote | Quarantines on disk | The sweeper aborts the txn and deletes `incoming/<txid>`. The client sees a dropped connection. | Nothing committed |
| F5 | Router dies after Promote, before PG commit | Unreferenced packs in `objects/pack` | Pruned after `prune_grace`. Not fetchable (§6 config). | Unreferenced objects are harmless |
| F6 | PG commit succeeds, router dies before Apply | PG at N, replicas at N-1 | Reconciler heals: the promoted packs are already local, so the fetch is a no-op and refs are applied. Reads wait or serve N-1 until healed (`read_wait`). | I1 (objects present), I2 (replicas stay at N-1 until applied) |
| F7 | PG commit succeeds, router dies before replying | Durable push, client sees an error | The client retries. The CAS fails with `stale info` because refs already moved, and `git` reports the ref as up to date or rejected. Documented as at-least-once ambiguity, the same as any Git server. | Correct state |
| F8 | Node crashes during Apply | reftable transaction either committed or not | On restart the node compares local refs with `ref_log`. If they match N, it CASes `applied_generation`. Otherwise it re-applies N. | I2, I4 |
| F9 | Stale `Apply(N)` arrives after a heal jumped to N+3 | — | The CAS `applied_generation = N-1` fails and the message is a no-op | I4 |
| F10 | Two routers push the same ref concurrently | Both prepare and promote | `FOR UPDATE` serializes them. The second CAS sees a different `old` and gets `ng`. Its objects are orphaned. | Linearizable refs |
| F11 | Node partitioned from PG and the routers | Node stuck at gen g | Excluded from writes and reads because its gen falls behind. Healed when the partition ends, replaced after `dead_after`. A partitioned node can never advance refs, since only the router's PG transaction does that. | No split brain |
| F12 | PG primary fails over mid-commit | Synchronous standby has the commit, or the txn was never acknowledged | If committed, it's F6/F7. If not, it's F5. Patroni guarantees an acknowledged commit is on the standby. | Requires synchronous replication |
| F13 | Disk loss on one node | All of that node's replicas gone | Mark the node `dead`, then the reconciler re-replicates, with under-replicated repos first | RF restored |
| F14 | Disk loss on both promoted nodes before the third heals | **Push lost** | None. This is the RF3/Q2 trade-off. Per-repo `write_quorum=3` closes the window at the cost of write availability. | Documented limit |
| F15 | Maintenance prune races an in-flight push | Promoted objects are new (mtime < grace) | Cruft expiration keeps them | I5 |
| F16 | Reconciler leader dies | Advisory lock released | Another instance takes the lock. All loops are idempotent. | — |
| F17 | Backup or archive upload dies midway | Objects under a prefix with no manifest or `backups` row | Ignored by readers, expired by the lifecycle rule. The repo stays `hot`, or goes back to it after a timeout. | Manifest is the commit marker |
| F18 | Push while `archiving` | `generation` moves past G | The final archival CAS fails. The repo stays `hot` and the archive is orphaned. | I1, I6 |
| F19 | Two routers try to rehydrate the same repo | — | The CAS `archived → rehydrating` lets exactly one win. The others wait. | — |
| F20 | Node dies mid-rehydrate | Partial `incoming/` | The reconciler places another node. The partial download is swept. | I2 (no refs until verified) |
| F21 | Object storage unavailable | — | Hot repos are unaffected. Archived repos are unavailable until it returns. Backups fall behind, and alerts fire on RPO. | Off the hot path by design |
| F22 | Archive corrupt (checksum mismatch on rehydrate) | — | Rehydrate from the backup chain at `archived_generation` instead, which I6 guarantees exists and is verified. | I6 |
| F23 | Compromised node tries to delete backups | — | Its write-only credentials can't delete, and object lock blocks deletes for the retention period. | — |
| F24 | Bad force-push or repo deletion replicated to all replicas | Valid but unwanted state | Restore from a backup as a forward push (§9.2). | I4 (generation never rewinds) |
| F25 | Router tee buffer budget exhausted (many large pushes at once) | Pushes in flight slowed by TCP backpressure; new pushes waiting for admission | New pushes past `admission_wait` get a retryable error. Nothing is buffered beyond `tee_buffer_budget`. | Nothing committed for rejected pushes |
| F26 | Router crashes | Its in-flight connections reset | The front door's health check removes it. Clients retry against another router. Push state is handled as F1, F4, F5 or F6/F7 depending on the phase. | Nothing beyond F1–F7 |
| F27 | Active front-door node fails (VRRP failover) | Connections through it reset | keepalived moves the VIP within seconds. Clients retry. | — |
| F28 | Drain exceeds `drain_timeout` | Long push or clone cut off | Same as F26 for that connection | — |
| F29 | Session signing key rotated during a multi-request fetch | Token signed with the previous key | The previous key stays valid for its overlap window. An expired token makes the client restart the fetch. | — |
| F30 | IdP or an issuer's JWKS endpoint unreachable | — | Routers keep using cached JWKS. Tokens, sessions, SSH keys and certificates already issued keep working. Only `gitdb login` and JWTs signed by a key the router hasn't seen yet fail, until the IdP is back. | — |
| F31 | `NOTIFY gitdb_authz` missed (router reconnecting to PG) | Stale authz cache | Entries expire within `authz_cache_ttl`. Pushes re-check access in the CAS transaction regardless (§11.4). | Writes never use stale access |

---

## 13. Operational defaults

| Setting | Default |
|---|---|
| Replication factor / write quorum | 3 / 2 |
| `apply_timeout` | 5s |
| `read_wait` | 2s |
| `heal_after` | 10s |
| `txn_ttl` | 1h |
| `heartbeat_interval` / `heartbeat_ttl` | 5s / 30s |
| `dead_after` | 15m (after `heartbeat_ttl`) |
| `breaker_failures` / `breaker_cooldown` | 5 / 10s |
| `read_locality_slack` | 4 in-flight streams |
| `prune_grace` | 14d |
| `maint_workers_per_disk` | 2 |
| Max pack input size | 2 GiB (configurable per repo) |
| Git version on nodes | ≥ 2.45 (reftable, geometric repack, cruft packs, MIDX bitmaps) |
| Internal transport | gRPC/HTTP2, mTLS; separate control and bulk `ClientConn` per peer |
| Bulk chunk size | 1 MiB (pooled buffers) |
| `tee_replica_buffer` / `tee_drop_after` | 8 MiB / 5s |
| `tee_buffer_budget` / `admission_wait` | 1 GiB per router / 10s |
| Node listeners | separate control and bulk ports |
| `min_routers` / `drain_timeout` | 3 / 5m |
| `ready_pg_grace` | 5s |
| `session_token_ttl` / `session_key_rotation` | 10m / 24h (previous key stays valid for one period) |
| `hostkey_overlap` | 30d |
| Front-door balancing | L4, `leastconn`, PROXY protocol v2 |
| `authz_cache_ttl` | 30s (NOTIFY usually invalidates sooner) |
| `session_ttl` / `token_max_ttl` | 12h / 1y (default token expiry 90d) |
| `federated_token_max_ttl` / `clock_skew` / `jwks_refresh` | 1h / 60s / 15m |
| `prepare_workers_per_disk` | 4 |
| Bulk stream / connection window | 16 MiB / 64 MiB (to be tuned by benchmark) |
| `backup_interval` / `backup_full_interval` | 1h (only if changed) / 7d |
| Backup retention (object lock) | 30d |
| Restore-test sample | 1% of repos per day, at least 20 |
| `archive_after` / `archive_grace` (v2) | 90d without access / 7d |
| `rehydrate_wait` (v2) | 60s |
| `bundle_uri_min_clones` / `bundle_uri_max_lag` (v2) | 100 per day / 500 generations or 1d |

Key metrics: push latency by phase (prepare, promote, commit, apply), replicas behind (count and age), reads served stale, number of repos below Q, quarantine bytes on disk, maintenance queue depth, backup age per repo (the RPO alert), restore-test failures, router tee buffer bytes in use and admission wait time, node bulk-queue depth, rehydrations per hour and their duration, and control-RPC p99 latency split by whether bulk traffic is in flight (the main input to the transport criteria in §10.2).

---

## 14. Open questions

1. **Custom policy hooks:** identity, access and ref rules are settled (§11). What remains is how custom hooks are packaged: plug-in RPCs or scripts on the hook runner, and how they're sandboxed.
2. **Advertise refs on reads from PG?** Serving `ls-refs` from PostgreSQL and passing only `fetch` through to git would remove read freshness from the replicas entirely. It costs a custom upload-pack front-end, and `upload-pack` would need to accept wants it can't reach from its own refs.
3. **Scaling past ~100k repos:** `ref_log` and `refs` partitioning, and moving reads of `replicas` to cache plus LISTEN/NOTIFY. If a single reconciler leader becomes the bottleneck first, shard it with a gossip ring (§10.4). That's cheaper than consensus. Going beyond that is the point where per-repo Raft with a shared WAL becomes worth its cost.
4. **SHA-256 repos and interop** with SHA-1 clients.
5. **Object storage:** which provider (S3, R2 or MinIO on-prem), whether to replicate the bucket to a second region for DR, and whether a promisor-remote design (§9.5) is ever worth it for very large hot repos.
6. **Deployment target:** Kubernetes with local PVs plus an operator, or bare metal with systemd. The front door is specified for both (§10.3). On Kubernetes, check that draining a router pod under MetalLB BGP mode doesn't reset its in-flight connections before relying on it without HAProxy in front.

---

## Diagrams

Diagram sources are kept in the repository and rendered with scripts:

| Source | Generated | How |
|---|---|---|
| `architecture.drawio` (hand-drawn) | `architecture.drawio.png` | `scripts/render-diagrams.sh` |
| ` ```mermaid ` blocks in this doc | `diagrams/<name>.drawio` → `.drawio.png` | `scripts/mermaid2drawio.py`, then `scripts/render-diagrams.sh` |

`make diagrams` runs both. For Mermaid diagrams, the Mermaid block is the source of truth: edit it rather than the generated `.drawio`, which gets overwritten. Vendor icons live in `docs/icons/` and are attached to participants with `%% icon <participant> <icon>` directives.
