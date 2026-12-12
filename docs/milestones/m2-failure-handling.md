# M2 — Failure handling

Status: **In progress**. C1–C5, L1–L4, P1, F1, F2 and F3 (the harness) are done. Still open: the 24h soak and B1, which need the benchmark hardware, and F4, the LazyFS stretch goal. · Plan: [plan.md §5](../plan.md#m2--failure-handling) · Previous: [M1](m1-push-fetch.md) · Next: [M3](m3-protocol-identity-maintenance.md)

**Goal:** the cluster survives every crash, partition and failover in the design without human help, and proves it under randomised faults. By the end of M2, GitDB is correct. M3 and M4 make it complete and operable.

---

## Work items

### Reconciler

#### M2.C1 Leadership and loop framework

**Deps:** M1

- The leader holds `pg_advisory_lock(gitdb_reconciler)` on a dedicated connection. If that connection drops, the leader stops every loop before it tries to take the lock again. Standbys poll with `pg_try_advisory_lock` every `reconciler_lock_poll` (new default 5s; added to design §13 in the same commit).
- Each loop is a `Loop{Name, Interval, Run(ctx)}` with metrics (lag, runtime, errors) and a per-loop concurrency limit. Loops are idempotent, so a new leader takes over without any handoff.

*As built (C1):* `internal/reconciler` has `Loop{Name, Interval, Run}`, with per-loop metrics: pass counts by result, duration, and last success, so lag is now minus that. Loops read PostgreSQL afresh on every pass and hold no state.
- **Leadership.** `app.RunReconciler` polls `pg_try_advisory_lock` every `reconciler_lock_poll` on a dedicated connection that never goes back to the pool. The leader pings that connection on the same period. If the ping fails, it cancels the loops, waits for every one to return, closes the connection, and only then polls for the lock again. `gitdb_reconciler_leader` is 1 while leading.
- **Ages.** These are measured against PostgreSQL's `now()`, not the reconciler's clock, because heartbeats and commits are stamped by PG.

#### M2.C2 Heal

**Deps:** M2.C1

- Select lagging replicas (design §7) and call `Heal(repo, target=G, sibling_hint)`. Pick the sibling at ≥ G with the least load. Lagging repos below Q go first.
- **Node side:** the five steps in design §7: lock, fetch from the sibling into `refs/gitdb-sync/*` through `InternalFetch`, read refs and generation from PG in one snapshot, apply exactly, then the CAS. If the CAS fails, re-read and retry, at most 3 times.
- `InternalFetch` is served by `git upload-pack` on the sibling, so it uses the same code path as client reads.

*As built (C2):*
- **Node.** `node.Heal` reads PG's refs and generation in one statement, fetches only the missing tips from the sibling over `InternalFetch`, checks connectivity, sets the refs exactly in one `update-ref` transaction, and then runs the CAS. The design's order of steps 2 and 3 is swapped, so the fetch asks for exactly what PG names. `InternalFetch` serves upload-pack with `uploadpack.allowAnySHA1InWant`, which client reads never get, because of F5. There is no sync namespace: the pack is indexed straight into the repo, and refs move only after the connectivity check.
- **Seeding and repair.** A missing repo is created first, which is how C3 seeds replicas. A replica at the right generation with wrong refs is repaired without moving its generation.
- **What a node may read.** Migration `0004_heal` lets a node read `refs` only of repos where it holds a non-`removing` replica. `ref_log` is pruned, so it can't be the source.
- **Reconciler.** The heal loop picks replicas behind for longer than `heal_after`, measured from the commit they missed. Below-quorum repos go first. The sibling is the least loaded at or past the target, falling back to the furthest ahead. The heal gets its own 1h deadline.
- **Tests.** `reconciler_integration_test.go` heals a replica that missed a commit, every replica after a router stopped right after its commit, and a replica whose repo directory was deleted. Each ends with the I1 and I2 check.

#### M2.C3 Replace replicas

**Deps:** M2.C2, M2.L1

- For each node marked `dead`: insert a `healing` replica row on a new node, chosen by capacity and anti-affinity (no two replicas of a repo on one host; failure domains come later), then heal it, which clones the repo. Flip the row to `healthy` and mark the old one `removing`.
- Rate-limited by `replace_concurrency` (new default: 4 per target node) so re-replication doesn't starve client traffic. Repos below Q go first.

*As built (C3):* The `replace` loop (`store.AddReplacements`) runs every heal interval. Under a table lock it adds one `healing` replica per repo that has a replica on a dead or draining node and fewer than RF on active nodes. The target is an alive active node without a row for the repo, with the most free space and fewer than `replace_concurrency` seeds in flight. The heal loop also picks up `healing` rows, and after a successful heal `FinishSeed` flips the row to `healthy` and retires one dead (or draining) replica in the same transaction. Routers and the admin API now take heartbeat ages from PG's `now()` as well. Tests: `TestReplaceDeadNode` (kill a node, its replica moves, and the next push lands on the new set) and `TestDrainMovesReplicas`.

#### M2.C4 Sweep

**Deps:** M2.C1

- `txns` rows in `preparing` or `promoted` older than `txn_ttl` are marked `aborted`.
- Nodes ask for the live txids every `incoming_sweep_interval` (new default 5m) and delete `incoming/<txid>` for any txid not in the list. The node only deletes; it never decides on its own that a txn is dead.
- Promoted but uncommitted objects stay until pruning (M3). In M2 the F5 test checks that they can't be fetched, not that they're removed.

*As built (C4):* The `sweep-txns` loop aborts `preparing` and `promoted` txns older than `txn_ttl`. Each node's sweep, every `incoming_sweep_interval`, reads the live txids and deletes any other `incoming/<txid>` that is older than a minute. A node sees only `txns (id, state)` of live rows. `TestSweep` covers a stuck txn, an unknown directory, and a live txn whose directory must stay.

#### M2.C5 Session key rotation

**Deps:** M2.C1

- Add a `router_keys` entry (wrapped by the platform KEK, design §11.8) every `session_key_rotation`, keep the previous one valid for one period, and delete expired keys. Routers refresh their cached keys every minute (design §10.3).

*As built (C5):*
- **Reconciler.** The `rotate-keys` loop (`store.RotateRouterKeys`, under an advisory xact lock, in PG time) deletes expired keys. When the newest key's period will end within the lead (2m), it adds the next key, which starts at the later of the end of that period and now plus the lead, and verifies for two periods. Secrets are 256-bit and wrapped by the platform KEK, with the kid in the AAD.
- **Routers.** Each router loads a `keys.Ring` at start and every minute (`gitdb_router_session_keys`). `Ring.Sign` and `Ring.Verify` implement the token: claims for repo, principal, generation and expiry, plus kid and HMAC-SHA256.
- **Configuration.** `platform_kek_file` on routers and the reconciler. Compose generates one in `dev-certs.sh`. Without it, keys are not rotated, with a warning.
- **Not done: tokens aren't issued to clients yet.** As M1 noted, they are a locality optimisation, not needed for correctness, and stock git has no way to carry one between stateless requests unless cookies are configured. F29 is therefore tested at the ring level: `TestRingRotation` covers a token signed before a rotation verifying after it, expiry, and forgery, and `TestRingRetiredKey` covers retired keys. `TestRouterKeyRotation` covers the timing in real PG and the AAD binding, and `TestRoutersLoadRotatedKeys` covers the wiring.

### Liveness

#### M2.L1 Heartbeats and death

**Deps:** M1

- The node heartbeat from M0.12, now with the load fields. Routers exclude nodes whose heartbeat is older than `heartbeat_ttl` from new reads and tees. The reconciler marks a node `dead` once it's past `heartbeat_ttl` + `dead_after` (design §7.1).
- An operator command, `gitdb-admin node drain|undrain|dead <id>`, for planned work. `draining` nodes get no new replicas, and the reconciler moves their replicas away.

*As built (L1):* Heartbeats carried the load fields since M1. The `mark-dead` loop marks a node `dead` once its heartbeat is older than `heartbeat_ttl` + `dead_after` (`TestMarkDead`). Routers now treat `draining` nodes as alive: those nodes keep serving their replicas until the reconciler moves them. Dead nodes drop out of every registry. `gitdb-admin node drain|undrain|dead <id>` (`store.SetNodeState`, as the migrator) allows active→draining, draining→active and either→dead, never back from dead, and writes an audit row (`TestSetNodeState`).

#### M2.L2 Circuit breakers

**Deps:** M1

- One breaker per node in each router: `breaker_failures` consecutive failures open it, a probe after `breaker_cooldown` tests it (half-open), and a successful probe closes it. An open breaker counts as a stale heartbeat for that router only (design §7.1).

*As built (L2):* `router/breaker.go`. `Nodes.Get` is wrapped so every client reports its call outcomes, and `live()` asks the breaker. Only `ErrUnavailable` and timeouts count. In the half-open state `Get` hands out exactly one probe, and a probe that is never used expires after another cooldown. Streams are judged when they open. Reads that fail to open move to another current replica. Metrics: `gitdb_router_breakers_open` and `gitdb_router_breaker_transitions_total{to}`. Tests: `TestBreaker` (the state machine on a fake clock) and `TestCircuitBreaker` (the repo's locality replica drops reads, every read still succeeds, the breaker opens, and a probe closes it after recovery).

#### M2.L4 Per-node database identity

**Deps:** M0.4

- Each node logs into PostgreSQL as its own role `node_<id>` (in `gitdb_node`) with an mTLS client certificate. The per-node `replicas` policy from M0.4 then applies: a node can only update its own rows' `applied_generation` (design §11.7).
- **F35:** a test where a node tries to CAS another node's `replicas` row. 0 rows change, and the attempt alerts.

*As built (L4):*
- **Identity.** `node_<id>` logins and the per-node policy date from M0.4. A node now runs `SELECT gitdb.session_node()` at start and refuses to run unless it equals `node_id` (`TestNodeIdentityMismatch`).
- **F35.** When a CAS updates 0 rows and the row is still at `from`, the cause was RLS, not a lost race, because generations only rise. The node fails the call with `app.ErrIdentity`, counts it in `gitdb_node_identity_violations_total` and logs an error (`TestRealNodesPushByHand`).
- **Compose.** Nodes log in with client certificates whose CN is the role. `dev-certs.sh` issues `pg-node_<id>.pem` and a PostgreSQL server cert. pg_hba has `hostssl … +gitdb_node … cert`, then `host … +gitdb_node … reject`, and both a password and a plain-TCP node login were checked to fail.

#### M2.L3 Node restart recovery

**Deps:** M1.N5

- At startup, before serving, each node takes, for each of its repos, the per-repo lock and compares its local refs with `ref_log` at `applied_generation` and `applied_generation + 1`. It then either finishes the CAS (the refs already match N+1, F8) or leaves the replica for healing. Large nodes do this lazily: a repo is checked on first use and in the background, so startup isn't O(repos).
- Leftover `incoming/` directories are left for the sweep.

*As built (L3):* `node/recover.go`. Apply and UploadPack call `recoverOnce` before touching a repo, and a background walk covers the rest. The check rewinds PG's current refs through `ref_log` to the replica's `applied_generation` and compares them with the local refs. This is more general than comparing with N and N+1, and covers any crash that left refs wrong. On a mismatch it runs Heal's `converge` toward PG's current refs (the sibling from `HealSources`, though usually nothing is missing) and then CASes forward. A node that runs Heal marks the repo recovered. A failpoint `node/apply-before-cas` drives `TestF8CrashDuringApply`, and `TestRestartRepairsRefs` moves refs by hand while the node is down.

### PostgreSQL HA in compose

#### M2.P1 Patroni

**Deps:** M0.13

- Compose gets etcd (single member, development only), two PostgreSQL instances under Patroni, `synchronous_mode: true` and `synchronous_commit=on`.
- Services connect with a multi-host DSN and `target_session_attrs=read-write`, so after a failover they reconnect to the new primary without a proxy.
- A transaction that was mid-commit when the connection broke is resolved by reading `txns` by txid on reconnect: if it's `committed`, the router carries on with Apply; if not, it treats the push as never committed (design F12). This needs a test with a failpoint between `COMMIT` and its acknowledgement.

*As built (P1):*
- **Compose.** etcd v3.5 (one member), and `pg1` and `pg2` from a `patroni` Dockerfile stage (`postgres:17-bookworm` plus Debian's patroni), with `synchronous_mode: true`, `synchronous_commit=on`, `maximum_lag_on_failover: 0` and TLS on. Toxiproxy fronts both members, and every service uses a multi-host DSN with `target_session_attrs=read-write`.
- **Router.** `RouterStore.Commit` resolves an ambiguous COMMIT as design F12 now describes: read the txn, and fence it to `aborted` if it is still `promoted`. Failpoints `router/commit-lost-ack` and `router/commit-lost-before` drive `TestF12CommitAckLost`.
- **End to end.** `scripts/failover.sh` runs `test/e2e` `TestF12Failover`: 4 clients push for 90s while the script `docker kill`s the Patroni leader at 20s and restarts it 30s later. First run: pg2 killed, pg1 promoted, 2,117 pushes acknowledged and about 350 failed while it switched over. No acknowledged push was lost, the mirror passes `fsck --strict`, the invariant checker is clean, and pg2 rejoined as the sync standby.

### Fault testing at scale

#### M2.F1 Fault rows

One test for each, as listed in [plan.md §4.6](../plan.md#46-fault-matrix): F4, F5 (not fetchable; pruning in M3), F6, F7 (the linearizability history records "maybe applied"), F8, F9 (duplicate and delayed `Apply` through the faulty transport), F11 (toxiproxy blackhole between a node and PG and the routers), F12 (kill the Patroni primary during a commit-heavy workload), F16, F26 and F29.

*As built (F1):* `m2faults_integration_test.go` covers F4, F5, F6+F7, F9, F11, F16 and F26. F8 and F12 are with L3 and P1, F29 is with C5, and F35 is with L4. F2, F3, F10, F25 and F33 date from M1. What the rows needed:
- **A router that dies.** A router `crash` failpoint now stands for the router dying at that point: `push` skips its deferred abort, and the handler panics with `http.ErrAbortHandler`, so the client gets a dropped connection with no report. In testcluster the router keeps serving later requests, which looks the same as a replacement router.
- **curl resends.** If a reused keep-alive connection dies before any response byte, curl resends the POST. A one-shot crash point therefore lets the resend through as a new push, so the tests keep the point armed for the whole push. git 2.54 can exit 0 after such a drop. It never reports the ref as updated, so the tests read `--porcelain` output.
- **Several reconcilers.** testcluster gained `StartReconciler` and `KillReconciler`. A standby reconciler is now ready (healthy, not leading), where before it never became ready.
- **Found by F5: protocol v2 serves unreferenced objects by id.** It ignores `uploadpack.allow*SHA1InWant`, so promoted but uncommitted objects, including those from rejected pushes, were fetchable by anyone who could read the repo and knew the id. Nodes now check v2 wants themselves (design §6, `node/wants.go`, `gitexec.UnreachableWant`): tips pass, reachable commits pass, anything else gets `ERR`. The test fetches the orphan over v0 and v2 (both refused) and a reachable non-tip commit by id (allowed). The e2e suite passes on git 2.30, the node image's git, the latest git, and go-git.

#### M2.F2 Linearizability with faults

- The M1 workload, with a nemesis that injects faults on a schedule: kill and restart a node or router, partition one node, fail over PG, add latency to one link. Histories still have to pass. Ambiguous pushes are recorded as "maybe applied".

*As built (F2):* `test/linearizability/nemesis_integration_test.go` runs the M1 workload with a reconciler, while a nemesis injects one fault at a time for 0.5–2s:
- node kill and restart;
- node partitioned from the routers;
- 200–1000ms of latency on one node's Apply;
- a router crash at a random write-path point;
- a lost COMMIT acknowledgement (F12's in-process stand-in for PG failover).

A goroutine advances the fake clock so heals and breakers run. Pushes are classified from `--porcelain` output, and a push git exits 0 on without reporting its refs counts as Unknown. After the workload, every replica must be current and every txn closed within a minute. Then the cluster's I1 and I2 check runs.

The first runs found two bugs:
1. **Not linearizable.** A router that died after COMMIT had sent no response byte. curl resent the POST, the resend was rejected as stale, and the client recorded "rejected" for a push that had landed. Real clients would see the same. Fix: the router writes and flushes its status line before the commit point (`router/http.go`), so a later crash is an error the client sees (F7).
2. **Never converged.** A node killed during `update-ref` left `reftable/tables.list.lock`, and every later heal of that repo failed with `cannot lock references`. Fix: restart recovery removes stale ref locks, and Heal runs recovery first (design F8).

Since the fixes, 8 runs of 600 operations and one of 3,000 operations (39 faults, 61 Unknown pushes) all pass. Run it with `LIN_OPS=N go test -tags 'integration failpoints' -run TestLinearizableNemesis ./test/linearizability/`.

#### M2.F3 Soak

- `test/soak`: a long run of the linearizability workload plus random faults and background clones. The fast invariant check runs every 5 minutes and the full check hourly. It writes a report: violations, fault timeline, time to heal after each fault, and push and fetch error rates.
- Nightly in CI: 1h. Before the M2 exit: 24h on the benchmark hardware.

*As built (F3):* `test/soak` (`make soak`; `SOAK_DURATION` defaults to 1h, `SOAK_WINDOW` to 5m, and the report goes to `SOAK_REPORT`). The workload and the nemesis moved into importable files in `test/linearizability` (`Run`, `Nemesis`, `AdvanceClock`, `Converge`), so the soak and F2 share them. Each window works on fresh repos:
1. The workload and the nemesis run for the window, and the window's history must be linearizable.
2. The faults stop, and every replica must be current, with no txn open, within heal_after + 1 min. That is the M2 exit criterion, and the time it took is recorded.
3. The fast (PG-only) invariant check runs. The full I1/I2 check runs hourly and after the last window.

A background client clones and fscks a repo every second throughout. The report covers violations, error rates, a fault table, convergence times and the fault timeline. When a history is illegal, `Run` now names the repo and the shortest failing prefix and lists the operations before it.

The first soaks found a third bug. A router giving up on Apply cancelled the node's context, gitexec SIGKILLed `update-ref`, and the reftable lock it left blocked every later heal of that repo. This happened on a live node, not a restart, so recovery never saw it. Fix: every ref write (`node.updateRefs`) clears stale ref locks first, which is safe under the repo lock because all ref writers hold it and are reaped before it is released, and it runs detached from the caller's cancellation with its own timeout.

First 20-minute run, in [docs/results/soak-2026-12-12-20m.md](../results/soak-2026-12-12-20m.md):
- 4 windows, 528 faults, about 38,000 operations;
- no violations;
- convergence after the last fault: median 1.3s, max 2.0s;
- push error rate (failed or ambiguous) 11.8%;
- read error rate 0.25%, background clone error rate 0.3%.

Open:
- **One unexplained linearizability failure.** A 1-minute soak window, before the lock fix, failed the linearizability check. Its details were not captured, and it hasn't recurred in more than 12 windows since, nor in 9 F2 runs. The explainer will show it if it does.
- **One unexplained `TestLinearizable` failure.** It failed once during a full `make test-integration` under `-race`, with its message lost. It passed in every rerun, including three concurrent `-race` runs. *Explained in M3.T2:* it recurred with its message, `I1-objects-on-quorum: 1 replicas hold every reachable object, need 2`. The checker, not the cluster, was wrong. It required two replicas that each held the closure of every tip, which is stronger than I1. Under load, concurrent pushes to different refs promote on different pairs, e.g. {n1, n3} and {n2, n3}, which leaves every object on two replicas and everything on only one. The check now counts replicas per tip (a push's preparing replicas check its tips' connectivity, so each tip's closure is on a quorum), with `TestObjectsOnQuorumPerTip`.
- **Still to do:** the 1h nightly run needs CI (there is no remote yet), and the 24h run needs the benchmark hardware.

#### M2.F4 LazyFS (stretch goal)

*Not started.* It is a stretch goal and not an exit criterion. It needs LazyFS (C++/FUSE) built into a node image that runs privileged with `/dev/fuse`. Left for after B1, on Linux hardware.

- Run one node on LazyFS, which drops writes that weren't fsynced when told to. Kill it at failpoints between each fsync in Prepare and Promote, then drop the unsynced writes, restart, and check I1 and I2. This tests the fsync ordering in design §5.1 steps 4 and 6 directly.

### Transport benchmark

#### M2.B1 Multi-host benchmark

**Deps:** M1, hardware ([plan.md §6](../plan.md#6-decisions-and-dependencies-by-milestone))

*Blocked:* no benchmark hardware yet (plan §6). M2 stays open until this runs.

- Re-run `spike/router-tee` on the hardware first, to close the spike's follow-up and get a baseline.
- Then the real benchmark from design §10.2: a 2 GiB push to 3 replicas while 500 small pushes and 200 clones run at the same time. Record `Apply` p99 (idle and loaded), per-stream bulk throughput against link rate, router RSS and CPU, node CPU and disk.
- **Row-level security cost** (design §11.7): the push CAS transaction with RLS off and on, and ls-refs at 10, 10K and 1M refs including `ref-prefix` filters (a non-leakproof `LIKE` can lose index use under RLS).
- **Disk encryption cost** (design §11.8): cold clone, a 1 GiB `index-pack` and `repack -adb` on plain NVMe, on default LUKS2, and on tuned LUKS2.
- Write it up in `docs/benchmark-transport.md` with a verdict on each §10.2 criterion, and on whether RLS or LUKS2 costs anything measurable.

---

## Exit criteria

- Fault rows F4–F12, F16, F26, F29 and F35 pass.
- A 24h soak with randomised faults (kills, partitions, PG failover) has no invariant violations, no linearizability violations, and every repo back to RF=3 within `heal_after` + 1 min of the last fault.
- Transport benchmark results are recorded in `docs/benchmark-transport.md`, with a verdict.

## Out of scope

Pruning (M3), backups (M4), SSH and OIDC (M3), failure domains beyond "not on the same host".

## Risks for this milestone

- **Heal racing Apply.** The `heal_after` delay and the CAS are the guard. The F9 test and the soak must hit this race often, so the nemesis should favour latency on `Apply`.
- **Lazy restart recovery hides a bug** until a repo is first touched. The invariant checker's full mode runs after every restart in soak.
- **Benchmark hardware arrives late.** M2's correctness work doesn't depend on it, so the benchmark can finish after the other exit criteria. M2 isn't closed until it does.
