# Spike: router tee path, Go vs Rust

The time-boxed spike from [language-evaluation.md §7](../../docs/language-evaluation.md#7-optional-time-boxed-spike).
Results and the verdict are in [docs/spike-router-tee.md](../../docs/spike-router-tee.md).

**What is built:** only the router's tee path (design §5.1 step 3, §10.2), implemented the same way in each language:

- `POST /push?mode=…` accepts a pack body over HTTP/1.1, splits it into 1 MiB chunks and SHA-256 hashes it.
- It fans the pack out to 3 sinks over gRPC client streams, through a bounded buffer per sink (64 MiB). A sink whose buffer stays full for 5 s is dropped.
- It checks each sink's returned hash and size, and succeeds when quorum (2 of 3) prepared.
- Bulk and control traffic use separate gRPC connections per sink. Bulk connections get 64 MiB stream and connection windows.
- `POST /apply` fans one control RPC (`Apply`) out to all 3 sinks over the control connections.

| Path | What |
|---|---|
| `proto/sink.proto` | `Sink` service: `Prepare` (client stream) and `Apply` (unary) |
| `go/cmd/router` | Go router (net/http, grpc-go, pooled ref-counted chunks) |
| `rust/src/main.rs` | Rust router (axum/hyper, tonic, tokio; chunks as `bytes::Bytes`) |
| `go/cmd/sink` | **Shared** sink, used by both routers so the router is the only variable. Modes: `fsync` (write + fsync file and dir), `write`, `discard` (hash only) |
| `go/cmd/bench` | Load generator: concurrent pushes plus an open-loop `Apply` stream at 200/s; samples router RSS and CPU from `/proc` |
| `run.sh` | Runs every scenario against both routers, interleaved per repetition, with a fresh router process for each scenario |
| `summarize.py` | Medians over repetitions → markdown table |

## Run

```sh
docker build -t gitdb-router-tee .
docker volume create gitdb-tee-data
docker run --rm --mount source=gitdb-tee-data,target=/data \
  -v "$PWD/results:/results" -e REPS=5 gitdb-router-tee
python3 summarize.py results/results.jsonl         # medians
python3 summarize.py results/results.jsonl --raw   # every run
```

It runs in Linux (Docker) on purpose. On macOS, loopback runs out of mbufs under this load (`write: no buffer space available`, and `netstat -m` shows denied requests), and `fsync` semantics differ.

Native runs for quick iteration:

```sh
(cd go && go build -o bin/ ./cmd/...) && (cd rust && cargo build --release)
for i in 1 2 3; do go/bin/sink -addr 127.0.0.1:900$i -dir /tmp/tee/sink$i & done
go/bin/router &            # or: rust/target/release/router-tee &
go/bin/bench -pid $! -mode discard -size-mib 256 -pushes 1
```

## Scenarios

| Name | Load |
|---|---|
| `idle` | `Apply` stream only, 10 s |
| `tee-2g-discard` | one 2 GiB push; sinks only hash (router + transport cost) |
| `tee-2g-fsync` | one 2 GiB push; sinks write and fsync |
| `many-64x16m-discard` | 64 concurrent 16 MiB pushes × 4 rounds; sinks only hash |
| `many-64x16m-fsync` | same, with write + fsync |

`Apply` latency is measured from each request's *scheduled* send time, which means queueing is not hidden by coordinated omission.

## Known limits

- Everything runs in one VM, so sinks, bench and router share 10 vCPUs and one virtual disk. The absolute numbers are not production numbers. The *comparison* is what matters, and both routers see the same conditions.
- No TLS, no SSH, no PostgreSQL, no `git index-pack`. In production those add the same cost under either language, and `index-pack` dominates (see the evaluation doc).
- The `Apply` handler on the sink does nothing, so its latency is pure router + transport queueing.
