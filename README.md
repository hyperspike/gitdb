# GitDB

A distributed Git System

## Docs

The docs are at [docs.hyperspike.io/gitdb](https://docs.hyperspike.io/gitdb/), built from `docs/` by [hyperspike/docs](https://github.com/hyperspike/docs) with the other Hyperspike projects'. `docs/README.md` is the landing page; which pages are published, and the menu, are set there. The pages are plain Markdown and read fine on GitHub too.

- [Getting started](docs/getting-started.md) and [installation](docs/installation.md)
- [Verifying releases](docs/signing.md)
- [Design](docs/design.md) and the [build plan](docs/plan.md), which stay in the repository

## Install

```sh
helm repo add gitdb https://hyperspike.github.io/gitdb
helm install gitdb gitdb/gitdb --namespace gitdb --create-namespace -f values.yaml
```

The chart is also at `oci://ghcr.io/hyperspike/charts/gitdb`. See [installation](docs/installation.md) for the prerequisites and values.

## Development

You need Go 1.27 and Docker. On macOS that means Docker Desktop or Colima. With Colima, point testcontainers at its socket:

```sh
export DOCKER_HOST="unix://$HOME/.colima/default/docker.sock"
export TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock
export TESTCONTAINERS_RYUK_DISABLED=true   # if Ryuk can't reach the socket
```

| Command | What it does |
|---|---|
| `make generate` | regenerate protobuf and sqlc code (CI fails if this leaves a diff) |
| `make lint` | golangci-lint, the GitDB analyzers, buf lint/breaking, sqlc vet |
| `make test` | unit tests with `-race` |
| `make test-integration` | adds PostgreSQL (testcontainers), failpoints and the in-process test cluster |
| `make dev` | builds the images and starts the compose cluster (PostgreSQL, 3 nodes, router, reconciler, toxiproxy, an S3 store), then prints the endpoints |
| `make dev-down` | stops it; `make dev-down V=1` also deletes its volumes |
| `scripts/ci.sh` | what CI runs |

The dev cluster uses throwaway certificates from `scripts/dev-certs.sh` and the password `dev`. It's built with failpoints, so each service's `/failpoints/` endpoint is live. Don't expose it.

## Licence

gitdb is open source, under the [Apache License 2.0](LICENSE), as its `api` module already was. `NOTICE` says so; the licences of the libraries it is built with are in `docs/security/licences.csv`.

To contribute, see [CONTRIBUTING.md](CONTRIBUTING.md); contributors sign the [CLA](CLA.md) once. Report vulnerabilities as [SECURITY.md](SECURITY.md) says.
