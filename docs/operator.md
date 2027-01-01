# gitdb-operator

gitdb-operator runs GitDB's storage nodes on Kubernetes. Each GitDB cluster's nodes are one
`NodeSet`, and the operator takes them through their whole life: it adds nodes, drains and
retires them, replaces lost ones, and rolls upgrades in order. The routers and the reconciler
are ordinary Deployments, which the [Helm chart](installation.md) installs.
[Kubernetes](ops/kubernetes.md) covers why the nodes need an operator rather than a
StatefulSet.

There are three ways to run the operator:

| | Runs | Watches | Logs in to PostgreSQL with |
|---|---|---|---|
| **The Helm chart** (the default) | one operator per GitDB release | the release's namespace | its own `pg.dsn`, and the NodeSet's login |
| **OLM** | one operator for the Kubernetes cluster | every namespace, or those its OperatorGroup targets | each NodeSet's `spec.postgres.operatorLogin` |
| **kustomize** (`config/default`) | one operator for the Kubernetes cluster | every namespace | each NodeSet's `spec.postgres.operatorLogin` |

## What a NodeSet does

- **Adding a node.** The operator picks a new id, `<NodeSet>-<serial>`. It never reuses one,
  even after a node's disk is deleted, because PostgreSQL still knows every id. The node then
  gets:
  - a PostgreSQL login `node_<id>`;
  - two cert-manager `Certificate`s, one for mTLS and one for PostgreSQL;
  - a disk (a PVC, with no owner, so deleting the NodeSet keeps the data);
  - a pod.

  The node registers itself on its first heartbeat.
- **Retiring a node** happens when `spec.replicas` is lowered (the newest node goes first) or
  when the node is listed in `spec.retire`. The operator runs `node drain`, and the node keeps
  serving until PostgreSQL shows no replica left on it. Then the operator removes its pod, marks
  it dead, disables its login, and deletes its certificates and its disk. If the set is short
  of nodes, a replacement starts at once.
- **Replacing a lost node.** A node is lost when any of these happens:
  - the reconciler declared it dead;
  - its disk's PersistentVolume is deleted, or the Kubernetes Node that disk is pinned to is;
  - its pod has been unschedulable for `spec.replaceAfter`.

  The operator marks a lost node dead and removes it. The reconciler re-replicates its
  repositories, and a new node takes its place.
- **Rolling an upgrade.** A change to `spec.version` or to the pod spec replaces one node's pod
  at a time. It waits until the reconciler's Deployment (`spec.gates.before`) has rolled out at
  the new version, and it replaces a pod only while every node is ready and no repository is
  below `spec.gates.quorum`. The routers' Deployments (`spec.gates.after`) stay paused until
  every node runs the version. Then the operator unpauses them.

[Node lifecycle](ops/kubernetes.md#node-lifecycle) says how to do each of these day to day.

## Installing with the Helm chart

The chart runs the operator by default, one per release, watching the release's namespace.
[Installation](installation.md) covers that. You don't need anything else.

`operator.namespaced=false` makes the chart's operator watch every namespace, with a
ClusterRole instead of a Role. Use that only if you don't install the operator through OLM.

## Installing with OLM

Each release publishes an [Operator Lifecycle Manager](https://olm.operatorframework.io)
bundle, `ghcr.io/hyperspike/gitdb-operator-bundle:<version>`. It also publishes a catalog of
every release's bundle, `ghcr.io/hyperspike/gitdb-operator-catalog`, whose `stable` channel
upgrades from each release to the next. The bundle and the catalog are signed like the images
([Verifying releases](signing.md)).

OLM runs one operator for the whole Kubernetes cluster. That operator serves the NodeSets of
every GitDB cluster, and each NodeSet names the Secret it logs in to PostgreSQL with
([below](#the-operators-postgresql-login)). Install cert-manager first. The bundle declares no
dependencies, because OLM v1 accepts none.

### OLM v0 (OpenShift, and `operator-sdk olm install`)

```yaml
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: gitdb-operator
  namespace: olm                # openshift-marketplace on OpenShift
spec:
  sourceType: grpc
  image: ghcr.io/hyperspike/gitdb-operator-catalog:latest
  displayName: gitdb-operator
  updateStrategy:
    registryPoll: {interval: 1h}
---
apiVersion: v1
kind: Namespace
metadata:
  name: gitdb-operator-system
---
# No targetNamespaces: the operator watches every namespace. List some to restrict it.
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: gitdb-operator
  namespace: gitdb-operator-system
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: gitdb-operator
  namespace: gitdb-operator-system
spec:
  name: gitdb-operator
  channel: stable
  source: gitdb-operator
  sourceNamespace: olm          # openshift-marketplace on OpenShift
```

```sh
kubectl -n gitdb-operator-system get csv
```

Every install mode works: all namespaces, the operator's own, one other, or several. The
OperatorGroup's target namespaces become the operator's `GITDB_NAMESPACE`.

### OLM v1 (operator-controller)

```yaml
apiVersion: olm.operatorframework.io/v1
kind: ClusterCatalog
metadata:
  name: gitdb-operator
spec:
  source:
    type: Image
    image:
      ref: ghcr.io/hyperspike/gitdb-operator-catalog:latest
      pollIntervalMinutes: 60
---
apiVersion: olm.operatorframework.io/v1
kind: ClusterExtension
metadata:
  name: gitdb-operator
spec:
  namespace: gitdb-operator-system
  source:
    sourceType: Catalog
    catalog:
      packageName: gitdb-operator
      channels: [stable]
```

OLM v1 installs the operator for all namespaces. It checks each upgrade's CRD against the one
installed and refuses one that would break existing NodeSets.

To try a bundle without a catalog, for a release candidate say, run
`operator-sdk run bundle ghcr.io/hyperspike/gitdb-operator-bundle:0.3.0-rc.1`.

### The rest of GitDB

Install the chart with its operator off, and without its CRDs, which OLM owns:

```sh
helm install gitdb gitdb/gitdb --namespace gitdb --skip-crds \
  --set operator.enabled=false \
  ...the values in installation.md
```

The chart still makes the NodeSet, the operator's PostgreSQL login and the gates. The OLM
operator finds the NodeSet in the release's namespace and runs it.

## Installing with kustomize

`config/default` is the operator on its own, with its CRD, in the `gitdb-operator-system`
namespace. It runs two replicas with leader election:

```sh
kubectl apply --server-side -k 'https://github.com/hyperspike/gitdb/config/default?ref=v0.3.0'
```

Change the image tag to the release with a kustomization of your own. The checked-in
`config/manager` runs `ghcr.io/hyperspike/gitdb-operator:latest`. Install the rest of GitDB as
[with OLM](#the-rest-of-gitdb).

## The operator's PostgreSQL login

The operator logs in to each GitDB cluster's PostgreSQL as `gitdb_operator` (migration 0022).
That login reads node and replica counts, changes node states and manages the `node_<id>`
logins. It never sees a repository's name or a ref. `spec.postgres.operatorLogin.secretName`
names a Secret, in the NodeSet's namespace, holding one of these:

| Keys | Login |
|---|---|
| `tls.crt`, `tls.key` | a client certificate with CN `gitdb_operator`, as a cert-manager `Certificate` writes it |
| `password` | a password |
| `pgpass` | a passfile, with a line for the first of `spec.postgres.hosts` |

It also needs `ca.crt`, the CA that signed PostgreSQL's server certificate, unless
`spec.postgres.rootCA` names another Secret's key. The connection is always `verify-full`,
whatever `spec.postgres.params` says, and `sslcert`, `sslkey`, `sslrootcert`, `passfile` and
`password` there are ignored. `spec.postgres.operatorLogin.user` changes the login's name.

The chart makes this Secret, or names `secrets.operator` with `postgres.auth=passfile`. By hand:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: gitdb-operator-pg
  namespace: gitdb
spec:
  secretName: gitdb-operator-pg
  commonName: gitdb_operator
  usages: [client auth, digital signature]
  privateKey: {algorithm: ECDSA, size: 256, rotationPolicy: Always}
  issuerRef: {name: gitdb-ca, kind: Issuer}
```

The operator reads the Secret on every pass and reconnects when it changes, so a renewed
certificate is used within `resync`. It reads only the Secret a NodeSet names. It can `get`
Secrets but not list or watch them, and it caches none. Anyone who can create a NodeSet in a
namespace can point the operator at a Secret in that namespace. The operator uses the Secret
only to log in and never copies it anywhere, but keep NodeSet creation to people who could
read that namespace's Secrets anyway.

If a NodeSet names no login, the operator uses its own `pg.dsn`. The chart's operator has one,
so a NodeSet whose CRD predates `operatorLogin` (Helm doesn't upgrade CRDs) keeps working. If
there is neither, `DatabaseReachable` is False with reason `NoCredentials`.

## The NodeSet

```sh
kubectl -n gitdb get nodeset -o wide     # or: kubectl get gns, kubectl get gitdb
NAME         DESIRED   READY   RETIRING   VERSION   AVAILABLE   ROLLING    AGE
gitdb-node   3         3       0          0.2.0     True        UpToDate   4d
```

### Spec

| Field | | |
|---|---|---|
| `replicas` | required | Active nodes to run. Lowering it drains the newest. `kubectl scale nodeset` works too |
| `version` | required | The release the pods run. A change rolls the nodes, in order |
| `image`, `imagePullPolicy`, `imagePullSecrets` | `image` required | gitdb-node's image, at `version` |
| `serviceName` | required | The headless Service that gives each pod `<id>.<service>.<namespace>.svc`, the address peers dial |
| `storage.size`, `storage.storageClassName` | `size` required | Each node's disk: local NVMe, in a `WaitForFirstConsumer` class |
| `postgres.hosts`, `postgres.database` | required | `host:port[,host:port…]`. With several hosts, the login follows a failover |
| `postgres.params` | | Extra DSN parameters, e.g. `connect_timeout=5` |
| `postgres.rootCA` | | A Secret key with PostgreSQL's CA; unset uses each login's `ca.crt` |
| `postgres.operatorLogin` | | [The operator's login](#the-operators-postgresql-login) |
| `certificates.issuer` | required | The cert-manager `Issuer` or `ClusterIssuer` for each node's certificates |
| `certificates.postgres` | | Another issuer for the PostgreSQL client certificates |
| `certificates.trustDomain`, `duration`, `renewBefore` | | SPIFFE trust domain (default `gitdb`) and certificate lifetimes |
| `sharedSecret` | | A Secret every node mounts at `/etc/gitdb/shared` |
| `env` | | `GITDB_*` settings for every node ([design §13](design.md)) |
| `retire` | | Node ids to drain and remove; up to 64, each of this set |
| `replaceAfter` | | Replace a node whose pod has been unschedulable this long |
| `gates.before`, `gates.after`, `gates.quorum` | | [Upgrade order](#what-a-nodeset-does): the reconciler's Deployment, the routers', and `write_quorum` (default 2) |
| `pod` | | Labels, annotations, resources, node selector, tolerations, affinity, priority class, service account and grace period (default 60s) for each pod |

The API server refuses a NodeSet whose name is longer than 52 characters, since its node ids
are pod hostnames. It also refuses a `retire` entry that isn't one of the set's own ids.

### Status and conditions

`status.nodes` lists every node with:

- its phase: `Active`, `Retiring` or `Lost`;
- its state in PostgreSQL;
- whether it is ready;
- its version, its replica count, and its host and zone.

The counts (`activeNodes`, `readyNodes`, `retiringNodes`, `updatedNodes`), `currentVersion`
and `belowQuorum` sum them up.

| Condition | True | False, and why |
|---|---|---|
| `Available` | at least `replicas` nodes are ready | `ReadyNodes`: how many are |
| `DatabaseReachable` | the operator read the set's PostgreSQL | `NoCredentials` (no login, or the Secret is missing or incomplete) or `Error`, with the error as the message |
| `Rolling` | a node's pod is being replaced (the reason is `Rolling`, the message the node) | `UpToDate`, or what a roll waits for: `NodeNotReady`, `WaitingForGate`, `BelowQuorum` |

The operator also records Events on the NodeSet for what it does: `NodeAdded`, `NodeRetiring`,
`NodeRemoved`, `NodeLost`, `NodeRolling` and `GateReleased`. When it can't reach the database
it records `NoCredentials` or `Error`:

```sh
kubectl -n gitdb events --for nodeset/gitdb-node
```

## Configuration

The operator takes its settings like every GitDB service, as `GITDB_<KEY>` environment
variables or `--<key>` flags:

| Setting | Default | |
|---|---|---|
| `GITDB_NAMESPACE` | every namespace | The namespaces to watch, comma-separated |
| `GITDB_LEADER_ELECTION` | `false` | Elect a leader through a Lease in the operator's namespace, for more than one replica |
| `GITDB_PG_DSN` | unset | The login for NodeSets without `operatorLogin` |
| `GITDB_MANAGE_NODE_LOGINS` | `true` | Create `node_<id>` logins, and disable retired ones. Turn it off before PostgreSQL 16, or with a managed database that provisions them |
| `GITDB_RESYNC` | `15s` | How often each NodeSet is looked at when nothing in Kubernetes changes. PostgreSQL sends no events, so drains finishing and quorum are seen this often |
| `GITDB_CONCURRENCY` | `1` | How many NodeSets are reconciled at once. One NodeSet is never reconciled twice at once |
| `GITDB_HEARTBEAT_TTL` | design §13's | A node whose heartbeat is older doesn't count towards quorum |

## Permissions

The operator's permissions come from the `+kubebuilder:rbac` markers on its reconciler.
`make manifests` writes them to `config/rbac/role.yaml`, and the chart and the OLM bundle use
that file:

- NodeSets and their status: read, update.
- Pods and PVCs: create, delete, patch, watch. The cache holds only those labelled
  `app.kubernetes.io/managed-by=gitdb-operator`.
- cert-manager `Certificate`s: create, update, delete.
- Secrets: `get` only the login a NodeSet names, and `delete` a retired node's certificate
  Secrets. No list or watch.
- Deployments: read, and patch to unpause a gated one.
- Nodes (metadata only) and PersistentVolumes: read, to tell when a node's host or disk is gone.
- Events (`events.k8s.io`): create. Leases, in its own namespace, for leader election.

`config/rbac` also has `gitdb-nodeset-admin`, `-editor` and `-viewer` ClusterRoles, which
aggregate into the cluster's `admin`, `edit` and `view`. So whoever can edit a namespace can
edit its NodeSets.

## Metrics

The operator serves `/metrics`, `/livez` and `/readyz` on `:9090`, like every GitDB service.
`/metrics` has controller-runtime's metrics besides GitDB's own:

- `controller_runtime_reconcile_total{controller="nodeset",result=…}`
- `controller_runtime_reconcile_errors_total`
- `controller_runtime_reconcile_time_seconds`
- `workqueue_*`

The chart's NetworkPolicy lets `networkPolicy.metricsFrom` scrape it.

## Upgrading

- **Through OLM**, the catalog's channel upgrades the operator and its CRD together.
- **Through Helm**, upgrading the chart upgrades the operator but never the CRD, because Helm
  leaves `crds/` alone after the first install. Apply the release's CRD first:

  ```sh
  helm pull gitdb/gitdb --version 0.3.0 --untar
  kubectl apply --server-side -f gitdb/crds/
  helm upgrade gitdb gitdb/gitdb --namespace gitdb --reuse-values --version 0.3.0
  ```

  A CRD that is too old drops fields the new chart sets, such as `operatorLogin`, and the
  chart's operator falls back to its own `pg.dsn`.

The API server ratchets validation, so new rules don't fail NodeSets that were valid and
haven't changed.

## Troubleshooting

- **`DatabaseReachable` is False, `NoCredentials`.** The message says what is missing: no
  `operatorLogin` and no `pg.dsn`, a Secret that isn't there, or one without the keys
  [above](#the-operators-postgresql-login). With the chart, check that the
  `<release>-operator-pg` Certificate is Ready.
- **`DatabaseReachable` is False, `Error`.** The operator couldn't connect or query. Look at
  the message and at PostgreSQL's log for `gitdb_operator`. Is the login in `pg_hba`, and does
  its certificate's CA match?
- **`Rolling` waits on `WaitingForGate`.** The reconciler's Deployment hasn't rolled out at the
  version yet, or its pod template doesn't carry `gitdb.hyperspike.io/version`.
- **`Rolling` waits on `BelowQuorum`.** Some repositories have fewer healthy replicas than
  `gates.quorum`. The nodes roll once healing catches up
  ([GitDBReposBelowQuorum](ops/runbooks.md)).
- **A node stays `Retiring`.** It still holds replicas. A drain needs somewhere for them to go,
  so with fewer active nodes than `replication_factor` it waits.

## Development

gitdb-operator follows [kubebuilder](https://book.kubebuilder.io)'s go/v4 conventions, in
GitDB's monorepo layout:

| | |
|---|---|
| `internal/operator/api/v1alpha1` | The NodeSet API (`api/` is the public client module): types with `+kubebuilder` validation and CEL markers, `groupversion_info.go` |
| `internal/operator` | The reconciler, its RBAC markers and watches; per-NodeSet PostgreSQL logins (`databases.go`) |
| `internal/app/operator.go`, `cmd/gitdb-operator` | The manager: label-filtered caches, Secrets read uncached, leader election, controller-runtime's metrics on GitDB's `/metrics` |
| `config/` | kustomize: `crd`, `rbac`, `manager`, `default`, `samples`, `scorecard`, and `manifests` (the CSV's base) |
| `PROJECT` | What operator-sdk's bundle tooling reads |

```sh
make manifests      # the CRD, deepcopy and RBAC, into config/ and the chart (chart-check fails if stale)
make test           # unit tests, with a fake client
make test-envtest   # the CRD's validation and the controller against a real API server
make k8s-chart      # the chart and operator on minikube, under load (scripts/k8s-chart.sh)
make bundle VERSION=v0.3.0-dev OPERATOR_IMG=…   # the OLM bundle in dist/bundle, validated
```

A cluster to try it on by hand: `make minikube` starts a 3-node minikube (profile `gitdb`; kvm2,
cri-o and Cilium on Linux, with the Gateway API, the registry addon and PVCs writable by the
nodes' UID) and installs nothing of GitDB's. Push images through `make registry-proxy` to
`localhost:5000/<image>`, which the pods pull by that name; `make tunnel` reaches LoadBalancer
Services. After `minikube stop`, `make minikube` again starts it at the right Kubernetes version
and lets the nodes pull from the registry; `make minikube-destroy` deletes it.

Where it departs from the scaffold, and why:

- **Metrics.** They are served on GitDB's own `/metrics` (`:9090`, plain HTTP), like every
  GitDB service, and restricted by NetworkPolicy. controller-runtime's authenticated metrics
  server isn't used.
- **No webhooks.** Validation is in the CRD, as schema and CEL rules.
- **The PostgreSQL connection is per NodeSet**, not per process, so one operator can run many
  GitDB clusters.
