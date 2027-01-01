# Kubernetes

GitDB on Kubernetes is a Helm chart, [deploy/helm/gitdb](../../deploy/helm/gitdb), and an operator, `gitdb-operator`, that runs the nodes (M4.K1). The front door is Cilium ([design §10.3](../design.md#103-front-door), [Nodes, routers and the reconciler](nodes-and-routers.md#draining-a-router)).

| Piece | Kind | Notes |
|---|---|---|
| Routers | Deployment (3), LoadBalancer Service, PDB | Drain on SIGTERM; the grace period covers `drain_delay` + `drain_timeout` |
| Reconciler | Deployment (2), PDB | One holds the reconciler lock, the other is a hot spare (F16) |
| Nodes | a `NodeSet`, run by the operator; headless Service; PDB | One pod per node id, each with its own disk, login and certificates |
| Operator | Deployment (1, or more with leader election); or none, with `operator.enabled=false` and an operator from OLM | Logs into PostgreSQL as `gitdb_operator`; [gitdb-operator](../operator.md) |
| Migrations | a pre-install and pre-upgrade hook Job | `gitdb-admin migrate up` as the migrator |
| Certificates | cert-manager `Certificate`s | mTLS identities (`spiffe://<td>/<role>/<name>`), PostgreSQL client certificates, the HTTPS certificate |
| NetworkPolicies | ingress only | Node ports from routers, the reconciler and nodes; git ports from `networkPolicy.gitFrom`; metrics from `networkPolicy.metricsFrom` |

## Why an operator

Nodes are not interchangeable pods, so a StatefulSet doesn't fit them:

- **Ids are never reused.** A dead node can't come back under its id ([design §7](../design.md)), but a StatefulSet scaled down and up again recreates `node-3`. The operator names nodes `<NodeSet>-<serial>` and never reuses a serial: it skips any id it finds in a PVC or in the `nodes` table.
- **Scaling down must drain first.** A StatefulSet removes the highest pod at once. The operator runs `node drain`, keeps the node serving until PostgreSQL shows no replica left on it, and only then removes the pod, marks the node dead, disables its login and deletes its disk.
- **Each node has its own identity.** A login `node_<id>` (design §11.7), an mTLS certificate for `spiffe://<td>/node/<id>`, and a PostgreSQL client certificate with CN `node_<id>`. The operator creates them with the node.
- **Placement needs to know where each node runs.** Once a node's pod is scheduled, the operator writes its Kubernetes node as the node's `host` and that node's `topology.kubernetes.io/zone` label as its `zone`, and the reconciler spreads each repo's replicas over them ([design §7, Placement](../design.md)).
- **Upgrades have an order.** Reconciler, then nodes one at a time while no repo is below quorum, then routers ([Upgrading](#upgrading)). Helm applies everything at once; the operator holds the parts that must wait.

**Full nodes are rebalanced.** Besides spreading a repo over more hosts or zones, the reconciler moves replicas off a node more than `rebalance_threshold` (0.1) above the cluster's mean share of disk in use, onto nodes that stay at or below it, and never in a way that narrows a repo's spread ([design §7](../design.md)). So a new node fills over the following passes, a few seeds at a time (`replace_concurrency` per node). It goes by each replica's size, which a node records after its weekly maintenance, so a repo moves only once it has been maintained. Retiring a node (below) still empties it at once.

## Before installing

- **cert-manager**, and an `Issuer` (or `ClusterIssuer`) for the cluster CA. A CA issuer signs whatever a `Certificate` in its namespace asks for, so who may create `Certificate`s there is who may claim a GitDB identity: keep the namespace's RBAC tight, or add cert-manager's approver-policy with one policy per role (`spiffe://<td>/node/*` only for the operator's service account, and so on).
- **PostgreSQL 16 or later**, with `pg_hba` accepting client certificates from the cluster CA (or `postgres.certificates.postgresIssuer`'s) for `gitdb_router`, `gitdb_reconciler`, `gitdb_operator` and `node_*`, and the migrator's own login. The migrator is a login with `BYPASSRLS` and `CREATEROLE` that owns the database ([migration 0001](../../internal/store/migrations/0001_baseline.sql)). Grant `pg_read_all_stats` to `gitdb_reconciler` for the standby-lag metrics. Before PostgreSQL 16, migration 0022 can't give the operator a safe `CREATEROLE`: set `operator.manageNodeLogins=false` and create each `node_<id>` login before the operator adds the node.
- **Node disks:** local NVMe, under LUKS2 on the host ([Disk encryption](disk-encryption.md)), as local PersistentVolumes in a StorageClass with `volumeBindingMode: WaitForFirstConsumer` (local-static-provisioner, or local-path-provisioner for small setups).
- **Secrets**, which the chart never creates:

  | Secret (value) | Keys |
  |---|---|
  | `gitdb-migrator` (`migrate.dsnSecret`) | `dsn`: the migrator's DSN |
  | `gitdb-router` (`secrets.router`) | `ssh_host_ed25519_key`, `ssh_host_ecdsa_key`, `platform.kek` |
  | `gitdb-reconciler` (`secrets.reconciler`) | `platform.kek`; `s3-secret-key` with a bucket; `kek-token` with a `transit:` KEK store |
  | `gitdb-node` (`secrets.node`) | `secret-finding.key`; `s3-secret-key` with a bucket (the nodes' write-only user) |

  Files are mounted with mode 0440 and group 10001 (`fsGroup`), which the services accept (M4.X1); others can't read them.
- **Images:** `ghcr.io/hyperspike/gitdb-{router,node,reconciler,admin,operator}:<version>`, or `<version>-fips` with `image.fips=true`. Check signatures before deploying ([Images](#images)).

## Installing

```sh
helm install gitdb deploy/helm/gitdb -n gitdb \
  --set postgres.hosts=pg-a.db:5432,pg-b.db:5432 \
  --set 'router.https.dnsNames={git.example.com}' \
  --set objectStore.bucket=gitdb-backups,objectStore.reconcilerAccessKey=...,objectStore.nodeAccessKey=... \
  --set reconciler.kekStore=transit:https://bao.example.com:8200
```

The hook migrates first. Then the reconciler starts, the operator creates the nodes, and the routers start once every node is ready (they are created paused, and the operator unpauses them). Watch it:

```sh
kubectl -n gitdb get nodeset
NAME         DESIRED   READY   RETIRING   VERSION   AGE
gitdb-node   3         3       0          0.1.0     4m
```

`kubectl get nodeset -o yaml` lists every node with its phase, its state in PostgreSQL, its replica count and its host, and conditions: `Available`, `DatabaseReachable`, `Rolling` (with the reason a roll is waiting).

### Single-node mode

For development and small installs, `values-single-node.yaml` runs one node, one router and one reconciler, with `profile: single-node` (`replication_factor` and `write_quorum` 1; M5.S1):

```sh
helm install gitdb deploy/helm/gitdb -n gitdb -f deploy/helm/gitdb/values-single-node.yaml \
  --set postgres.hosts=pg.db:5432 \
  --set objectStore.bucket=gitdb-backups,objectStore.reconcilerAccessKey=...,objectStore.nodeAccessKey=... \
  --set reconciler.kekStore=transit:https://bao.example.com:8200
```

The node holds the only replica of every repo. Losing its volume loses every push since the last backup, so the RPO is `backup_interval` (1h by default), and with no bucket there are no backups at all. Upgrading GitDB restarts the node, and pushes and reads stop while it does. The node and the reconciler log both facts at startup. `gitdb_single_replica_repos` counts the repos with one healthy replica; its alert, GitDBSingleReplicaRepos, fires only once there are two active nodes.

To grow to three nodes with no downtime:

1. Upgrade with `--set nodes.replicas=3 --set reconciler.env.REPLICATION_FACTOR=3`, keeping the preset. The operator adds two nodes. Within a minute the reconciler adds two replicas to every repo (`gitdb_reconciler_replicas_moved_total{reason="replication"}`) and healing seeds them. The routers keep `write_quorum` 1 meanwhile, so pushes go on.
2. Once `gitdb_single_replica_repos` is 0, upgrade without the preset and without the override. The routers roll to `write_quorum` 2, and new repos get three replicas.

## Node lifecycle

All of these are a change to the chart's values (or to the `NodeSet`), never a pod deleted by hand.

**Adding nodes.** Raise `nodes.replicas`. Each new node registers on its first heartbeat and takes new repos and replacement replicas. Existing replicas don't move.

**Removing nodes.** Lower `nodes.replicas`. The newest nodes drain. Each keeps serving reads and pushes until the reconciler has a replacement replica current elsewhere for every repo on it, then goes. A drain needs somewhere to go: with fewer active nodes than `replication_factor`, it waits. `status.nodes[].replicas` counts down; the `Retiring` column shows how many are still draining.

**Retiring a node** (its host is being decommissioned, or its disk is failing): add its id to `nodes.retire`. A replacement starts at once, since a retiring node doesn't count towards `replicas`; the retiring one drains and goes as above. Remove the id from the list afterwards (it is harmless to leave).

**A lost node** is marked dead and replaced without anyone acting, when:

- the reconciler declared it dead (no heartbeat for `heartbeat_ttl` + `dead_after`, 15m30s by default), or `gitdb-admin node dead` did;
- its disk's PersistentVolume, or the Kubernetes Node that disk is pinned to, is deleted: `kubectl delete node` of a dead host is the fast way to say "this disk is gone";
- `nodes.replaceAfter` is set and its pod has been unschedulable that long.

The operator marks it dead (the reconciler then re-replicates its repos, under-replicated ones first), removes its pod, login, certificates and disk, and adds a node with a new id. A host that is only rebooting is none of these: its node's pod waits for it, on the same disk, and catches up when it is back (a short F6).

**Draining a Kubernetes node** (`kubectl drain`) for maintenance evicts its GitDB node's pod, within the PDB's one-at-a-time. The pod can't run elsewhere, since its disk is local, so it waits until the host is uncordoned. Pushes reach quorum on the other replicas meanwhile.

## Upgrading

```sh
kubectl apply --server-side -f deploy/helm/gitdb/crds/   # Helm doesn't upgrade CRDs
helm upgrade gitdb deploy/helm/gitdb -n gitdb --reuse-values --set image.tag=0.2.0
```

With `orderedRollout` (the default) this follows [the upgrade order](nodes-and-routers.md#upgrading):

1. **Migrations** run in the pre-upgrade hook. If they fail, nothing rolls.
2. **The reconciler** rolls at once, one pod at a time.
3. **Nodes** roll when the reconciler's Deployment has rolled out at the new version, one at a time: the operator deletes one outdated pod, waits for its replacement to be ready, and goes on only while every node is ready and no repo is below quorum. The `Rolling` condition says what it is waiting for.
4. **Routers** roll last. Helm leaves their Deployment paused; the operator unpauses it when every node runs the version. Each router drains as it goes.

Don't use `helm upgrade --wait`: it waits for the paused router Deployment, which only rolls after the nodes. Watch `kubectl get nodeset` and `kubectl rollout status deployment/gitdb-router` instead.

`orderedRollout=false` rolls everything at once. That is safe only for a release that says its routers and nodes don't depend on each other's changes.

## Images

Every release image is built for linux/amd64 and linux/arm64, in two variants, by `scripts/images.sh`:

- **standard**, and **`-fips`**: built with `GOFIPS140=v1.0.0`, Go's FIPS 140-3 module v1.0.0 (CMVP certificate #5247), with FIPS mode on by default (`GODEBUG=fips140=on`). GitDB uses only Go's standard crypto for its own encryption ([design §11.8](../design.md)), so the variant has no second code path. The SSH server's key exchange and ciphers come from `golang.org/x/crypto`, which is outside the module.
- Each carries an SPDX SBOM and SLSA provenance as attestations, and is signed with cosign (keyless, from the release workflow's identity, unless a key is configured).

Verify before deploying:

```sh
cosign verify ghcr.io/hyperspike/gitdb-node:0.2.0 \
  --certificate-identity-regexp '^https://github.com/hyperspike/gitdb/.github/workflows/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
docker buildx imagetools inspect ghcr.io/hyperspike/gitdb-node:0.2.0 --format '{{ json .SBOM }}'
```

Enforce it at admission too (Kyverno's `verifyImages` or the Sigstore policy controller), which also pins each pod to the digest that verified.

## Values worth knowing

| Value | Default | |
|---|---|---|
| `env` | `{}` | `GITDB_*` settings for every service, e.g. `{WRITE_QUORUM: "2"}` |
| `env.PROFILE` | unset | `single-node` for one node ([single-node mode](#single-node-mode)) |
| `nodes.storage.storageClassName` | `local-nvme` | Local PVs; the operator's lost-host detection reads their node affinity |
| `nodes.replaceAfter` | unset | Replace a node whose pod can't be scheduled this long |
| `nodes.affinity` | one node per host | Keep it required where you can. With fewer hosts than nodes, some repos must keep two replicas on one host, and losing it can lose pushes only they had acknowledged (the K1 rehearsal did exactly this); GitDBReposMisplaced says so. The reconciler spreads replicas over hosts and zones, and moves them once there is room |
| `router.drainDelay`, `router.drainTimeout` | 10s, 2m | Must fit in `router.terminationGracePeriodSeconds` (150) |
| `postgres.auth` | `cert` | `passfile` reads `pgpass` from each service's Secret (nodes always use certificates) |
| `operator.manageNodeLogins` | `true` | Off before PostgreSQL 16 or with a managed database that provisions logins |
| `operator.enabled` | `true` | Off when an operator installed through OLM runs every GitDB cluster; install with `--skip-crds` ([gitdb-operator](../operator.md#installing-with-olm)) |
| `operator.namespaced` | `true` | Watch the release's namespace (a Role); `false` watches every namespace (a ClusterRole) |
| `networkPolicy.metricsFrom` | the `monitoring` namespace | Who may scrape :9090 |
| `podMonitor.enabled` | `false` | A Prometheus Operator PodMonitor; the alert rules are in [deploy/monitoring](../../deploy/monitoring) |

## Rehearsal

`scripts/k8s-chart.sh up|test|down` (`make k8s-chart`) installs the chart on minikube with Cilium, cert-manager, local-path-provisioner and a PostgreSQL that authenticates by certificate, using the `-fips` images. `test` scales the nodes up, retires one, upgrades, and deletes a node's disk, each under push and clone load, and checks that no acknowledged push was lost. Results: [results/k1-2026-12-14-minikube.md](../results/k1-2026-12-14-minikube.md).
