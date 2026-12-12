#!/bin/sh
# PostgreSQL wants its TLS key owned by itself and private; the bind-mounted dev certs are
# neither, so copy them in first.
set -eu
install -d -m 700 /var/lib/postgresql/certs
install -m 600 /certs/postgres.pem /var/lib/postgresql/certs/server.pem
install -m 600 /certs/postgres-key.pem /var/lib/postgresql/certs/server-key.pem
install -m 600 /certs/ca.pem /var/lib/postgresql/certs/ca.pem
exec patroni /etc/patroni.yml
