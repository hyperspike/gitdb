# M0 — Foundations

Status: **Done** (2026-12-12) · Plan: [plan.md §5](../plan.md#m0--foundations) · Next: [M1](m1-push-fetch.md)

**Goal:** build the skeleton every later milestone builds on, and put the correctness tooling in place before the logic it checks. At the end of M0 nothing serves git yet. The services start, talk to each other over the real transport, and are tested by the real harness.

---

## Work items

Items are numbered for reference. **Deps** lists what has to land first.

### M0.1 Module, layout and build

**Deps:** —

- `go.mod` for `github.com/hyperspike/gitdb` (Go 1.27.x). Development tools are pinned with `tool` directives in a separate `tools/go.mod` (sqlc, buf, goose, protoc-gen-go, protoc-gen-go-grpc), so `go tool -modfile=tools/go.mod <name>` always runs the pinned version. They live in their own module because putting them in the root `go.mod` pulled buf's and sqlc's dependencies into the service binaries' module graph (a protobuf release candidate, sqlite, wazero). `golangci-lint` is installed by the Makefile at a pinned version, as its maintainers recommend.
- `tools/gitdblint`: a `go/analysis` multichecker for rules golangci-lint can't express. It's built into `bin/` and run by `make lint`.
- The directory layout from [plan.md §2](../plan.md#2-repository-layout), with a `doc.go` in each package stating what it owns.
- Make targets: `generate`, `lint`, `test`, `test-integration`, `test-e2e`, `dev`. `soak` is a stub until M2.
- `.golangci.yml`: errcheck, govet, staticcheck, gosec, revive, `forbidigo` (bans `fmt.Print*` and `log.*` outside `cmd/`, and direct `os/exec` outside `internal/gitexec`), and `depguard` (bans `google.golang.org/grpc` and `jackc/pgx` imports in `internal/router` and `internal/node`, design §10.2).
- Data-protection lint rules (design §11.6–§11.7): no metric label or log attribute named `path` or `ref`, and no session-level `SET` against PostgreSQL (only `SecureTx`'s transaction-local `set_config`).
- `scripts/ci.sh` runs `make generate` (and fails if anything changed), then `lint`, `test` and `test-integration`.

**Done when** a fresh clone runs `make lint test` green with only Go and Docker installed.

### M0.2 Config

**Deps:** M0.1

- `internal/config`: one struct for each service, with every default from design §13 in a single place and the design section noted beside each field.
- Load order: built-in defaults, then a YAML file, then `GITDB_*` env vars, then flags. `--print-config` dumps the effective config with secrets redacted.
- Validation at startup: durations positive, `Q ≤ RF`, `tee_replica_buffer ≤ tee_buffer_budget`, required secrets present.

**Done when** each service fails fast with a clear message on bad config, and a unit test checks the defaults against design §13. The test parses the markdown table, so a change to the doc that isn't in the code (or the reverse) fails CI.

*As built:* the defaults live in `config.Defaults`, keyed by their §13 names. Fields refer to them with a `design:"…"` tag, so two services can share a setting such as `prune_grace` without repeating its value. YAML, `GITDB_*` env and flags all set fields through one string parser. Durations accept `d` and `y`, and sizes accept `KiB`…`TiB`. Unknown YAML keys are errors. `control_rpc_timeout` (2s) was added to §13 in this change rather than in M0.6. v2 rows and rows that describe the deployment, not a setting (git version, disk encryption, …), are skipped by name, so an unrecognised new row fails the test.

### M0.3 Telemetry

**Deps:** M0.1

- `internal/telemetry`: `slog` JSON handler with service, instance, `txid` and `repo_id` attributes; Prometheus registry and `/metrics`; OpenTelemetry tracer with OTLP export (off by default).
- gRPC interceptors for metrics (per RPC: count, latency histogram, class = control or bulk) and trace propagation.
- A `/debug/pprof` listener on a separate localhost-only port.

*As built:* besides the lint rule, the slog handler replaces the value of any `path`/`ref`-like attribute at run time, including inside groups and under dynamic keys. A test checks that, and another gathers the registry and fails on any such metric label (design §11.6 asks for both a lint rule and a test). `PprofServer` refuses any address that isn't loopback. gRPC metrics are `gitdb_grpc_{server,client}_calls_total{method,class,code}` and `…_duration_seconds{method,class}`. A stream is timed until it ends. Trace context travels through otelgrpc stats handlers, with the W3C propagator installed even while export is off.

### M0.4 Schema and migrations

**Deps:** M0.1

- `internal/store/migrations/0001_init.sql`: every table in design §4 and §11.5 (`nodes`, `router_keys`, `pools`, `orgs`, `repos`, `refs`, `ref_log`, `backups`, `replicas`, `txns`, `principals`, `oidc_identities`, `teams`, `team_members`, `grants`, `credentials`, `trusted_issuers`, `trust_policies`, `ssh_revocations`, `ref_rules`, `audit_log`) and the indexes they need.
- `gitdb_effective_role(principal, credential, repo)` as a SQL function (design §11.3), so the router's cache and the commit-time re-check in §4.1 use the same logic. Table tests cover it: org vs repo grants, team grants, `public_read`, scope narrowing, disabled principals.
- The data-protection schema (design §11.6–§11.9): `org_id` on `refs`, `ref_log`, `txns`, `backups`, `ref_rules`, `audit_log` and `secret_findings`, with composite FKs to `repos(id, org_id)`; `repos.protection_level` and its `public_read` CHECK; `orgs.kek_ref`, `erased_at`; `backups.wrapped_dek`; `router_keys.secret_wrapped`.
- **Roles and row-level security** in the same migration (design §11.7): `gitdb_owner` (NOLOGIN, owns everything), `gitdb_migrator`, `gitdb_router`, `gitdb_node`, `gitdb_reconciler`, `gitdb_backup`. `ENABLE` and `FORCE ROW LEVEL SECURITY` plus the `org_fence` policy on every tenant table. `gitdb.current_org()` (raises when unset). `SECURITY DEFINER` effective-role and credential-lookup functions with a pinned `search_path`. The per-node `replicas` policy is defined here, and per-node logins arrive in M2.
- CI checks: `relrowsecurity` and `relforcerowsecurity` on every tenant table, and `pg_policies` compared against a committed snapshot.
- A `schema_version` row. Each service refuses to start against a schema newer than it knows, and logs a warning against an older one. (Since M4.G1 a newer schema is accepted when its `min_binary` is at most the binary's version, so the previous release keeps starting after `migrate up`.)
- `sqlc.yaml` with pgx/v5 output. M0 writes the queries M0 needs (nodes, heartbeats). Later milestones add theirs.
- `gitdb-admin migrate up|status`.

**Done when** migrations apply to an empty PostgreSQL 16 and 17, and `sqlc generate` passes `vet`.

*As built:* `nodes` has `control_addr` and `bulk_addr` instead of `grpc_addr` (one per listener, design §10.1). sqlc's `db-prepare` rule needs a live database, so `TestQueriesPrepare` prepares every query against the migrated schema instead. `internal/store/pgtest` runs one container per test package, migrates a template database once, and clones it for each test. Role passwords are set there, so tests connect as the real roles. The org fence raises only for a query that reaches a fenced row (design §11.7), so the no-context test seeds a row in every fenced table.

### M0.5 Node API protobuf

**Deps:** M0.1

- `proto/gitdb/node/v1/control.proto`: `NodeControl` with `Promote`, `Abort`, `Apply`, `Heal`, `RunHooks`, `CreateRepo`, `RunMaintenance`. Every state-changing request carries its fencing token (`txid`, or `repo_id` + `generation`). Responses carry the node's resulting state, so callers can treat a duplicate as success.
- `proto/gitdb/node/v1/bulk.proto`: `NodeBulk` with `Prepare` (client stream: a header message, then raw chunks; the reply is `PREPARED{input_sha256, size}` or an error), `UploadPack` and `InternalFetch` (bidirectional raw pkt-line streams).
- `buf.yaml` (lint `STANDARD`, breaking `FILE`) and `buf.gen.yaml`.

**Done when** `buf lint` and `buf generate` pass and the generated code is committed.

*As built:* buf's `STANDARD` lint names the services `gitdb.node.v1.ControlService` and `BulkService`, and the bulk request types `PrepareRequest`, `UploadPackRequest` and `InternalFetchRequest`. Each is a `oneof { header, bytes }` frame, so the wire format stays plain protobuf, while M0.6's codec writes a data frame as a few bytes of tag and length in front of the pooled chunk, with no copy. Generated code is in `internal/gen/gitdb/node/v1` (package `nodev1`). `make lint` runs `buf breaking` against `main` once `main` has protos.

### M0.6 Transport

**Deps:** M0.5

- `internal/transport`: the `NodeClient` and `PackWriter` interfaces from design §10.2, plus a `Registry` that maps `NodeID` to a client and is refreshed from the `nodes` table.
- `internal/transport/grpc`:
  - two `ClientConn`s per node, control and bulk, dialling the node's two listeners;
  - explicit `InitialWindowSize` / `InitialConnWindowSize` on bulk connections (16 MiB / 64 MiB, design §13);
  - a pass-through codec so bulk streams carry `[]byte` chunks without protobuf copies;
  - mTLS from files (M4 automates issuance), with `scripts/dev-certs.sh` generating a dev CA and certs for compose;
  - deadlines on every control call (`control_rpc_timeout`, new default 2s; added to design §13 in the same commit).
- Server-side helpers in `internal/node` for the two listeners. In M0 they serve stub handlers that record calls.

**Done when** a testcluster test round-trips every RPC against the stubs, and a 1 GiB `Prepare` stream reaches 3 stub nodes with matching hashes.

*As built:* the gRPC servers live in `internal/transport/grpc` (`NewServer` serves a `transport.NodeServer` on the two listeners), because depguard keeps gRPC out of `internal/node`. `internal/node.Stub` is the recording stub. `PackWriter.WriteChunk(transport.Chunk)` is the zero-copy path. The bulk codec hands gRPC the chunk wrapped in a `mem.Buffer` whose pool `Put` releases the codec's reference once the bytes are written. Unreachable and timed-out nodes surface as `transport.ErrUnavailable`. Control calls get `control_rpc_timeout` unless the caller's deadline is sooner. `RunMaintenance` gets only the caller's deadline. mTLS is TLS 1.3 with required client certificates. The tests generate their certs in Go, so `make test` needs no openssl. Both done-when checks pass today as direct loopback tests (every RPC over mTLS; 1 GiB to 3 nodes, about 0.7 s on an M-series laptop, with every chunk reference released). They move onto testcluster in M0.10.

### M0.7 Tee

**Deps:** M0.6

Ported from `spike/router-tee/go` and hardened:

- `Chunk`: a pooled 1 MiB buffer with a reference count. It goes back to the pool when the last replica has sent it.
- `Budget`: router-wide byte budget (`tee_buffer_budget`). `Acquire(ctx, n)` blocks, and `AcquireFirst(ctx, n, admission_wait)` fails with a typed `ErrAdmission` (retryable).
- `Fanout`: reads from an `io.Reader`, hashes it with SHA-256, and writes to N `PackWriter`s through per-replica queues bounded by `tee_replica_buffer`. A replica stuck past `tee_drop_after` is dropped. It returns each replica's `Prepared` or error, and the quorum result.

**Tests:** unit tests for budget accounting under concurrency (`-race`, with goroutine-leak checks), for dropping a slow replica, for quorum loss, and that a cancelled context returns every chunk to the pool.

*As built:* `Budget` is a FIFO `x/sync/semaphore`. A chunk's budget is held from before the read until its last reference is released, and that includes the reference gRPC holds until the bytes are written (`PackWriter.WriteChunk`). Each replica has a sender goroutine fed by a queue of `tee_replica_buffer / bulk_chunk_size` chunks. The tee drops a replica whose queue stays full for `tee_drop_after`, and drops at once one whose sender failed. The replica's stream is aborted, its queue drained and its references released. `Tee.Run` returns each replica's verdict, counting a replica as prepared only if its hash and size match what the router read, and returns `ErrQuorumLost` when fewer than Q remain during or after the tee. Tests also cover client read errors (every writer aborted), corrupt replica hashes and config validation.

### M0.8 Failpoints

**Deps:** M0.1

- `internal/failpoint`: `failpoint.Inject(ctx, "router/after-commit")`. With `-tags failpoints` it looks the name up in a registry. Without the tag it compiles to an empty inline function.
- Actions: `off`, `error(msg)`, `delay(d)`, `hang` (until the context ends), `crash` (calls a hook: `os.Exit(137)` in a process, or cancelling the service in testcluster), and `count(n)` (fire on the nth hit).
- Control: a Go API for testcluster, and `GITDB_FAILPOINTS="name=action;…"` plus an admin-port endpoint for e2e.
- A lint check that every failpoint name is listed in `internal/failpoint/names.go`, so tests can't refer to points that don't exist.

*As built:* `Inject(ctx, name) error`. Rules can be scoped to one service instance (`failpoint.WithScope(ctx, "n1")`, or `n1:node/heartbeat=crash` in `GITDB_FAILPOINTS`), because testcluster runs several nodes in one process. `count(n):action` fires on the nth hit only. After the crash hook returns (in testcluster), `Inject` returns `ErrCrashed` so the caller unwinds. A build without the tag refuses a non-empty `GITDB_FAILPOINTS`, so a misbuilt image fails loudly. gitdblint's `failpointname` analyzer requires the name to be a constant from `internal/failpoint`, and a unit test checks that `Names` lists every constant. The admin handler is `GET /`, `PUT /<name>` (body is the action, `?scope=`) and `DELETE /<name>`.

### M0.9 Faulty transport

**Deps:** M0.6

- `internal/transport/faulty`: a `NodeClient` decorator. For each node and RPC it can drop (return `Unavailable`), delay, duplicate (send twice, return the first result), hold (stall until released) and reorder (queue calls and release them in a chosen order). Rules can be changed while a test runs.

*As built:* `faulty.New()` returns a rule set. `Wrap(client)` and `Dialer(d)` apply it. Rules are keyed by node and method (`faulty.Any` for every method). `Partition`/`Heal` drop or restore every call to a node. Holding and reordering are one mechanism: `Hold` queues calls, `WaitHeld` waits until n are queued, and `Release(node, method, order...)` releases them one at a time, each finishing before the next starts. `Duplicate` applies to control calls only. A stream's rule applies when it opens. Faults inside a stream come from failpoints (`node/bulk-rpc`) and toxiproxy in e2e.

### M0.10 Test cluster harness

**Deps:** M0.6, M0.8, M0.9

- `internal/testcluster`: `New(t, Options{Nodes: 3, Routers: 1, Reconciler: true})` starts PostgreSQL (testcontainers, one container per package, a fresh database per test), applies migrations, and runs the services in-process on loopback, each node with its own temp directory. The harness:
  - `Kill(node)` and `Restart(node)`, with state on disk kept;
  - `Partition(a, b)` through the faulty transport;
  - `Failpoints()` for the failpoint registry;
  - `Clock()`, a fake clock injected into every service for grace periods and TTLs;
  - `Check(t)`, which runs the invariant checker and fails the test on any violation. It is registered with `t.Cleanup`, so every test ends with a check.
- Services take a `clock.Clock` and a `transport.Registry` through their constructors. Nothing reads `time.Now` or dials directly.

*As built:* `testcluster.Main(m)` in TestMain shares one PostgreSQL container per package. Services start through `internal/app` with a `clockwork.FakeClock`, an in-memory log buffer (printed when a test fails) and, for routers, a dialer wrapped by `faulty`, so tests and binaries run the same wiring. Clocks come in through `app.Deps` and the node registry through `RouterDeps.Dialer`. Differences from the sketch above:
- `Partition(node)` cuts a node off from every router, which is the only shape M0 needs. Per-pair partitions wait until nodes call each other (heal, M2).
- `Failpoints(rule)` sets one rule. The crash hook stops the scoped node with `app.ErrKilled`, which drops connections without draining, as `Kill` does.
- A restarted node keeps its data directory and addresses. Clients reconnect after gRPC's dial backoff. Until the router's retries land in M1, tests poll.
- `Check` runs `invariant.Run` as the superuser, with I4 history from a `gitdb_test.replica_history` trigger the harness installs on `replicas`.

Exit-criteria tests: `TestControlAndBulkThroughTee` (a no-op control RPC and 1 GiB through `tee.Run` to 3 nodes, with the budget returned in full; 64 MiB under `-short`) and `TestCrashFailpointAndRestart` (`-tags failpoints`).

### M0.11 Invariant checker skeleton

**Deps:** M0.4, M0.10

- `internal/invariant`: a `Checker` with pluggable checks and a report listing each violation with its repo, replica and evidence.
- In M0: generations are consistent (no replica above `repos.generation`), I4 over a recorded history of `applied_generation`, and no `txns` row older than `txn_ttl` that isn't finished. The I2 ref comparison and the I1 object walk come in M1, once nodes hold real repos.
- `gitdb-admin check [--repo …] [--full]` wraps it.

*As built:* `invariant.Run(ctx, Env, checks...)` with three checks: `generations` (no replica above `repos.generation`, none negative), `stuck-txns` (none unfinished past `txn_ttl`) and `I4-monotonic-apply`. I4 reads a recorded history through `Env.History`, which testcluster records with a trigger. The checker reads as `gitdb_reconciler`, whose policies cover these tables. `gitdb-admin check` prints the report and exits 1 on a violation. `--full` is refused until M1.

### M0.12 Service binaries

**Deps:** M0.2, M0.3, M0.6

- `gitdb-router`, `gitdb-node`, `gitdb-reconciler`: config loading, telemetry, a PG pool (pgx with a multi-host DSN and `target_session_attrs=read-write`, ready for Patroni in M2), signal handling (SIGTERM starts a graceful stop), and `/livez` and `/readyz` stubs.
- `gitdb-node` registers itself in `nodes` and heartbeats on its control plane (design §7.1). This is simple to do now, and M2 adds the behaviour built on it.
- `gitdb-reconciler` takes `pg_advisory_lock(gitdb_reconciler)` and idles. The loops come in M2.

*As built:* services are wired in `internal/app` (`RunNode`, `RunRouter`, `RunReconciler`). They take a config and a `Deps` struct (clock, logger, metrics registry, listeners, dialer, ready callback), so the binaries and testcluster run the same code. `internal/app` is the one place gRPC and pgx meet the logic packages, so it's an addition to plan §2's layout. The node heartbeat (`node.Heartbeater`) runs on the control plane. It reports filesystem capacity and usage and leaves a dead node dead on re-registration. The router keeps a `transport.Registry` of non-dead nodes, refreshed every `heartbeat_ttl / 6`. The reconciler polls `pg_try_advisory_lock` on a dedicated connection and is ready only while it holds the lock. `/livez`, `/readyz`, `/metrics` (and `/failpoints/` in failpoint builds) share `telemetry.metrics_addr`. Smoke-tested by hand: all three binaries against PostgreSQL 17, each ready, the node registered and heartbeating, and a clean exit on SIGTERM.

### M0.14 Keys

**Deps:** M0.1

- `internal/keys`: a `KEK` interface (`Wrap(ctx, plaintext, aad)` / `Unwrap(ctx, wrapped, aad)`, returning the KEK version), and the envelope header format `version ‖ kek_ref ‖ kek_version ‖ wrapped_dek ‖ nonce` (design §11.8). Go standard-library crypto only, so a `GOFIPS140` build needs no second code path.
- Backends: a local file KEK for compose and tests in M0. OpenBao/Vault Transit and AWS KMS come in M4.
- A chunked AES-256-GCM stream writer and reader with associated data, used by backups in M4. Tests cover tampering, truncation, reordered chunks and the wrong associated data.
- `router_keys` secrets are stored wrapped by the platform KEK from the start.

*As built:* `KEK.Unwrap` takes the version, because the version travels in the envelope header and in `backups.kek_version`. `FileKEK` reads `v<n> <base64>` lines, refuses a file readable by group or others, wraps with the highest version, and unwraps with any version listed. Deleting a line shreds that version. Wraps use `cipher.NewGCMWithRandomNonce` (FIPS-approved). The stream is STREAM-construction AES-256-GCM in 64 KiB chunks: nonce = 7-byte random prefix ‖ chunk counter ‖ last flag, with the header plus the caller's AAD as associated data. The DEK's wrap is bound to the same caller AAD. Its counter nonces are built outside the FIPS module, which is fine with `fips140=on` but would need a variant for `fips140=only` (M4). `router_keys` secrets are `GDBK` blobs that carry the KEK ref and version, bound to the row's `kid`.

### M0.13 Compose dev cluster

**Deps:** M0.12

- `deploy/compose/docker-compose.yml`:
  - PostgreSQL 17 with `synchronous_commit=on`. There's one instance, so there's no standby yet; Patroni arrives in M2.
  - 3 nodes, each with its own named volume and XFS where the host allows it (ext4 otherwise, with a warning).
  - 1 router and 1 reconciler.
  - toxiproxy in front of each node's two listeners and in front of PG.
  - S3-compatible object storage (MinIO in the original plan; versitygw as built), idle until M4.
- One multi-stage `Dockerfile` producing the router, node and reconciler images. The node image installs git ≥ 2.45 and runs as a non-root user.
- `make dev`: build, start, migrate, wait until healthy, and print the endpoints.

*As built:* `make dev` runs `scripts/dev.sh`. It generates the dev certificates, then runs `docker compose up --build --wait`. One-shot `migrate` (gitdb-admin) and `bootstrap` (psql: dev passwords and the `node_nodeN` logins) services run before the cluster starts. Every internal link goes through toxiproxy (API on :8474): PostgreSQL, and each node's control and bulk listeners. Nodes advertise their proxy addresses. Images are built with `GO_TAGS=failpoints`, so `/failpoints/` is live on each service's metrics port. Other details:
- The node image is Alpine 3.24 with git 2.54. It runs as uid 10001.
- Named volumes are ext4 under Docker Desktop. The node logs a warning when `data_dir` isn't on XFS (`node.FSType`).
- Object storage is versitygw (`versity/versitygw`), not MinIO, whose upstream images are no longer published. It was picked over RustFS and SeaweedFS after probing each for design §9.1's needs (2026-12-12): versioning, compliance object lock (a locked version can't be deleted), SHA-256 checksums, multipart, and a PutObject-only credential under `repos/`. SeaweedFS's write permission also allows delete. RustFS couldn't be checked for scoped credentials without a MinIO admin client.

`make dev-down [V=1]` stops the cluster.

Verified by hand from a clean state:
- the whole cluster is healthy in about 35s;
- a router-certificate client inside the network makes a control call and a 64 MiB Prepare to each node through toxiproxy;
- a node dialled under another node's ID is refused;
- a disabled proxy gives `ErrUnavailable`;
- cutting PostgreSQL makes nodes log failed heartbeats and recover, while the reconciler exits on losing its lock session and is restarted into the lock;
- `gitdb-admin check` is clean.

Two transport fixes came out of this. First, `packWriter.Write`, `pipe.Write` and the server's frame writer sent a whole write as one message, so `io.Copy` from a `bytes.Reader` broke gRPC's 4 MiB limit. All writes, and `WriteChunk` (zero copy, one reference per frame), now split at `MaxFrame` (1 MiB); covered by `TestLargeWrites`. Second, clients verify a node's certificate against its node ID through the gRPC authority (`TestNodeIdentityChecked`; design §10.2).

---

## Exit criteria

- `make dev` brings the cluster up from scratch. `make lint test test-integration` passes in CI.
- A testcluster test sends a no-op control RPC and a 1 GiB bulk stream through `NodeClient` to 3 nodes, with per-replica and router-wide buffering bounded (F25 budget accounting as a unit test).
- A testcluster test kills a node with a failpoint `crash` and restarts it, and the invariant checker passes afterwards.
- The config-defaults test matches design §13.
- The RLS CI checks pass, and a test shows that `gitdb_router` without an org context gets an error, not empty results, on every tenant table.

## Out of scope

Any git protocol handling, authentication, reconciler loops, and maintenance.

## Risks for this milestone

- **Over-building the harness.** Keep testcluster to what M1's tests need, and grow it with each milestone.
- **testcontainers on macOS.** It needs Docker Desktop or Colima. Document the setup in the README.
