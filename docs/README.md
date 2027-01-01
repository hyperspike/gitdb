# GitDB documentation

GitDB is a distributed Git storage service. It keeps every repository as an ordinary Git
repository on local NVMe, with three replicas, and its refs in PostgreSQL, the one source of
truth for what each repository contains. Every acknowledged push survives the loss of any
storage node, ref updates are linearizable per repository, and a fetch after a push always
sees it. Reads are served by unmodified `git upload-pack`.

![Architecture](architecture.drawio.png)

It is made of stateless routers, which speak Git over HTTPS and SSH and a gRPC API; storage
nodes, which hold the replicas; a reconciler, which places, heals and backs them up; and
gitdb-operator, which runs the nodes on Kubernetes.

## Start here

- [Getting started](getting-started.md): a three-node cluster on your machine, an org, a
  repository and a first push, in about ten minutes.
- [Installation](installation.md): installing GitDB on Kubernetes with Helm, and upgrading it.
- [Verifying releases](signing.md): checking the images' and the chart's signatures.
- [Kubernetes](ops/kubernetes.md): what the chart runs, its prerequisites, node lifecycle and
  the values worth knowing.
- [gitdb-operator](operator.md): the NodeSet, installing the operator with OLM, its
  PostgreSQL login, conditions and permissions.

## Operating

- [Nodes, routers and the reconciler](ops/nodes-and-routers.md), and
  [disk loss and write quorum](ops/disk-loss.md)
- [Backups and restore](ops/backup-restore.md), and
  [PostgreSQL point-in-time recovery](ops/pg-pitr.md)
- [Repository maintenance](ops/maintenance.md), [mirrors](ops/mirrors.md) and
  [secret scanning](ops/secret-scanning.md)
- [Keys and certificates](ops/keys-and-certificates.md),
  [disk encryption](ops/disk-encryption.md) and
  [CI and workload identity](ops/federated-identity.md)
- [Monitoring](ops/monitoring.md) and the [runbooks](ops/runbooks.md) for every alert
- [Erasure](ops/erasure.md)

## Security

- [Threat model](security/threat-model.md)
- [Fuzzing and dependency audit](security/audit.md)

## Design

The [design](design.md) and the [build plan](plan.md) live in the repository, with the
research and test results behind them.
