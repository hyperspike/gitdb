GOLANGCI_LINT_VERSION ?= v2.16.0
BIN := $(CURDIR)/bin
GOTOOL := go tool -modfile=tools/go.mod

.PHONY: dev-down help generate lint test test-integration test-e2e fuzz audit dev soak maint-load pg-pitr-test failover gameday frontdoor frontdoor-f27 k8s-chart images chart-check monitoring-check tools clean \
	helm-package helm-verify helm-index diagrams diagrams-mermaid diagrams-render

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
	@sum() { cat deploy/helm/gitdb/crds/*.yaml internal/operator/api/v1alpha1/zz_generated.deepcopy.go | shasum; }; \
		before=$$(sum); (cd internal/operator/api/v1alpha1 && go generate .); \
		[ "$$before" = "$$(sum)" ] || { echo "chart-check: the NodeSet CRD or deepcopy was stale; regenerated, review and commit" >&2; exit 1; }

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
