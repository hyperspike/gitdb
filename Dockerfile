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
