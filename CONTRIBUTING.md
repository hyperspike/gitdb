# Contributing to gitdb

Thanks for helping. gitdb is open source under the [Apache License 2.0](LICENSE).

## Before you start

- **The CLA.** Every contributor signs the [Hyperspike Contributor License Agreement](CLA.md) once. The CLA Assistant bot asks you to on your first pull request. Hyperspike runs gitdb in its hosted service as well as publishing it, and the CLA lets it include your contribution there. You keep the copyright in your work.
- **Security problems** go to security@hyperspike.io, not to an issue or a pull request. See [SECURITY.md](SECURITY.md).
- **Bigger changes:** open an issue first to agree the approach, especially for a change to the public API (`api/`, which is a separate module with its own compatibility promise) or a new migration. The plan and the design notes are in `docs/`.

## Building and testing

- `make generate` regenerates the protobuf and sqlc code; CI fails if it leaves a diff.
- `make lint` runs golangci-lint, gitdb's analyzers, buf lint and breaking, and sqlc vet.
- `make test` runs the unit tests with `-race`; `make test-integration` adds PostgreSQL, failpoints and the in-process cluster.
- `make dev` starts a local cluster; `make dev-down` stops it.

## What we look for

- **Tests** for every change, and integration tests for anything that touches the store, replication or the API.
- **Migrations:** a new numbered file in `internal/store/migrations/`, above the highest number on `main`; never edit one that has landed.
- **The API module** (`api/`) changes compatibly: `buf breaking` must pass.
- **Code from elsewhere** needs a licence that allows it, its notice kept, and a mention in your pull request.
- **Commits** say what changed and why. Keep a pull request to one change.
