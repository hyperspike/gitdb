# syntax=docker/dockerfile:1
# One build, one image per service (plan M0.13). Targets: router, node, reconciler, admin.
#   docker build --target node -t gitdb-node .
# GO_TAGS=failpoints builds failpoints in, for the dev and e2e clusters (never release images).

FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG GO_TAGS=""
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=0 go build -trimpath -tags "$GO_TAGS" -o /out/ \
	./cmd/gitdb-router ./cmd/gitdb-node ./cmd/gitdb-reconciler ./cmd/gitdb-admin

FROM alpine:3.24 AS base
RUN apk add --no-cache ca-certificates \
	&& addgroup -S -g 10001 gitdb \
	&& adduser -S -D -u 10001 -G gitdb -h /var/lib/gitdb gitdb
USER gitdb
WORKDIR /var/lib/gitdb

FROM base AS router
COPY --from=build /out/gitdb-router /usr/local/bin/
ENTRYPOINT ["gitdb-router"]

FROM base AS reconciler
COPY --from=build /out/gitdb-reconciler /usr/local/bin/
ENTRYPOINT ["gitdb-reconciler"]

FROM base AS admin
COPY --from=build /out/gitdb-admin /usr/local/bin/
ENTRYPOINT ["gitdb-admin"]

FROM base AS node
USER root
# Nodes shell out to git (design §3); 2.45 is the oldest supported.
RUN apk add --no-cache 'git>=2.45' \
	&& install -d -o gitdb -g gitdb /var/lib/gitdb/data
USER gitdb
COPY --from=build /out/gitdb-node /usr/local/bin/
ENV GITDB_DATA_DIR=/var/lib/gitdb/data
VOLUME /var/lib/gitdb/data
ENTRYPOINT ["gitdb-node"]

# e2e clients (plan §4.7, M1.T1): the e2e test binary next to different git versions. Run with
# `make test-e2e`; GITDB_E2E_* point it at the compose cluster.
FROM build AS e2e-build
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=0 go test -c -trimpath -tags e2e -o /out/e2e.test ./test/e2e

# git 2.30, the oldest client git supported.
FROM alpine:3.13 AS e2e-git-oldest
RUN apk add --no-cache git ca-certificates
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]

# The git the node image ships.
FROM alpine:3.24 AS e2e-git-node
RUN apk add --no-cache 'git>=2.45' ca-certificates
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]

# The newest packaged git.
FROM alpine:edge AS e2e-git-latest
RUN apk add --no-cache git ca-certificates
COPY --from=e2e-build /out/e2e.test /usr/local/bin/
ENTRYPOINT ["e2e.test", "-test.v", "-test.timeout=60m"]
