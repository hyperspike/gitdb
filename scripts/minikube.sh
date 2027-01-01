#!/bin/sh
# A 3-node minikube cluster for developing gitdb-operator and the chart (make minikube), after
# pivot's hack/minikube.sh: on Linux kvm2 with cri-o and Cilium in place of kube-proxy, serving
# the Gateway API (its CRDs and the cilium GatewayClass), the registry addon, and every PVC
# writable by rootless pods. macOS gets minikube's own Cilium, without the Gateway API.
#
# It installs nothing of gitdb's: see docs/operator.md for the chart or the OLM bundle.
#
#   PROFILE (gitdb)       the minikube profile, and the cluster's DNS domain cluster.$PROFILE
#   NODES (3)             hosts, the control plane included
#   MEMORY (4g), CPUS (2) per host
#   DRIVER (kvm2)         Linux only
#   K8S_VERSION, CILIUM_VERSION, GATEWAY_API_VERSION
#
#   scripts/minikube.sh            start the cluster (make minikube); a stopped one is started
#                                  again, at K8S_VERSION, and its nodes' registries.conf redone
#   scripts/minikube.sh registry   let every node pull from the registry addon again, after a
#                                  minikube stop and start (make minikube-registry)
#
# Images pushed through make registry-proxy are pulled as localhost:5000/<image>: the registry
# addon's proxy serves that port on every node, over plain HTTP. minikube's --insecure-registry
# only reaches CRI-O's command line, which CRI-O 1.35 no longer applies to pulls, so each node's
# registries.conf lists localhost:5000 as insecure.
#
# The profile, pod and Service CIDRs and cluster id differ from pivot's north cluster.
set -eu

export CILIUM_CLI_MODE=classic
# $0, not BASH_SOURCE: /bin/sh may be dash.
SCRIPT_DIR=$(cd -- "$(dirname -- "$0")" >/dev/null 2>&1 && pwd)

PROFILE=${PROFILE:-gitdb}
NODES=${NODES:-3}
# minikube node add has no --memory: the first one resets the profile to 2200MB, which the
# later ones copy, unless minikube's own memory setting is set, so it's passed to node add as
# MINIKUBE_MEMORY. The ISO's root filesystem takes about 1GB of it.
MEMORY=${MEMORY:-4g}
CPUS=${CPUS:-2}
DRIVER=${DRIVER:-kvm2}
K8S_VERSION=${K8S_VERSION:-1.37.3}
CILIUM_VERSION=${CILIUM_VERSION:-1.20.5}
# Cilium needs the Gateway API's CRDs before it starts; 1.20 supports v1.6.
GATEWAY_API_VERSION=${GATEWAY_API_VERSION:-v1.6.3}
NETWORK=${NETWORK:-gitdb}
SUBNET=${SUBNET:-10.61.0.0/16}
POD_CIDR=${POD_CIDR:-10.62.0.0/16}
SERVICE_CIDR=${SERVICE_CIDR:-10.97.0.0/16}
CLUSTER_ID=${CLUSTER_ID:-2}

log() { printf '%s  %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
k() { kubectl --context "$PROFILE" "$@"; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

start_linux() {
	log "minikube $PROFILE: Kubernetes $K8S_VERSION on $DRIVER, no kube-proxy"
	minikube start -p "$PROFILE" --driver "$DRIVER" --memory "$MEMORY" --cpus "$CPUS" \
		--container-runtime=cri-o \
		--kubernetes-version="v$K8S_VERSION" \
		--extra-config kubeadm.pod-network-cidr="$POD_CIDR" \
		--service-cluster-ip-range "$SERVICE_CIDR" \
		--extra-config kubeadm.skip-phases=addon/kube-proxy \
		--network "$NETWORK" \
		--subnet "$SUBNET" \
		--host-only-cidr "$SUBNET" \
		--dns-domain "cluster.$PROFILE" --cni="$SCRIPT_DIR/minikube/blank-cni.yaml"

	# Before Cilium's chart is rendered: --validate checks its GatewayClass against the APIs.
	log "Gateway API $GATEWAY_API_VERSION"
	k apply --server-side -f \
		"https://github.com/kubernetes-sigs/gateway-api/releases/download/$GATEWAY_API_VERSION/standard-install.yaml"

	log "Cilium $CILIUM_VERSION"
	helm repo add cilium https://helm.cilium.io/ >/dev/null 2>&1 || true
	helm repo update cilium >/dev/null
	helm template cilium cilium/cilium --kube-context "$PROFILE" --validate \
		--version "$CILIUM_VERSION" --namespace kube-system \
		--set cluster.name="$PROFILE" \
		--set cluster.id="$CLUSTER_ID" \
		--set ipam.operator.clusterPoolIPv4PodCIDRList="$POD_CIDR" \
		--set ipv4NativeRoutingCIDR=10.0.0.0/8 \
		--set routingMode=native \
		--set autoDirectNodeRoutes=true \
		--set operator.replicas=1 \
		--set kubeProxyReplacement=true \
		--set k8sServiceHost="$(minikube ip -p "$PROFILE")" \
		--set k8sServicePort=8443 \
		--set socketLB.enabled=true \
		--set socketLB.hostNamespaceOnly=true \
		--set gatewayAPI.enabled=true \
		--set gatewayAPI.gatewayClass.create=true \
		--set loadBalancer.l7.backend=envoy \
		--set-string extraConfig.enable-envoy-config=true \
		--set localRedirectPolicy=true \
		--set externalIPs.enabled=true \
		--set hostPort.enabled=true \
		--set nodePort.enabled=true \
		--set bgpControlPlane.enabled=true \
		--set endpointRoutes.enabled=true >"$work/cilium.yaml"
	k apply -f "$work/cilium.yaml"
	k -n kube-system rollout status ds/cilium --timeout=300s

	i=1
	while [ "$i" -lt "$NODES" ]; do
		log "node $((i + 1)) of $NODES"
		MINIKUBE_MEMORY=$MEMORY minikube node add -p "$PROFILE"
		i=$((i + 1))
	done
	# PVCs on the worker nodes aren't writable by rootless pods without this.
	k apply -f "$SCRIPT_DIR/minikube/storage.yaml"
}

start_macos() {
	log "minikube $PROFILE: Kubernetes $K8S_VERSION, minikube's Cilium"
	minikube start -p "$PROFILE" --nodes "$NODES" --memory "$MEMORY" --cpus "$CPUS" \
		--container-runtime=cri-o \
		--kubernetes-version="v$K8S_VERSION" \
		--extra-config kubeadm.pod-network-cidr="$POD_CIDR" \
		--service-cluster-ip-range "$SERVICE_CIDR" \
		--network "$NETWORK" \
		--subnet "$SUBNET" \
		--host-only-cidr "$SUBNET" \
		--dns-domain "cluster.$PROFILE" --cni=cilium
}

addons() {
	log "registry addon, CoreDNS on 2 replicas"
	minikube addons enable registry -p "$PROFILE"
	# CoreDNS started before Cilium had pod networking: restart it, then spread it.
	k -n kube-system scale deploy/coredns --replicas 2
	k -n kube-system rollout restart deploy/coredns
	k -n kube-system rollout status deploy/coredns --timeout=180s
	k wait --for=condition=Ready nodes --all --timeout=300s
}

# registry marks localhost:5000 insecure in every node's registries.conf (v1, as the ISO ships
# it) and restarts CRI-O where it changed.
registry() {
	for node in $(minikube node list -p "$PROFILE" | cut -f1); do
		log "$node: pulls from localhost:5000 over HTTP"
		minikube ssh -p "$PROFILE" -n "$node" -- "
			grep -q '^registries = .*localhost:5000' /etc/containers/registries.conf || {
				sudo sed -i '/^\[registries.insecure\]/,/^registries/ s/^registries = .*/registries = [\"localhost:5000\"]/' /etc/containers/registries.conf &&
				sudo systemctl restart crio
			}"
	done
}

case ${1:-up} in
up) ;;
registry)
	registry
	exit
	;;
*)
	echo "usage: $0 [up|registry]" >&2
	exit 2
	;;
esac

# A plain minikube start would try to downgrade the cluster to minikube's default Kubernetes.
if [ -f "${MINIKUBE_HOME:-$HOME/.minikube}/profiles/$PROFILE/config.json" ]; then
	log "minikube $PROFILE exists: starting it at Kubernetes $K8S_VERSION"
	# With the registry addon on, minikube start waits for its DaemonSet's pods before it
	# starts the workers, minutes until it gives up: off for the start, on again after.
	minikube addons disable registry -p "$PROFILE" >/dev/null 2>&1 || true
	minikube start -p "$PROFILE" --kubernetes-version="v$K8S_VERSION"
	k wait --for=condition=Ready nodes --all --timeout=300s
	minikube addons enable registry -p "$PROFILE"
	registry
	exit
fi

case $(uname) in
Linux) start_linux ;;
Darwin) start_macos ;;
*)
	echo "unsupported OS: $(uname)" >&2
	exit 1
	;;
esac
addons
registry
log "ready: kubectl --context $PROFILE; make tunnel for LoadBalancers, make registry-proxy to push images"
