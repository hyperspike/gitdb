# Getting started

This runs a whole GitDB cluster on your machine with Docker Compose: an HA PostgreSQL under
Patroni, three storage nodes, a router, the reconciler and an S3 store for backups. Then it
makes a site admin, an org and a repository, and pushes to it. It takes about ten minutes,
most of it building the images the first time.

The cluster uses throwaway certificates and the password `dev`, and its services are built
with failpoints, so each one's `/failpoints/` endpoint is live. Don't expose it. To run
GitDB for real, see [Installation](installation.md).

## Before you start

- Docker with Compose v2. On macOS, Docker Desktop or Colima.
- Go 1.27, `make` and `git`.
- `curl` and `jq`.
- Free local ports: 8443 (git over HTTPS and the admin API), 2222 (git over SSH), 9443 (the
  git API), 5432 and 5433 (PostgreSQL) and 9000 (S3).

## Start the cluster

```sh
git clone https://github.com/hyperspike/gitdb.git
cd gitdb
make dev
```

`make dev` makes the certificates, builds the images, starts everything, waits until each
service is healthy and prints the endpoints:

```text
GitDB dev cluster is up.
  router        metrics/health http://127.0.0.1:19090/readyz   (git over HTTPS :8443, SSH :2222, API :9443)
  reconciler    metrics/health http://127.0.0.1:19091/readyz
  node1..3      metrics/health http://127.0.0.1:1910{1,2,3}/readyz
  ...
```

`SINGLE=1 make dev` starts one node instead of three
([single-node mode](ops/kubernetes.md#single-node-mode)).

The router's certificate is signed by the cluster's own CA. Tell `curl` and `git` about it:

```sh
export CA=$PWD/deploy/compose/certs/ca.pem
export GIT_SSL_CAINFO=$CA
GITDB=https://127.0.0.1:8443
```

## Make a site admin

A new cluster has no users. `gitdb-admin bootstrap` makes the first site admin, once, and
prints their token:

```sh
docker compose -f deploy/compose/docker-compose.yml run --rm migrate bootstrap --name admin
```

```text
created site admin "admin". Their token, shown only now:

gdb_pat_...
```

Keep it in a variable:

```sh
TOKEN=gdb_pat_...
```

## An org and a repository

Every repository belongs to an org. Make one, then a repository in it, with the admin API:

```sh
api() { curl -fsS --cacert "$CA" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' "$@"; }

api -X POST "$GITDB/api/v1/orgs" -d '{"name": "demo"}'
api -X POST "$GITDB/api/v1/orgs/demo/repos" -d '{"name": "hello"}'
api "$GITDB/api/v1/orgs/demo/repos" | jq .
```

## Push and clone

The token is the password for git over HTTPS, with any user name:

```sh
mkdir hello && cd hello
git init -q -b main
echo 'Hello, GitDB' > README.md
git add README.md
git commit -qm 'First commit'
git push "https://git:$TOKEN@127.0.0.1:8443/demo/hello.git" main
cd ..

git clone "https://git:$TOKEN@127.0.0.1:8443/demo/hello.git" hello-clone
cat hello-clone/README.md
```

The push returned once two of the three nodes had the pack and PostgreSQL had committed the
new ref. Each node holds a full copy of the repository, so the clone could have come from
any of them.

A token in a URL ends up in your shell history and in `.git/config`. For anything that
lasts, use `gitdb login` and `gitdb credential install`, which store it with git's
credential helper, or SSH keys ([CI and workload identity](ops/federated-identity.md) covers
tokens for CI).

## See it survive a node

Stop a node and push again:

```sh
docker compose -f deploy/compose/docker-compose.yml stop node3
cd hello-clone
echo 'Still here' >> README.md
git commit -qam 'With a node down'
git push origin main
cd ..
docker compose -f deploy/compose/docker-compose.yml start node3
```

The push still reaches its write quorum of two nodes. When node3 is back, it catches up on
its own: the reconciler sees its replica is behind and heals it from another node. The
router's metrics at `http://127.0.0.1:19090/metrics` and the reconciler's at
`http://127.0.0.1:19091/metrics` show it happening ([Monitoring](ops/monitoring.md)).

## Clean up

```sh
make dev-down       # stop the cluster
make dev-down V=1   # and delete its volumes: every repository and the database
```

## Next

- [Installation](installation.md): GitDB on Kubernetes, with Helm.
- [Nodes, routers and the reconciler](ops/nodes-and-routers.md): how the cluster changes
  shape, and [disk loss](ops/disk-loss.md): what happens when a node loses its disk.
- [Backups and restore](ops/backup-restore.md): the cluster you just ran backs up to its S3
  store every hour.
