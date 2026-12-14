#!/usr/bin/env bash
# The Kubernetes front door (M4.D1; design §10.3), rehearsed on minikube with Cilium.
#
#   scripts/frontdoor-k8s.sh up     start the cluster, FRR, and the routers
#   scripts/frontdoor-k8s.sh test   drain and roll the routers under load; report
#   scripts/frontdoor-k8s.sh f27    kill a node under load (F27); report
#   scripts/frontdoor-k8s.sh down   delete the cluster and FRR
#
# The routers run in a minikube profile (docker driver, cri-o, no kube-proxy) with Cilium as
# CNI and kube-proxy replacement: Maglev, DSR, LB IPAM, and the BGP control plane. An FRR
# container stands in for the top-of-rack router: every node peers with it and announces the
# routers' VIP, and FRR spreads flows over them with ECMP. Clients reach the VIP through FRR,
# as they would through the data-centre fabric.
#
# Everything behind the routers is the compose cluster (make dev), which must be up: the
# minikube nodes join its network and the router pods reach PostgreSQL and the nodes through
# toxiproxy, as the compose router does.
#
# `test` runs TestFrontDoorDrain (long clones over HTTPS and SSH, small pushes) in a client
# container while it rolls the routers, deletes one, drains a node, and restarts Cilium. A
# single failed clone or push fails it: that is requirement 1, connection-preserving drain.
#
# `f27` is fault row F27 for this target: the node a share of the VIP's flows enters through
# dies without warning (docker kill), taking its routers with it. Connections through it fail
# and clients retry; the report measures how long new connections kept failing, and when the
# fabric, Kubernetes and Cilium each noticed. The node is started again at the end.
set -euo pipefail

cd "$(dirname "$0")/.."

PROFILE=${PROFILE:-gitdb-fd}
NET=${NET:-gitdb-fd}
SUBNET=${SUBNET:-10.62.0.0/16}
FRR_IP=${FRR_IP:-10.62.0.250}
CLIENT_IP=${CLIENT_IP:-10.62.0.240}
POOL=${POOL:-10.63.0.0/24}
FABRIC_ASN=${FABRIC_ASN:-64512}
CLUSTER_ASN=${CLUSTER_ASN:-64513}
NODES=${NODES:-2}
MEMORY=${MEMORY:-1800m}
K8S_VERSION=${K8S_VERSION:-1.37.3}
CILIUM_VERSION=${CILIUM_VERSION:-1.20.5}
COMPOSE_NET=${COMPOSE_NET:-gitdb_default}
LOAD=${FRONTDOOR_LOAD:-}
# What the client may download from the VIP, so a clone of FRONTDOOR_SIZE lasts long enough to
# be mid-transfer when its router drains: at 40mbit four clones of 64 MiB take about a minute.
RATE=${FRONTDOOR_RATE:-40mbit}
REPORT=${FRONTDOOR_REPORT:-}
FRR=$PROFILE-frr
CLIENT=$PROFILE-client
COMPOSE=(docker compose -f deploy/compose/docker-compose.yml)
CLIENT_ENV=()

log() { printf '%s  %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
k() { kubectl --context "$PROFILE" "$@"; }
nodes() { minikube node list -p "$PROFILE" | awk '{print $1}'; }
ip_on() { docker inspect -f "{{(index .NetworkSettings.Networks \"$2\").IPAddress}}" "$1"; }

# join_compose connects a minikube node to the compose network, so pods reach toxiproxy.
join_compose() {
	grep -qw "$1" <<<"$(docker network inspect "$COMPOSE_NET" -f '{{range .Containers}}{{.Name}} {{end}}')" ||
		docker network connect "$COMPOSE_NET" "$1"
}

cilium_install() {
	local chart
	chart=$(mktemp -d)
	helm repo add cilium https://helm.cilium.io/ >/dev/null 2>&1 || true
	helm repo update cilium >/dev/null
	helm pull cilium/cilium --version "$CILIUM_VERSION" --untar --untardir "$chart"
	helm template cilium "$chart/cilium" --namespace kube-system \
		--set operator.replicas=1 \
		--set kubeProxyReplacement=true \
		--set k8sServiceHost="$(minikube ip -p "$PROFILE")" \
		--set k8sServicePort=8443 \
		--set routingMode=native \
		--set autoDirectNodeRoutes=true \
		--set ipv4NativeRoutingCIDR=10.0.0.0/8 \
		--set ipam.operator.clusterPoolIPv4PodCIDRList=10.64.0.0/16 \
		--set loadBalancer.algorithm=maglev \
		--set loadBalancer.mode=dsr \
		--set loadBalancer.dsrDispatch=opt \
		--set bgpControlPlane.enabled=true \
		--set 'devices={eth0,eth1}' |
		k apply -f - >/dev/null
	rm -rf "$chart"
}

frr_up() {
	local dir
	dir=$(mktemp -d)
	cat >"$dir/daemons" <<-EOF
		bgpd=yes
		vtysh_enable=yes
		zebra_options="  -A 127.0.0.1 -s 90000000"
		bgpd_options="   -A 127.0.0.1"
	EOF
	# Dynamic neighbours: any node in the minikube subnet may peer. ECMP over every node that
	# announces the VIP, hashed on the 5-tuple (fib_multipath_hash_policy=1), so one client's
	# connections spread over the nodes as a fabric's would.
	cat >"$dir/frr.conf" <<-EOF
		frr defaults datacenter
		hostname fabric
		router bgp $FABRIC_ASN
		 bgp router-id $FRR_IP
		 no bgp ebgp-requires-policy
		 bgp bestpath as-path multipath-relax
		 neighbor CLUSTER peer-group
		 neighbor CLUSTER remote-as $CLUSTER_ASN
		 bgp listen range ${SUBNET} peer-group CLUSTER
		 address-family ipv4 unicast
		  maximum-paths 8
		 exit-address-family
	EOF
	docker rm -f "$FRR" >/dev/null 2>&1 || true
	docker run -d --name "$FRR" --network "$NET" --ip "$FRR_IP" --privileged \
		--sysctl net.ipv4.ip_forward=1 --sysctl net.ipv4.fib_multipath_hash_policy=1 \
		-v "$dir/daemons:/etc/frr/daemons:ro" -v "$dir/frr.conf:/etc/frr/frr.conf:ro" \
		quay.io/frrouting/frr:10.4.1 >/dev/null
}

bgp_config() {
	k apply -f - >/dev/null <<-EOF
		apiVersion: cilium.io/v2
		kind: CiliumLoadBalancerIPPool
		metadata: {name: frontdoor}
		spec:
		  allowFirstLastIPs: "No"
		  blocks: [{cidr: $POOL}]
		---
		apiVersion: cilium.io/v2
		kind: CiliumBGPClusterConfig
		metadata: {name: frontdoor}
		spec:
		  bgpInstances:
		  - name: gitdb
		    localASN: $CLUSTER_ASN
		    peers:
		    - name: fabric
		      peerASN: $FABRIC_ASN
		      peerAddress: $FRR_IP
		      peerConfigRef: {name: fabric}
		---
		apiVersion: cilium.io/v2
		kind: CiliumBGPPeerConfig
		metadata: {name: fabric}
		spec:
		  # A restarting agent keeps its routes announced (the datapath keeps forwarding).
		  gracefulRestart: {enabled: true, restartTimeSeconds: 120}
		  timers: {holdTimeSeconds: 9, keepAliveTimeSeconds: 3}
		  families:
		  - afi: ipv4
		    safi: unicast
		    advertisements:
		      matchLabels: {advertise: frontdoor}
		---
		apiVersion: cilium.io/v2
		kind: CiliumBGPAdvertisement
		metadata:
		  name: frontdoor
		  labels: {advertise: frontdoor}
		spec:
		  advertisements:
		  - advertisementType: Service
		    service: {addresses: [LoadBalancerIP]}
		    selector:
		      matchLabels: {app.kubernetes.io/name: gitdb-router}
	EOF
}

routers() {
	local certs=deploy/compose/certs files=()
	for f in ca.pem router.pem router-key.pem ssh_host_ed25519_key ssh_host_ecdsa_key platform.kek pgpass; do
		files+=("--from-file=$f=$certs/$f")
	done
	k create secret generic gitdb-router-secrets "${files[@]}" --dry-run=client -o yaml | k apply -f - >/dev/null
	k create configmap gitdb-secrets-sh --from-file=secrets.sh=deploy/compose/secrets.sh --dry-run=client -o yaml |
		k apply -f - >/dev/null
	k apply -f deploy/kubernetes/router.yaml >/dev/null
	# Compose's names, as the compose network resolves them.
	local tp s3
	tp=$(ip_on gitdb-toxiproxy-1 "$COMPOSE_NET")
	s3=$(ip_on gitdb-s3-1 "$COMPOSE_NET")
	# minikube image load puts images in cri-o under localhost/.
	k patch deployment gitdb-router --type strategic -p "{\"spec\":{\"template\":{\"spec\":{
		\"containers\":[{\"name\":\"router\",\"image\":\"localhost/gitdb-router:dev\"}],
		\"hostAliases\":[{\"ip\":\"$tp\",\"hostnames\":[\"toxiproxy\"]},{\"ip\":\"$s3\",\"hostnames\":[\"s3\"]}]}}}}" >/dev/null
	k rollout status deployment/gitdb-router --timeout=5m
}

vip() { k get svc gitdb-router -o jsonpath='{.status.loadBalancer.ingress[0].ip}'; }

up() {
	docker network inspect "$COMPOSE_NET" >/dev/null 2>&1 || {
		log "the compose cluster isn't up: run make dev first"
		exit 1
	}
	local blank
	blank=$(mktemp)
	printf 'apiVersion: v1\nkind: ConfigMap\nmetadata: {name: blank-cni, namespace: kube-system}\n' >"$blank"
	log "minikube profile $PROFILE: Kubernetes $K8S_VERSION, no kube-proxy"
	minikube start -p "$PROFILE" --driver docker --container-runtime=cri-o \
		--kubernetes-version="v$K8S_VERSION" --memory "$MEMORY" --cpus 2 \
		--network "$NET" --subnet "$SUBNET" \
		--extra-config kubeadm.skip-phases=addon/kube-proxy \
		--extra-config kubeadm.pod-network-cidr=10.64.0.0/16 \
		--cni="$blank" >/dev/null
	rm -f "$blank"
	join_compose "$PROFILE"
	log "Cilium $CILIUM_VERSION: kube-proxy replacement, Maglev, DSR, BGP"
	cilium_install
	local i have
	have=$(nodes | wc -l)
	for ((i = have; i < NODES; i++)); do
		minikube node add -p "$PROFILE" >/dev/null
	done
	for n in $(nodes); do join_compose "$n"; done
	# Agents that started before their node joined the compose network: pick up eth1.
	k -n kube-system rollout restart daemonset/cilium >/dev/null
	cilium status --context "$PROFILE" --wait --wait-duration 10m >/dev/null
	# Pods can't reach Docker Desktop's resolver (192.168.65.254) through the node's masquerade,
	# and without DNS the routers' gRPC dials to the nodes outlast control_rpc_timeout even
	# though hostAliases names toxiproxy. Forward CoreDNS to public resolvers instead.
	k -n kube-system get cm coredns -o json |
		sed -E 's#forward \. /etc/resolv.conf#forward . 1.1.1.1 8.8.8.8#' |
		k replace -f - >/dev/null
	k -n kube-system rollout restart deployment/coredns >/dev/null
	k -n kube-system rollout status deployment/coredns --timeout=5m >/dev/null
	log "FRR at $FRR_IP (AS $FABRIC_ASN), the cluster AS $CLUSTER_ASN"
	frr_up
	bgp_config
	log "building and loading gitdb-router:dev"
	"${COMPOSE[@]}" build -q router
	minikube image load -p "$PROFILE" gitdb-router:dev
	routers
	local v
	for _ in $(seq 60); do
		v=$(vip)
		[ -n "$v" ] && grep -q "via" <<<"$(docker exec "$FRR" vtysh -c "show ip route $v" 2>/dev/null)" && break
		sleep 2
	done
	log "VIP $v; FRR's route to it:"
	docker exec "$FRR" vtysh -c "show ip route $v" >&2
}

# client runs TestFrontDoorDrain in a container on the fabric side of FRR, also on the compose
# network for PostgreSQL (to mint its admin token). It polices what it receives from the VIP to
# RATE, which makes every clone a long flow. eth0 is the fabric side and carries only the VIP's
# traffic (the compose network is eth1), so the police filter matches everything on it: a u32
# match on the source address stopped matching anything on Docker Desktop's 7.0 kernel, and
# flower isn't built into it.
client() {
	local v=$1
	docker rm -f "$CLIENT" >/dev/null 2>&1 || true
	"${COMPOSE[@]}" build -q e2e-git-latest # the test binary, from this tree
	docker create --name "$CLIENT" --network "$NET" --ip "$CLIENT_IP" --cap-add NET_ADMIN \
		--add-host "router:$v" -v "$PWD/deploy/compose/certs:/certs:ro" \
		-e GITDB_E2E_FRONTDOOR="$LOAD" -e GITDB_E2E_FRONTDOOR_MIN_CLONE="${FRONTDOOR_MIN_CLONE:-20s}" "${CLIENT_ENV[@]}" \
		-e GITDB_E2E_FRONTDOOR_SIZE="${FRONTDOOR_SIZE:-67108864}" \
		-e GITDB_E2E_URL=https://router:8443 \
		-e GITDB_E2E_SSH=router:2222 \
		-e GITDB_E2E_SSH_HOSTKEYS=/certs/ssh_host_ed25519_key.pub,/certs/ssh_host_ecdsa_key.pub \
		-e GITDB_E2E_CA=/certs/ca.pem \
		-e 'GITDB_E2E_DSN=postgres://postgres:dev@pg1:5432,pg2:5432/gitdb?sslmode=require&target_session_attrs=read-write' \
		--entrypoint sh gitdb-e2e-git-latest:dev -c \
		"ip route add $POOL via $FRR_IP && apk add -q iproute2-tc >/dev/null &&
		 tc qdisc add dev eth0 handle ffff: ingress &&
		 tc filter add dev eth0 parent ffff: matchall action police rate $RATE burst 256k drop &&
		 exec e2e.test -test.v -test.run '^TestFrontDoorDrain\$' -test.timeout 60m" >/dev/null
	docker network connect "$COMPOSE_NET" "$CLIENT"
	docker start "$CLIENT" >/dev/null
}

# follow_logs keeps every router pod's log in $1 from $2 (RFC 3339) on, including pods that
# terminate mid-test: their drain lines are the evidence. It runs until killed.
follow_logs() {
	local dir=$1 since=$2 p
	declare -A seen=()
	while :; do
		for p in $(k get pod -l app.kubernetes.io/name=gitdb-router -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
			if [ -z "${seen[$p]:-}" ]; then
				seen[$p]=1
				k logs -f --since-time="$since" "$p" -c router >"$dir/$p.log" 2>/dev/null &
			fi
		done
		sleep 1
	done
}

# settle waits until the old routers have finished draining: rollout status returns once the
# new pods are ready, while the old ones are still finishing their connections.
settle() {
	local want
	want=$(k get deployment gitdb-router -o jsonpath='{.spec.replicas}')
	for _ in $(seq 300); do
		[ "$(k get pod -l app.kubernetes.io/name=gitdb-router --no-headers 2>/dev/null | wc -l | tr -d ' ')" = "$want" ] && return
		sleep 1
	done
	log "routers didn't settle to $want pods"
}

T0=0
since() { echo $(($(date +%s) - T0)); }
EVENTS=()
event() {
	EVENTS+=("| +$(since)s ($(date -u +%H:%M:%S)) | $* |")
	log "$*"
}

# start_load starts the client and returns once its load runs; T0 is then.
start_load() {
	V=$(vip)
	[ -n "$V" ] || {
		log "no VIP: run up first"
		exit 1
	}
	LOGS=$(mktemp -d)
	follow_logs "$LOGS" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" &
	FOLLOWER=$!
	client "$V"
	log "load $LOAD through $V; router logs in $LOGS"
	for _ in $(seq 300); do
		grep -q FRONTDOOR_READY <<<"$(docker logs "$CLIENT" 2>&1)" && break
		if [ "$(docker inspect -f '{{.State.Running}}' "$CLIENT")" != true ]; then
			docker logs "$CLIENT" 2>&1 | tail -20 >&2
			exit 1
		fi
		sleep 1
	done
	T0=$(date +%s)
}

# finish_load waits for the client and sets OUT (its log), RES (the result JSON), RC (its exit
# code), and READS and MINE (read access records, and those with the client's own address).
finish_load() {
	log "waiting for the load to finish"
	docker wait "$CLIENT" >/dev/null
	OUT=$(docker logs "$CLIENT" 2>&1)
	RES=$(grep '^FRONTDOOR_RESULT ' <<<"$OUT" | cut -d' ' -f2- || true)
	RC=$(docker inspect -f '{{.State.ExitCode}}' "$CLIENT")
	log "load: exit $RC $RES"
	sleep 5
	kill "$FOLLOWER" 2>/dev/null || true
	pkill -f "kubectl --context $PROFILE logs -f" 2>/dev/null || true
	# Requirement 3: the routers saw the client's own address on every read.
	READS=$(cat "$LOGS"/*.log | grep -c '"log":"access"' || true)
	MINE=$(cat "$LOGS"/*.log | grep '"log":"access"' | grep -c "\"client_addr\":\"$CLIENT_IP\"" || true)
}

# report_head prints the report's title, setup, events, load and client address lines.
report_head() {
	echo "# $1 on minikube + Cilium $CILIUM_VERSION, $(date +%F)"
	echo
	echo "$NODES nodes, Kubernetes $K8S_VERSION, kube-proxy replacement with Maglev and DSR, BGP to FRR with ECMP."
	echo
	echo "| t (UTC) | event |"
	echo "|---|---|"
	printf '%s\n' "${EVENTS[@]}"
	echo
	echo "Load: \`$RES\` (exit $RC)"
	echo
	echo "Client address: $MINE of $READS read access records carry the client's own address ($CLIENT_IP)."
}

# client_errors prints the failures the client logged, without git's -c flags and with tokens
# masked.
client_errors() {
	echo '```'
	grep -E -- '--- FAIL|frontdoor_e2e_test.go:[0-9]+: (clone|push|probe|[0-9]+ workers)' <<<"$OUT" | head -40 |
		sed -E -e 's/git (-[cF] [^ ]+ )+/git /' -e 's/gdb_pat_[A-Za-z0-9]+/gdb_pat_.../g'
	echo '```'
}

test_() {
	LOAD=${LOAD:-12m}
	start_load
	sleep 30

	event "rolling restart of the routers"
	k rollout restart deployment/gitdb-router >/dev/null
	k rollout status deployment/gitdb-router --timeout=15m >/dev/null
	event "new routers ready"
	settle
	event "old routers drained"
	sleep 20

	local pod
	pod=$(k get pod -l app.kubernetes.io/name=gitdb-router -o jsonpath='{.items[0].metadata.name}') # settled: none terminating
	event "delete pod $pod"
	k delete pod "$pod" --wait=true --timeout=5m >/dev/null
	settle
	event "pod drained, replacement ready"
	sleep 20

	local node
	node=$(nodes | tail -1)
	event "drain node $node"
	k drain "$node" --ignore-daemonsets --delete-emptydir-data --timeout=10m >/dev/null
	event "node drained"
	k uncordon "$node" >/dev/null
	k rollout restart deployment/gitdb-router >/dev/null # spread the routers out again
	k rollout status deployment/gitdb-router --timeout=15m >/dev/null
	settle
	event "uncordoned, routers spread again"
	sleep 20

	event "restart the Cilium agents"
	k -n kube-system rollout restart daemonset/cilium >/dev/null
	k -n kube-system rollout status daemonset/cilium --timeout=10m >/dev/null
	event "Cilium agents back"

	finish_load
	if [ -n "$REPORT" ]; then
		{
			report_head "Front door drain"
			echo
			echo "Router drains (from each pod's log):"
			echo
			echo "| pod | draining | drained | drain_timeout reached |"
			echo "|---|---|---|---|"
			local f
			for f in "$LOGS"/*.log; do
				pod=$(basename "$f" .log)
				grep -q 'msg=draining' "$f" || continue
				echo "| $pod | $(grep -o 'time=[^ ]*' <<<"$(grep 'msg=draining' "$f")" | head -1 | cut -c17-24) |" \
					"$(grep -o 'time=[^ ]*' <<<"$(grep 'msg=drained' "$f")" | head -1 | cut -c17-24) |" \
					"$(grep -c 'drain_timeout reached' "$f") |"
			done
			if [ "$RC" != 0 ]; then
				echo
				client_errors
			fi
		} >"$REPORT"
		log "report: $REPORT"
	fi
	return "$RC"
}

# watch_state appends a row to $3 whenever what the fabric, Kubernetes or Cilium knows about
# node $1 changes: FRR's next hops for the VIP, the node's Ready condition, and which router
# endpoints are ready on which node.
watch_state() {
	local node=$1 out=$3 prev="" cur hops st eps
	while :; do
		hops=$(fabric_hops | tr '\n' ' ')
		st=$(k get node "$node" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || echo '?')
		eps=$(k get endpointslices -l kubernetes.io/service-name=gitdb-router \
			-o jsonpath='{range .items[*].endpoints[*]}{.nodeName}:{.conditions.ready}{"\n"}{end}' 2>/dev/null | sort | uniq -c | awk '{print $2"x"$1}' | tr '\n' ' ')
		cur="${hops:-none} | $st | ${eps:-none}"
		[ "$cur" != "$prev" ] && echo "| +$(since)s ($(date -u +%H:%M:%S)) | $cur |" >>"$out"
		prev=$cur
		sleep 1
	done
}

# until_ok runs its command every second until it succeeds or $1 seconds pass.
until_ok() {
	local n=$1
	shift
	for _ in $(seq "$n"); do
		"$@" >/dev/null 2>&1 && return
		sleep 1
	done
	return 1
}
# fabric_hops prints FRR's next hops for the VIP ("  * 10.62.0.3, via eth0, weight 1").
fabric_hops() { docker exec "$FRR" vtysh -c "show ip route $V" 2>/dev/null | sed -nE 's/^ *\* ([0-9.]+),.*/\1/p' | sort; }
hop_gone() { ! grep -qx "$1" <<<"$(fabric_hops)"; }
hop_back() { grep -qx "$1" <<<"$(fabric_hops)"; }
node_ready() { [ "$(k get node "$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = "$2" ]; }
eps_off() { ! grep -q "$1:true" <<<"$(k get endpointslices -l kubernetes.io/service-name=gitdb-router -o jsonpath='{range .items[*].endpoints[*]}{.nodeName}:{.conditions.ready}{"\n"}{end}')"; }

f27_() {
	LOAD=${LOAD:-10m}
	local node nip down=${F27_DOWN:-240} kill_at watcher
	node=$(nodes | tail -1)
	nip=$(ip_on "$node" "$NET")
	# Failures are expected: each is recorded and retried. A clone through the dead node stalls
	# rather than failing, so its timeout is what a client's retry waits.
	CLIENT_ENV=(-e GITDB_E2E_FRONTDOOR_TOLERATE=1 -e GITDB_E2E_FRONTDOOR_CLONE_TIMEOUT="${F27_CLONE_TIMEOUT:-2m}")
	start_load
	: >"$LOGS/timeline"
	watch_state "$node" "$nip" "$LOGS/timeline" &
	watcher=$!
	sleep 30

	local here
	here=$(k get endpointslices -l kubernetes.io/service-name=gitdb-router \
		-o jsonpath='{range .items[*].endpoints[*]}{.nodeName}:{.conditions.ready}{"\n"}{end}' | grep -c "^$node:true\$" || true)
	event "kill node $node ($nip): docker kill, no warning; ready routers there: $here"
	kill_at=$(date +%s)
	docker kill "$node" >/dev/null
	until_ok 300 hop_gone "$nip" && event "the fabric stops routing the VIP via $node"
	until_ok 300 node_ready "$node" Unknown && event "Kubernetes marks $node not ready"
	until_ok 300 eps_off "$node" && event "the router endpoints on $node are out of the Service"
	local left=$((down - ($(date +%s) - kill_at)))
	[ "$left" -le 0 ] || sleep "$left"

	event "start $node again"
	docker start "$node" >/dev/null
	# minikube writes the control plane's name into /etc/hosts when it creates a node, and
	# docker resets that file on a restart.
	local cp
	cp=$(docker exec "$PROFILE" getent hosts control-plane.minikube.internal | awk '{print $1}')
	until_ok 120 docker exec "$node" systemctl is-active kubelet # systemd is up
	docker exec "$node" sh -c "echo '$cp control-plane.minikube.internal' >>/etc/hosts && systemctl restart kubelet"
	until_ok 600 node_ready "$node" True && event "$node ready"
	until_ok 600 hop_back "$nip" && event "the fabric routes via $node again"
	k rollout restart deployment/gitdb-router >/dev/null # spread the routers out again
	k rollout status deployment/gitdb-router --timeout=15m >/dev/null
	settle
	event "routers spread again"

	finish_load
	kill "$watcher" 2>/dev/null || true
	if [ -n "$REPORT" ]; then
		local started first last
		started=$(grep -o '"started_unix":[0-9]*' <<<"$RES" | cut -d: -f2)
		first=$(grep -o '"first_fail_s":-\{0,1\}[0-9]*' <<<"$RES" | cut -d: -f2)
		last=$(grep -o '"last_fail_s":-\{0,1\}[0-9]*' <<<"$RES" | cut -d: -f2)
		{
			report_head "F27: a node carrying the VIP fails"
			echo
			if [ -n "$started" ] && [ "${first:--1}" -ge 0 ]; then
				echo "Failures from $((started + first - kill_at))s to $((started + last - kill_at))s after the kill (by when each failed attempt started or ended)."
			else
				echo "No failures."
			fi
			echo
			echo "What each layer knew, sampled every second (+t from the start of the load):"
			echo
			echo "| t (UTC) | FRR next hops for the VIP | $node Ready | ready router endpoints (node x count) |"
			echo "|---|---|---|---|"
			cat "$LOGS/timeline"
			echo
			echo "Failures the client logged (first ten of each kind):"
			echo
			client_errors
		} >"$REPORT"
		log "report: $REPORT"
	fi
	return "$RC"
}

down() {
	docker rm -f "$CLIENT" "$FRR" >/dev/null 2>&1 || true
	minikube delete -p "$PROFILE"
	docker network rm "$NET" >/dev/null 2>&1 || true # minikube leaves a --network it was given
}

case ${1:-} in
up) up ;;
routers) # reapply the BGP config and the routers to a cluster that is up
	bgp_config
	"${COMPOSE[@]}" build -q router
	minikube image load -p "$PROFILE" gitdb-router:dev
	routers
	k rollout restart deployment/gitdb-router >/dev/null # the same tag, a new image
	k rollout status deployment/gitdb-router --timeout=10m
	;;
test) test_ ;;
f27) f27_ ;;
down) down ;;
*)
	echo "usage: $0 up|test|f27|down|routers" >&2
	exit 2
	;;
esac
