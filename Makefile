GOLANGCI_LINT_VERSION ?= v2.16.0
BIN := $(CURDIR)/bin
GOTOOL := go tool -modfile=tools/go.mod

.PHONY: dev-down help generate lint test test-envtest test-integration test-e2e fuzz audit dev soak maint-load pg-pitr-test failover gameday frontdoor frontdoor-f27 k8s-chart images chart-check manifests monitoring-check tools clean \
	helm-package helm-verify helm-index bundle bundle-build bundle-push catalog catalog-build catalog-push diagrams diagrams-mermaid diagrams-render \
	minikube minikube-registry minikube-destroy tunnel registry-proxy

## help: list targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'

## generate: regenerate protobuf and sqlc code (CI fails if this changes anything)
generate:
	@if [ -f buf.gen.yaml ]; then $(GOTOOL) buf generate; fi
	@if [ -f sqlc.yaml ]; then $(GOTOOL) sqlc generate; fi
	@go generate ./...

## lint: golangci-lint plus the project analyzers in tools/gitdblint
lint: $(BIN)/golangci-lint $(BIN)/gitdblint
	@$(BIN)/golangci-lint run ./...
	@cd api && $(BIN)/golangci-lint run ./...
	@$(BIN)/gitdblint ./...
	@if [ -f buf.yaml ]; then $(GOTOOL) buf lint; fi
	@if git cat-file -e main:buf.yaml 2>/dev/null; then $(GOTOOL) buf breaking --against '.git#branch=main'; fi
	@if [ -f sqlc.yaml ]; then $(GOTOOL) sqlc vet; fi

## test: unit tests with the race detector
test:
	@go test -race ./...
	@cd api && go test -race ./...
	@cd tools && go test ./...

## test-envtest: gitdb-operator against a real API server and the CRD in config/crd (envtest);
## setup-envtest fetches the binaries for ENVTEST_K8S_VERSION once
ENVTEST_K8S_VERSION ?= 1.37.0
test-envtest:
	@KUBEBUILDER_ASSETS="$$($(GOTOOL) setup-envtest use -i -p path $(ENVTEST_K8S_VERSION) 2>/dev/null || $(GOTOOL) setup-envtest use -p path $(ENVTEST_K8S_VERSION))" \
		go test -race -count=1 -run Envtest ./internal/operator/

## test-integration: tests that need Docker (PostgreSQL via testcontainers) and failpoints
test-integration:
	@go test -race -tags 'integration failpoints' ./...

## fuzz: every fuzz target for FUZZTIME each (default 1m): pkt-line, receive-pack commands, ref
## names, repo paths, SSH commands, tokens and JWTs (M4.X2)
fuzz:
	@scripts/fuzz.sh

## audit: govulncheck, plus licences of the shipped binaries checked and compared with
## docs/security/licences.csv (UPDATE=1 rewrites it) (M4.X2)
audit:
	@scripts/audit.sh

## test-e2e: the e2e suite under git 2.30, the node image's git and the latest git, plus go-git,
## against the compose cluster (needs `make dev`). GITDB_E2E_LARGE sets the large push (bytes).
test-e2e:
	@scripts/e2e.sh

## dev: build and start the compose dev cluster, wait until healthy, print endpoints (SINGLE=1:
## single-node mode, M5.S1)
dev:
	scripts/dev.sh

## dev-down: stop the dev cluster (V=1 also removes its volumes)
dev-down:
	docker compose -f deploy/compose/docker-compose.yml down $(if $(V),-v)

## soak: the fault soak (M2.F3) for SOAK_DURATION (default 1h, the nightly run) in SOAK_WINDOW
## windows (default 5m); the report goes to SOAK_REPORT (default soak-report.md)
SOAK_DURATION ?= 1h
SOAK_REPORT ?= $(CURDIR)/soak-report.md
soak:
	@SOAK_DURATION=$(SOAK_DURATION) SOAK_REPORT=$(SOAK_REPORT) \
		go test -tags 'integration failpoints' -count=1 -v -run TestSoak -timeout 0 ./test/soak/

## maint-load: maintenance under load (M3.T3): the load mix in alternating idle and forced-
## maintenance phases for MAINTLOAD_DURATION (default 8m); the report goes to MAINTLOAD_REPORT
MAINTLOAD_DURATION ?= 8m
MAINTLOAD_REPORT ?= $(CURDIR)/maintload-report.md
maint-load:
	@MAINTLOAD_DURATION=$(MAINTLOAD_DURATION) MAINTLOAD_REPORT=$(MAINTLOAD_REPORT) \
		go test -tags 'integration failpoints' -count=1 -v -run TestMaintenanceUnderLoad -timeout 0 ./test/soak/

## pg-pitr-test: point-in-time recovery drill against the dev cluster (M4.B3), into a
## throwaway container; the cluster is left alone
pg-pitr-test:
	scripts/pg-pitr-test.sh

## gameday: the game-day rehearsal (M4.G1) on compose with two spare nodes: a rolling upgrade
## from GAMEDAY_PREV (default HEAD~1), then node kill, router kill, PG failover, disk wipe and
## a restore from backups alone, each under GAMEDAY_LOAD (default 4m) of load. Recreates the
## dev cluster. SCENARIOS picks some; the report goes to GAMEDAY_REPORT (gameday-report.md)
gameday:
	@scripts/gameday.sh $(SCENARIOS)

## frontdoor: the Kubernetes front door (M4.D1) on minikube with Cilium and BGP to FRR, in front
## of the dev cluster: drains and rolls the routers under long clones (needs `make dev`). Run
## `scripts/frontdoor-k8s.sh up` once first and `down` after; the report goes to FRONTDOOR_REPORT
frontdoor:
	@scripts/frontdoor-k8s.sh test

## frontdoor-f27: F27 on the same cluster: kill a node that carries the VIP under load
frontdoor-f27:
	@scripts/frontdoor-k8s.sh f27

## k8s-chart: the Helm chart and gitdb-operator (M4.K1) on minikube: scale, retire, a rolling
## upgrade and a lost host, each under load. Run `scripts/k8s-chart.sh up` once first and
## `down` after; the report goes to K1_REPORT
k8s-chart:
	@scripts/k8s-chart.sh test

## images: release images (M4.K1): multi-arch, standard and -fips, with SBOM and provenance,
## pushed to REGISTRY as VERSION and signed with cosign (see scripts/images.sh)
images:
	@scripts/images.sh

## chart-check: lint and render the Helm chart, and check its CRD matches the Go types
chart-check:
	@helm lint deploy/helm/gitdb --set router.https.dnsNames='{git.example.com}'
	@helm template gitdb deploy/helm/gitdb --set router.https.dnsNames='{git.example.com}' >/dev/null
	@sum() { cat deploy/helm/gitdb/crds/*.yaml deploy/helm/gitdb/files/*.yaml config/crd/bases/*.yaml config/rbac/role.yaml internal/operator/api/v1alpha1/zz_generated.deepcopy.go | shasum; }; \
		before=$$(sum); $(MAKE) -s manifests; \
		[ "$$before" = "$$(sum)" ] || { echo "chart-check: the NodeSet CRD, the operator's RBAC or deepcopy was stale; regenerated, review and commit" >&2; exit 1; }

## manifests: regenerate the NodeSet CRD and deepcopy, and the operator's RBAC from its
## +kubebuilder:rbac markers, into config/ and the chart
manifests:
	@mkdir -p deploy/helm/gitdb/files
	@(cd internal/operator/api/v1alpha1 && go generate .)
	@(cd internal/operator && go generate .)

# The release's chart: VERSION (v1.2.3) without its "v" is the chart's version and appVersion.
CHART_DIR := deploy/helm/gitdb
CHART_VERSION = $(patsubst v%,%,$(VERSION))
CHART_PACKAGE = dist/gitdb-$(CHART_VERSION).tgz
# Set HELM_SIGN_KEY (the key's name, email or ID), HELM_KEYRING (a binary secret keyring: an
# armored secret key export through `gpg --dearmor`) and HELM_PASSPHRASE_FILE to sign: helm
# package then writes the .prov next to the .tgz. Releases sign with the Hyperspike chart key,
# whose public half is KEYS (docs/signing.md).
HELM_SIGN_KEY ?=
HELM_KEYRING ?=
HELM_PASSPHRASE_FILE ?=
HELM_SIGN_FLAGS = $(if $(HELM_SIGN_KEY),--sign --key "$(HELM_SIGN_KEY)" --keyring "$(HELM_KEYRING)" $(if $(HELM_PASSPHRASE_FILE),--passphrase-file "$(HELM_PASSPHRASE_FILE)"))
# Where GitHub Pages serves the Helm repository's index; the charts are release assets.
CHART_PAGES_URL ?= https://hyperspike.github.io/gitdb

## helm-package: package the chart into dist/ for VERSION=v1.2.3, signed when HELM_SIGN_KEY is
## set (a stale .prov goes first, so an unsigned chart never sits next to an old signature)
helm-package:
	@test -n "$(VERSION)" || { echo "VERSION is required, e.g. VERSION=v1.2.3" >&2; exit 1; }
	@test -z "$(HELM_SIGN_KEY)" || test -n "$(HELM_KEYRING)" || { echo "HELM_KEYRING is required with HELM_SIGN_KEY" >&2; exit 1; }
	@rm -f $(CHART_PACKAGE).prov
	@helm package $(CHART_DIR) --version $(CHART_VERSION) --app-version $(CHART_VERSION) -d dist $(HELM_SIGN_FLAGS)

## helm-verify: check the packaged chart's .prov against KEYS, for VERSION=v1.2.3
helm-verify:
	@k=$$(mktemp) && trap 'rm -f "$$k"' EXIT && gpg --dearmor <KEYS >"$$k" && helm verify $(CHART_PACKAGE) --keyring "$$k"

## helm-index: the Helm repository GitHub Pages serves, into dist/pages: an index of every
## release's chart, KEYS and a page on adding the repository (needs gh)
helm-index:
	@scripts/helm-index.sh dist/pages $(CHART_PAGES_URL)

# OLM (docs/operator.md, "Installing with OLM"). The bundle is made for each release from
# config/manifests and isn't committed; its version is the chart's, VERSION without its "v".
OPERATOR_SDK_VERSION ?= v1.42.3
OPM_VERSION ?= v1.74.0
OPERATOR_SDK = $(BIN)/operator-sdk-$(OPERATOR_SDK_VERSION)
OPM = $(BIN)/opm-$(OPM_VERSION)
OPERATOR_IMG ?= ghcr.io/hyperspike/gitdb-operator:$(CHART_VERSION)
BUNDLE_REPO ?= ghcr.io/hyperspike/gitdb-operator-bundle
BUNDLE_IMG ?= $(BUNDLE_REPO):$(CHART_VERSION)
CATALOG_IMG ?= ghcr.io/hyperspike/gitdb-operator-catalog:latest
BUNDLE_CHANNEL ?= stable
CONTAINER_TOOL ?= docker
HOST_OS = $(shell go env GOHOSTOS)
HOST_ARCH = $(shell go env GOHOSTARCH)

## bundle: the OLM bundle in dist/bundle for VERSION=v1.2.3 (OPERATOR_IMG, default the
## release's operator image), validated with operator-sdk's operatorframework suite
bundle: $(OPERATOR_SDK)
	@test -n "$(VERSION)" || { echo "VERSION is required, e.g. VERSION=v1.2.3" >&2; exit 1; }
	@OPERATOR_SDK=$(OPERATOR_SDK) scripts/olm.sh bundle $(CHART_VERSION) $(OPERATOR_IMG)

## bundle-build, bundle-push: the bundle image BUNDLE_IMG, from dist/bundle
bundle-build:
	@$(CONTAINER_TOOL) build -f bundle.Dockerfile -t $(BUNDLE_IMG) .
bundle-push:
	@$(CONTAINER_TOOL) push $(BUNDLE_IMG)

## catalog: the file-based catalog of every release's bundle in dist/catalog (the bundle
## images must be pushed); catalog-build, catalog-push: its image, CATALOG_IMG
catalog: $(OPM)
	@OPM=$(OPM) scripts/olm.sh catalog dist/catalog $(BUNDLE_CHANNEL) $(BUNDLE_REPO)
catalog-build:
	@$(CONTAINER_TOOL) build -f scripts/olm/catalog.Dockerfile -t $(CATALOG_IMG) dist
catalog-push:
	@$(CONTAINER_TOOL) push $(CATALOG_IMG)

# operator-sdk and opm come from their GitHub releases, checked against the release's
# checksums, since they build what is published.
$(OPERATOR_SDK):
	@$(call download-tool,$@,https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION),operator-sdk_$(HOST_OS)_$(HOST_ARCH))
$(OPM):
	@$(call download-tool,$@,https://github.com/operator-framework/operator-registry/releases/download/$(OPM_VERSION),$(HOST_OS)-$(HOST_ARCH)-opm)

DOWNLOAD_CURL = curl -fsSL --connect-timeout 30 --retry 5 --retry-delay 5 --retry-all-errors
define download-tool
mkdir -p $(BIN); \
echo "Downloading $(2)/$(3)"; \
$(DOWNLOAD_CURL) -o $(1).tmp $(2)/$(3); \
want=$$($(DOWNLOAD_CURL) $(2)/checksums.txt | awk '$$2 == "$(3)" { print $$1 }'); \
got=$$( (sha256sum $(1).tmp 2>/dev/null || shasum -a 256 $(1).tmp) | awk '{ print $$1 }'); \
if [ -z "$$want" ] || [ "$$want" != "$$got" ]; then \
  echo "checksum mismatch for $(3): want '$$want', got '$$got'" >&2; rm -f $(1).tmp; exit 1; \
fi; \
chmod +x $(1).tmp; mv $(1).tmp $(1)
endef

# A local cluster for gitdb-operator and the chart, as in pivot's Makefile: make minikube, then
# the chart or OLM (docs/operator.md). Its own profile and network, so it runs beside pivot's.
MINIKUBE_PROFILE ?= gitdb
K8S_VERSION ?= 1.37.3
CILIUM_VERSION ?= 1.20.5

## minikube: start a 3-node minikube cluster (MINIKUBE_PROFILE, default gitdb) for development:
## kvm2, cri-o and Cilium without kube-proxy on Linux, the Gateway API, the registry addon and
## PVCs writable by rootless pods (NODES=, MEMORY=, CPUS=, DRIVER=; see scripts/minikube.sh)
minikube:
	@PROFILE=$(MINIKUBE_PROFILE) K8S_VERSION=$(K8S_VERSION) CILIUM_VERSION=$(CILIUM_VERSION) scripts/minikube.sh

## minikube-registry: let the nodes pull localhost:5000/<image> (the registry addon) again,
## after a minikube stop and start; make minikube does it once
minikube-registry:
	@PROFILE=$(MINIKUBE_PROFILE) scripts/minikube.sh registry

## minikube-destroy: delete the minikube cluster
minikube-destroy:
	@minikube delete -p $(MINIKUBE_PROFILE)

## tunnel: minikube's tunnel, to reach LoadBalancer Services and Gateways from the host
tunnel:
	@minikube tunnel -p $(MINIKUBE_PROFILE)

## registry-proxy: forward localhost:5000 to the registry addon, to push locally built images,
## which pods then pull as localhost:5000/<image>
registry-proxy:
	@kubectl --context $(MINIKUBE_PROFILE) port-forward --namespace kube-system service/registry 5000:80

## failover: kill the Patroni primary under a push workload (F12; needs `make dev`)
failover:
	@scripts/failover.sh

## tools: install pinned golangci-lint and build gitdblint into bin/
tools: $(BIN)/golangci-lint $(BIN)/gitdblint

$(BIN)/golangci-lint:
	@curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/$(GOLANGCI_LINT_VERSION)/install.sh | sh -s -- -b $(BIN) $(GOLANGCI_LINT_VERSION)

$(BIN)/gitdblint: $(shell find tools/gitdblint -name '*.go' -not -path '*/testdata/*') tools/go.mod
	@cd tools && go build -o $(BIN)/gitdblint ./gitdblint

## clean: remove built tools
clean:
	@rm -rf $(BIN)

## diagrams: regenerate draw.io files from Mermaid blocks, then render all .drawio to PNG
diagrams: diagrams-mermaid diagrams-render

## diagrams-mermaid: docs/*.md mermaid blocks -> docs/diagrams/<name>.drawio
diagrams-mermaid:
	@python3 scripts/mermaid2drawio.py docs/*.md

## diagrams-render: docs/**/*.drawio -> <name>.drawio.png (needs draw.io desktop; DRAWIO= to override)
diagrams-render:
	@scripts/render-diagrams.sh

## monitoring-check: promtool checks and unit tests for deploy/monitoring/alerts.yml (needs docker)
monitoring-check:
	docker run --rm -v "$(CURDIR)/deploy/monitoring:/m:ro" -w /m --entrypoint promtool prom/prometheus:v3.17.0 check rules alerts.yml
	docker run --rm -v "$(CURDIR)/deploy/monitoring:/m:ro" -w /m --entrypoint promtool prom/prometheus:v3.17.0 test rules alerts_test.yml
