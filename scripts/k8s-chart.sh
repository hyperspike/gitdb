#!/usr/bin/env bash
# The Helm chart and gitdb-operator (M4.K1), rehearsed on minikube.
#
#   scripts/k8s-chart.sh up     start the cluster and its dependencies, build the images
#                               (the FIPS variant), and install the chart at OLD_VERSION
#   scripts/k8s-chart.sh images   rebuild and load the images only
#   scripts/k8s-chart.sh release  install the chart only (after a chart or image fix)
#   scripts/k8s-chart.sh test   the node lifecycle under load; report
#   scripts/k8s-chart.sh down   delete the cluster
#
# The cluster: minikube (HOSTS hosts, containerd, Cilium as CNI so the NetworkPolicies are
# enforced), cert-manager with a CA Issuer for the cluster CA, local-path-provisioner for node
# disks (local PVs pinned to a host, as local NVMe would be), and a single PostgreSQL 17 with
# TLS and certificate logins, migrated by the chart's hook as a migrator that isn't a superuser.
#
# `test` runs each step under TestGameDayLoad (pushers on linear branches, cloners), in a pod
# inside the cluster, through the router Service:
#   1. scale: nodes 3 -> 4; the new node registers and takes new replicas.
#   2. retire: spec.retire one node; its replicas move, it is removed, nothing is lost.
#   3. upgrade: helm upgrade to NEW_VERSION; the reconciler rolls, then the nodes one at a
#      time, then the routers, which the operator unpauses last.
#   4. lost: delete one node's disk (its PersistentVolume) and the node with it; the operator
#      marks the node dead and replaces it, and the reconciler re-replicates its repos. Not a
#      whole host: with two hosts, every host runs two nodes, and losing two replicas of a
#      repo at once loses what only they had acknowledged (write quorum 2). Deleting a host
#      (`minikube node delete`) works the same way for the operator; see the K1 results.
#
# STEPS="lost" (space-separated) runs only those steps, for iterating; scale, retire and
# upgrade expect the ones before them to have run.
# A step passes when the load's check passes (no acknowledged push lost, every repo clones and
# passes fsck) and the cluster ends in the expected shape. The report goes to K1_REPORT.
set -euo pipefail
cd "$(dirname "$0")/.."

PROFILE=${PROFILE:-gitdb-k1}
HOSTS=${HOSTS:-3}
MEMORY=${MEMORY:-3400m} # per host; the control plane also runs PostgreSQL and the load
CPUS=${CPUS:-4}
NS=gitdb
REL=gitdb
OLD_VERSION=${OLD_VERSION:-0.1.0}
NEW_VERSION=${NEW_VERSION:-0.1.1}
CERT_MANAGER_VERSION=${CERT_MANAGER_VERSION:-v1.21.3}
LOCAL_PATH_VERSION=${LOCAL_PATH_VERSION:-v0.0.39}
LOAD=${K1_LOAD:-2m}
REPORT=${K1_REPORT:-}
REG=gitdb.local
FIPS=${FIPS:-1}
SUFFIX=$([ "$FIPS" = 1 ] && echo -fips || true)

log() { printf '%s  %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
k() { kubectl --context "$PROFILE" "$@"; }
kn() { k -n "$NS" "$@"; }

values() {
	cat <<EOF
image: {registry: $REG, tag: "$1", fips: $([ "$FIPS" = 1 ] && echo true || echo false), pullPolicy: Never}
postgres: {hosts: "postgres.$NS.svc:5432", database: gitdb}
router:
  replicas: 2
  drainDelay: 4s
  drainTimeout: 30s
  terminationGracePeriodSeconds: 45
  https: {dnsNames: [$REL-router, $REL-router.$NS.svc]}
  service: {type: ClusterIP, httpsPort: 443, sshPort: 22}
reconciler: {replicas: 2}
nodes:
  replicas: ${2:-3}
  storage: {storageClassName: local-path, size: 2Gi}
  # Soft spread: the rehearsal has fewer hosts than a scale-up plus a replacement needs.
  affinity:
    podAntiAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
      - weight: 100
        podAffinityTerm:
          topologyKey: kubernetes.io/hostname
          labelSelector: {matchLabels: {app.kubernetes.io/name: gitdb-node}}
  retire: [${3:-}]
operator: {resync: 5s}
env: {HEAL_AFTER: 5s, HEARTBEAT_TTL: 15s}
networkPolicy: {metricsFrom: []}
EOF
}

install() { # install|upgrade version [replicas] [retire]
	local verb=$1 v=$2
	values "$v" "${3:-3}" "${4:-}" >"$tmp/values.yaml"
	helm --kube-context "$PROFILE" "$verb" "$REL" deploy/helm/gitdb -n "$NS" -f "$tmp/values.yaml" --timeout 5m
}

build_images() {
	local t
	for t in router node reconciler admin operator; do
		log "image gitdb-$t$SUFFIX"
		docker buildx build -q --target "$t" --build-arg GOFIPS140="$([ "$FIPS" = 1 ] && echo v1.0.0 || true)" \
			--build-arg VERSION="$OLD_VERSION$SUFFIX" -t "$REG/gitdb-$t:$OLD_VERSION$SUFFIX" --load . >/dev/null
		docker tag "$REG/gitdb-$t:$OLD_VERSION$SUFFIX" "$REG/gitdb-$t:$NEW_VERSION$SUFFIX"
		minikube -p "$PROFILE" image load "$REG/gitdb-$t:$OLD_VERSION$SUFFIX" "$REG/gitdb-$t:$NEW_VERSION$SUFFIX"
	done
	log "image gitdb-e2e"
	docker buildx build -q --target e2e-git-node -t "$REG/gitdb-e2e:dev" --load . >/dev/null
	minikube -p "$PROFILE" image load "$REG/gitdb-e2e:dev"
}

postgres() {
	kn apply -f - <<EOF
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: postgres-tls}
spec:
  secretName: postgres-tls
  dnsNames: [postgres, postgres.$NS.svc]
  usages: [server auth, digital signature]
  privateKey: {algorithm: ECDSA, size: 256}
  issuerRef: {name: gitdb-ca, kind: Issuer}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: postgres-conf}
data:
  pg_hba.conf: |
    local all all trust
    hostssl all postgres all scram-sha-256
    hostssl all gitdb_migrator all scram-sha-256
    hostssl all all all cert
  init.sql: |
    CREATE ROLE gitdb_migrator LOGIN BYPASSRLS CREATEROLE PASSWORD 'k1';
    CREATE DATABASE gitdb OWNER gitdb_migrator;
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec:
  selector: {app: postgres}
  ports: [{port: 5432}]
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: postgres}
spec:
  serviceName: postgres
  selector: {matchLabels: {app: postgres}}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      # The control plane: the lost step deletes another host, and with it a local volume.
      nodeSelector: {kubernetes.io/hostname: $PROFILE}
      securityContext: {fsGroup: 70}
      containers:
      - name: postgres
        image: postgres:17-alpine
        args: [-c, ssl=on, -c, ssl_cert_file=/tls/tls.crt, -c, ssl_key_file=/tls/tls.key,
               -c, ssl_ca_file=/tls/ca.crt, -c, hba_file=/etc/pg/pg_hba.conf, -c, max_connections=300]
        env:
        - {name: POSTGRES_PASSWORD, value: k1}
        ports: [{containerPort: 5432}]
        readinessProbe: {exec: {command: [pg_isready, -U, postgres]}, periodSeconds: 2}
        volumeMounts:
        - {name: tls, mountPath: /tls}
        - {name: conf, mountPath: /etc/pg}
        - {name: init, mountPath: /docker-entrypoint-initdb.d}
      volumes:
      - name: tls
        secret: {secretName: postgres-tls, defaultMode: 0640}
      - name: conf
        configMap: {name: postgres-conf, items: [{key: pg_hba.conf, path: pg_hba.conf}]}
      - name: init
        configMap: {name: postgres-conf, items: [{key: init.sql, path: init.sql}]}
EOF
	kn rollout status statefulset/postgres --timeout 3m
}

secrets() {
	local d=$tmp/secrets
	mkdir -p "$d"
	ssh-keygen -q -t ed25519 -N '' -C gitdb-k1 -f "$d/ssh_host_ed25519_key"
	ssh-keygen -q -t ecdsa -N '' -C gitdb-k1 -f "$d/ssh_host_ecdsa_key"
	printf 'v1 %s\n' "$(openssl rand -base64 32)" >"$d/platform.kek"
	openssl rand 32 >"$d/secret-finding.key"
	kn create secret generic gitdb-router --from-file="$d/ssh_host_ed25519_key" \
		--from-file="$d/ssh_host_ecdsa_key" --from-file="$d/platform.kek"
	kn create secret generic gitdb-reconciler --from-file="$d/platform.kek"
	kn create secret generic gitdb-node --from-file="$d/secret-finding.key"
	kn create secret generic gitdb-migrator \
		--from-literal=dsn="postgres://gitdb_migrator:k1@postgres.$NS.svc:5432/gitdb?sslmode=require"
	kn create configmap gitdb-e2e-hostkeys --from-file="$d/ssh_host_ed25519_key.pub" --from-file="$d/ssh_host_ecdsa_key.pub"
}

up() {
	log "minikube $PROFILE: $HOSTS hosts, Cilium"
	minikube start -p "$PROFILE" --nodes "$HOSTS" --memory "$MEMORY" --cpus "$CPUS" \
		--container-runtime containerd --cni cilium --wait all >/dev/null
	log "cert-manager $CERT_MANAGER_VERSION, local-path-provisioner $LOCAL_PATH_VERSION"
	helm repo add jetstack https://charts.jetstack.io >/dev/null 2>&1 || true
	helm --kube-context "$PROFILE" upgrade --install cert-manager jetstack/cert-manager -n cert-manager \
		--create-namespace --version "$CERT_MANAGER_VERSION" --set crds.enabled=true --wait >/dev/null
	k apply -f "https://raw.githubusercontent.com/rancher/local-path-provisioner/$LOCAL_PATH_VERSION/deploy/local-path-storage.yaml" >/dev/null
	# On the control plane, which the lost step never deletes (it would come back elsewhere
	# only if that host can pull its image).
	k -n local-path-storage patch deploy local-path-provisioner --type merge \
		-p "{\"spec\":{\"template\":{\"spec\":{\"nodeSelector\":{\"kubernetes.io/hostname\":\"$PROFILE\"}}}}}" >/dev/null
	k create namespace "$NS" --dry-run=client -o yaml | k apply -f - >/dev/null
	log "cluster CA"
	kn apply -f - <<EOF
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: selfsigned}
spec: {selfSigned: {}}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: gitdb-ca}
spec:
  isCA: true
  commonName: gitdb-k1-ca
  secretName: gitdb-ca
  privateKey: {algorithm: ECDSA, size: 256}
  issuerRef: {name: selfsigned, kind: Issuer}
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: gitdb-ca}
spec: {ca: {secretName: gitdb-ca}}
EOF
	kn wait --for=condition=Ready certificate/gitdb-ca --timeout 2m >/dev/null
	log "PostgreSQL"
	postgres
	secrets
	build_images
	release
}

# release installs the chart on a cluster up has prepared (rerun it alone after a chart fix).
release() {
	log "helm install $OLD_VERSION$SUFFIX"
	install install "$OLD_VERSION"
	wait_shape 3 "$OLD_VERSION$SUFFIX"
	# The reconciler's standby-lag metrics need it (as compose's bootstrap does).
	kn exec postgres-0 -- psql -qU postgres -c 'GRANT pg_read_all_stats TO gitdb_reconciler'
	log "up"
}

# wait_shape waits until the NodeSet has n ready nodes at version v and none retiring, and the
# routers run v.
wait_shape() {
	local n=$1 v=$2 start=$SECONDS
	until [ "$(kn get nodeset $REL-node -o jsonpath='{.status.readyNodes}/{.status.retiringNodes}/{.status.currentVersion}' 2>/dev/null)" = "$n/0/$v" ] &&
		[[ "$(kn get deploy $REL-router -o jsonpath='{.spec.paused}/{.status.updatedReplicas}/{.status.availableReplicas}/{.spec.template.metadata.annotations.gitdb\.hyperspike\.io/version}' 2>/dev/null)" =~ ^(false)?/2/2/$v$ ]]; do
		if ((SECONDS - start > 300)); then
			log "timed out waiting for $n nodes at $v"
			kn get nodeset,pods -o wide >&2
			return 1
		fi
		sleep 3
	done
}

# load starts TestGameDayLoad for $LOAD in a pod; finish_load waits and prints its result.
load() {
	kn delete pod k1-load --ignore-not-found --wait >/dev/null
	kn apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: k1-load, labels: {app: k1-load}}
spec:
  restartPolicy: Never
  nodeSelector: {kubernetes.io/hostname: $PROFILE} # survives the lost step
  containers:
  - name: load
    image: $REG/gitdb-e2e:dev
    imagePullPolicy: Never
    args: [-test.run, TestGameDayLoad, -test.v]
    env:
    - {name: GITDB_E2E_GAMEDAY, value: "$1"}
    - {name: GITDB_E2E_URL, value: "https://$REL-router.$NS.svc"}
    - {name: GITDB_E2E_SSH, value: "$REL-router.$NS.svc:22"}
    - {name: GITDB_E2E_SSH_HOSTKEYS, value: "/hostkeys/ssh_host_ed25519_key.pub,/hostkeys/ssh_host_ecdsa_key.pub"}
    - {name: GITDB_E2E_TRANSPORTS, value: "https,ssh"}
    - {name: GITDB_E2E_DSN, value: "postgres://postgres:k1@postgres.$NS.svc:5432/gitdb?sslmode=require"}
    - {name: GITDB_E2E_CA, value: /ca/ca.crt}
    - {name: GITDB_E2E_CLIENTS, value: git}
    - {name: GITDB_E2E_GAMEDAY_REPOS, value: "4"}
    volumeMounts:
    - {name: ca, mountPath: /ca}
    - {name: hostkeys, mountPath: /hostkeys}
  volumes:
  - name: ca
    secret: {secretName: gitdb-ca, items: [{key: ca.crt, path: ca.crt}]}
  - name: hostkeys
    configMap: {name: gitdb-e2e-hostkeys}
EOF
	kn wait --for=condition=Ready pod/k1-load --timeout 2m >/dev/null || true
	# Disrupt nothing until its repos exist: setup isn't retried, a step's load is.
	local start=$SECONDS
	until grep -q '^GAMEDAY_ORG ' <<<"$(kn logs k1-load 2>/dev/null)"; do
		if ((SECONDS - start > 120)) || [ "$(kn get pod k1-load -o jsonpath='{.status.phase}')" = Failed ]; then
			log "load never started:"
			kn logs k1-load 2>&1 | tail -5 >&2
			break
		fi
		sleep 1
	done
}

finish_load() { # step name
	local start=$SECONDS phase
	while phase=$(kn get pod k1-load -o jsonpath='{.status.phase}' 2>/dev/null) &&
		[ "$phase" != Succeeded ] && [ "$phase" != Failed ] && ((SECONDS - start < 600)); do
		sleep 2
	done
	kn logs k1-load >"$out/$1.log" 2>&1 || true
	local res
	res=$(sed -n 's/^GAMEDAY_RESULT //p' "$out/$1.log")
	[ -n "$res" ] || res='{"failed":true,"error":"no result"}'
	echo "$res"
}

# watch_pods records every second which version each GitDB pod runs and whether it is ready.
watch_pods() {
	while :; do
		kn get pods -l app.kubernetes.io/part-of=gitdb -o \
			jsonpath='{range .items[*]}{.metadata.labels.app\.kubernetes\.io/name} {.metadata.name} {.metadata.annotations.gitdb\.hyperspike\.io/version} {.status.containerStatuses[0].ready}{"\n"}{end}' |
			sed "s/^/$(date +%s) /" || true
		sleep 1
	done
}

step() { # name description
	log "step $1: $2"
	printf '\n## %s\n\n%s\n\n' "$1" "$2" >>"$report"
}

result() { # step json [extra]
	local ok
	ok=$(grep -q '"failed":false' <<<"$2" && echo pass || echo FAIL)
	[ "$ok" = pass ] || failed=1
	printf -- '- Load: `%s`\n- Result: **%s**%s\n' "$2" "$ok" "${3:+ — $3}" >>"$report"
	log "step $1: $ok $2"
}

nodestatus() { kn get nodeset $REL-node -o jsonpath='{range .status.nodes[*]}{.id}:{.phase}:{.state}:{.replicas}@{.host} {end}'; }

# want says whether STEPS (default: every step) includes step $1.
want() { [ -z "${STEPS:-}" ] || [[ " $STEPS " == *" $1 "* ]]; }

test_() {
	out=$(mktemp -d)
	report=${REPORT:-$out/report.md}
	failed=0
	printf '# K1 rehearsal on minikube (%s)\n\nImages: %s. Load per step: TestGameDayLoad for %s (4 repos x 2 pushers, 4 cloners, HTTPS and SSH).\n' \
		"$(date -u +%FT%TZ)" "$OLD_VERSION$SUFFIX -> $NEW_VERSION$SUFFIX" "$LOAD" >"$report"

	if want scale; then
	step scale "nodes.replicas 3 -> 4 under load."
	load "$LOAD"
	sleep 20
	install upgrade "$OLD_VERSION" 4
	wait_shape 4 "$OLD_VERSION$SUFFIX"
	res=$(finish_load scale)
	result scale "$res" "nodes: $(nodestatus)"
	fi

	if want retire; then
	step retire "spec.retire the oldest node under load: drained, replicas moved, removed; a replacement keeps 4."
	victim=$(kn get nodeset $REL-node -o jsonpath='{.status.nodes[0].id}')
	load "$LOAD"
	sleep 20
	install upgrade "$OLD_VERSION" 4 "$victim"
	t0=$SECONDS
	until ! kn get pvc "data-$victim" >/dev/null 2>&1; do
		((SECONDS - t0 < 300)) || { log "$victim never removed"; break; }
		sleep 3
	done
	took=$((SECONDS - t0))
	wait_shape 4 "$OLD_VERSION$SUFFIX"
	res=$(finish_load retire)
	state=$(kn exec postgres-0 -- psql -qtAU postgres -d gitdb -c "SELECT state || '/' || (SELECT count(*) FROM replicas WHERE node_id = '$victim') FROM nodes WHERE id = '$victim'")
	result retire "$res" "$victim removed after ${took}s, in PostgreSQL: $state (state/replicas); nodes: $(nodestatus)"
	fi

	if want upgrade; then
	step upgrade "helm upgrade $OLD_VERSION -> $NEW_VERSION under load: reconciler, then nodes one at a time, then routers."
	watch_pods >"$out/pods.log" &
	watcher=$!
	load "$LOAD"
	sleep 20
	install upgrade "$NEW_VERSION" 4 "$victim"
	wait_shape 4 "$NEW_VERSION$SUFFIX"
	kill "$watcher"
	res=$(finish_load upgrade)
	# The first moment each pod was ready at the new version, in seconds from the first one.
	order=$(awk -v v="$NEW_VERSION$SUFFIX" '$4 == v && $5 == "true" && !seen[$3]++ {if (!t0) t0 = $1; print $2, $3, $1 - t0}' "$out/pods.log")
	# Every reconciler before any node, every node before any router.
	ok=$(awk '{if (!($1 in first)) first[$1] = $3; last[$1] = $3}
		END {print (last["gitdb-reconciler"] <= first["gitdb-node"] && last["gitdb-node"] <= first["gitdb-router"]) ? "in order" : "OUT OF ORDER"}' <<<"$order")
	[ "$ok" = "in order" ] || failed=1
	printf -- '- Rollout (first ready at the new version, seconds after the first):\n\n```\n%s\n```\n- Order: **%s**\n' "$order" "$ok" >>"$report"
	result upgrade "$res"
	fi

	if want lost; then
	step lost "delete one node's disk (its PersistentVolume) under load: the operator marks the node dead and replaces it."
	lostnode=$(kn get nodeset $REL-node -o jsonpath='{.status.nodes[0].id}')
	pv=$(kn get pvc "data-$lostnode" -o jsonpath='{.spec.volumeName}')
	n=$(kn get nodeset $REL-node -o jsonpath='{.spec.replicas}')
	v=$(kn get nodeset $REL-node -o jsonpath='{.status.currentVersion}')
	load "$LOAD"
	sleep 20
	t0=$SECONDS
	# The disk dies under the node: the PV goes (past its protection finalizer) and the pod
	# with it, at once.
	k delete pv "$pv" --wait=false >/dev/null
	k patch pv "$pv" --type merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1 || true
	kn delete pod "$lostnode" --grace-period=0 --force >/dev/null 2>&1
	until [ "$(kn exec postgres-0 -- psql -qtAU postgres -d gitdb -c "SELECT state FROM nodes WHERE id = '$lostnode'")" = dead ]; do
		((SECONDS - t0 < 300)) || break
		sleep 2
	done
	dead=$((SECONDS - t0))
	wait_shape "$n" "$v" || true
	replaced=$((SECONDS - t0))
	res=$(finish_load lost)
	below=$(kn get nodeset $REL-node -o jsonpath='{.status.belowQuorum}')
	result lost "$res" "$lostnode's disk ($pv) deleted; dead after ${dead}s, $n ready nodes after ${replaced}s; repos below quorum now $below; nodes: $(nodestatus)"
	fi

	log "operator log: $out/operator.log"
	kn logs deploy/$REL-operator >"$out/operator.log" 2>&1 || true
	cat "$report"
	[ -z "$REPORT" ] || log "report: $REPORT"
	return "$failed"
}

down() { minikube delete -p "$PROFILE"; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
case "${1:-}" in
up) up ;;
release) release ;;
images) build_images ;;
test) test_ ;;
down) down ;;
*) echo "usage: $0 up|images|release|test|down" >&2 && exit 2 ;;
esac
