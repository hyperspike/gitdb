# Installation

GitDB installs on Kubernetes with one Helm chart. The chart runs the routers and the
reconciler, and gitdb-operator, which runs the storage nodes. What each piece is and why the
nodes need an operator is in [Kubernetes](ops/kubernetes.md). To run one operator for every
GitDB cluster, installed through OLM, see [gitdb-operator](operator.md#installing-with-olm).

## Prerequisites

- Kubernetes 1.30 or later.
- [cert-manager](https://cert-manager.io), and an `Issuer` or `ClusterIssuer` for the
  cluster CA. Every GitDB service has an mTLS identity issued from it.
- PostgreSQL 16 or later that accepts client certificates from that CA, and a migrator login
  with `BYPASSRLS` and `CREATEROLE` that owns the database.
- Local NVMe for the nodes, as local PersistentVolumes in a StorageClass with
  `volumeBindingMode: WaitForFirstConsumer`, encrypted on the host
  ([disk encryption](ops/disk-encryption.md)).
- An S3 bucket for backups, set up once with `gitdb-admin bucket init`
  ([backups](ops/backup-restore.md)).
- A KEK store for the per-org keys that encrypt backups: OpenBao or Vault Transit
  (`transit:<url>`), or AWS KMS (`kms:<region>`). Without one, backups are off
  ([keys and certificates](ops/keys-and-certificates.md)).
- The Secrets the chart reads but never creates: the migrator's DSN, the routers' SSH host
  keys, and the KEKs.

[Kubernetes: before installing](ops/kubernetes.md#before-installing) has each of these in
detail, with the Secrets' keys.

## Installing with Helm

Add the Helm repository:

```sh
helm repo add gitdb https://hyperspike.github.io/gitdb
helm repo update
```

Then install, with your PostgreSQL, HTTPS name, bucket and KEK store:

```sh
helm install gitdb gitdb/gitdb --namespace gitdb --create-namespace \
  --set postgres.hosts=pg-a.db:5432,pg-b.db:5432 \
  --set 'router.https.dnsNames={git.example.com}' \
  --set objectStore.bucket=gitdb-backups,objectStore.reconcilerAccessKey=...,objectStore.nodeAccessKey=... \
  --set reconciler.kekStore=transit:https://bao.example.com:8200
```

The chart is also published as an OCI artifact:

```sh
helm install gitdb oci://ghcr.io/hyperspike/charts/gitdb --version 0.2.0 \
  --namespace gitdb --create-namespace -f values.yaml
```

A pre-install hook runs the schema migrations first. Then the reconciler starts, the operator
creates the nodes, and the routers start once every node is ready. Watch the nodes come up:

```sh
kubectl -n gitdb get nodeset
NAME         DESIRED   READY   RETIRING   VERSION   AGE
gitdb-node   3         3       0          0.2.0     4m
```

To check the chart's signature as you install, add `--verify --keyring hyperspike.gpg`
([Verifying releases](signing.md)).

### One node

For development and small installs, `values-single-node.yaml` runs one node, one router and
one reconciler, with a replication factor of 1. That node holds the only copy of every
repository, so read [single-node mode](ops/kubernetes.md#single-node-mode) before using it,
and how to grow to three nodes later without downtime.

```sh
helm show values gitdb/gitdb > values.yaml   # every value, with comments
helm pull gitdb/gitdb --untar                # values-single-node.yaml is in gitdb/
```

## Images

Each release publishes `ghcr.io/hyperspike/gitdb-{router,node,reconciler,admin,operator}`
for linux/amd64 and linux/arm64, and a `-fips` variant of each built with Go's FIPS 140-3
module (`image.fips=true`). Every image tag defaults to the chart's `appVersion`. All of them
are signed; see [Verifying releases](signing.md).

## Upgrading

```sh
helm repo update
helm upgrade gitdb gitdb/gitdb --namespace gitdb --reuse-values --version 0.3.0
```

Helm doesn't upgrade CRDs: apply the release's NodeSet CRD first
([gitdb-operator: upgrading](operator.md#upgrading)). The migrations run first, in a
pre-upgrade hook. Then the reconciler rolls, then the nodes one
at a time while no repository is below quorum, then the routers. Don't pass `--wait`: Helm
would wait on the routers, which the operator holds until the nodes have rolled. Watch
`kubectl get nodeset` instead. [Kubernetes: upgrading](ops/kubernetes.md#upgrading) has the
details.

## Next

- [Getting started](getting-started.md) has the first org, repository and push, against a
  local cluster; the same commands work against yours.
- [Monitoring](ops/monitoring.md): the metrics, and the alert rules in `deploy/monitoring`.
- [Runbooks](ops/runbooks.md), one for each alert.
