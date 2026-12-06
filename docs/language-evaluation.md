# Implementation language: Go vs Rust vs V

Status: **Accepted** · Last updated: 2026-12-05 · Context: [design.md](design.md)

## Decision

**Go only**, for all three services (router, node, reconciler) and any helper tools. The CPU-heavy pack work stays in the `git` binary. The project uses one language and one toolchain; we will not keep a Rust side-tool in reserve.

The [router tee spike](spike-router-tee.md) backs this up: Rust did not win by a margin that would pay for a second language in CI, release, hiring and code review.

**V** is not a candidate for this system. It's too immature for the libraries we depend on and for a storage service that has to stay correct.

---

## 1. What the code actually does

The language choice should follow from the workload, not from benchmarks of things we won't run. From the design:

| Component | Work | Where the CPU goes |
|---|---|---|
| gitdb-router | SSH and smart-HTTP termination; pkt-line parsing; acting as the server side of `receive-pack`; copying pack streams to 3 nodes; PG transactions; proxying reads | Network I/O, TLS, copying bytes |
| gitdb-node | gRPC server; running `git index-pack`, `rev-list`, `update-ref`, `upload-pack`, `repack` as subprocesses; fsync; file renames | **The `git` subprocesses**, then disk |
| gitdb-reconciler | Polling loops against PostgreSQL; state machines (heal, archive, rehydrate); S3 uploads | Next to none |

Most of the CPU goes to `git` itself, which is C, the same in every option. Our code is mostly glue for concurrency, networking and state machines. So the things that matter are: **library coverage, correctness tooling for state machines, tail latency of byte-copying proxies, and how fast the team can ship and operate it.**

## 2. Libraries we need

| Need | Go | Rust | V |
|---|---|---|---|
| gRPC | grpc-go (reference implementation) | tonic (mature) | no mature implementation that I know of |
| ConnectRPC / HTTP/3 / QUIC (§10.2) | connect-go, quic-go | quinn, h3 (mature); Connect support is community-built | none that I know of |
| SSH *server* | `golang.org/x/crypto/ssh`, gliderlabs/ssh (used by Gitea, Soft Serve and GitLab Shell) | russh (usable; fewer git-hosting deployments) | none production-grade that I know of |
| PostgreSQL | pgx (excellent) | tokio-postgres, sqlx (excellent) | built-in `db.pg` (basic) |
| S3 | aws-sdk-go-v2, minio-go | aws-sdk-rust (GA) | none official |
| Raft (§14 future) | etcd/raft, hashicorp/raft | openraft, raft-rs (TiKV) | none |
| Git in-process (optional) | go-git (pure Go; incomplete and slower than `git` for pack work) | **gitoxide / gix** (fast, actively developed; server-side protocol still incomplete) | libgit2 through C interop |
| Observability | Prometheus, OpenTelemetry, pprof (first-class) | Prometheus, OpenTelemetry, tracing (good); profiling is through perf/pprof-rs | minimal |

**Prior art.** The closest existing systems are GitLab's Gitaly, GitLab Shell, Gitea/Forgejo and Charm's Soft Serve. They are all Go, and Gitaly also runs `git` as subprocesses, which is exactly our model. On the Rust side, Meta's Mononoke (Sapling's server) and Radicle show it's workable for source-control servers. Neither runs git as a subprocess the way we do, and Mononoke serves Sapling/Mercurial rather than git. I don't know of any production git-hosting backend written in V.

## 3. How the criteria compare

**Correctness of state machines.** This is where Rust clearly wins. The design is full of explicit states: `txns.state`, `repos.tier`, `replicas.state`, and the generation compare-and-swap steps. Rust enums with exhaustive `match` turn "forgot to handle `rehydrating`" into a compile error. Ownership rules out data races on shared state. In Go the same guarantee needs discipline: typed state constants, `exhaustive` and `nilaway` linters, the race detector in CI, and property tests of the state machine. Those mitigations are real, but they're conventions, not guarantees.

**Tail latency and memory.** Rust wins on paper, and the gap in practice is small for us. Go's concurrent GC pauses are typically well under a millisecond. The router's large flows are byte copies through pooled buffers, so they produce little garbage. On Linux, `io.Copy` between sockets and files uses `splice` and `sendfile` where it can. Memory per connection is higher in Go (goroutine stacks plus GC headroom), but that's a cost-of-hardware issue at tens of thousands of repos, not a feasibility issue. §10.2 already defines a benchmark (control-RPC p99 while a large tee is running), and it would expose GC-driven tail latency if it exists.

**Subprocess orchestration.** Go has the edge: `os/exec` with `context` cancellation, process groups, and goroutines for stdin and stdout are simple and well-trodden (Gitaly does exactly this). Rust's `tokio::process` works fine, but async cancellation has sharp edges. Dropping a future mid-`await` while a child process holds a quarantine directory is precisely the kind of bug this design can't afford.

**Velocity and hiring.** Go is faster to an MVP, its compile and test loops are quicker, and more infrastructure engineers already know it. Rust has a steeper ramp, especially async Rust (pinning, `Send` bounds, cancellation safety), and slower compiles. That gap narrows once the team is fluent, but it matters most now, while the design is still changing.

**Operations.** It's a tie between Go and Rust: both produce static binaries and have good container stories. Go's built-in `pprof` and goroutine dumps are very useful when diagnosing stuck replication in production.

**V.** It's pre-1.0, and it has a history of breaking changes and features that were announced long before they worked, notably memory management: autofree is still experimental, and the default is a conservative GC. It has none of the libraries in the table above at production quality. We'd spend most of our effort building gRPC, SSH, S3 and QUIC support instead of GitDB. For a system whose whole job is never losing an acknowledged push, a young compiler and runtime adds risk with no matching benefit. If anyone wants to revisit it, re-check its status at that time, since my information may be dated.

## 4. Scorecard

Scores run from 1 (poor) to 5 (excellent). The weights reflect this project's workload.

| Criterion | Weight | Go | Rust | V |
|---|---:|---:|---:|---:|
| Library fit (gRPC, SSH server, PG, S3, QUIC, Raft) | 25% | 5 | 4 | 1 |
| Prior art for git hosting backends | 10% | 5 | 3 | 1 |
| Correctness tooling (state machines, races) | 15% | 3 | 5 | 2 |
| Subprocess orchestration and cancellation | 10% | 5 | 3 | 2 |
| Tail latency and memory efficiency | 10% | 4 | 5 | 3 |
| Team velocity and hiring | 20% | 5 | 3 | 1 |
| Operations and observability | 5% | 5 | 4 | 2 |
| Language and toolchain maturity | 5% | 5 | 5 | 1 |
| **Weighted total** | | **4.60** | **3.90** | **1.50** |

**Sensitivity check:** doubling the weights for correctness tooling and tail latency, and halving velocity, still leaves Go narrowly ahead (4.30 vs 4.22, after renormalising). Rust only wins if you weight those two criteria well above library fit and velocity. That doesn't match a workload where `git` does the heavy lifting and the team needs to iterate on the design.

## 5. What would change the decision

Revisit when any of these happens:

1. **Pack handling moves in-process.** For example, we replace `git index-pack` or the connectivity check with something custom (deduplication, scanning for secrets as data streams through, inspecting packs without spawning a process). Try it in Go first, keeping the `os/exec` process boundary so it can be swapped out. Revisit the language only if a profiled Go implementation can't keep up with `git` itself.
2. **The §10.2 benchmark shows GC-driven tail latency** in the router that survives buffer pooling and `GOGC`/`GOMEMLIMIT` tuning.
3. **Router memory becomes a meaningful cost** at our connection counts.
4. **State-machine bugs escape to production** despite the linters and property tests. That would be evidence that the type system's guarantees are worth the velocity cost.
5. **Node storage goes below the filesystem** (raw block devices, or io_uring and `O_DIRECT` in an in-process pack path). Both require replacing the `git` binary on the node, and a second language is acceptable if that replacement needs one. Parked, with findings and reopen triggers, in [research/storage-io](research/storage-io/report.md).

## 6. Guardrails for Go

To get most of Rust's safety benefits in Go:

- **States as types:** one named type per state machine, no raw strings. Use the `exhaustive` linter on every `switch` over a state, and `nilaway` plus the race detector (`go test -race`) in CI.
- **Property tests:** state-machine tests (rapid or gopter) for the write path, heal, and archive/rehydrate. They check invariants I1–I6 after every randomly generated step, including injected crashes.
- **Cancellation:** every subprocess runs under a `context` with a process group. A context cancel kills the group and the quarantine sweeper owns the cleanup, so no goroutine is responsible for deleting `incoming/<txid>`.
- **Buffers:** `sync.Pool` with 1 MiB buffers on bulk paths, plus allocation benchmarks in CI for the tee path.
- **Error handling:** fencing and compare-and-swap failures are typed errors (`ErrStaleGeneration`, `ErrTierChanged`), never string matching.

## 7. Optional time-boxed spike

If the team wants evidence rather than judgment: spend one week building only the router's tee path (receive a pack over HTTP, copy it to 3 sinks over gRPC with fsync on the far side) in Go and in Rust. Compare throughput, p99 for a concurrent control RPC, RSS, and lines of code and time spent. Decide only if Rust wins by a margin large enough to pay for the velocity criteria above. My expectation is that it won't, because the disk and `git` dominate.

**Result (2026-12-05):** done. Rust did not win by a margin; Go stays. Go had higher router-bound throughput (+35–38%). Rust had a smaller baseline RSS (4 vs 23 MiB) and a 25–30% lower control p99 when the router was the bottleneck. Under fsync the disk dominated and the two were within noise. The spike also surfaced two language-independent design gaps: a router-wide buffer budget, and isolating node control RPCs. See [spike-router-tee.md](spike-router-tee.md).
