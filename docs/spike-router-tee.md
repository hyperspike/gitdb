# Spike results: router tee path, Go vs Rust

Status: **Done** · Run: 2026-12-05 · Plan: [language-evaluation.md §7](language-evaluation.md#7-optional-time-boxed-spike) · Code: [`spike/router-tee/`](../spike/router-tee/README.md)

## Verdict

**Stay with Go, and only Go.** No Rust fallback is kept in reserve (see [language-evaluation.md](language-evaluation.md#decision)). Rust did not win by a margin that would pay for the velocity criteria. On the router-bound scenarios (sinks discard), Go moved **38% more bytes on a single 2 GiB tee** (1593 vs 1151 MiB/s) and **35% more on 64 concurrent pushes**, at about the same CPU per GiB. Rust used **far less memory when idle or on a single stream** (4 vs 23 MiB idle, 43 vs 124 MiB during a 2 GiB tee) and had **somewhat lower `Apply` p99 when the router itself was the bottleneck** (7.6 vs 10.5 ms, 85 vs 116 ms).

On the fsync scenarios, which are closer to production, the disk dominated. Run-to-run spread was larger than the gap between languages. That is what §7 predicted.

None of the triggers in [language-evaluation.md §5](language-evaluation.md#5-what-would-change-the-decision) fired.

The spike also produced **two design findings that apply whichever language we use**. They matter more than the language result. See [Design findings](#design-findings).

## Setup

- **What was built:** the router's tee path only, the same design in both languages (details in [`spike/router-tee/README.md`](../spike/router-tee/README.md)). The router receives a pack over HTTP and SHA-256 hashes it. It tees 1 MiB chunks to 3 sinks over gRPC client streams with a 64 MiB buffer per sink, which drops a sink stuck for 5 s, and needs a quorum of 2 with matching hashes. Bulk and control traffic use separate gRPC connections, and the bulk ones have 64 MiB windows (design §10.2 mitigations 1–3).
- **Go:** net/http, grpc-go, and a `sync.Pool` of ref-counted chunks. **Rust:** axum/hyper, tonic 0.14, tokio, with chunks as `bytes::Bytes` (shared, zero-copy across sinks).
- **Shared:** one Go sink binary and one Go load generator, so the router is the only variable.
- **Load:** an open-loop `Apply` stream at 200 req/s, with latency measured from each request's scheduled send time, plus the push load. Each scenario runs in a fresh router process. 5 repetitions, with the two routers interleaved per repetition. **Medians are shown.**
- **Environment:** Docker Desktop's Linux VM on an Apple Silicon Mac (kernel 7.0.14-linuxkit, 10 vCPU, 8 GiB). Router, sinks and load generator share the VM and one virtual disk. Native macOS was abandoned because loopback ran out of mbufs (`ENOBUFS`) under load.

## Results

| scenario | router | MiB/s | Apply p50 ms | Apply p99 ms | Apply p99.9 ms | peak RSS MiB | router CPU s/GiB |
|---|---|--:|--:|--:|--:|--:|--:|
| idle | go | – | 1.35 | 2.35 | 3.86 | 23 | – |
| idle | rust | – | 1.28 | 2.29 | 3.92 | **4** | – |
| tee-2g-discard | go | **1593** | 2.47 | 10.52 | 13.77 | 124 | 1.64 |
| tee-2g-discard | rust | 1151 | 1.86 | **7.61** | 10.71 | **43** | 1.74 |
| tee-2g-fsync | go | 407 | 1.66 | 25.92 | 34.19 | 150 | **2.63** |
| tee-2g-fsync | rust | 340 | 2.25 | 101.29 | 143.32 | 162 | 4.51 |
| many-64x16m-discard | go | **1314** | 8.21 | 115.80 | 164.51 | 1478 | **2.21** |
| many-64x16m-discard | rust | 973 | 5.42 | **85.11** | 100.37 | 1761 | 3.33 |
| many-64x16m-fsync | go | 197 | 5.93 | 783.70 | 938.57 | 1545 | **5.33** |
| many-64x16m-fsync | rust | 214 | 6.14 | **287.90** | 377.71 | 1748 | 7.88 |

All 50 runs completed with zero push errors and zero dropped sinks, and every sink's hash matched. The one exception was a Go `many-64x16m-fsync` run (rep 1) where 216 of about 6,200 `Apply` calls timed out during an I/O stall. Raw data: [`spike/router-tee/results/results.jsonl`](../spike/router-tee/results/results.jsonl).

### How to read it

- **Throughput (router-bound):** Go wins clearly and consistently. In every one of the 5 reps, Go's single-tee throughput was higher than Rust's best. The likely cause is buffering in the tonic/h2 send path and the copy from hyper's body frames. Neither router was tuned beyond the design's mitigations, so this is a defaults-to-defaults comparison, not a ceiling for either language.
- **Throughput (fsync):** a tie inside the noise. Single-tee results ranged 296–556 MiB/s for Go and 256–468 MiB/s for Rust. The disk sets the pace.
- **`Apply` p99 under router-bound load:** Rust is about 25–30% lower. Both rise to 3–5× their idle p99 during a single tee. In a shared-CPU VM that's expected: the load generator, 3 sinks and the router compete for 10 vCPUs.
- **`Apply` p99 under fsync:** the medians favour Rust (288 vs 784 ms with 64 concurrent pushes), but the spread swamps the difference. Go's per-rep p99s were 214, 414, 784, 871 and 5480 ms; Rust's were 152, 273, 288, 505 and 1694 ms. The sink's `Apply` does nothing at all, so this latency is the whole VM stalling on I/O, not the router. It can't be attributed to the language without separate machines.
- **Memory:** Rust's baseline is roughly 5× smaller. Under heavy concurrency both are dominated by the bounded buffers (see finding 1), and Rust peaked *higher* there (1.76 vs 1.48 GiB), probably because the allocator kept freed chunks rather than reusing them from a pool.
- **CPU:** the same per GiB when the router is the bottleneck (1.64 vs 1.74 s/GiB). Under backpressure (fsync), Rust burned 50–70% more CPU per GiB. That points to wake-up churn in the bounded-channel/h2 path; it was not profiled.

### Code and build

| | Go | Rust |
|---|--:|--:|
| Router source, non-blank non-comment lines | 323 | 263 (incl. `build.rs`) |
| Third-party modules / crates | 40 | 133 |
| Linux release binary | 17.5 MB | 4.1 MB |

*Time spent* isn't a useful measure here. Both routers were written in the same session by the same author (an AI assistant), so it doesn't reflect team ramp-up, which is where §3 expects Rust's cost to land. The Rust version was shorter, mostly because `Bytes` makes the shared-chunk bookkeeping free, whereas Go needs explicit ref counts and pool returns.

## Design findings

These apply to the design whichever language is used.

1. **Buffering per sink alone does not bound router memory.** With 64 concurrent pushes, both routers peaked at 1.5–1.8 GiB, because the bound is pushes × replicas × 64 MiB, here about 12 GiB at worst. design.md §5.1 step 3 needs a **router-wide byte budget**: admission control that queues or rejects new pushes when total buffered bytes exceed a cap. Per-sink buffers then become a share of that budget, not a fixed 64 MiB. Consider a smaller default per-sink buffer (8–16 MiB). Large buffers mostly let the router read ahead of the disk, so they don't raise sustained throughput.
2. **Splitting control and bulk connections is not enough to protect `Apply` p99 when nodes are I/O-bound.** The sink's `Apply` does nothing and has its own connection, yet its p99 reached hundreds of ms (one run: seconds, with timeouts) during fsync storms. The likely cause is that the node process itself is starved (CPU/I/O scheduling), not transport head-of-line blocking. For gitdb-node, run control RPCs on their own listener and goroutine pool, and size `apply_timeout` (§5.1 step 9, default 5 s) for this. Before using this as §10.2 transport evidence, re-run on production-shaped hardware with sinks on separate hosts. In this VM, the "2× idle p99" criterion would fire for both languages for reasons that have nothing to do with transport.

## Caveats

- Single VM, shared CPUs and disk, virtualised fsync. Absolute numbers aren't production numbers, and the comparison between languages is the only output.
- No TLS, SSH, PostgreSQL or `git index-pack`. Those cost the same in either language and would shrink the relative differences further.
- Defaults-to-defaults. A day of tuning on either side (tonic buffer sizes, `GOGC`/`GOMEMLIMIT`, a pooled allocator in Rust) could move the throughput and RSS numbers. None of the gaps is large enough that tuning would flip the verdict *toward Rust* on the criteria in §4.

## Follow-ups

- [x] Add a router-wide buffered-bytes budget to design.md §5.1 (finding 1): `tee_buffer_budget`, `tee_replica_buffer` down to 8 MiB, failure mode F25.
- [x] Add a separate control listener for gitdb-node to design.md §10.1–10.2 (finding 2), with bulk admission and cgroup I/O weighting for `git` subprocesses.
- [ ] Re-run `spike/router-tee` on multi-host Linux hardware as the first pass of the §10.2 transport benchmark.
