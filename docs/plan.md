# GitDB Build Plan

Status: **Draft** · Last updated: 2026-12-20 · Design: [design.md](design.md)

This plan turns [design.md](design.md) into code. It sets the repo layout and tooling, the testing strategy, six milestones (M0–M5) with exit criteria, the order in which the failure modes (design §12) get tests, and which open questions (design §14) must be settled before which milestone.

Milestones are ordered by dependency, not by date. Each one ends with a working, tested system that is a strict superset of the one before.

---

## 1. Principles

1. **Correctness before features.** The design rests on invariants I1–I6 (design §3) and the failure table F1–F35 (design §12). The tools that check them (the invariant checker, failpoints and the linearizability checker) are built in M0 and M1, before the code they check is complete.
2. **Every state change is fenced, and every fence has a test.** Any change to the commit path (design §5.1 steps 4–9), to healing, or to pruning lands with a test that crashes or partitions the system at that step and then runs the invariant checker.
3. **Use the real thing.** Tests use real PostgreSQL, real `git` and real network sockets. Mocks are reserved for clocks and for faults that can't be produced any other way.
4. **One language, one toolchain.** Go only (language-evaluation.md). The CPU-heavy pack work stays in the `git` binary.
5. **The design doc stays true.** A change that deviates from design.md updates design.md in the same commit.

---

## 2. Repository layout

A single Go module, `github.com/hyperspike/gitdb`, at the repo root. `spike/router-tee` keeps its own module and is never imported.

```
cmd/
  gitdb-router/          # front-end service (design §2)
  gitdb-node/            # storage node daemon (Linux only)
  gitdb-reconciler/      # healer and scheduler
  gitdb/                 # user and admin CLI: login, tokens, orgs, repos, grants (§11.4)
  gitdb-admin/           # break-glass: bootstrap (§11.4), check (invariant checker), migrate
  git-credential-gitdb/  # git credential helper for `gitdb login` sessions (§11.2)
proto/gitdb/node/v1/     # NodeControl and NodeBulk services (design §10.1)
internal/
  pktline/               # pkt-line framing, side-band, capability parsing
  receivepack/           # receive-pack server state machine (router side)
  uploadpack/            # protocol v0/v2 proxying, session pinning
  router/                # admission, tee, quorum, commit, read routing, drain
  tee/                   # pooled ref-counted chunks, per-replica buffers, router-wide budget
  node/                  # quarantine, promote, apply, per-repo locks, two listeners
  gitexec/               # running git subprocesses: env, timeouts, cgroups, stderr capture
  maintenance/           # design §8
  reconciler/            # heal, replace, sweep, scheduling, key rotation
  store/                 # pgx pool, sqlc-generated queries, embedded migrations
  transport/             # NodeClient interface (design §10.2)
  transport/grpc/        # v1 implementation
  transport/faulty/      # fault-injecting NodeClient decorator, for tests
  auth/                  # authn (tokens, SSH keys and certs, OIDC, federated JWTs), authz, ref rules
  keys/                  # KEK interface and envelope encryption (design §11.8)
  scan/                  # built-in secret scanner on the hook runner (design §11.9)
  sshserver/             # x/crypto/ssh server, host keys, hostkeys-00
  failpoint/             # named failpoints, compiled in only with -tags failpoints
  invariant/             # I1–I6 checker, used by tests and by `gitdb-admin check`
  testcluster/           # in-process cluster harness
  telemetry/             # slog, Prometheus metrics, OpenTelemetry tracing
test/
  e2e/                   # real git client against the compose cluster
  linearizability/       # porcupine models and workloads
  soak/                  # nemesis-driven long runs
deploy/
  compose/               # dev and e2e cluster
```

`internal/` keeps everything private until there's a reason to publish an API. Packages under `internal/router` and `internal/node` depend on `transport.NodeClient` and `store`, never on gRPC or pgx types directly (design §10.2).

---

## 3. Tooling decisions

| Concern | Choice | Why |
|---|---|---|
| Go | 1.27.x, pinned in `go.mod` and CI | Matches the spike |
| PostgreSQL driver | `jackc/pgx/v5` (pool, LISTEN/NOTIFY, COPY) | The standard choice. Native NOTIFY is needed for §11.4 |
| Queries | `sqlc`, generating from `internal/store/queries/*.sql` | The design is SQL-first (§4.1 is literal SQL). Queries stay reviewable as SQL and are type-checked at build time. |
| Migrations | `pressly/goose`, SQL files embedded in the binaries, forward-only | `gitdb-admin migrate` runs them. Every service checks the schema version at startup and refuses to run against a newer one. |
| RPC | `grpc-go` + `protoc-gen-go`/`-go-grpc`, managed with `buf` (lint, breaking-change check) | Design §10.2. `buf breaking` against `main` runs in CI. |
| SSH | `golang.org/x/crypto/ssh` | The router sends `hostkeys-00` itself (design §10.3) |
| OIDC | `coreos/go-oidc/v3` + `golang.org/x/oauth2` (device flow) | Mature and maintained. Uses go-jose for JWT checks. |
| Logging, metrics, tracing | `log/slog` (JSON), `prometheus/client_golang`, OpenTelemetry (OTLP) | Standard. Trace context crosses the gRPC hop between router and node. |
| Lint and vulnerability checks | `golangci-lint` (pinned config), `govulncheck`, `buf lint` | |
| Linearizability | `anishathalye/porcupine` | A Go linearizability checker for recorded histories |
| Network faults (e2e) | Shopify `toxiproxy` | Latency, blackholes and resets on router↔node and node↔PG links |
| Disk faults (M2 stretch goal) | LazyFS | Drops writes that weren't fsynced, to test the fsync ordering in §5.1 steps 4 and 6 |
| Containers | One multi-stage Dockerfile, three images | The node image pins git ≥ 2.45 (design §13) |
| Crypto | Go standard library only (`crypto/aes`, `cipher`, `hmac`, `sha256`, `hkdf`) | A `GOFIPS140` build needs no second code path (design §11.8) |
| Key store | OpenBao/Vault Transit, AWS KMS for customer keys, a local file in compose | Per-org KEKs for backups, a platform KEK for `router_keys` |
| Secret scanning | Betterleaks or Gitleaks rule engine (MIT), behind `internal/scan` | Chosen by benchmark in M3. TruffleHog is AGPL. |

The storage node is **Linux only**, because of cgroup v2, XFS and `sync_file_range`. The router, reconciler and CLIs also build on macOS. Development on a Mac uses the compose cluster, which runs in Docker's Linux VM, as the spike did.

**Make targets** (CI calls only these, so the CI provider can change; there is no git remote yet):

| Target | Does |
|---|---|
| `make generate` | `buf generate`, `sqlc generate`; CI fails if the generated files differ from what's committed |
| `make lint` | golangci-lint, `gitdblint`, `buf lint`, `buf breaking`, `sqlc vet` |
| `make test` | unit and component tests (`go test -race ./...`) |
| `make test-integration` | testcluster suites with `-tags failpoints`, against a PostgreSQL container |
| `make test-e2e` | brings up `deploy/compose`, runs `test/e2e` and `test/linearizability` |
| `make fuzz FUZZTIME=…` | every fuzz target in turn (M4.X2) |
| `make audit` | `govulncheck`, licences of the shipped binaries checked and compared with the record (M4.X2) |
| `make soak DURATION=…` | `test/soak` against compose (nightly) |
| `make dev` | compose cluster for manual testing, with a bootstrapped admin and a demo repo |

---

## 4. Testing strategy

### 4.1 Layers

| Layer | Scope | Runs | Real dependencies |
|---|---|---|---|
| Unit | pure logic: pkt-line, capability negotiation, tee budget accounting, effective-role computation, ref-rule matching, token format | every commit | none |
| Component | one service against real dependencies: node with real `git` in temp dirs, `store` and `auth` against real PG | every commit | git, PG (testcontainers) |
| Integration | `testcluster`: router, N nodes and the reconciler in-process, real PG, real gRPC on loopback, failpoints enabled | every commit | git, PG |
| E2E | compose cluster driven by the real `git` CLI over HTTPS and SSH, with toxiproxy on internal links | every commit (short), nightly (full) | everything |
| Linearizability | concurrent push and fetch workloads, histories checked by porcupine | every commit (short), nightly (long), with faults from M2 | everything |
| Soak | randomised faults for hours, invariant checker every few minutes | nightly from M2 | everything |
| Performance | the transport benchmark (design §10.2) and regression benchmarks | per milestone, on multi-host Linux | production-shaped hardware |

### 4.2 The invariant checker (`internal/invariant`)

One package, used both by tests and by `gitdb-admin check` in production. For each repo it checks:

- **I1:** every object reachable from PostgreSQL's refs is present on at least Q replicas (`git cat-file --batch-check` over `git rev-list --objects`, through alternates).
- **I2:** for every replica with `applied_generation = N`, its local refs equal PostgreSQL's refs at N, rebuilt from `refs` and the `ref_log` tail.
- **I4:** `applied_generation` never goes down. The testcluster records every CAS on `replicas`, and the checker compares histories.
- **I5:** no object reachable from PostgreSQL's refs has been pruned on any replica (part of I1, run after maintenance).
- **I6** (from M4): an archived or backed-up generation is restorable. Covered by the restore test.
- Housekeeping: no `txns` stuck past `txn_ttl`, and no `incoming/` directory without a live txn after the sweep.

The fast mode checks refs and generations only. The full mode also walks objects. Every integration and e2e test ends with a full check. Soak runs the fast mode continuously and the full mode hourly.

### 4.3 Failpoints (`internal/failpoint`)

Named points in the code, such as `router/after-prepared`, `router/after-promote`, `router/after-commit`, `node/apply/after-update-ref` and `node/promote/between-pack-and-idx`. A failpoint can be set to `crash` (exit the process, or cancel the service in testcluster), `error`, `delay(d)` or `hang`. Failpoints compile to nothing without `-tags failpoints`, so release builds contain none. They are controlled through the testcluster API, or an env var in e2e.

Every arrow in the write-path diagram (design §5) gets a failpoint before the step it starts and one after it.

### 4.4 Fault injection on the transport

`transport/faulty` wraps `NodeClient` and can drop, delay, duplicate or reorder calls for a node. Duplicating and reordering control RPCs is how F9 (a stale `Apply`) is tested, and it checks the idempotency and fencing rule in design §10.1. toxiproxy does the same between processes in e2e.

### 4.5 Linearizability (`test/linearizability`)

- **Model:** each ref is a register with compare-and-set (push `old → new`) and read (fetch). An atomic multi-ref push is a CAS over several registers. Non-atomic pushes are modelled per ref.
- **Read-your-writes (I3):** a client that pushed generation N and then fetches must see refs at generation N or later. This is a session check on top of porcupine.
- **Workload:** 8–32 clients, 1–4 repos, 2–8 refs, a mix of pushes (mostly small, some multi-MiB) and fetches. Pushes use real `git push` against hand-built commits, so the protocol path is exercised too.
- **Ambiguous outcomes** (F7: the client sees an error but the push committed) are recorded as "maybe applied". Porcupine supports this.

### 4.6 Fault matrix

Every failure mode in design §12 has a test before the milestone that ships the behaviour. **FP** is a failpoint in testcluster, **TX** a faulty transport, **PX** toxiproxy in e2e, **K** a process kill in compose.

| F | Failure | Milestone | Mechanism |
|---|---|---|---|
| F1 | Client disconnects mid-stream | M1 | e2e: kill `git push` partway through |
| F2 | One node dies during Prepare | M1 | FP crash on one node during Prepare |
| F3 | Two nodes die during Prepare | M1 | FP crash on two nodes |
| F4 | Router dies after PREPARED, before Promote | M2 | FP `router/after-prepared` crash, then the sweeper |
| F5 | Router dies after Promote, before the PG commit | M2 | FP `router/after-promote` crash, then prune after grace (fake clock) |
| F6 | PG commit succeeds, router dies before Apply | M2 | FP `router/after-commit` crash, then heal |
| F7 | PG commit succeeds, router dies before replying | M2 | FP crash before `report-status`; linearizability "maybe applied" |
| F8 | Node crashes during Apply | M2 | FP `node/apply/after-update-ref` crash, then restart recovery |
| F9 | Stale `Apply(N)` after a heal jump | M2 | TX duplicate and delay `Apply` |
| F10 | Two routers push the same ref concurrently | M1 | two routers in testcluster, plus linearizability |
| F11 | Node partitioned from PG and the routers | M2 | PX blackhole |
| F12 | PG primary fails over mid-commit | M2 | compose with Patroni; K the primary during a commit-heavy workload |
| F13 | Disk loss on one node | M3 | K the node and wipe its volume; measure re-replication time |
| F14 | Disk loss on both promoted nodes before the third heals | M3 | Documented limit: a test asserts the push is lost and that `write_quorum=3` prevents the loss |
| F15 | Maintenance prune races an in-flight push | M3 | FP pause the push after Promote, force prune, check I5 |
| F16 | Reconciler leader dies | M2 | K the leader; a second instance takes the lock |
| F17 | Backup upload dies midway | M4 | FP crash during upload; the bundle is ignored and expires |
| F18–F20, F22 | Archival and rehydration | v2 | — |
| F21 | Object storage unavailable | M4 | PX blackhole to the object store; hot path unaffected, RPO alert fires |
| F23 | Compromised node tries to delete backups | M4 | node credentials and object lock against the compose object store (versitygw) |
| F24 | Bad force-push replicated everywhere | M4 | restore as a forward push; generation never rewinds |
| F25 | Tee buffer budget exhausted | M1 | unit (budget accounting) plus integration (admission wait, retryable error) |
| F26 | Router crashes | M2 | K the router under load; clients retry |
| F27 | Active front-door node fails | M4 | Kubernetes: K a node carrying the VIP under load (`scripts/frontdoor-k8s.sh f27`); bare metal: the keepalived pair, if that target is supported |
| F28 | Drain exceeds `drain_timeout` | M4 | a stalled clone and held pushes during a drain (`TestF28DrainTimeoutCuts`) |
| F29 | Session signing key rotated mid-fetch | M2 | rotate between `ls-refs` and `fetch` |
| F30 | IdP or JWKS unreachable | M3 | PX blackhole to a mock IdP |
| F31 | `NOTIFY gitdb_authz` missed | M3 | drop the router's LISTEN connection; revocation within `authz_cache_ttl`; push re-check at commit |
| F32 | KEK store unavailable | M4 | PX blackhole to OpenBao; backups wait, hot path unaffected |
| F33 | Missing or wrong org context | M1 | FP drops the context before the CAS; internal error, no ref change |
| F34 | Secret scan exceeds caps or budget | M3 | oversized pushes on `standard` and `restricted` repos |
| F35 | Node tries to advance another node's generation | M2 | as `node_a`, CAS `node_b`'s `replicas` row |

### 4.7 Git compatibility

The router implements the `receive-pack` server itself, so protocol fidelity is a top risk (§7). Coverage:

- **Clients:** git 2.30 (oldest supported), the version in the node image, and latest. Also go-git, JGit and libgit2, since automation and IDEs use them.
- **Protocols:** fetch over v0 and v2, on HTTPS and SSH. Push over v0 (git push doesn't use v2). Stateless HTTP v2 sessions that span several requests and several routers.
- **Push features:** atomic and non-atomic pushes, `--force-with-lease`, push options, `quiet`, side-band-64k progress, thin packs, large packs up to the 2 GiB limit, and rejected-ref reporting that matches upstream `receive-pack` byte for byte where git checks it.
- **Differential testing:** for each scenario, run the same push against stock `git http-backend` and against GitDB, then compare `report-status`, the resulting refs and the client's exit code.
- SHA-256 is out of scope for v1. The router rejects `object-format=sha256` with a clear error (open question 4).

### 4.8 Definition of done (for each feature)

- Unit and component tests, and integration tests if it touches more than one service.
- Its rows in the fault matrix pass, and the invariant checker is clean afterwards.
- Metrics from design §13 for the feature exist and are exported.
- design.md is updated if behaviour or defaults changed.

---

## 5. Milestones

Each milestone has its own breakdown into numbered work items, with dependencies, interfaces and tests: [M0](milestones/m0-foundations.md) · [M1](milestones/m1-push-fetch.md) · [M2](milestones/m2-failure-handling.md) · [M3](milestones/m3-protocol-identity-maintenance.md) · [M4](milestones/m4-production-readiness.md). This section is the summary. If the two disagree, the milestone file is more detailed and should win, and this section gets fixed.

### M0 — Foundations

Detail: [milestones/m0-foundations.md](milestones/m0-foundations.md)

**Goal:** the skeleton every later milestone builds on, with the correctness tooling in place before the logic it checks.

- Module, layout (§2), Make targets (§3), golangci-lint config, the CI script (`make lint test test-integration`).
- Migrations for the **whole** schema in design §4 and §11.5. It's already designed, and adding tables later costs more than having unused ones.
- `proto/gitdb/node/v1`: `NodeControl` and `NodeBulk` services (design §10.1), with fencing fields (`txid`, `generation`) on every state-changing message.
- `transport.NodeClient` and its gRPC implementation: separate control and bulk connections, tuned bulk windows, a pass-through codec for pkt-line streams. Pooled ref-counted chunks, ported from the spike's `tee` code.
- Skeletons of `failpoint`, `transport/faulty`, `testcluster` and `invariant` (refs and generation checks only).
- `deploy/compose`: a single PostgreSQL with `synchronous_commit=on`, 3 nodes on separate volumes, 1 router, 1 reconciler, toxiproxy.
- `telemetry`: structured logs, a `/metrics` endpoint, and trace propagation across gRPC.

**Exit criteria**

- `make dev` brings the cluster up from scratch. `make lint test test-integration` passes.
- A testcluster test sends a no-op control RPC and a 1 GiB bulk stream through `NodeClient` to 3 nodes, with per-replica and router-wide buffering bounded (the F25 budget, as a unit test).

### M1 — Push and fetch over HTTPS

Detail: [milestones/m1-push-fetch.md](milestones/m1-push-fetch.md)

**Goal:** a real `git` client can create, push to, clone and fetch from a repo on a 3-node cluster, with correct concurrency, before failure recovery exists.

- **Node:** `CreateRepo` (reftable, design §2), `Prepare` (quarantine, `index-pack --strict --fix-thin`, connectivity check, fsync, hash check), `Promote` (pack before idx, then fsync the directory), `Abort`, `Apply` (per-repo lock, `update-ref --stdin`, CAS in PG), `UploadPack`. Two listeners, bulk admission (`prepare_workers_per_disk`), `git` subprocesses in a lower-weight cgroup, with `core.fsync=all` and `core.fsyncMethod=fsync` pinned on every invocation.
- **Router, receive-pack:** advertisement from PG, pkt-line command parsing, capabilities (`report-status`, `side-band-64k`, `atomic`, `quiet`, `object-format`, `push-options`). Tee with quorum and the buffer budget, the CAS transaction (design §4.1) including the access re-check, `Apply` fan-out, `report-status`.
- **Router, reads:** route only to current replicas (I3), `read_wait`, protocol v0 and v2 `upload-pack` proxying, session pinning with `router_keys`. M1 seeds a single key; rotation comes in M2.
- **Identity, minimal:** access tokens (`gdb_pat_`, `gdb_svc_`), orgs, grants, `gitdb_effective_role`, `gitdb-admin bootstrap`, and the `/api/v1` endpoints for orgs, repos, tokens and grants. A minimal `gitdb` CLI for those endpoints.
- Linearizability workload without faults. Differential tests against `git http-backend` for the push scenarios in §4.7.

**Exit criteria**

- E2E: create a repo, push, clone, fetch, with the git versions in §4.7 over HTTPS.
- Fault matrix rows F1, F2, F3, F10, F25 and F33 pass, and the tenant-isolation tests pass for every database role.
- Linearizability: 10,000 operations across 16 clients with no violations. The invariant checker is clean after every test.
- First numbers recorded, on the compose cluster only: push latency by phase, and clone throughput.

### M2 — Failure handling

Detail: [milestones/m2-failure-handling.md](milestones/m2-failure-handling.md)

**Goal:** the cluster survives every crash, partition and failover in the design without human help, and proves it under randomised faults.

- **Reconciler:** advisory-lock leadership, healing (sibling fetch, snapshot read, exact ref apply, CAS), replacing replicas, sweeping txns and `incoming/`, rotating `router_keys`.
- **Liveness:** heartbeats on the node's control plane (design §7.1), `heartbeat_ttl` exclusion in routers, `dead_after` in the reconciler, per-router circuit breakers.
- Node restart recovery after a crash during Apply (F8).
- Patroni with a synchronous standby in compose.
- Faults added to the linearizability workload. The nightly soak starts.
- **Transport benchmark** (design §10.2), first run on multi-host Linux, which also covers the remaining spike follow-up. It needs hardware (§6).

**Exit criteria**

- Fault matrix rows F4–F12, F16, F26, F29 and F35 pass.
- A 24h soak with randomised faults (kills, partitions, PG failover) has no invariant violations, no linearizability violations, and every repo back to RF=3 within `heal_after` + 1 min of the last fault.
- Transport benchmark results are recorded in a `docs/benchmark-transport.md`, with a verdict on the §10.2 criteria.

### M3 — Full protocol, identity and maintenance

Detail: [milestones/m3-protocol-identity-maintenance.md](milestones/m3-protocol-identity-maintenance.md)

**Goal:** everything a developer or CI system needs every day, and repos that stay fast over time.

- **SSH:** the `x/crypto/ssh` server, registered keys, deploy keys, SSH certificates from trusted CAs, `principal_pattern`, `ssh_revocations`, shared host keys and the `hostkeys-00` announcement.
- **OIDC:** `gitdb login` (device flow), `git-credential-gitdb`, session tokens, team sync from IdP groups, federated JWTs with trust policies, JWKS caching.
- **Access control:** ref rules at admission and the force-push check on the hook runner (design §11.3), rate limiting, `audit_log`, authz caching with LISTEN/NOTIFY.
- **Custom hooks:** a `PolicyHook` gRPC service the operator runs (open question 1, settled as plug-in RPC).
- **Maintenance** (design §8.1) and **fork networks** (§8.2), including the I5 prune guard.
- Compatibility suite (§4.7) over SSH.

**Exit criteria**

- Fault matrix rows F13, F14, F15, F30, F31 and F34 pass.
- The §4.7 compatibility suite passes over HTTPS and SSH, for every listed client.
- Under the M2 load mix, running maintenance raises `upload-pack` p99 by no more than 25%. This is a starting target, to be revisited once the M2 benchmark gives real numbers.
- A GitHub Actions or GitLab CI job pushes using only its platform OIDC token (no stored secret), and a Kubernetes pod clones using only its projected service-account token.

### M4 — Production readiness

Detail: [milestones/m4-production-readiness.md](milestones/m4-production-readiness.md)

**Goal:** something an operator can run, back up, restore and upgrade.

- **Backups** (design §9.2): bundle chains to object storage, PG base backups and WAL archiving, sampled restore tests, restore as a forward push (F24), least-privilege bucket credentials with object lock.
- **Front door** for the chosen deployment target (design §10.3): `/livez` and `/readyz`, drain, PROXY protocol v2, `min_routers`. Verify MetalLB drain behaviour if the target is Kubernetes.
- **Operations:** all metrics and alerts in design §13, dashboards, runbooks (one per failure mode an operator acts on), and rolling upgrades with schema-version gating.
- **Packaging:** signed multi-arch container images (and a FIPS variant), a Helm chart, and an operator for node lifecycle (open question 6, settled 2026-12-14: Kubernetes only).
- **Security:** mTLS between services with automated certificate issuance, secrets handling for host keys and CA material, a threat-model review, and a dependency audit.

**Exit criteria**

- Fault matrix rows F17, F21, F23, F24, F27, F28 and F32 pass, and the crypto-shred and erasure tests pass.
- Game day on production-shaped hardware: kill a node, a router and the PG primary under load; wipe a node's disk; restore one repo from backup. Measured RPO and RTO match design §9.2.
- A rolling upgrade from the previous build, under load, with no failed pushes beyond clients retrying.

### M5 — Public git API for the forge

Source: Hagane's architecture draft (`hagane/docs/README.md` §4.1, §4.4, §4.5 and §6, stages S1 and S3; `hagane/docs/research/gitdb.md`, "Forge-relevant gaps"). Hagane is the Hyperspike forge. Detail: [milestones/m5-public-api.md](milestones/m5-public-api.md)

**Goal:** a forge with no local repos and no `git` binary can render, edit and merge everything through gitdb. This milestone reverses the v1 non-goal "a server-side merge or edit API" (design §1). The rest of v1's non-goals stand.

**Gates:**
- M4's hardware validation (soak, B1, LazyFS, game day) must finish before anyone outside this team uses M5. Design work and the read API can start now, in parallel.
- The read RPCs are designed together with the forge's OpenAPI operations (Hagane spike 3, "page-shaped gitdb RPCs"), so they aren't designed here alone.
- The token issuer (Hagane architecture §8 open 2) must be settled before M5.A1.

**Phase 1: reads, events and single-node mode (Hagane stage S1)**

- **M5.R1 API package and serving path.** A versioned public gRPC package, `gitdb.git.v1`, kept separate from `gitdb.node.v1` and checked by `buf breaking`. It is a public contract, unlike the node protocol. *To decide in the detail doc:* where it is served. The suggestion is that the router terminates it (authn, authz, routing to a current replica) and the node executes it on a read listener with its own cgroup budget, so it can't starve the control plane (the tee spike) or `upload-pack`.
- **M5.R2 Read services**, built on `internal/gitexec` (the `cat-file --batch` ObjectReader, IsAncestor and NewObjects):
  - `RepositoryService`: Exists, Size, Languages, ObjectFormat, plus the existing Create, Delete and Fork (pools) moved behind the public API;
  - `RefService`: ListRefs (paginated, by prefix), FindBranch, FindTag, FindDefaultBranch, RefExists;
  - `CommitService`: GetCommit(s), ListCommits (path, range, author, pagination), CountCommits, IsAncestor, MergeBase, LastCommitForPaths;
  - `TreeService` and `BlobService`: GetTreeEntries (recursive, paginated), GetBlob(s) (streamed, size-capped), path at revision;
  - `DiffService`: CommitDiff, CompareDiff, DiffStats, RawPatch, FileList with renames;
  - `BlameService`: Blame (range-limited, streamed);
  - `ArchiveService`: GetArchive (tar or zip, streamed, cached by tree id).
- **M5.R3 Page-shaped composite RPCs**, such as `GetTreeWithLastCommits` and `GetPullRequestView`, defined with the forge's operations for the repo home, tree, PR files and blame pages. The aim is a few coarse calls per page.
- **M5.R4 Read consistency.** Reads go only to replicas whose `applied_generation` equals the repo's generation, as fetches already do (I3). Every response carries that generation. The forge caches by `(repo, generation)` and derives HTTP `ETag`s from it. Requests may pass a minimum generation for read-your-writes after an API write or a push.
- **M5.E1 Event stream.** Add a global sequence column to `ref_log` (a forward-only migration; see the §8 working agreements). `EventService.StreamRefUpdates` streams from a cursor equal to that sequence; within one repo the events are ordered by generation. Delivery is at least once, consumers resume from their cursor, and NOTIFY is only a wake-up. `ref_log` is the outbox: there are no post-receive hooks. Each event carries the updates, `principal_id`, `auth_method` and `committed_at`.
- **M5.S1 Single-node mode.** One replica with write quorum 1, for development and small installs, and the forge's only storage path in that shape. It has its own config profile, a compose target and a `NodeSet` of one. The docs say plainly that one disk loss loses every push since the last backup, so RPO is `backup_interval`.

**Phase 2: server-side writes (Hagane stage S3)**

- **M5.W1 Write path for computed objects.** One current node computes the objects, using `merge-tree --write-tree` and `commit-tree` in a quarantine. The other replicas get them over `InternalFetch` until the quorum is met. The update then goes through the same RunHooks (ref rules, the force-push check, secret scanning, PolicyHook) and the same Postgres ref CAS as a push. The expected old oid makes every write idempotent, so a client retry is safe.
- **M5.W2 `RefService.UpdateRefs`** (a multi-ref CAS) and **`RepositoryService.SetHead`**. gitdb has no endpoint for setting HEAD today.
- **M5.W3 `OperationService`:**
  - MergeBranch (merge, squash, rebase, ff-only);
  - CherryPick and Revert;
  - CommitFiles, for web edits, wikis and bot commits;
  - CreateBranchFromCommit;
  - **speculative merge** for the merge queue: a batch of merges computed and reported, with nothing published until the forge asks for it (Hagane spike 4).
- **M5.W4 `ConflictService`:** CheckMergeable, ListConflicts and ResolveConflicts. Conflicts come back as structured data that an agent can act on.
- **M5.W5 Fault rows** for the new write path, added to design §12 from F36 on: the computing node dies before the fetch; quorum fetch fails partway; the router dies between the quorum and the CAS; the CAS loses to a concurrent push. API writes join the linearizability workload (§4.5) next to pushes.

**Phase 3: identity and the repo model (Hagane stages S2 and S3)**

- **M5.A1 `AuthzProvider` plugin** in the router, on the same lines as PolicyHook. It asks the forge `can(principal, repo, op, ref)`, caches the answer, and invalidates the cache from events. With the plugin set, the forge is the only authz source. gitdb's own grants, teams and tokens remain only for standalone gitdb.
- **M5.A2 Tokens.** gitdb verifies the tokens of the issuer chosen in Hagane architecture §8 open 2 (the forge, or the IdP directly). SPIFFE JWT-SVIDs for workloads come through the existing trust policies.
- **M5.A3 Acting on behalf of a user.** API writes carry both the forge's service identity and the user it acts for. Both go into `ref_log` and `audit_log`.
- **M5.M1 Repo model.** `refs/pull/*` is a namespace only the forge can write, enforced by ref rules. Wikis are ordinary sibling repos. Forks keep using object pools.

**Exit criteria**

- A forge built only on this API renders the repo home, tree, blob, commit, compare, PR files and blame pages from single-node gitdb, within the latency budgets that Hagane spike 3 sets.
- On a 3-replica cluster, API reads keep working through the loss of a node, and read-your-writes holds across a mix of `git push` and API writes.
- The linearizability checker passes with API writes and pushes on the same refs, under the fault rows of M5.W5.
- A `StreamRefUpdates` consumer survives a router restart and a PG failover, resumes from its cursor, and loses no event.
- Diff, blame and merge output match the `git` CLI in differential tests (§4.7), including renames, binary files and conflicts.
- Under the M2 load mix, API reads raise `upload-pack` p99 by no more than 25% (a starting target, like M3's).

### M6 — Forge follow-ups

Source: Hagane's architecture draft (`hagane/docs/README.md` §4.1, the "From the inventory" rows) and inventory (`hagane/docs/research/inventory/`). Detail: [milestones/m6-forge-followups.md](milestones/m6-forge-followups.md)

**Goal:** Hagane's stages S3 to S5 need nothing outside gitdb's gRPC API. Also server-side commit signing and restoring deleted repos.

- **Phase 1 (Hagane S3):** AdminService parity (forks, transfers, restore, wikis), PR-merge context in PolicyHook, reads for pull requests (patch-id, ChangedPaths, ListNewCommits, ListAncestryMerges, BlameReverse, fork heads), Grep, CheckAttributes, bundles, ApplyPatch, CreateTag, SyncFork.
- **Phase 2:** signing with org and instance keys in OpenBao Transit; a 30-day delete grace with instant restore.
- **Phase 3 (Hagane S5):** pull and push mirrors with host policy at dial time.

### v2 (after M6)

Cold-repo archival and rehydration (design §9.3, F18–F20, F22) and bundle URIs (§9.4). Planned separately once M4 numbers exist.

---

## 6. Decisions and dependencies by milestone

| Needed before | Item | Status |
|---|---|---|
| M1 | Identity model | **Settled** (design §11) |
| M2 | Multi-host Linux hardware for the transport benchmark: at least 2 router hosts, 3 node hosts with NVMe, 1 PG host, 10 GbE or faster | To arrange |
| M3 | Open question 1: how custom hooks are packaged (plug-in RPCs or scripts) and sandboxed | **Settled** 2026-12-12: plug-in RPC (design §14, M3.H2) |
| M4 | Open question 5: object storage provider; replicate the bucket to a second region or not | Open (versitygw in compose until then) |
| M4 | Open question 7: retention defaults (audit 1y, access logs 90d, PG backups 30d) | Open |
| M4 | Open question 6: deployment target (Kubernetes or bare metal), which decides the front door and packaging | Front door chosen 2026-12-13: Kubernetes with Cilium (M4.D1). Packaging chosen 2026-12-14: Kubernetes only, a Helm chart plus an operator for node lifecycle (M4.K1); bare metal not supported |
| M5 | Read API designed together with the forge's OpenAPI operations (Hagane spike 3) | **Settled** 2026-12-20: `ViewService` plus the R2 reads, with budgets (M5.R3 as-built) |
| M5 | Where the public API is served: the router terminates it and the node executes it (proposed), or a separate API tier | The router terminates it and forwards reads to a node read listener (built 2026-12-20, M5.R1) |
| M5.A1 | Token issuer: the forge issues the tokens gitdb verifies, or both trust the IdP (Hagane architecture §8 open 2; the forge is recommended there) | **Settled** 2026-12-20: the forge issues them (M5.A2) |
| M5 | Event transport: Postgres outbox plus gRPC streams (recommended), or NATS (Hagane architecture §8 open 7) | **Settled** 2026-12-21: gRPC streams first, NATS later |
| M5 | Licence for gitdb's public API and clients (Hagane architecture §8 open 8) | **Settled** 2026-12-21: Apache-2.0 for the `api` module |
| — | Licence for gitdb's server | **Settled** 2026-12-30: Apache-2.0 (`LICENSE`, `NOTICE`), like the `api` module; this replaces the 2026-12-27 decision that the server was proprietary |
| M6 | Server-side commit signing | **Settled** 2026-12-21: org key, else instance key, in OpenBao Transit (M6.G1) |
| M6 | Restoring deleted repos | **Settled** 2026-12-21: kept whole for `delete_grace` (30d), then purged; erasure skips the grace (M6.D1) |
| M6 | Licence for the gitdb server | Open |
| after v1 | Open questions 2 (ref advertisement from PG), 3 (scaling past 100k repos), 4 (SHA-256) | Deferred |

---

## 7. Risks

| Risk | Impact | Mitigation |
|---|---|---|
| The `receive-pack` server in the router diverges from git's behaviour in edge cases (capabilities, error reporting, push options, push certificates) | Client breakage that unit tests won't catch | Differential testing against `git http-backend` (§4.7) from M1. Multiple client implementations. Implement only the capabilities we advertise. |
| fsync ordering bugs on the node (pack, idx, directory) | Acknowledged pushes lost after power loss, which breaks I1 | Failpoints between every fsync in M1. `gitexec` pins git's fsync config on every invocation (M1.N1). LazyFS tests in M2. Review checklist for any change under `internal/node`. |
| PostgreSQL becomes the bottleneck (every push takes a row lock and writes 3+ rows; every read queries `replicas`) | Push latency and throughput ceiling | Metrics on PG time per push from M1. Router-side caching of `replicas` with NOTIFY if reads dominate (design §14 question 3). Measure in the M2 benchmark. |
| Node control-plane starvation under bulk load (seen in the spike) | `Apply` and heartbeat stalls, false "stale" nodes | Two listeners, cgroup weights and bulk admission in M1. The M2 benchmark measures control p99 under load. |
| Go GC tail latency in the router | Control RPC p99 | Pooled buffers. `GOMEMLIMIT` tuning. The §10.2 benchmark watches for it (language-evaluation.md §5). |
| Differences between multi-request HTTP fetches and session pinning across routers | Failed or slow fetches during router churn | F29 test. E2E test that sends each request of one fetch to a different router. |
| Row-level security slows the push CAS or large ls-refs | Push latency, or index loss on `ref-prefix` | Simple org equality on a denormalised column only; no functions in policies. Measured in M2 (RLS on vs off). |
| The secret scanner can't keep up with a 2 GiB push | Scans skipped on `standard`, retryable rejections on `restricted` | Scan new blobs only, size caps, benchmark both engines in M3, rescan asynchronously |
| Crypto-shredding fails silently because plaintext survives elsewhere | Erasure promise broken | No paths or ref names in telemetry (lint plus test), short KEK-store snapshot retention, crypto-shred test in M4 |
| Scope creep from v2 features | M4 slips | v2 items stay out of M0–M5 except where the schema already reserves them |
| Public API reads (blame, diff, archive) compete with `upload-pack` and the control plane for node CPU | Fetch latency, or `Apply` and heartbeat stalls | A separate read listener and cgroup on the node (M5.R1), size caps and range limits, archive caching by tree id, and a p99 exit criterion |
| The public API grows into a copy of Gitaly | M5 slips, and the contract becomes hard to evolve | Only RPCs a forge page or operation needs, designed with the forge's OpenAPI; composite RPCs before fine-grained ones; `buf breaking` from the first release |
| Server-side writes skip a check that pushes get | A policy bypass (protection, secret scanning) | API writes go through the same RunHooks and CAS as a push (M5.W1); tests show each check rejects an API write |
| Single-node mode ends up in production without its durability limits being understood | Lost pushes on one disk failure | Documented RPO, a startup warning, and a metric or alert when `write_quorum=1` |
| The `ref_log` sequence and stream consumers add load to Postgres | Push latency (already the named bottleneck) | Sequence assigned inside the existing CAS transaction; consumers read in batches from a replica where possible; measure against the M2 benchmark |

---

## 8. Working agreements

- **Commits** go on `main` while there's no remote. Once a remote exists, use short-lived branches and review every change to the commit path, healing or pruning.
- **Schema changes** are forward-only goose migrations. A migration must not break the previous release's binaries, so rolling upgrades keep working (M4).
- **Proto changes** must pass `buf breaking`. Fields are only added, never renumbered.
- **Errors** returned to git clients are mapped deliberately: retryable errors use wording that tells the user to retry, and internal details go only to logs.
- **Defaults** live in one config package and match design §13. Changing a default changes the doc.
