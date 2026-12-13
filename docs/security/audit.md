# Fuzzing and dependency audit

Two Make targets keep the parsers and the dependency graph honest (M4.X2). CI runs both, as it runs every other target.

## `make fuzz`

Runs each fuzz target for `FUZZTIME` (default 1m). The targets are the parsers an attacker reaches first, the router's side of the [threat model](threat-model.md#1-the-router-as-the-internet-facing-parser):

| Target | Package | Checks |
|---|---|---|
| `FuzzReader`, `FuzzParseCapabilities` | `pktline` | no panic, payloads within `MaxPayload`, control packets carry nothing, capabilities come from the input |
| `FuzzReadPushRequest` | `router` | receive-pack commands: ids of the object format's length; every ref name `checkRefName` passes obeys git's check-ref-format rules, restated independently |
| `FuzzCheckRefName` | `router` | the same rules on any string |
| `FuzzNormalizeRepoPath` | `router` | an accepted path is lower-case `org/name` with no traversal, normalising it again changes nothing, and `parseGitPath` agrees for all three endpoints |
| `FuzzParseCommand` | `sshserver` | SSH exec commands: only the two git services, a non-empty unquoted path |
| `FuzzParseToken` | `auth` | an accepted `gdb_` token has its prefix, length and checksum, and isn't also taken for a JWT |
| `FuzzVerifyJWT` | `auth` | against a live test issuer, only the issued token verifies |
| `FuzzRingVerify` | `keys` | only a token the ring signed verifies, with the claims that were signed |

`scripts/fuzz.sh` fails if a `Fuzz` function exists that it doesn't list. A failing input is written under the package's `testdata/fuzz/<target>/`: commit it with the fix, and plain `go test` replays it from then on (`pktline` keeps one, the `=` capability that showed the first version of the capability check was wrong).

## `make audit`

1. **Vulnerabilities.** `govulncheck ./...`, failing on findings in imported packages and required modules too, not only on reachable ones. The first run found GO-2026-7051 (`golang.org/x/net`, reachable through `net/http`), GO-2025-3922 (`github.com/ulikunitz/xz`, through the secret scanner's archive support) and GO-2025-4020 (`github.com/nwaples/rardecode/v2`, imported, unreachable). All three are fixed by upgrades, `rardecode` with `github.com/mholt/archives` 0.1.5 to match.
2. **Licences.** `go-licenses check` over the shipped binaries (`./cmd/...` for linux/amd64, so test-only modules such as testcontainers don't count) refuses forbidden (AGPL and the like), restricted (GPL, LGPL) and unidentified licences (design §10.4).
3. **Record.** Every module the binaries link, with its licence, is in [licences.csv](licences.csv). A change fails the audit until someone reviews it and runs `UPDATE=1 make audit`. At M4.X2: 134 modules, Apache-2.0 47, MIT 42, BSD-3-Clause 39, MPL-2.0 3 (HashiCorp's `go-version`, `golang-lru`, `hcl`, used unmodified as libraries), BSD-2-Clause 2, 0BSD 1.

The tools are pinned in `tools/go.mod`. The vulnerability database is fetched at run time, so the audit needs network access.
