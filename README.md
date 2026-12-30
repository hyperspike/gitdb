# GitDB

A distributed Git System

## Docs

The docs are plain Markdown in `docs/` and read fine on GitHub. To browse them as a site, install [mdBook](https://rust-lang.github.io/mdBook/) (`brew install mdbook`) and run `make docs`. The sidebar comes from `docs/SUMMARY.md`, and a page must be listed there to be built.

- [Design](docs/design.md)
- [Build plan](docs/plan.md)
- [Language evaluation](docs/language-evaluation.md)
- [Router tee spike](docs/spike-router-tee.md)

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
