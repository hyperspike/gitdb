# Builds both routers, the shared sink and the bench for Linux, and runs the
# scenarios in run.sh. Usage: see README.md.
FROM golang:1.27 AS go
WORKDIR /src/go
COPY go/go.mod go/go.sum ./
RUN go mod download
COPY go/ ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/sink ./cmd/router ./cmd/bench

FROM rust:1.100 AS rust
RUN apt-get update && apt-get install -y --no-install-recommends protobuf-compiler && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY proto/ proto/
COPY rust/Cargo.toml rust/Cargo.lock rust/build.rs rust/
COPY rust/src rust/src
RUN cd rust && cargo build --release && mkdir -p /out && cp target/release/router-tee /out/

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends procps && rm -rf /var/lib/apt/lists/*
COPY --from=go /out/ /usr/local/bin/
COPY --from=rust /out/router-tee /usr/local/bin/
COPY run.sh /usr/local/bin/run.sh
ENTRYPOINT ["/usr/local/bin/run.sh"]
