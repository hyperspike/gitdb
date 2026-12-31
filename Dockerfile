# syntax=docker/dockerfile:1
# One build, one image per service (plan M0.13). Targets: router, node, reconciler, admin,
# operator.
#   docker build --target node -t gitdb-node .
# GO_TAGS=failpoints builds failpoints in, for the dev and e2e clusters (never release images).
# GOFIPS140=v1.0.0 builds against Go's FIPS 140-3 module v1.0.0 (CMVP certificate #5247) and
# turns FIPS mode on by default (M4.K1, design §11.8); scripts/images.sh tags those -fips.
# The build runs on the builder's own platform and cross-compiles, so a multi-arch build
# needs no emulation for Go.

# The e2e image of the oldest client git supported (git 2.30). An ARG, so Dependabot leaves
# it where it is; ARGs used in FROM come before the first.
ARG GIT_OLDEST_IMAGE=alpine:3.13

# Release bases are pinned by digest (TM-5); bump the tag and the digest together.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY api/go.mod api/go.sum ./api/
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG GO_TAGS=""
ARG GOFIPS140=""
ARG TARGETOS TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOFIPS140=${GOFIPS140:-off} \
	go build -trimpath -tags "$GO_TAGS" -ldflags "-X github.com/hyperspike/gitdb/internal/buildinfo.Version=$VERSION" -o /out/ \
	./cmd/gitdb-router ./cmd/gitdb-node ./cmd/gitdb-reconciler ./cmd/gitdb-admin ./cmd/gitdb-operator

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS base
ARG VERSION=dev
LABEL org.opencontainers.image.source="https://github.com/hyperspike/gitdb" \
	org.opencontainers.image.version="$VERSION"
# apk upgrade: the base digest is pinned, so take the security fixes Alpine has published since
# (release.yaml's trivy scan fails on a fixed HIGH or CRITICAL, as busybox's was in 3.25.1).
RUN apk upgrade --no-cache \
	&& apk add --no-cache ca-certificates \
	&& addgroup -S -g 10001 gitdb \
	&& adduser -S -D -u 10001 -G gitdb -h /var/lib/gitdb gitdb
USER 10001:10001
WORKDIR /var/lib/gitdb

FROM base AS router
COPY --from=build /out/gitdb-router /usr/local/bin/
ENTRYPOINT ["gitdb-router"]

FROM base AS reconciler
COPY --from=build /out/gitdb-reconciler /usr/local/bin/
# kek_store=file: in compose keeps per-org KEKs here; production uses Transit or KMS.
RUN install -d -m 700 /var/lib/gitdb/keks
ENTRYPOINT ["gitdb-reconciler"]

FROM base AS admin
COPY --from=build /out/gitdb-admin /usr/local/bin/
ENTRYPOINT ["gitdb-admin"]

FROM base AS operator
COPY --from=build /out/gitdb-operator /usr/local/bin/
ENTRYPOINT ["gitdb-operator"]

FROM base AS node
USER 0
# Nodes shell out to git (design §3); 2.45 is the oldest supported.
RUN apk add --no-cache 'git>=2.45' \
	&& install -d -o gitdb -g gitdb /var/lib/gitdb/data
USER 10001:10001
COPY --from=build /out/gitdb-node /usr/local/bin/
ENV GITDB_DATA_DIR=/var/lib/gitdb/data
VOLUME /var/lib/gitdb/data
ENTRYPOINT ["gitdb-node"]

# PostgreSQL under Patroni for the compose cluster (plan M2.P1). Development only.
FROM postgres:17-bookworm AS patroni
ARG TARGETARCH
# WAL-G archives WAL and takes base backups to the bucket's pg/ prefix, encrypted with
# libsodium (M4.B3, design §9.2, §11.8). The Ubuntu 22.04 build links against glibc 2.35,
# which bookworm's 2.36 runs.
ARG WALG_VERSION=v3.0.10
ARG WALG_SHA256_amd64=ef16ca5fc079feab65c79cfdb75d80ce0d84622a3ab25b1fd2c8a3b9f1e0d9e5
ARG WALG_SHA256_arm64=b137200f2adef0787ac5b460d0c2be56be0284811bbb42f5f8819daa82058223
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
RUN apt-get update \
	&& apt-get install -y --no-install-recommends patroni python3-etcd curl ca-certificates \
	&& arch=$([ "$TARGETARCH" = arm64 ] && echo aarch64 || echo amd64) \
	&& sum=$([ "$TARGETARCH" = arm64 ] && echo "$WALG_SHA256_arm64" || echo "$WALG_SHA256_amd64") \
	&& curl -fsSL -o /usr/local/bin/wal-g "https://github.com/wal-g/wal-g/releases/download/${WALG_VERSION}/wal-g-pg-22.04-${arch}" \
	&& echo "$sum  /usr/local/bin/wal-g" | sha256sum -c - \
	&& chmod 755 /usr/local/bin/wal-g \
	&& rm -rf /var/lib/apt/lists/*
COPY deploy/compose/patroni/patroni.yml /etc/patroni.yml
COPY deploy/compose/patroni/entrypoint.sh /usr/local/bin/gitdb-patroni
COPY deploy/compose/patroni/post-bootstrap.sh /usr/local/bin/gitdb-post-bootstrap
COPY deploy/compose/patroni/walg.sh /usr/local/bin/gitdb-walg
COPY deploy/compose/patroni/pg-backup.sh /usr/local/bin/gitdb-pg-backup
USER 999:999
ENTRYPOINT ["gitdb-patroni"]

# e2e clients (plan §4.7, M1.T1): the e2e test binary next to different git versions. Run with
# `make test-e2e`; GITDB_E2E_* point it at the compose cluster.
FROM build AS e2e-build
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=0 go test -c -trimpath -tags e2e -o /out/e2e.test ./test/e2e

# git 2.30, the oldest client git supported: GIT_OLDEST_IMAGE's (alpine 3.13).
FROM ${GIT_OLDEST_IMAGE} AS e2e-git-oldest
RUN apk add --no-cache git openssh-client ca-certificates
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]

# The git the node image ships.
FROM alpine:3.25 AS e2e-git-node
RUN apk add --no-cache 'git>=2.45' openssh-client ca-certificates
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]

# The newest packaged git.
FROM alpine:edge AS e2e-git-latest
RUN apk add --no-cache git openssh-client ca-certificates
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]

# JGit's command line (M3.T1), the pinned release from Maven Central. JGit 8 needs Java 25.
FROM eclipse-temurin:25-jre-alpine AS e2e-jgit
ARG JGIT_VERSION=8.0.0.202612020050-r
ARG JGIT_SHA256=b883d4a8c52a4a05b7601a668ca2d6b7b6cb13122d9928c13f9c9da8946f5306
ADD --checksum=sha256:${JGIT_SHA256} \
	https://repo1.maven.org/maven2/org/eclipse/jgit/org.eclipse.jgit.pgm/${JGIT_VERSION}/org.eclipse.jgit.pgm-${JGIT_VERSION}.sh \
	/usr/local/bin/jgit
RUN chmod 0755 /usr/local/bin/jgit
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]

# libgit2 (M3.T1) through pygit2, whose wheels bundle libgit2 with libssh2; lg2 is the e2e
# suite's small command-line wrapper around it.
FROM python:3.15-alpine AS e2e-libgit2
RUN pip install --no-cache-dir 'pygit2==1.21.0'
COPY test/e2e/lg2/lg2.py /usr/local/bin/lg2
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]
