#!/usr/bin/env bash
# make dev: build and start the compose dev cluster, wait until it is healthy, and print the
# endpoints (plan M0.13). `make dev-down` stops it; `make dev-down V=1` also drops its volumes.
# SINGLE=1 starts single-node mode instead: one node, replication_factor 1 (M5.S1).
set -euo pipefail
cd "$(dirname "$0")/.."
compose=(docker compose -f deploy/compose/docker-compose.yml)
nodes="node1..3      metrics/health http://127.0.0.1:1910{1,2,3}/readyz"
if [ -n "${SINGLE:-}" ]; then
	compose+=(-f deploy/compose/docker-compose.single.yml)
	nodes="node1         metrics/health http://127.0.0.1:19101/readyz   (single-node mode)"
fi

scripts/dev-certs.sh deploy/compose/certs >/dev/null
# PostgreSQL, WAL-G and the e2e clients read these through a bind mount. Dev keys only. The
# GitDB services get private copies through the "secrets" service, since they refuse key files
# others can read (M4.X1).
chmod a+r deploy/compose/certs/*.pem deploy/compose/certs/ssh_host_* deploy/compose/certs/s3-secret deploy/compose/certs/s3-node-secret deploy/compose/certs/pg-backup.key

"${compose[@]}" up -d --build --wait --wait-timeout 180

cat <<TXT

GitDB dev cluster is up.
  router        metrics/health http://127.0.0.1:19090/readyz   (git over HTTPS :8443, SSH :2222, API :9443)
  reconciler    metrics/health http://127.0.0.1:19091/readyz
  $nodes
  postgres      postgres://postgres:dev@127.0.0.1:5432,127.0.0.1:5433/gitdb?target_session_attrs=read-write
                (Patroni pg1 :5432 / REST :8008, pg2 :5433 / REST :8009)
  toxiproxy     http://127.0.0.1:8474/proxies
  s3            http://127.0.0.1:9000 (versitygw; gitdbadmin / gitdb-dev-secret; bucket gitdb-backups)

  invariants    docker compose -f deploy/compose/docker-compose.yml run --rm migrate check \\
                  --dsn 'postgres://postgres:dev@pg1:5432,pg2:5432/gitdb?target_session_attrs=read-write'
  logs          docker compose -f deploy/compose/docker-compose.yml logs -f
TXT
