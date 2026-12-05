# GitDB Design

Status: **Draft** · Last updated: 2026-12-05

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

**Non-goals (v1)**

- Running across regions or availability zones with locality-aware placement.
- Serving millions of repositories. That scale changes the metadata design (see §12).
- Git LFS, tiering cold packs to object storage, and a server-side merge or edit API.
- Replacing `git` with a library for pack handling.

---

## 2. Components

| Component | Language / tech | State | Responsibility |
|---|---|---|---|
| **gitdb-router** | Go | stateless | Terminates SSH/HTTPS Git traffic, authenticates and authorizes, acts as the server side of `receive-pack`, tees pack streams to replicas, runs the ref CAS transaction, and routes reads. |
| **gitdb-node** | Go + `git` binary | local NVMe | gRPC daemon on each storage node. Stages and indexes packs, checks connectivity, moves objects into the repo, applies ref updates locally, serves `upload-pack`, and runs maintenance. |
| **gitdb-reconciler** | Go | stateless (leader-elected through a PG advisory lock) | Heals lagging replicas, places new replicas, and schedules maintenance and pool syncs. |
| **PostgreSQL** | PG 16+, Patroni | primary + synchronous standby | Holds refs, the ref log, the repository generation, replica sets, transactions and node membership. |

Storage nodes use XFS on local NVMe. Repositories use the **reftable** ref backend (Git ≥ 2.45), so a multi-ref update is atomic on disk.

```
/var/lib/gitdb/
  repos/<shard>/<repo_id>.git      # bare repo, extensions.refStorage=reftable
  pools/<shard>/<pool_id>.git      # object pool for a fork network
  incoming/<txid>/                 # quarantine, same filesystem as repos/
```

---

## 3. Invariants

The whole design exists to keep these true. Every failure case in §10 has to preserve them.

- **I1 (objects before refs).** PostgreSQL commits a ref update to commit `C` only after a quorum of replicas has durably moved every object reachable from `C` into the live object store.
- **I2 (no premature advertisement).** A replica reports `applied_generation = N` only once its local refs exactly match PostgreSQL's refs at generation `N` and it holds every object those refs reach.
- **I3 (fresh reads only).** Reads are routed only to replicas whose `applied_generation` is at least the generation the client has already seen. By default that means `= repos.generation`.
- **I4 (monotonic, ordered apply).** A replica's `applied_generation` only ever increases, one step at a time (`N-1 → N`) or by an explicit heal jump. Each step is a compare-and-swap in PostgreSQL.
- **I5 (safe pruning).** An object is pruned only on a replica that is current (`applied_generation = repos.generation`), and only once it has been unreachable for longer than `prune_grace` (default 14 days, and always longer than the maximum transaction lifetime).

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
  used_bytes      bigint NOT NULL DEFAULT 0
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
  pusher        text   NOT NULL,
  committed_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (repo_id, generation)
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

-- For each command (old, new, name). Zero OID means "absent".
-- update:  UPDATE refs SET target=$new WHERE repo_id=$repo AND name=$name AND target=$old;  -- expect 1 row
-- create:  INSERT INTO refs VALUES ($repo,$name,$new) ON CONFLICT DO NOTHING;             -- expect 1 row
-- delete:  DELETE FROM refs WHERE repo_id=$repo AND name=$name AND target=$old;           -- expect 1 row
-- A row count of 0 marks that command "ng stale info".

UPDATE repos SET generation = generation + 1 WHERE id = $repo RETURNING generation;   -- = N
INSERT INTO ref_log (repo_id, generation, txid, updates, pusher) VALUES ($repo, N, $txid, $accepted, $pusher);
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
    participant A as node A (primary)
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

1. **Admission.** The router authenticates the user, resolves `path → repo_id`, and loads the healthy replicas with `applied_generation = repos.generation`. If fewer than **Q** are current (Q = 2 of 3 by default), the push is rejected with a retryable error and the reconciler is nudged.
2. **Advertisement.** The router builds the `receive-pack` ref advertisement from the `refs` table, not from any replica. The router is the receive-pack server. It parses pkt-line commands, capabilities (`report-status`, `side-band-64k`, `atomic`, `push-options`, `quiet`, `object-format`), push options and push certificates.
3. **Tee.** The router hashes the incoming pack stream and fans it out over gRPC client-streams to every current replica, with bounded buffers. A slow replica is dropped from the transaction once its buffer fills, without stalling the client. It is healed later.
4. **Prepare (on each node), inside `incoming/<txid>/`:**
   - `GIT_OBJECT_DIRECTORY=incoming/<txid>`, `GIT_ALTERNATE_OBJECT_DIRECTORIES=<repo>/objects`
   - `git index-pack --strict --fix-thin --stdin` (with a `--max-input-size` limit)
   - connectivity check: `git rev-list --objects --stdin --not --all --alternate-refs --quiet` over the new tips. This catches packs that are missing a tree or blob. `index-pack` alone does not.
   - fsync the pack, the idx and the directory, verify the input hash matches the router's, then reply `PREPARED`.
5. **Policy hooks.** The router asks one prepared node (the primary) to run policy checks against the quarantine, such as protected branches, file size limits and secret scanning. A rejection here means abort, and the quarantine is deleted. Hooks run **once**, never on every replica.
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

1. The router resolves the repo and picks a replica where `state='healthy'` and `applied_generation = repos.generation`. Among those it prefers the least loaded, with a stable hash on `repo_id` for page-cache locality.
2. If no replica is current, which happens only in the short window after a commit, the router waits up to `read_wait` (default 2s) for one to catch up. If none does, it serves from the replica with the highest generation and logs a freshness violation metric.
3. The router proxies the bytes to `git upload-pack` on that node (protocol v2). The node's local refs are, by I2, exactly PostgreSQL's refs at that generation.
4. **Stateless HTTP v2:** a single fetch can span several HTTP requests (`ls-refs`, then one or more `fetch` rounds). The router pins the session to one replica with a short-lived signed token, and falls back to any replica with `applied_generation ≥` the generation it advertised. Objects only ever get added within `prune_grace`, so that fallback is safe.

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

**Replace replicas.** For a node marked `dead`, or past its heartbeat TTL plus `dead_after` (default 15m): for each affected repo, it inserts a new `replicas` row (`state='healing'`, `applied_generation=0`) on a node chosen by capacity and anti-affinity. It then heals that row, which seeds the repo by cloning from a sibling. When the new row is current it flips to `healthy`, and the dead row moves to `removing`. Repos with fewer than Q current replicas go first.

**Sweep transactions.** `txns` rows stuck in `preparing` or `promoted` longer than `txn_ttl` (default 1h) are marked `aborted`. Nodes delete `incoming/<txid>` for any txid that isn't live. Promoted but uncommitted objects are left for maintenance to prune once the grace period is up.

**Maintenance and pool scheduling.** See §8.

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

## 9. Node API and transport

### 9.1 Node API (gitdb-node)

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

All RPCs that change state are idempotent, keyed by `txid` or `(repo, generation)`. They carry a **fencing token**: the repo's `generation` or the txid. A late or duplicate message is a no-op, never a regression.

### 9.2 Transport

**Client-facing transport is fixed by git.** Clients speak SSH, smart HTTP (HTTP/1.1 or HTTP/2 through libcurl) and `git://`. Git's `http.version` setting doesn't offer HTTP/3, so QUIC is not an option toward clients. The router terminates SSH and HTTPS, and everything after that is internal.

**Internal traffic comes in two kinds** with opposite needs:

| Class | RPCs | Size | Sensitive to |
|---|---|---|---|
| Control | `Promote`, `Abort`, `Apply`, `Heal`, `RunHooks`, `CreateRepo`, `RunMaintenance` | bytes to KB | latency (p99) |
| Bulk | `Prepare` (pack tee), `UploadPack`, `InternalFetch` | up to GiB | throughput |

**v1: gRPC over HTTP/2 (TLS 1.3, mTLS between services).** It is mature in Go and comes with deadlines, cancellation, retries, health checks, interceptors for auth and metrics, and tooling such as `grpcurl`. Its known weaknesses for this mix, and the mitigations v1 ships with:

1. **TCP head-of-line blocking.** Every stream on a connection shares one TCP byte stream, so a lost packet stalls an `Apply` behind a multi-GiB tee. *Mitigation:* separate gRPC connections for control and bulk traffic to each peer (`ClientConn` per class), so control RPCs never queue behind bulk bytes.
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

- `Apply` p99 latency during a large tee exceeds **2×** its idle p99, and the cause is traced to transport queueing, not to fsync or CPU.
- Per-stream bulk throughput stays below **70%** of link rate, and the bottleneck is the transport, not `index-pack` CPU or disk.
- The deployment grows across zones with measurable packet loss (≥ 0.1%), since TCP head-of-line blocking gets worse with loss.

Our expectation is that fsync, `index-pack` CPU and disk bandwidth bind long before the transport does. The point of the interface is to make that a measurement, not a debate.

---

## 10. Failure modes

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

---

## 11. Operational defaults

| Setting | Default |
|---|---|
| Replication factor / write quorum | 3 / 2 |
| `apply_timeout` | 5s |
| `read_wait` | 2s |
| `heal_after` | 10s |
| `txn_ttl` | 1h |
| `dead_after` | 15m |
| `prune_grace` | 14d |
| `maint_workers_per_disk` | 2 |
| Max pack input size | 2 GiB (configurable per repo) |
| Git version on nodes | ≥ 2.45 (reftable, geometric repack, cruft packs, MIDX bitmaps) |
| Internal transport | gRPC/HTTP2, mTLS; separate control and bulk `ClientConn` per peer |
| Bulk chunk size | 1 MiB (pooled buffers) |
| Bulk stream / connection window | 16 MiB / 64 MiB (to be tuned by benchmark) |

Key metrics: push latency by phase (prepare, promote, commit, apply), replicas behind (count and age), reads served stale, number of repos below Q, quarantine bytes on disk, maintenance queue depth, and control-RPC p99 latency split by whether bulk traffic is in flight (the main input to the transport criteria in §9.2).

---

## 12. Open questions

1. **Auth and policy:** how user identity is passed to the router (SSH keys and tokens), and whether policy hooks run as plug-in RPCs or as scripts on the primary.
2. **Advertise refs on reads from PG?** Serving `ls-refs` from PostgreSQL and passing only `fetch` through to git would remove read freshness from the replicas entirely. It costs a custom upload-pack front-end, and `upload-pack` would need to accept wants it can't reach from its own refs.
3. **Scaling past ~100k repos:** `ref_log` and `refs` partitioning, and moving reads of `replicas` to cache plus LISTEN/NOTIFY. Going beyond that is the point where per-repo Raft with a shared WAL becomes worth its cost.
4. **SHA-256 repos and interop** with SHA-1 clients.
5. **Archival tier:** moving cold repos' packs to S3 and keeping `.idx`, the MIDX and the commit-graph local.
6. **Deployment target:** Kubernetes with local PVs plus an operator, or bare metal with systemd.

---

## Diagrams

Diagram sources are kept in the repository and rendered with scripts:

| Source | Generated | How |
|---|---|---|
| `architecture.drawio` (hand-drawn) | `architecture.drawio.png` | `scripts/render-diagrams.sh` |
| ` ```mermaid ` blocks in this doc | `diagrams/<name>.drawio` → `.drawio.png` | `scripts/mermaid2drawio.py`, then `scripts/render-diagrams.sh` |

`make diagrams` runs both. For Mermaid diagrams, the Mermaid block is the source of truth: edit it rather than the generated `.drawio`, which gets overwritten. Vendor icons live in `docs/icons/` and are attached to participants with `%% icon <participant> <icon>` directives.
