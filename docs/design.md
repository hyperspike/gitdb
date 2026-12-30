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
- Git LFS.
- A server-side merge or edit API. *Revised 2026-12-20:* a public gRPC git API with server-side writes is now planned after v1, as M5 (plan.md §5), for Hagane, the Hyperspike forge.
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
  control_addr    text NOT NULL,                  -- control listener (§10.1)
  bulk_addr       text NOT NULL,                  -- bulk listener (§10.1)
  state           text NOT NULL CHECK (state IN ('active','draining','dead')),
  last_heartbeat  timestamptz NOT NULL,
  capacity_bytes  bigint NOT NULL,
  used_bytes      bigint NOT NULL DEFAULT 0,
  -- Advisory load, written with each heartbeat (§7.1). Used only to rank read replicas.
  active_upload_packs  int NOT NULL DEFAULT 0,
  bulk_queue_depth     int NOT NULL DEFAULT 0,
  -- Failure domains (§7, Placement); '' is unknown. The node's zone and host settings, or
  -- gitdb-operator on Kubernetes.
  zone            text NOT NULL DEFAULT '',
  host            text NOT NULL DEFAULT ''
);

-- HMAC keys for protocol v2 session tokens (§6, §10.3). Rotated by the reconciler.
CREATE TABLE router_keys (
  kid         text PRIMARY KEY,
  secret_wrapped bytea NOT NULL,                  -- wrapped by the platform KEK (§11.8)
  not_before  timestamptz NOT NULL,
  not_after   timestamptz NOT NULL
);

CREATE TABLE pools (
  id          bigserial PRIMARY KEY,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE repos (
  id             bigserial PRIMARY KEY,
  org_id         bigint NOT NULL REFERENCES orgs(id),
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
  public_read    boolean NOT NULL DEFAULT false,
  protection_level text NOT NULL DEFAULT 'standard'
                 CHECK (protection_level IN ('standard','restricted','regulated')),  -- §11.6
  deleted_at     timestamptz,
  UNIQUE (id, org_id),                             -- target of the org-fence composite FKs (ON UPDATE CASCADE: a transfer, M5.M1)
  CHECK (protection_level = 'standard' OR NOT public_read)
);

-- A renamed repo's old path, served until expires_at (M5.M1). Ids never change.
CREATE TABLE repo_redirects (
  path       text PRIMARY KEY,
  org_id     bigint NOT NULL REFERENCES orgs(id),
  repo_id    bigint NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos (id, org_id)
);

-- A repo offered to another org (M5.M1): frozen until the receiving org's admin accepts and the
-- reconciler moves it, or the offer is cancelled or expires. Spans two orgs, so not fenced.
CREATE TABLE repo_transfers (
  repo_id       bigint PRIMARY KEY REFERENCES repos(id),
  from_org_id   bigint NOT NULL REFERENCES orgs(id),
  to_org_id     bigint NOT NULL REFERENCES orgs(id),
  to_path       text   NOT NULL,
  was_read_only boolean NOT NULL,
  offered_by    bigint NOT NULL REFERENCES principals(id),
  offered_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  accepted_by   bigint REFERENCES principals(id),
  accepted_at   timestamptz,
  attempts      int    NOT NULL DEFAULT 0,
  retry_at      timestamptz NOT NULL DEFAULT '-infinity',
  last_error    text
);

CREATE TABLE refs (
  repo_id  bigint NOT NULL,
  org_id   bigint NOT NULL,                         -- org fence (§11.7)
  name     text   NOT NULL,                         -- "refs/heads/main"
  target   bytea  NOT NULL,                         -- raw object id (20 or 32 bytes)
  PRIMARY KEY (repo_id, name),
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);

-- One row per committed generation. Replicas replay this to apply refs locally.
CREATE TABLE ref_log (
  repo_id       bigint NOT NULL,
  org_id        bigint NOT NULL,                    -- org fence (§11.7); FK (repo_id, org_id) → repos
  generation    bigint NOT NULL,
  txid          uuid   NOT NULL,
  updates       jsonb  NOT NULL,                    -- [{"name":..,"old":"hex","new":"hex"}], or [{"name":"HEAD","head":"refs/heads/x"}] (SetHead)
  principal_id  bigint NOT NULL REFERENCES principals(id),  -- who pushed (§11)
  credential_id bigint REFERENCES credentials(id),           -- NULL for SSH certificates and federated JWTs
  auth_method   text   NOT NULL,                            -- 'token','ssh_key','ssh_cert','oidc_session','federated'
  committed_at  timestamptz NOT NULL DEFAULT now(),
  seq           bigint NOT NULL DEFAULT nextval('ref_log_seq'),  -- event stream order (M5.E1)
  xid           xid8   NOT NULL DEFAULT pg_current_xact_id(),    -- writer's transaction, for the stream's hold-back
  via           text   NOT NULL DEFAULT 'git',                   -- 'git' (a push) or 'api' (a public API write, M5.W1)
  idempotency_key text,                                          -- an API write's key, to answer its retry (M5.W1)
  acting_for_principal_id bigint REFERENCES principals(id),     -- the user a service acted for (M5.A3)
  PRIMARY KEY (repo_id, generation)
);

-- Backup bundles in object storage (§9.2). A chain is one full bundle plus the incrementals on top of it.
CREATE TABLE backups (
  repo_id          bigint NOT NULL,
  org_id           bigint NOT NULL,                -- org fence (§11.7); FK (repo_id, org_id) → repos
  generation       bigint NOT NULL,                -- refs in the bundle = PG refs at this generation
  kind             text   NOT NULL CHECK (kind IN ('full','incremental')),
  base_generation  bigint,                         -- incremental only
  object_key       text   NOT NULL,
  sha256           bytea  NOT NULL,
  bytes            bigint NOT NULL,
  wrapped_dek      bytea  NOT NULL,                -- bundle DEK wrapped by the org KEK (§11.8)
  kek_version      int    NOT NULL,
  aad_org_id       bigint REFERENCES orgs(id),     -- the org the stream is bound to, once the repo moved (M5.M1)
  cipher           text   NOT NULL DEFAULT 'aes-256-gcm-stream-v1',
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
  repo_id       bigint NOT NULL,
  org_id        bigint NOT NULL,                    -- org fence (§11.7); FK (repo_id, org_id) → repos
  router_id     text   NOT NULL,
  state         text   NOT NULL CHECK (state IN ('preparing','promoted','committed','rejected','aborted')),
  base_generation   bigint NOT NULL,
  commit_generation bigint,
  promoted_nodes    text[] NOT NULL DEFAULT '{}',
  started_at    timestamptz NOT NULL DEFAULT now(),
  finished_at   timestamptz
);
```

`ref_log` is pruned by generation once every replica of a repo has applied past it. Keep a configurable tail for audit. `ref_log` is also the outbox of the public API's ref event stream (M5.E1): consumers read it after a cursor, so the tail bounds how far back a consumer can resume.

### 4.1 Ref CAS transaction

This runs under `READ COMMITTED`. The `FOR UPDATE` lock on the repo row serializes ref changes per repository, so the CAS checks cannot race. The lock is taken only at commit time, never while a pack is streaming.

```sql
BEGIN;
SELECT set_config('gitdb.org_id', $org, true);              -- through SecureTx only (§11.7)
SELECT generation, read_only FROM repos WHERE id = $repo FOR UPDATE;
-- 0 rows here is an internal error (missing or wrong org context), never "not found" or "stale" (§11.7)
-- abort if read_only
SELECT gitdb_effective_role($principal, $credential, $repo);  -- re-check access (§11.4); abort unless >= 'write'

-- For each command (old, new, name). Zero OID means "absent".
-- update:  UPDATE refs SET target=$new WHERE repo_id=$repo AND name=$name AND target=$old;  -- expect 1 row
-- create:  INSERT INTO refs VALUES ($repo,$name,$new) ON CONFLICT DO NOTHING;             -- expect 1 row
-- delete:  DELETE FROM refs WHERE repo_id=$repo AND name=$name AND target=$old;           -- expect 1 row
-- A row count of 0 marks that command "ng stale info".

UPDATE repos SET generation = generation + 1 WHERE id = $repo RETURNING generation;   -- = N
INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, credential_id, auth_method)
  VALUES ($repo, $org, N, $txid, $accepted, $principal, $credential, $method);
-- plus one secret_findings row per finding returned by RunHooks (§11.9)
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

1. **Admission.** The router authenticates the client and authorizes `write` on the repo (§11), resolves `path → repo_id`, and loads the healthy replicas with `applied_generation = repos.generation`. Right after any commit the replicas are still applying it, so if fewer than **Q** are current (Q = 2 of 3 by default), admission re-reads every 50ms for up to `read_wait`, as reads do (§6). Only then is the push rejected with a retryable error and the reconciler nudged. The refs used to pre-check the commands (step 2) and the replica set are read at the same generation. If a commit lands between the two reads, both are read again rather than answering "fetch first" to commands whose old values may still hold.
2. **Advertisement.** The router builds the `receive-pack` ref advertisement from the `refs` table, not from any replica. The router is the receive-pack server. It parses pkt-line commands, capabilities (`report-status`, `side-band-64k`, `atomic`, `push-options`, `quiet`, `object-format`), push options and push certificates. It then applies the ref rules and the credential's ref patterns that need only the commands (§11.3). Commands that fail get `ng` before any pack bytes are teed. For an atomic push, the whole push is rejected, and every ref reports `atomic transaction failed`, as stock `receive-pack` does. Deleting a ref that doesn't exist (old and new both zero) is reported `ok` and commits nothing, also as stock does. If the ref does exist, a zero old value is stale. GitDB never does stock's "delete whatever is there".
3. **Tee.** The router hashes the incoming pack stream and fans it out over gRPC client-streams to every current replica. Each chunk is read once and shared by all replicas (ref-counted, pooled). Buffering is bounded at two levels:
   - **Per replica** (`tee_replica_buffer`, default 8 MiB). A replica whose buffer stays full for `tee_drop_after` (default 5s) is dropped from the transaction without stalling the client, and healed later. If fewer than **Q** replicas remain, the push aborts with a retryable error.
   - **Router-wide** (`tee_buffer_budget`, default 1 GiB, counted once per chunk regardless of fan-out). Each chunk acquires budget before it is read from the client socket and releases it when the last replica has sent it. When the budget is exhausted the router simply stops reading, and TCP backpressure slows the clients. A new push waits up to `admission_wait` (default 10s) for its first chunk of budget, then is rejected with a retryable error. A push already in flight waits at most `tee_drop_after` for each later chunk, then aborts with a retryable error and releases what it holds. Without that bound the budget can deadlock: pushes queued on a busy node (behind `prepare_workers_per_disk`, §7) hold budget in their replica buffers, while the pushes that node is running wait for budget that never frees.

   The per-replica limit alone does not bound memory: it scales with concurrent pushes × replicas. In the [tee spike](spike-router-tee.md), 64 concurrent pushes with 64 MiB per-replica buffers took the router to 1.5–1.8 GiB RSS. Larger buffers only let the router read further ahead of the disks. They do not raise sustained throughput.
4. **Prepare (on each node), inside `incoming/<txid>/`:**
   - `GIT_OBJECT_DIRECTORY=incoming/<txid>`, `GIT_ALTERNATE_OBJECT_DIRECTORIES=<repo>/objects`
   - `git index-pack --strict --fix-thin --stdin` (with a `--max-input-size` limit)
   - connectivity check: `git rev-list --objects --stdin --not --all --alternate-refs --quiet` over the new tips. This catches packs that are missing a tree or blob. `index-pack` alone does not.
   - fsync the pack, the idx and the directory, verify the input hash matches the router's, then reply `PREPARED`.
5. **Policy hooks.** The router asks one prepared node, the **hook runner**, to run policy checks against the quarantine: the force-push check from the ref rules (§11.3), the built-in secret scan (§11.9), and custom hooks such as file size limits. A rejection here means abort, and the quarantine is deleted. Hooks run **once**, never on every replica.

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

   *As built (M1):* there is no token yet. Every request, advertisement or `fetch` round, goes through steps 1–2 on its own. A current replica is at `repos.generation`, which is never below the generation an earlier request advertised, so each round lands on a replica that has every object the client was shown. What the token would add is page-cache locality across rounds, and the `repo_id` hash already gives most of that. A ref that moves between rounds can still produce `not our ref`, as it does with `git http-backend`.

Upload-pack configuration: `uploadpack.allowAnySHA1InWant=false` and `uploadpack.allowReachableSHA1InWant=false`, so objects that were promoted but rejected or orphaned can never be fetched. Also `pack.useBitmaps=true` and `repack.writeBitmaps=true`.

**Protocol v2 ignores those settings.** Its upload-pack serves any object the repo holds (checked against git 2.54, found by the F5 test in M2). So the node checks each v2 `fetch` request before git sees it. Wants that are current ref tips pass. Any other want must be a commit reachable from a ref, the rule v0 applies with `allowReachableSHA1InWant`. Anything else gets `ERR upload-pack: not our ref`. Ref tips are the usual case and cost one `for-each-ref`. The rest cost one `cat-file --batch-check` and one `rev-list --max-count=1 <wants> --not --all`. This is slightly more lenient than the v0 configuration, which allows tips only: a reachable commit can be fetched by id, which also covers a ref that moved between `ls-refs` and `fetch`. It is strictly safer than stock v2.

**Partial clone.** Client upload-packs run with `uploadpack.allowFilter`, limited to `blob:none`, `blob:limit` and `tree:<depth>`. `sparse:oid` stays off, as it makes the server read a file from the repo and match every path against it, and so does `combine`. A partial clone's lazy fetch asks for blobs and trees by id, so a v2 want that isn't a tip may also be a tree, blob or tag, when a ref reaches it. Those are looked for first in the trees of the `refs/heads/` tips, then in a bitmap walk of every ref (`rev-list --objects --use-bitmap-index --all`). Each walk stops at the last want it finds. On kubernetes (1.86M objects, 1,329 refs) the heads' trees take 0.6 s and the full walk 1.3 s. A checkout sends its missing blobs in one request, so this is paid once a checkout, not once a file. Objects no ref reaches are refused as before (F5). Under v0 a lazy fetch is refused, as v0 allows tips only. Git uses v2 unless told otherwise.

---

## 7. Reconciler

The reconciler is a single active instance, holding `pg_advisory_lock(gitdb_reconciler)`. It runs loops:

**Heal lagging replicas.** It selects `replicas` with `applied_generation < repos.generation` that have been behind for longer than `heal_after` (default 10s, so in-flight Applies aren't raced). "Behind since" is the commit time of generation `applied_generation + 1`, or the row's `updated_at` if that is later. A replica's own `updated_at` alone would not do: one that last applied an hour ago and missed a commit a second ago would be healed under the router's Apply. Ages are measured against PostgreSQL's `now()`, the clock that stamped the commits and heartbeats, so the reconciler host's clock skew doesn't matter.

For each such replica it sends `Heal(repo, target=G, sibling)` to the lagging node, with a deadline of its own (1h) rather than `control_rpc_timeout`, since a heal may fetch a whole repo. The sibling is the least-loaded healthy replica at `≥ G` on a live node. If none has reached G (every Apply of a commit failed), the furthest-ahead one is used. The commit's objects were promoted on Q replicas, and the healing node may need none of them. Repos below Q go first. The node:

1. Takes the per-repo local lock.
2. Reads PostgreSQL's refs and generation in one statement, giving `(refs@G', G')` with `G' ≥ G`. The node's database role reads `refs` only for repos where it holds a non-`removing` replica row (§11.7). `ref_log` can't stand in for this, because it is pruned once every replica has applied past a generation.
3. Fetches from the sibling the objects `refs@G'` names that it lacks. This goes over the internal gRPC channel to the sibling's `upload-pack`, which is the client read path with `uploadpack.allowAnySHA1InWant` on, so a node can ask for exact tips. Its own ref tips are sent as `have`s. The pack is indexed straight into the repo. Nothing references it until step 4, so no sync namespace is needed. Healing is always object-level. Replicas repack independently, so their pack files are never byte-identical. A repo that isn't on disk is created first, which is how new replicas are seeded (Replace replicas, below).
4. Checks connectivity of `refs@G'`, then applies them exactly, creating, updating and deleting refs to match, in one `update-ref --stdin` transaction.
5. Runs the CAS `applied_generation = g → G'`, where `g` is the value it read at the start. If the CAS fails, another Apply won the race, so it re-reads and retries, at most 3 times.

A replica that is already at `G'` but whose refs differ (left by a crash, F8) is repaired by the same steps without moving its generation.

**Replace replicas.** This applies to each repo with a replica on a `dead` node (past `heartbeat_ttl` plus `dead_after`, default 15m, or marked by an operator) or on a `draining` node, and with fewer than RF replicas on `active` nodes. For each, it inserts a new `replicas` row (`state='healing'`, `applied_generation=0`) on an alive `active` node that holds no row for the repo, chosen as Placement (below) chooses against the replicas that stay. A target takes at most `replace_concurrency` healing rows at a time. The heal loop picks the row up like any lagging replica, and Heal seeds the repo from a sibling. When the row is current, one transaction flips it to `healthy` and moves one replica on a dead node (or else a draining one) to `removing`. Repos with fewer than Q current replicas go first. A `healing` replica is not a write target until it flips. A draining node keeps serving until its replicas are moved.

**Placement.** A push is acknowledged once Q replicas have it, so it survives the loss of anything that doesn't hold all Q of them. Replicas on one host share its fate, and replicas in one zone share the zone's. So every choice of a replica's node (a new repo's RF nodes, a fork's among its pool's, a replacement) takes, one at a time, the node in the zone holding fewest of the repo's replicas, then on the host holding fewest, then with the most free space. `nodes.zone` and `nodes.host` come from each node's `zone` and `host` settings, or on Kubernetes from gitdb-operator (the pod's Kubernetes node and its `topology.kubernetes.io/zone` label). An empty host counts as a host of its own, so nodes that say nothing are spread by node, as before. Host names are per zone.

Spreading is a preference, never a refusal: with two hosts, a repo's three replicas still land, two on one host. When a node appears that would spread a repo further (two of its replicas share a host while another host has room, or it spans fewer zones than it could), Replace adds a healing replica there, at most once a minute and `replace_concurrency` seeds per target as above. When that replica is current, one transaction flips it to `healthy` and moves the worst-placed of the others to `removing`: the one whose loss leaves the widest spread. A repo is never below RF on the way. `gitdb_repos_misplaced{domain}` counts what can't be fixed, and GitDBReposMisplaced fires after an hour of it.

**Rebalancing for space.** In the same pass, Replace moves replicas off full nodes. It compares each active, alive node's share of its capacity in use with the cluster's (sum of `used_bytes` over sum of `capacity_bytes`). A node more than `rebalance_threshold` (0.1) above that mean gives up repos, fullest node first, largest repo first, and never more than takes it down to the mean. A repo goes only to a node that stays at or below the mean with it added, and only where the move leaves the repo spread at least as widely across zones and hosts (`placement.Swap`): space never buys a narrower spread. The new healing replica names the full node in `move_from`, and when it is current FinishSeed gives up that replica rather than the worst-placed one. A node's use counts what is in flight: repos it is seeding count as on it, and replicas it is giving up as gone, so the next pass doesn't move the same bytes twice. A repo's size is its largest replica's `bytes`, which each node writes after the weekly maintenance (§8.1). Repos with no size yet, a seed in flight, or a replica on a dead or draining node wait. `gitdb_reconciler_replicas_moved_total{reason="space"}` counts the moves; `rebalance_threshold: 0` turns them off.

**Sweep transactions.** `txns` rows stuck in `preparing` or `promoted` longer than `txn_ttl` (default 1h, plus `txns.open_for`: the timeout a mirror fetch asked for) are marked `aborted`. Nodes delete `incoming/<txid>` for any txid that isn't live. Promoted but uncommitted objects are left for maintenance to prune once the grace period is up.

**Maintenance and pool scheduling.** See §8.

**Secret rescans and tenant erasure.** It rescans audited scan skips and runs baseline scans (§11.9), and drives the tenant-erasure procedure (§11.10).

**Backups, archival and bundle publishing.** See §9. It schedules backups and restore tests (v1), and drives the archival and rehydration state machine and bundle-URI refreshes (v2).

### 7.1 Node liveness and coordination

**The storage layer has no leader and no gossip.** The router coordinates every push (§5), the three replicas are equal peers, and PostgreSQL arbitrates every state change through a CAS. So there is no per-repo primary to elect, no failover gap when a node dies (F2), and no split brain when a node is partitioned (F11). The consensus the system depends on is Patroni's, which keeps PostgreSQL itself available. This follows GitHub's Spokes, not Gitaly Cluster/Praefect, which elects a primary for each repo. Per-repo Raft is reconsidered only at the scale in open question 3.

**Heartbeats.** Each node updates its `nodes` row every `heartbeat_interval`: `last_heartbeat`, `used_bytes`, `active_upload_packs` and `bulk_queue_depth`. The heartbeat runs on the node's control plane, in the node process's own cgroup and off any bulk-plane lock or queue (§10.1). Otherwise a node busy with fsync-heavy Prepares would miss beats and look dead exactly when it is most loaded, as the [tee spike](spike-router-tee.md) showed for control RPCs.

The heartbeat drives two decisions with deliberately different speeds:

| Condition | Effect | Who acts | Reversible |
|---|---|---|---|
| `last_heartbeat` older than `heartbeat_ttl` | Not chosen for new reads or tees. Pushes continue with the other current replicas if at least Q remain. | each router, at admission | Yes, on the next heartbeat |
| `last_heartbeat` older than `heartbeat_ttl` + `dead_after` | Marked `dead`. Its replicas are re-placed (§7 "Replace replicas"). | the reconciler | No. Re-replication is expensive, so this stays slow. |

**Circuit breakers in the routers.** Each router keeps a breaker for each node. It opens after `breaker_failures` consecutive RPC failures or timeouts to that node, then lets one probe through after `breaker_cooldown` (half-open) and closes when the probe succeeds. While it is open, that router treats the node as if its heartbeat were stale. Breakers are local and advisory. They never write to PostgreSQL and never mark a node `dead`, so one router with a bad network path can't start re-replication. Only unavailability and timeouts count as failures; a conflict or a rejection is a healthy node answering. A read whose upload-pack can't be opened on its chosen replica moves to another current replica, since nothing has reached the client yet.

**Why not gossip for liveness.** A SWIM failure detector (memberlist, §10.4) would notice a dead node in seconds. It would also flag nodes that are merely busy, which makes them flap under load. Fast avoidance is already covered by breakers and `heartbeat_ttl`. The slow, irreversible decision belongs in PostgreSQL, where a single reconciler makes it. Heartbeat writes are negligible load: hundreds of nodes × one row every 5s.

---

## 8. Maintenance and object pools

### 8.1 Per-node maintenance

Maintenance is scheduled per node and capped at `maint_workers_per_disk` (default 2), each repack using `maint_pack_threads` (default 1) threads, and runs below pack transfer in CPU and IO priority (§10.1), so `upload-pack` latency stays flat.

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
  repos/<repo_id>/backups/<generation>-full-<nonce>.bundle
  repos/<repo_id>/backups/<generation>-incr-<base_generation>-<nonce>.bundle
  repos/<repo_id>/archive/<generation>/        # pack-*.pack, .idx, .bitmap, commit-graph, refs.json, manifest.json
  pools/<pool_id>/archive/<generation>/
  bundle-uri/<repo_id>/<generation>.bundle     # v2
  pg/                                           # managed by pgBackRest / WAL-G
```

- **Immutable keys.** Every key contains the generation and is written once. Nothing is updated in place. Backup keys also carry a random nonce: after a point-in-time recovery of PostgreSQL, generations are numbered again from the recovered one, and a new backup must not overwrite a bundle of the lost history.
- **The manifest is the commit marker.** `manifest.json` (refs, object format, generation, sha256 and size of every file) is uploaded last. A prefix without a manifest is garbage, and a lifecycle rule expires it after 7 days.
- **Least-privilege credentials.** Storage nodes get credentials that can only `PutObject` under `repos/` and `pools/`. Restore and rehydration use separate read credentials, and only the reconciler can delete. Bucket versioning plus object lock (compliance mode, set to the backup retention) means a compromised node, or a bug, cannot destroy backups.

### 9.2 Backups (v1)

Three replicas protect against losing a disk. They do not protect against a bad force-push, a deleted repo, or a bug that every replica faithfully applies. Backups do.

- **Scheduling.** The reconciler schedules an incremental bundle for any repo whose `generation` has moved since its last backup, at most once per `backup_interval` (default 1h). It schedules a full bundle every `backup_full_interval` (7d) or once an incremental chain gets longer than 24.
- **Consistent snapshots without a long lock.** A *current* replica (`applied_generation = repos.generation = G`) briefly takes the per-repo lock and reads its local refs. By I2 these equal PostgreSQL's refs at G. It releases the lock and then runs `git bundle create` from exactly those tips. Incrementals pass the previous backup's tips as negative refs (`^<oid>`). Objects are immutable, and I5 means nothing reachable can be pruned, so Applies that land while the bundle is being built don't matter.
- **Encrypt, upload and record.** Encrypt the bundle client-side under a fresh DEK wrapped by the org's KEK, bound to the repo (§11.8). Upload with a checksum (S3 `x-amz-checksum-sha256`) over the ciphertext, then insert the `backups` row with the wrapped DEK. The row is written only after the upload succeeds. Restore unwraps the DEK and decrypts before `index-pack`.
- **PostgreSQL.** Continuous WAL archiving plus nightly base backups (pgBackRest or WAL-G, encrypted, §11.8) to `pg/`, giving PITR for refs, `ref_log` and all metadata. Retained for `pg_backup_retention`.
- **Restoring a repo** is an ordinary push:
  1. Pick the chain covering the target generation.
  2. Fetch the bundles into a fresh quarantine on Q nodes.
  3. Promote.
  4. Run a ref CAS transaction that sets refs to the bundle's refs.

  The generation therefore moves forward (`N+1`), never back, which keeps I4 intact, and the `ref_log` records it under the `system:restore` service principal with `auth_method = 'restore'`. Restoring a deleted repo is the same, into a new `repos` row.

  When every replica is lost, step 2 fetches into fresh repos on the repo's replicas instead, and promoting there also sets each replica's refs to the bundle's. The commit in step 4 names every ref of the backup (unchanged ones with old = new), so each rebuilt replica applies it as already in place, and the heal loop catches up any replica that missed the rebuild (`gitdb-admin restore --rebuild`).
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

**Peer identity.** Every service's certificate names its role and name in a URI SAN, `spiffe://<trust domain>/<role>/<name>` (roles `node`, `router`, `reconciler`, `admin`), which any issuer can put in (cert-manager, OpenBao/Vault PKI, step-ca). Clients check a node's certificate against the node ID they expect (the TLS server name is the node ID, not the dialed address), so a proxy or load balancer in the path changes nothing, and one node can't answer for another. Nodes check the caller's role on every RPC: routers may call the push, read and admin-API RPCs, the reconciler the commit, heal, maintenance, scan, backup, restore and erasure RPCs, `gitdb-admin` only `UploadPack`, and a node only `InternalFetch` for itself, so a compromised node can't apply, promote or delete on its peers. Certificates and CA bundles reload when their files change, so issuers rotate them without restarts (M4.X1). Data frames are at most 1 MiB whatever the caller writes, which keeps them under gRPC's message limit.

**Transport is hidden behind an interface.** Router, reconciler and node code depend on `transport.NodeClient`, never on gRPC types. Swapping the transport later changes one package.

```go
package transport

// NodeClient is everything callers need from a storage node.
// Implementations: grpc (v1), and possibly quic/http3 later.
type NodeClient interface {
    // Control plane: small, idempotent, fenced by txid or generation.
    Promote(ctx context.Context, repo RepoID, tx TxID) error
    Abort(ctx context.Context, repo RepoID, tx TxID) error
    Apply(ctx context.Context, repo RepoID, gen Generation) (Generation, error)
    Heal(ctx context.Context, repo RepoID, target Generation, sibling NodeID) (Generation, error)
    RunHooks(ctx context.Context, req HookRequest) (HookResult, error)
    CreateRepo(ctx context.Context, repo RepoID, objectFormat string, pool int64) error
    RunMaintenance(ctx context.Context, repo RepoID, task MaintenanceTask, gen Generation) error

    // Bulk plane: raw byte streams, so the transport never re-frames packs.
    Prepare(ctx context.Context, hdr PrepareHeader) (PackWriter, error) // write pack, then CloseAndVerify returns PREPARED
    UploadPack(ctx context.Context, hdr UploadPackHeader) (io.ReadWriteCloser, error)
    InternalFetch(ctx context.Context, hdr InternalFetchHeader) (io.ReadWriteCloser, error)
}

type PackWriter interface {
    io.Writer                  // sends a copy
    WriteChunk(c Chunk) error  // sends a pooled, ref-counted chunk without copying it
    // CloseAndVerify ends the stream and waits for the node's verdict.
    CloseAndVerify() (Prepared, error)
    Abort()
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
| Kubernetes (on-prem, v1) | Cilium as kube-proxy replacement: a LoadBalancer Service (`externalTrafficPolicy: Cluster`) whose VIP LB IPAM assigns and the BGP control plane announces from every node; Maglev; DSR | Every node always announces the VIP, so draining a router never withdraws a route. The router's `/readyz` takes it out of the endpoints, and Cilium's connection tracking keeps its existing flows reaching it from any node (requirement 1). DSR keeps the client address without PROXY protocol (requirement 3). BGP graceful restart covers agent restarts. **Verified** 2026-12-13 on minikube with FRR as the fabric (`scripts/frontdoor-k8s.sh`): rolling restarts, pod deletion, node drain and agent restarts under long clones, with no connection lost. F27 on the same setup (2026-12-14): a node killed outright costs its in-flight connections and about 50s of failures for a share of new ones, until Kubernetes marks the node not ready. There is no `leastconn` (requirement 4): Maglev places by hash, and each router's admission control bounds its own load. MetalLB with kube-proxy is the alternative, not tested. |

The front door doesn't need resilient hashing at the router tier, because the front door itself holds the per-flow state (HAProxy, the cloud LB, or GLB's second chance). Plain ECMP rehashing only matters when the front door's *own* nodes change, which is rare and is handled by clients retrying.

Routers don't announce the VIP themselves (for example by embedding a BGP speaker). That would be simpler, but withdrawing a route moves the router's existing flows to other routers along with the new ones, so it breaks requirement 1.

**State that every router or front-door node must share.** There is no runtime replicated state. What is shared is configuration and key material, fixed for each deployment:

| Shared item | Shared by | Source of truth | Rotation |
|---|---|---|---|
| SSH host keys (ed25519 + ECDSA) | all routers | secret store (Vault / Kubernetes Secret), mounted read-only | Rarely. Announce the new key first through OpenSSH's `hostkeys-00@openssh.com` (`UpdateHostKeys`) extension for `hostkey_overlap`, then switch. `x/crypto/ssh` doesn't send this global request by itself, so the router sends it. |
| TLS certificate and key for HTTPS | all routers | secret store / cert-manager / ACME | Automatic. Routers reload on change without restarting. |
| mTLS certificate, key and CA bundle (internal gRPC, §10.2) | every service, one identity each | cert-manager (Kubernetes) or an OpenBao/Vault PKI agent (bare metal) | Automatic and short-lived. Services reload on change; the CA rotates in three passes without restarts. |
| Session-token signing keys (§6 step 4) | all routers | PostgreSQL `router_keys` table: `(kid, secret_wrapped, not_before, not_after)`, wrapped by the platform KEK (§11.8) | The reconciler adds a key every `session_key_rotation` and keeps the previous one valid. It publishes each key 2 minutes before the key starts signing, so every router holds it first. A key verifies until one period after its successor starts. Expired rows are deleted. Routers cache keys and refresh them every minute. Tokens carry `kid`, bind `repo_id`, user and advertised generation, and expire after `session_token_ttl`. A forged token gains nothing, because authorization is checked again on every request. The worst a holder could do is pin their own read to an older replica. |
| Router backend set, VIP, BGP/VRRP settings | front-door nodes | deployment config (inventory or Kubernetes objects) | On scale events. Health checks decide which routers are live, not this list. |

**Health.** `/livez` passes while the process is serving. `/readyz` passes while the router is not draining *and* has reached PostgreSQL within the last `ready_pg_grace` (default 5s). The grace keeps a short PostgreSQL blip or a Patroni failover (F12) from pulling every router out of rotation at once. Losing PostgreSQL for longer does make all routers unready, which is correct: without it the router can neither resolve repos nor pick a current replica.

**Drain** (on SIGTERM, a rolling deploy, or scale-in). Closing a connection lingers: the router shuts its write side and waits for the client to close, because with a slow client megabytes of a clone can still be in the kernel's send buffer when git is done, and a plain close resets them, or loses them when the drained router exits.

1. Mark the router draining. `/readyz` fails, so the front door stops sending it new connections. Existing connections continue. The router keeps accepting for `drain_delay` (default 10s, a few of the front door's health-check intervals) so connections the front door sends before it notices still land; then it closes its listeners.
2. For HTTP, send `Connection: close` (HTTP/1.1) or `GOAWAY` (HTTP/2) after the current request. A protocol v2 fetch that continues on another router keeps working, because the session token verifies on every router.
3. For SSH, refuse new channels on existing connections and let the running `git-upload-pack` or `git-receive-pack` finish. Then let each client disconnect, as sshd does: OpenSSH may still be handing output to git after the exit status.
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

## 11. Identity, access and data protection

GitDB stands alone, but it uses the identity providers an organisation already has. **Who someone is** comes from outside: an OIDC provider, an SSH certificate authority, or a key or token registered with GitDB. **What they may do** lives in GitDB's PostgreSQL: orgs, teams, grants and ref rules. The router authenticates and authorizes every request itself (§2). There is no separate auth service on the hot path.

### 11.1 Principals

| Principal | Who | How it authenticates |
|---|---|---|
| **User** | A human using the git CLI | OIDC login through `gitdb login` (a session token), registered SSH keys, SSH certificates from a trusted CA, or personal access tokens |
| **Service account** | Long-lived automation, internal services such as a forge or code search, and deploy keys | Tokens and SSH keys registered to it, or federated workload tokens (below) |
| *Federated workload* | One CI job, or one Kubernetes pod | Presents a short-lived OIDC JWT from its own platform (GitHub Actions, GitLab CI, or a Kubernetes projected service-account token). A trust policy maps it to a service account. No row is stored per job. |

**Users belong to orgs.** Every user has a **personal org**, named after their login, created with them and administered by them; users and orgs share one namespace, because both are the first segment of a repo path. A user also belongs to any org that adds them, and joins an org implicitly through an org-level grant or a place on one of its teams. Membership says whom an org vouches for (an org's SSH CA certifies only its members, §11.5) and which orgs a user sees; it grants no repo access by itself, which stays with grants (§11.3). A repo grant to a non-member makes an *outside collaborator*. Leaving an org removes the org's grants and team places with it, but not repo grants. A personal org has one member and can't be left. A service account belongs to the org that owns it.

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

A credential's **scope** can only narrow what its principal may do: a repo list, a maximum role, and for writes a list of ref patterns. A CI token that may only push `refs/tags/v*` is a scope, not a separate role. A credential with any scope can't administer.

Ref patterns, in scopes and in ref rules, are `/`-separated globs: `*`, `?` and `[...]` match within one segment, and a `**` segment matches any number of segments. `refs/tags/v*` matches `refs/tags/v1.2` but not `refs/tags/v1/rc`; `refs/heads/**` matches every branch.

**Ref rules** are built in because they are policy every deployment needs. They are checked in two places:

- At admission (§5.1 step 2), from the commands alone, before any pack bytes are teed: which refs may be created, updated or deleted, the credential's ref patterns, and whether deletion is blocked.
- On the hook runner (§5.1 step 5), for the checks that need the object graph: blocking non-fast-forward updates (force pushes) on matching refs. That's `git merge-base --is-ancestor old new` against the quarantine.

Custom policy (file-size limits and the like) stays a hook. Hooks are plug-in RPCs: the operator runs a `PolicyHook` gRPC service, which the hook runner calls with the commands and a reader over the quarantine's objects (§14, item 1).

### 11.4 On the hot path

- **Caching.** Each router caches credential → principal and (principal, repo) → effective role, for `authz_cache_ttl`. Changes to grants, team membership, credentials and principals `NOTIFY gitdb_authz` with the affected ids, so routers usually drop entries within milliseconds. The TTL is the upper bound if a notification is missed, for example across a reconnect.
- **With an AuthzProvider (M5.A1).** When the forge runs gitdb, it decides authorization: the router asks its `AuthzProviderService` instead of these grants, teams and ref rules, caches each answer for the TTL the forge gives (capped by `authz_provider_max_ttl`), and drops answers when the forge's `Watch` stream says so. The commit-time re-check asks the provider afresh, just before the CAS. Past the cache, an unreachable provider fails closed with a retryable error. Identity (§11.1–11.3) is unchanged. Each request names the caller's address (`client_ip`, for a forge's IP allowlist; answers are cached per address): the peer's, or over HTTPS from one of `trusted_proxies` (a forge that proxies git), the address `X-Forwarded-For` gives before the trusted hops, right to left. The provider also answers `git-lfs-authenticate` on the SSH door (`LFSAuthenticate`): the forge's Git LFS address and a short-lived credential, which the client then uses over HTTPS. gitdb holds no LFS files, and without such a forge the command isn't there (exit 127). A forge whose rules count clones, fetches and pushes as they're made marks its answers (`count_exchanges`), and the router then asks it to count each exchange (`CountExchange`), uncached, before serving it (M5.A1, counted exchanges).
- **Checked when it matters.** Over HTTPS, every request is authorized. Over SSH, the check runs when the `git-upload-pack` or `git-receive-pack` command starts. A long clone finishes even if access is revoked partway through it. A push can't: the CAS transaction (§4.1) re-checks write access inside the same PostgreSQL transaction that moves the refs. A push started before a revocation commits only if it reaches PG before the revocation does.
- **Brute force.** Authentication failures are rate-limited per source address (from PROXY protocol, §10.3) and per presented key or token prefix, in each router.
- **Audit.** `ref_log` records the principal, the credential and the auth method of every committed push. Every change to an identity or access table is written to `audit_log` in the same transaction. Reads are logged to the router's access log, not to PG, because of their volume.

**Administration.** Admins use an HTTPS API on the routers (`/api/v1`), with the same authentication, and the `gitdb` CLI, which wraps it. The first admin is created by `gitdb-admin bootstrap`, which writes directly to PG, so a fresh cluster never has a default password. The router's PG role has no grant on `orgs`, `principals`, `credentials` or `grants`. Every admin change is a call to a `SECURITY DEFINER` function (`gitdb.admin_*`), which checks the actor's authority itself and writes `audit_log` in the same transaction. Administering needs an unscoped credential. Site admins create orgs and users. Org admins (site admins included) create repos, service accounts and grants in their org. Anyone may mint and revoke their own tokens. Org admins also do this for their org's service accounts.

### 11.5 Schema

```sql
CREATE TABLE orgs (
  id          bigserial PRIMARY KEY,
  name        text NOT NULL UNIQUE,
  default_protection_level text NOT NULL DEFAULT 'standard',  -- §11.6
  kek_ref     text,                                 -- Transit key name or KMS key ARN (§11.8); NULL until first backup
  erased_at   timestamptz,                          -- §11.10
  personal_principal_id bigint UNIQUE REFERENCES principals(id),  -- a user's personal org (§11.1)
  created_at  timestamptz NOT NULL DEFAULT now()
);
-- repos.org_id, public_read and protection_level are defined in §4.

CREATE TABLE principals (
  id           bigserial PRIMARY KEY,
  kind         text NOT NULL CHECK (kind IN ('user','service')),
  name         text NOT NULL UNIQUE,              -- user login, or "org/name" for a service account
  owner_org_id bigint REFERENCES orgs(id),        -- service accounts belong to an org
  is_site_admin boolean NOT NULL DEFAULT false,
  disabled_at  timestamptz,
  erased_at    timestamptz,                         -- §11.10: name becomes 'erased-<id>'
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
CREATE TABLE org_members (                       -- §11.1; orgs.personal_principal_id marks a personal org
  org_id        bigint NOT NULL REFERENCES orgs(id),
  principal_id  bigint NOT NULL REFERENCES principals(id),   -- users only
  source        text   NOT NULL CHECK (source IN ('personal','manual','grant','team','idp')),
  created_at    timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (org_id, principal_id)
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
  login              boolean NOT NULL DEFAULT false, -- oidc: used by `gitdb login` (site-wide only)
  auto_provision     boolean NOT NULL DEFAULT false, -- login: create a user on an unlinked first login
  disabled_at        timestamptz                     -- disabled issuers authenticate no one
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
  -- org_id is always set (org fence, §11.7); repo_id NULL means the rule covers the whole org.
  CHECK (org_id IS NOT NULL)
);

CREATE TABLE audit_log (
  id            bigserial PRIMARY KEY,
  org_id        bigint REFERENCES orgs(id),         -- NULL = site-level; org fence (§11.7)
  at            timestamptz NOT NULL DEFAULT now(),
  actor_id      bigint REFERENCES principals(id),
  credential_id bigint REFERENCES credentials(id),
  action        text  NOT NULL,                    -- "grant.create", "credential.revoke", ...
  target        jsonb NOT NULL                     -- ids only, never names or emails (§11.8)
);

CREATE TABLE secret_findings (                    -- §11.9
  id            bigserial PRIMARY KEY,
  org_id        bigint NOT NULL,
  repo_id       bigint NOT NULL,
  txid          uuid,
  generation    bigint,                           -- set when committed with a bypass, or by the rescan
  rule_id       text   NOT NULL,
  fingerprint   bytea  NOT NULL,                  -- HMAC-SHA256(finding key, secret); never the secret
  blob_oid      bytea  NOT NULL,
  commit_oid    bytea,
  path          text,
  state         text   NOT NULL CHECK (state IN ('blocked','bypassed','open','resolved','false_positive','used_in_tests','revoked')),
  bypass_reason text,
  principal_id  bigint NOT NULL REFERENCES principals(id),
  created_at    timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);
```

An org admin can trust an issuer or CA only for their own org (`owner_org_id`). The policies it maps to can only name that org's service accounts, and a CA scoped to an org can only certify that org's members (§11.1). A certificate from an org's CA also reaches only that org's repos, so an org's CA can't vouch for a member in their other orgs. Site-wide issuers, such as the IdP used for `gitdb login`, are managed by site admins.

### 11.6 Data classification

The research behind §11.6–§11.11 is in [research/data-protection](research/data-protection/report.md).

**Repo paths and ref names are customer content, not metadata.** A branch called `customer-acme-migration` or `cve-2026-xxxx-fix` leaks as much as the code does. GitDB uses five classes, modelled on GitLab's published standard, and two rules from it:

- **A system, log or bucket takes the highest class of anything it holds.** That makes backup bundles and PostgreSQL WAL Restricted.
- **A credential takes the class of what it protects.** That makes `router_keys` secrets Restricted. SHA-256 hashes of 256-bit tokens grant nothing, so they're only Confidential.

| Class | GitDB data |
|---|---|
| **Restricted-Regulated** | Restricted data of repos at protection level `regulated` (reserved, see below), with their backups |
| **Restricted** | Git objects (code; author and committer names and emails; signatures), `repos.path`, `refs`, `ref_log.updates`, `ref_rules.pattern`, quarantine contents, backup bundles, PG WAL and base backups, `router_keys` secrets, KEKs, the secret-finding HMAC key, TLS and SSH host private keys |
| **Confidential** | `principals.name`, `oidc_identities`, `teams.idp_group`, `credentials` (hashes, public keys, scopes), `trust_policies.claims`, `audit_log`, router access logs, `secret_findings` |
| **Internal** | Metrics and logs labelled only by `repo_id`, `org_id`, `node_id`; topology; capacity |
| **Public** | Docs, API schemas, contents of `public_read` repos, tenant hostnames (which become public through Certificate Transparency logs anyway) |

**Consequence for telemetry.** Paths and ref names never appear in metric labels or log attributes, only ids. A lint rule and a test enforce it (no label or attribute named `path` or `ref`). Otherwise every log pipeline would become Restricted.

For FIPS 199 purposes, GitDB rates **confidentiality Moderate** (High for `regulated`), **integrity High** and **availability Moderate**. Integrity is the high-water mark: a tampered `refs` row ships malware downstream. That is why the most valuable database policy below protects `replicas`, not tenant data.

**Protection levels.** Each repo has a `protection_level`, set by an admin and inherited from the org's default when the repo is created. It never lowers a data class. It only adds controls.

| Control | `standard` (default) | `restricted` | `regulated` (reserved) |
|---|---|---|---|
| Secret scan times out or exceeds its caps (§11.9) | Accept, audit `secret_scan.skipped`, rescan asynchronously | Reject (retryable) | Reject |
| Bypassing a finding | Push option with a reason | Reason plus an approval id from a repo admin | Approval id; `fix_later` not allowed |
| Live GitDB token found | Block; no bypass | Block; no bypass | Block; no bypass |
| PII and export-marker rules | Alert | Block | Block |
| `public_read` | Allowed | Forbidden (CHECK constraint) | Forbidden |
| Forks | Any org | Same org only; the fork inherits the level | Same org only |
| Third-party validity checks | Optional async worker with an egress allowlist | Off by default | Off |
| Changing the level | Repo admin may raise it | Lowering needs a second admin; audited | Site admin only |

`regulated` is reserved in the schema and enabled only for deployments that can meet its placement and operator rules (§11.11).

### 11.7 Tenant isolation in PostgreSQL

Authorization stays in `gitdb_effective_role` (§11.3). Row-level security is added underneath as a **coarse org fence**: defense in depth against the bug class it catches cheaply, a query that forgets its org filter or uses a `repo_id` from the wrong org. It is not an authorization engine. Policies that call row-dependent functions are catastrophically slow (Supabase measured 178 s falling to 12 ms once fixed), so `gitdb_effective_role` never appears in a policy.

- **`org_id` on every tenant table.** `refs`, `ref_log`, `txns`, `backups`, `ref_rules` and `secret_findings` carry `org_id`, with a composite foreign key `(repo_id, org_id) → repos(id, org_id)`, so a wrong `org_id` can't be written. The policy is then an indexed equality, not a subquery per row. The cost: every ref write checks one more FK, and moving a repo to another org becomes an explicit multi-table migration. GitDB has no repo-transfer feature.
- **The policy.** Every tenant table has `ENABLE` and `FORCE ROW LEVEL SECURITY` and `CREATE POLICY org_fence ON <t> FOR ALL TO gitdb_router, gitdb_owner USING (org_id = (SELECT gitdb.current_org())) WITH CHECK (org_id = (SELECT gitdb.current_org()))`. `gitdb_owner` is included because FORCE applies RLS to the owner too, and the `SECURITY DEFINER` functions run as the owner: they then read tenant rows under the caller's org context instead of widening it. `gitdb.current_org()` is `STABLE` and **raises** when `gitdb.org_id` is unset, so a missing context fails loudly instead of returning nothing.
- **Setting the context.** Only through a `SecureTx` helper: `set_config('gitdb.org_id', $1, true)` as the first statement of the transaction. It's transaction-local, so a pooled connection can never carry one org's context into another request. Session-level `SET` is banned by a lint rule. The router sets the target repo's org, then authorizes with `gitdb_effective_role`, which is `SECURITY DEFINER` with a pinned `search_path`. Cross-org principals and `public_read` reads therefore work without widening any policy.
- **Resolving a path.** The router has no org context until it knows the repo. The org is the path's first segment (§11.3), and `orgs` is not fenced, so the router reads `orgs.id` by name first, then reads the repo by path inside `SecureTx` with that org. No function widens the fence for this.
- **The CAS hazard.** Without a context, `UPDATE refs … WHERE target=$old` would match 0 rows, which the CAS reads as "ng stale info". The CAS's first statement, `SELECT … FROM repos WHERE id=$repo FOR UPDATE`, therefore treats 0 rows as an internal error, never as a missing repo or a stale ref (§4.1).
- **When the fence raises.** PostgreSQL evaluates a policy against each row it reaches, so `gitdb.current_org()` raises only for a query that reaches a fenced row. A query that matches no rows returns nothing, with or without a context (found in M0.4). Missing-context errors are therefore reliable only for statements that are certain to touch a row, which is why the CAS starts from the repo's own row.
- **What it doesn't do.** A custom setting is not authentication: SQL running as the router role can set it. RLS stops logic bugs, not SQL injection. Unique and foreign-key checks bypass RLS, and globally unique `repos.path` and `orgs.name` reveal existence regardless, so GitDB keeps its 404-not-403 behaviour (§11.3) rather than pretending RLS hides names.

**Roles.**

| Role | Login | RLS |
|---|---|---|
| `gitdb_owner` | no | Owns every table; FORCE makes RLS apply even to it |
| `gitdb_migrator` | yes | `BYPASSRLS`, used only for migrations and backfills |
| `gitdb_router` | yes | The org fence on tenant tables. Identity tables (`principals`, `credentials`, …) aren't readable directly, only through `SECURITY DEFINER` functions (effective role, credential lookup). `audit_log` is insert-only. |
| `gitdb_node` (one login `node_<id>` per node, mTLS client certificate) | yes | `UPDATE (applied_generation, updated_at)` on `replicas` only, with policy `node_id = gitdb.session_node()`, derived from `session_user`. Read access to `ref_log` and `repos` for Apply. For healing, `refs` of the repos it holds a non-`removing` replica of, and nothing else. For the incoming sweep, `txns (id, state)` of live txns only. No org fence: nodes already hold every org's repos on disk, so hiding metadata from them gains nothing. |
| `gitdb_reconciler` | yes | Explicit `USING (true)` policies on the tables it needs, not global `BYPASSRLS`, so its reach is bounded table by table |
| `gitdb_backup` | yes | `BYPASSRLS`, read-only (logical dumps). Physical backups and Patroni replication are unaffected by RLS. |

**The per-node `replicas` policy is the most valuable one.** It is real authentication (a certificate per node), not a setting. It means a compromised node can't advance another node's `applied_generation`, which I2 and I4 depend on.

CI asserts `relrowsecurity` and `relforcerowsecurity` on every tenant table and compares `pg_policies` against a committed snapshot. Negative tests run as each role.

### 11.8 Encryption at rest and keys

**Field-level encryption, blind indexes and tokenization of metadata are deliberately not used.** `repos.path` and `refs.name` are plaintext in git's own reftable and packfiles on the nodes, and in every git protocol exchange. Ref rules need glob matching, which blind indexes can't do without indexing every prefix, and each extra index leaks more. None of the vendors surveyed encrypts these fields. Deterministic encryption (e.g. AES-SIV) leaks equality and length and has documented inference attacks. Format-preserving encryption has no use here, and NIST's draft SP 800-38G Rev. 1 drops FF3/FF3-1. These columns are protected by disk encryption, the org fence, encrypted PG backups and the telemetry ban instead. **Tokenization in the sense of surrogate keys is already the main PII control:** `ref_log` and `audit_log` refer to `principal_id`, and `audit_log.target` holds ids only, never names or emails, so erasing a principal never touches history. If an OIDC subject ever needs encrypting, its blind index must use a global or per-issuer key, because the lookup happens before the org is known.

| Data | At rest |
|---|---|
| Live git data (nodes) | **LUKS2** on the NVMe devices: `aes-xts-plain64`, 512-bit key, `--sector-size 4096`, `--perf-no_read_workqueue --perf-no_write_workqueue` stored in the header, kernel ≥ 6.10. Unlocked unattended with Clevis (Tang and/or TPM2). Self-encrypting drives are never the only layer. fscrypt is ruled out: it doesn't support XFS, and it refuses the `incoming/<txid>` promote rename across encryption policies (`EXDEV`). |
| PostgreSQL volumes | LUKS2, same settings. Community PostgreSQL has no native TDE. |
| PG backups and WAL | pgBackRest `repo-cipher-type=aes-256-cbc` (or WAL-G with libsodium), with the passphrase from the secret store. A test checks that a WAL segment read from the bucket is ciphertext (WAL-G once uploaded cleartext silently, CVE-2021-38599). |
| Repo backup bundles (§9.2) | **Client-side envelope encryption under a per-org KEK** (below) |
| `router_keys` secrets | Wrapped by the platform KEK, unwrapped into router memory |
| `credentials.lookup` | Unchanged: SHA-256 of a 256-bit random token can't be brute-forced, and lookup stays one indexed read |

LUKS2 covers stolen, returned and decommissioned drives and powered-off nodes. It does not protect a compromised running node, and it can't erase one tenant. With the workqueue bypass, dm-crypt overhead in Cloudflare's production fleet was indistinguishable from none, but there is no published benchmark for git workloads, so M2 measures it.

**Backup bundle encryption.**
- Each bundle gets a fresh random 256-bit DEK and is encrypted as a chunked AES-256-GCM stream. The associated data is `org_id ‖ repo_id ‖ generation ‖ kind`, so a bundle restored into the wrong repo fails to decrypt. This binds ciphertext to the repo, the same idea as CodeCommit's KMS encryption context.
- The DEK is wrapped by the org's **KEK**: a named key in OpenBao/Vault Transit, or an AWS KMS key for a tenant that brings its own. The wrapped DEK is stored in the bundle header (so disaster recovery doesn't depend on PG) and in the `backups` row.
- The KEK is per org, not global, because PG base backups contain the wrapped DEKs. With a global KEK, restoring an old PG backup would reopen every "shredded" bundle.
- Rotation: `kek_rotation` (default 90d) is longer than backup retention, so at most two KEK versions are ever live. Rotation re-wraps the `backups` rows. Bundle headers keep the old version, which stays decryptable until those bundles expire.
- Backups are off the hot path: one wrap per bundle and one unwrap per restore, with no DEK caching.
- A repo moving to another org (M5.M1) keeps its bundles. Each row's DEK is re-wrapped under the receiving org's KEK, and the row records the org its stream's associated data names (`aad_org_id`). Destroying the old org's KEK then leaves the moved repo's backups restorable.

**Crypto library.** Go standard library only: `crypto/aes` and `crypto/cipher` (GCM), `crypto/hmac`, `crypto/sha256`, `crypto/hkdf`. Go's built-in FIPS 140-3 module (`GOFIPS140`) can then produce a FIPS build with no second code path. No XChaCha20 or BLAKE2 anywhere that must run in FIPS mode. The envelope header is GitDB's own (`version ‖ kek_ref ‖ kek_version ‖ wrapped_dek ‖ nonce`). `internal/keys` defines a `KEK` interface (`Wrap`/`Unwrap` with associated data) with three backends: OpenBao/Vault Transit, AWS KMS, and a local file for compose.

### 11.9 Secret scanning

Secret scanning is a **built-in check on the hook runner** (§5.1 step 5), next to the force-push check. It does not wait on open question 1. It follows the industry pattern: block on a narrow set of high-confidence rules, accept the push when a scan is too large or too slow, and rescan asynchronously.

- **What is scanned: new blobs only.** `git rev-list --objects <new tips> --not <PG ref tips>`, with the quarantine as the object directory and the repo as an alternate. Filter by size with `cat-file --batch-check`, then stream through `cat-file --batch` into the scanner, in-process. Each unique blob is scanned once. Commit and path are recovered only for hits.
- **Engine.** The Betterleaks or Gitleaks rule format and engine (both MIT, Go), behind GitDB's own interface so the engine can be swapped. TruffleHog is out because it is AGPL-3.0.
- **Caps** (GitLab's): `secret_scan_max_blob` 1 MiB, `secret_scan_max_paths` 3,150, `secret_scan_max_lines` 350,000, and `secret_scan_budget` 20s within `hook_timeout`. What happens when a push exceeds them depends on the protection level (§11.6).
- **GitDB's own tokens** (`gdb_pat_`, `gdb_svc_`, `gdb_ses_`, with a CRC32 suffix) are detected with almost no false positives. The router checks `sha256(token)` against `credentials` to tell a live token from a dead one, with no outside calls. A live GitDB token always blocks. One found later by the rescan in a `public_read` repo is revoked automatically.
- **Findings commit with the refs.** `RunHooks` returns findings to the router: rule id, blob OID, path, commit, and an HMAC fingerprint of the secret under a Restricted platform key, never the secret itself. The router inserts them into `secret_findings` inside the §4.1 CAS transaction, so a bypassed push and its bypass record are atomic.
- **Bypass** is a push option: `-o gitdb.secret-bypass=<tests|false_positive|fix_later>`, plus `-o gitdb.secret-bypass-approval=<id>` on `restricted` repos. Every bypass is audited and owners are notified.
- **Imports are scanned after they land, at every level.** A forge importing old history can't fix it first. `FetchMirror` with `import_history`, which only the authorization provider can allow (`OP_IMPORT`), skips the scan in the push path and queues an `import` rescan. Its findings are `bypassed` with the reason `imported`, except a live GitDB token, which is `open`. The forge keeps the repo closed until `GetImportScan` says the scan is done and no live token is left.
- **Third-party validity checks never run from storage nodes**, because that sends customer secrets to external endpoints from inside the push path. If offered at all, they run in a separate worker with an egress allowlist, after the finding exists.
- **The reconciler's rescan loop** scans each audited skip after commit, and runs a one-time baseline scan when scanning is enabled on a repo or the rules change. Findings land as `open`, and owners are notified asynchronously.

On `standard` repos, a determined pusher can get a secret past the scan by sending a huge push. The rescan finds it within minutes, but by then others may have fetched it. `restricted` exists for repos where that isn't acceptable.

### 11.10 Retention and erasure

A commit's object ID covers its author and committer lines, so **changing an author email changes that commit's hash and every descendant's**. Pseudonymising in place is impossible. `.mailmap` and `git replace` only change what's displayed. For object content the tenant org is the controller and GitDB the processor. Erasure therefore has three bounded paths:

| What | How | Published bound |
|---|---|---|
| Platform PII outside git objects (a principal) | Set `principals.name` to `erased-<id>`, set `erased_at`, delete its `oidc_identities` and `credentials`. History keeps only the surrogate `principal_id`. | Immediate in PG; gone from PG backups within `pg_backup_retention` |
| PII inside git history | The tenant rewrites history and force-pushes. GitDB prunes the unreachable objects on all replicas after `prune_grace`, and they age out of backups within backup retention. | About 44 days after the force-push (14d + 30d). Forks in other orgs keep their own copies, as on any git host. |
| A whole tenant (offboarding) | The reconciler's erasure procedure: mark the org erased, delete its repos on all replicas and drop their pool memberships (§8.2), **destroy the org KEK**, and record completion times | Live systems within 7 days. Object-storage backups unreadable once the KEK is destroyed, plus any KMS pending-deletion window (7–30 days on AWS). PG backups and WAL gone within `pg_backup_retention`. |

Destroying the KEK is the only way to make backups unreadable early: compliance-mode object lock (§9.1) prevents deleting object versions, but not deleting the key. Shredding only works if no plaintext survives elsewhere. That is the other reason for the telemetry ban, and the KEK store's own snapshots must be kept for less time than the published window. Rotation is not destruction: an old Transit key version can be re-enabled until the key itself is deleted.

Cross-org forks don't break this in v1. Each org's bundles are built from its own tips and contain the objects reached through alternates, so they're self-contained. A fork in org B legitimately keeps a copy of org A's objects, and that is disclosed rather than engineered around. The v2 pool archives (§9.3) will need a key scoped to the fork network.

Retention defaults: `audit_log` and the `ref_log` audit tail 1 year, router access logs 90 days, PG backups 30 days (matching bundle retention). These are proposed defaults to confirm (open question 7).

### 11.11 Export control and regulated data

The ITAR and EAR rules (22 CFR 120.54(a)(5), 15 CFR 734.18(a)(5)) treat cloud storage of controlled technical data as "not an export" only if:
- it is end-to-end encrypted with FIPS-validated modules;
- no third party holds the means of decryption;
- it isn't stored in a proscribed country.

A server that runs `index-pack` and `upload-pack` on plaintext fails this by construction. So:

- **A multi-tenant hosted GitDB excludes export-controlled data in its terms**, as GitHub does for github.com.
- **An operator-run deployment can hold it.** There the operator is the endpoint, and export control is about who operates it and where the data sits. GitDB's part is the `regulated` protection level, after M4:
  - placement pinned to labelled nodes;
  - in-jurisdiction backup and DR buckets;
  - a FIPS build;
  - a per-org KEK the tenant can own;
  - just-in-time, recorded operator access by approved (e.g. US-person) staff;
  - every read and push streamed to the tenant's audit sink;
  - no outbound validity checks.

---

## 12. Failure modes

Replication factor is 3 and Q = 2.

| # | Failure | State left behind | Recovery | Invariants |
|---|---|---|---|---|
| F1 | Client disconnects mid-stream | `txns` row in `preparing`, partial quarantines | Router sends `Abort`. The sweeper handles it if the router is also gone. | Nothing committed |
| F2 | One node dies during Prepare | 2 of 3 PREPARED | Continue with Q=2. The dead node is healed or replaced later. | I1 holds with 2 promoted |
| F3 | Two nodes die during Prepare | < Q PREPARED | Abort, and the client gets a retryable error | Nothing committed |
| F4 | Router dies after PREPARED, before Promote | Quarantines on disk | The sweeper aborts the txn and deletes `incoming/<txid>`. The client sees a dropped connection. | Nothing committed |
| F5 | Router dies after Promote, before PG commit | Unreferenced packs in `objects/pack` | Pruned after `prune_grace`. Not fetchable: by v0's configuration, and by the node's want check for v2 (§6). | Unreferenced objects are harmless |
| F6 | PG commit succeeds, router dies before Apply | PG at N, replicas at N-1 | Reconciler heals: the promoted packs are already local, so the fetch is a no-op and refs are applied. Reads wait or serve N-1 until healed (`read_wait`). | I1 (objects present), I2 (replicas stay at N-1 until applied) |
| F7 | PG commit succeeds, router dies before replying | Durable push, client sees an error (the router sends its status line before the commit point; otherwise curl silently resends a request whose connection died before any response byte, and the resend is rejected as stale, so the client is told "rejected" for a push that landed) | The client retries. The CAS fails with `stale info` because refs already moved, and `git` reports the ref as up to date or rejected. Documented as at-least-once ambiguity, the same as any Git server. | Correct state |
| F8 | Node crashes during Apply | reftable transaction either committed or not, and a reftable lock file may be left | Before a repo is first used after restart (including by Heal), the node removes ref lock files left by the dead process (every ref write holds the per-repo lock, and the old process's git children died with it: systemd `KillMode=control-group` or the container's restart), and and in a background walk, the node compares its local refs with PG's refs rewound through `ref_log` to its `applied_generation`. On a mismatch it converges to PG's current refs (fetching from a sibling only what is missing) and CASes forward. | I2, I4 |
| F9 | Stale `Apply(N)` arrives after a heal jumped to N+3 | — | The CAS `applied_generation = N-1` fails and the message is a no-op | I4 |
| F10 | Two routers push the same ref concurrently | Both prepare and promote | `FOR UPDATE` serializes them. The second CAS sees a different `old` and gets `ng`. Its objects are orphaned. | Linearizable refs |
| F11 | Node partitioned from PG and the routers | Node stuck at gen g | Excluded from writes and reads because its gen falls behind. Healed when the partition ends, replaced after `dead_after`. A partitioned node can never advance refs, since only the router's PG transaction does that. | No split brain |
| F12 | PG primary fails over mid-commit | Synchronous standby has the commit, or the txn was never acknowledged | Services reach PG through a multi-host DSN with `target_session_attrs=read-write` and reconnect to the new primary. A router whose COMMIT failed after the transaction body ran reads the txn by id on a fresh connection. If it is `committed`, the router carries on (F6/F7). If it is still `promoted`, the router fences it to `aborted` (that UPDATE waits out a COMMIT still in flight on the old connection) and the push fails (F5). Patroni guarantees an acknowledged commit is on the standby. | Requires synchronous replication |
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
| F25 | Router tee buffer budget exhausted (many large pushes at once) | Pushes in flight slowed by TCP backpressure; new pushes waiting for admission | New pushes past `admission_wait` get a retryable error, and so does a push in flight that waits `tee_drop_after` for budget. Nothing is buffered beyond `tee_buffer_budget`. | Nothing committed for rejected pushes |
| F26 | Router crashes | Its in-flight connections reset | The front door's health check removes it. Clients retry against another router. Push state is handled as F1, F4, F5 or F6/F7 depending on the phase. | Nothing beyond F1–F7 |
| F27 | Active front-door node fails (VRRP failover; on Kubernetes, a node that announces the VIP and runs routers) | Connections through it, or to routers on it, reset or stall | keepalived moves the VIP within seconds. On Kubernetes, the fabric drops the node's route when its BGP session ends (hold time, plus graceful restart's restart time), and Kubernetes takes its routers out of the Service when it marks the node not ready (`node-monitor-grace-period`); until then a share of new connections fail. Clients retry. | — |
| F28 | Drain exceeds `drain_timeout` | Long push or clone cut off | Same as F26 for that connection | — |
| F29 | Session signing key rotated during a multi-request fetch | Token signed with the previous key | The previous key stays valid for its overlap window. An expired token makes the client restart the fetch. | — |
| F30 | IdP or an issuer's JWKS endpoint unreachable | — | Routers keep using cached JWKS. Tokens, sessions, SSH keys and certificates already issued keep working. Only `gitdb login` and JWTs signed by a key the router hasn't seen yet fail, until the IdP is back. | — |
| F31 | `NOTIFY gitdb_authz` missed (router reconnecting to PG) | Stale authz cache | Entries expire within `authz_cache_ttl`. Pushes re-check access in the CAS transaction regardless (§11.4). | Writes never use stale access |
| F32 | KEK store (OpenBao/Vault or KMS) unavailable | Backups and restores wait; `router_keys` rotation waits | Routers keep their cached unwrapped session keys. Backup age alerts fire on RPO. Hot path unaffected. | Off the hot path by design |
| F33 | Router transaction without (or with the wrong) org context | — | `gitdb.current_org()` raises, or the CAS lock query returns 0 rows: the request fails as an internal error and alerts. It never reads or writes another org's rows, and never reports a false "stale info". | Org fence (§11.7) |
| F34 | Secret scan exceeds its caps or `secret_scan_budget` | — | `standard`: push accepted, skip audited, reconciler rescans. `restricted`: retryable rejection. | §11.9 |
| F35 | Compromised node tries to advance another node's `applied_generation` | — | The per-node `replicas` policy matches 0 rows. The node tells this apart from a lost race (its row is still at `from`, and generations only rise), counts it in `gitdb_node_identity_violations_total` and fails the call. Alert on any. A node also refuses to start if `gitdb.session_node()` isn't its `node_id`. | I2, I4 |
| F36 | Compute node dies after building an API write's objects, before answering (M5.W5) | A scratch quarantine, emptied when the node restarts | The router computes again on another current replica. A write whose file contents were already streamed to it fails retryably instead. | Nothing published: a compute writes only to scratch |
| F37 | Router fails between an API write's compute and the push path | A scratch quarantine, removed when the call ends | The write fails retryably; no txn was opened. | Nothing committed |
| F38 | Router dies between an API write's quorum and its CAS | As F4 or F5 | As F4 or F5: the sweeper aborts the txn. The caller's retry with its idempotency key commits as a fresh write. | Nothing committed |
| F39 | An API write's CAS loses to a concurrent push | Promoted objects no ref names | The write fails with ABORTED on its old target. The objects are unreachable and pruned later. | I3, F5 |
| F40 | AuthzProvider unreachable (M5.A1) | Authorization can't be decided | Cached answers serve until their TTL; writes, which re-ask afresh, and then every request fail closed and retryable (503, UNAVAILABLE). Watch reconnects with backoff and flushes the cache | Never fails open |

---

## 13. Operational defaults

| Setting | Default |
|---|---|
| Replication factor / write quorum | 3 / 2 |
| `apply_timeout` | 5s |
| `read_wait` | 2s |
| `heal_after` | 10s |
| `reconciler_lock_poll` | 5s (how often a standby reconciler tries for the lock) |
| `replace_concurrency` | 4 replica seeds in flight per target node |
| `rebalance_threshold` | 0.1 (a node more than this share of its capacity above the cluster's mean disk use has replicas moved off it; 0 turns space moves off) |
| `txn_ttl` | 1h |
| `incoming_sweep_interval` | 5m (each node deletes `incoming/<txid>` of txns no longer live) |
| `replica_check_interval` | 1m (each node stamps replicas missing from its disk as lost; a repo with none left alerts) |
| `heartbeat_interval` / `heartbeat_ttl` | 5s / 30s |
| `dead_after` | 15m (after `heartbeat_ttl`) |
| `breaker_failures` / `breaker_cooldown` | 5 / 10s |
| `control_rpc_timeout` | 2s (deadline on every control RPC) |
| `node_reconnect_backoff_max` | 1s (longest wait between redials of an unreachable node; a control RPC waits for the connection, within `control_rpc_timeout`) |
| `read_locality_slack` | 4 in-flight streams |
| `prune_grace` | 14d |
| `maint_workers_per_disk` | 2 |
| `maint_pack_threads` | 1 (pack threads per maintenance repack) |
| Max pack input size | 2 GiB (configurable per repo) |
| `mirror_max_input_size` | 20 GiB (an import's pack, in place of the row above) |
| `mirror_timeout` / `mirror_max_timeout` | 1h / 12h (the default, and the most a caller may ask for) |
| Git version on nodes | ≥ 2.45 (reftable, geometric repack, cruft packs, MIDX bitmaps) |
| Internal transport | gRPC/HTTP2, mTLS; separate control and bulk `ClientConn` per peer |
| Bulk chunk size | 1 MiB (pooled buffers) |
| `tee_replica_buffer` / `tee_drop_after` | 8 MiB / 5s |
| `tee_buffer_budget` / `admission_wait` | 1 GiB per router / 10s |
| Node listeners | separate control and bulk ports |
| `min_routers` / `drain_delay` / `drain_timeout` | 3 / 10s / 5m |
| `ready_pg_grace` | 5s |
| `session_token_ttl` / `session_key_rotation` | 10m / 24h (previous key stays valid for one period) |
| `hostkey_overlap` | 30d |
| Front-door balancing | L4, `leastconn`, PROXY protocol v2 |
| `authz_cache_ttl` | 30s (NOTIFY usually invalidates sooner) |
| `auth_failure_burst` / `auth_failure_refill` | 50 / 1s (failures per source address or credential prefix; one more per refill) |
| `session_ttl` / `token_max_ttl` | 12h / 1y (default token expiry 90d) |
| `federated_token_max_ttl` / `clock_skew` / `jwks_refresh` | 1h / 60s / 15m |
| `hook_timeout` | 30s (a timeout is an infrastructure failure: one retry on another prepared node) |
| `secret_scan_budget` / `secret_scan_max_blob` | 20s (within `hook_timeout`) / 1 MiB |
| `secret_scan_max_paths` / `secret_scan_max_lines` | 3,150 / 350,000 |
| `kek_rotation` | 90d (must exceed backup retention) |
| `erasure_window` / `kek_snapshot_retention` | 7d / 1d (the KEK store's snapshots must expire inside the window) |
| `audit_retention` / `access_log_retention` / `pg_backup_retention` | 1y / 90d / 30d (to confirm, open question 7) |
| `git_access_retention` | 7d (clone, fetch and refusal records in `git_access`, M5.E2; a forge keeps its own copy) |
| Disk encryption | LUKS2, `aes-xts-plain64`, 4K sectors, workqueue bypass, kernel ≥ 6.10 |
| `prepare_workers_per_disk` | 4 |
| Bulk stream / connection window | 16 MiB / 64 MiB (to be tuned by benchmark) |
| `backup_interval` / `backup_full_interval` | 1h (only if changed) / 7d |
| `backup_retention` | 30d (object lock to match) |
| `delete_grace` | 30d (a deleted repo is kept whole and can be restored; at most `backup_retention`, M6.D1) |
| `read_concurrency` / `read_timeout` | 32 per node / 60s (public git API reads, M5) |
| `archive_cache_size` | 1 GiB per node (archives by tree, M5) |
| Restore-test sample | 1% of repos per day, at least 20 |
| `archive_after` / `archive_grace` (v2) | 90d without access / 7d |
| `rehydrate_wait` (v2) | 60s |
| `bundle_uri_min_clones` / `bundle_uri_max_lag` (v2) | 100 per day / 500 generations or 1d |

Key metrics: push latency by phase (prepare, promote, commit, apply), replicas behind (count and age), reads served stale, number of repos below Q, quarantine bytes on disk, maintenance queue depth, backup age per repo (the RPO alert), restore-test failures, router tee buffer bytes in use and admission wait time, node bulk-queue depth, rehydrations per hour and their duration, control-RPC p99 latency split by whether bulk traffic is in flight (the main input to the transport criteria in §10.2), secret-scan duration, skips and findings by state, and KEK wrap/unwrap errors. Metric labels and log attributes carry ids, never repo paths or ref names (§11.6).

---

## 14. Open questions

1. **Custom policy hooks** — *settled 2026-12-12: plug-in RPC.* The hook runner calls a `PolicyHook` gRPC service run by the operator, passing the commands, push options, pusher and an object reader over the quarantine. Hooks can be written in any language, nodes stay identical, and sandboxing is the operator's concern rather than Linux-specific code in GitDB. Existing `pre-receive` scripts port through a small adapter that runs them inside the operator's service with the upstream environment. Scripts on the node were the alternative, rejected because every node would need the scripts deployed and GitDB would own a sandbox.
2. **Advertise refs on reads from PG?** Serving `ls-refs` from PostgreSQL and passing only `fetch` through to git would remove read freshness from the replicas entirely. It costs a custom upload-pack front-end, and `upload-pack` would need to accept wants it can't reach from its own refs.
3. **Scaling past ~100k repos:** `ref_log` and `refs` partitioning, and moving reads of `replicas` to cache plus LISTEN/NOTIFY. If a single reconciler leader becomes the bottleneck first, shard it with a gossip ring (§10.4). That's cheaper than consensus. Going beyond that is the point where per-repo Raft with a shared WAL becomes worth its cost.
4. **SHA-256 repos and interop** with SHA-1 clients.
5. **Object storage:** which provider (S3, R2 or MinIO on-prem), whether to replicate the bucket to a second region for DR, and whether a promisor-remote design (§9.5) is ever worth it for very large hot repos. Decide on whether the provider and the KEK store together give a verifiable, bounded key-destruction window: the erasure promise (§11.10) rests on that, not on server-side encryption options.
6. **Deployment target** — *front door chosen 2026-12-13: Kubernetes with Cilium* (BGP control plane, Maglev, DSR; §10.3). Draining router pods under long clones was verified on minikube and found two router bugs, both fixed (lingering close, SSH clients disconnecting themselves). *Packaging settled 2026-12-14 (M4.K1): Kubernetes only, with a Helm chart and an operator.* The operator (`gitdb-operator`, a `NodeSet` resource) runs the node lifecycle: ids never reused, drain before removal, lost nodes marked dead and replaced, and rolling upgrades in the order reconciler, nodes, routers ([docs/ops/kubernetes.md](ops/kubernetes.md)). Bare metal (keepalived + HAProxy, systemd units, packages) is not supported; the reference HAProxy design in §10.3 stays for whoever needs it.
7. **Retention defaults:** confirm `audit_retention` (1y), `access_log_retention` (90d) and `pg_backup_retention` (30d) against customer contracts. They were proposed in the data-protection research, not sourced (§11.10).

---

## Diagrams

Diagram sources are kept in the repository and rendered with scripts:

| Source | Generated | How |
|---|---|---|
| `architecture.drawio` (hand-drawn) | `architecture.drawio.png` | `scripts/render-diagrams.sh` |
| ` ```mermaid ` blocks in this doc | `diagrams/<name>.drawio` → `.drawio.png` | `scripts/mermaid2drawio.py`, then `scripts/render-diagrams.sh` |

`make diagrams` runs both. For Mermaid diagrams, the Mermaid block is the source of truth: edit it rather than the generated `.drawio`, which gets overwritten. Vendor icons live in `docs/icons/` and are attached to participants with `%% icon <participant> <icon>` directives.
