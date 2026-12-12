# M1 — Push and fetch over HTTPS

Status: **Done** 2026-12-12 (JGit and libgit2 moved to M3.T1; see the T1 As-built note) · Plan: [plan.md §5](../plan.md#m1--push-and-fetch-over-https) · Previous: [M0](m0-foundations.md) · Next: [M2](m2-failure-handling.md)

**Goal:** a real `git` client can create, push to, clone and fetch from a repo on a 3-node cluster over HTTPS, with correct concurrency (linearizable refs, read-your-writes), before any failure recovery exists. Crash recovery is M2. In M1 a failure may leave work for the reconciler, but must never break an invariant.

---

## Work items

### Node

#### M1.N1 `gitexec`

**Deps:** M0

- `internal/gitexec`: runs `git` with a clean environment (`GIT_CONFIG_NOSYSTEM=1`, `HOME` set to a private dir, no inherited `GIT_*`), a context timeout, captured and size-limited stderr, and an optional cgroup (cgroup v2 `io.weight` and `cpu.weight` for the bulk and maintenance classes, design §10.1).
- Durability is pinned on every invocation, not only in repo config: `gitexec` sets `core.fsync=all` and `core.fsyncMethod=fsync` through `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_<n>`/`GIT_CONFIG_VALUE_<n>`, which has command scope and so wins over every config file (repo, global, a changed node image) and over git's platform defaults (macOS defaults to `writeout-only`). Only an explicit `git -c` beats it, so `gitexec` rejects `-c` for any `core.fsync*` key. The repo-config copy in M1.N2 stays for anyone running `git` by hand on the node.
- Typed helpers for every command the design uses: `index-pack`, `rev-list`, `update-ref --stdin`, `upload-pack`, `for-each-ref`, `cat-file --batch-check`.
- At startup: check `git --version` ≥ 2.45 and that reftable is supported.
- Test: in a repo whose config sets `core.fsyncMethod=writeout-only` and `core.fsync=none`, `git config --show-origin core.fsync` and `core.fsyncMethod`, run through `gitexec`, report `all` and `fsync` from `command line:`.

*As built:* `gitexec.New` checks the version and probes `git init --ref-format=reftable`. `Runner.Run` builds the environment from scratch:
- PATH is the only variable from the node's environment;
- HOME and XDG_CONFIG_HOME point at a private directory, and `GIT_CONFIG_NOSYSTEM=1` and `LC_ALL=C` are set;
- the pinned `GIT_CONFIG_*` keys are always added;
- callers may add only the quarantine variables and `GIT_PROTOCOL`;
- `-c`, `-c<kv>` and `--config-env` of any `core.fsync*` key are refused.

Each git runs in its own process group, so a timeout kills its children too. Stdin goes through a pipe `gitexec` owns, so a caller's reader that never returns can't hang `Run` once git is dead (os/exec waits for its own stdin copier). Stderr is kept up to 64 KiB. The cgroup per class is entered at fork with `CgroupFD`, so the process is never briefly outside it; without one, Bulk and Maintenance run under `nice`/`ionice`. Helpers: `Init`, `ConfigSet`/`ConfigGet`, `IndexPack`, `CheckConnectivity`, `UpdateRefs` (start/prepare/commit), `ForEachRef`, `Missing` (cat-file batch-check), `UploadPack`. `TestQuarantineRoundTrip` covers:
- a thin pack, with its base found through the alternate;
- the repo's `objects/` left untouched by index-pack;
- objects invisible to the repo until promoted;
- an atomic multi-ref update, and a stale update that fails as a whole;
- an incomplete pack, which is refused. `--strict` already catches a pack missing its tree; the rev-list check catches tips the pack lacks.

#### M1.N2 Repo creation and layout

**Deps:** M1.N1

- `CreateRepo(repo_id, object_format)`: `git init --bare --ref-format=reftable` under `repos/<shard>/<repo_id>.git`, where the shard is `repo_id % 256` as two hex digits. Then set the repo config: `uploadpack.allowAnySHA1InWant=false`, `uploadpack.allowReachableSHA1InWant=false`, `pack.useBitmaps=true`, `repack.writeBitmaps=true`, `receive.fsckObjects=true`, `core.fsync=all` and `core.fsyncMethod=fsync` (design §6).
- Idempotent: if the repo already exists with the same `repo_id` and format, return success.
- The per-repo lock is an in-process mutex keyed by `repo_id`. The node is the only writer to its repos.

#### M1.N3 Prepare

**Deps:** M1.N2, M0.7

- Create `incoming/<txid>/` on the same filesystem as `repos/`.
- Stream the request into `git index-pack --strict --fix-thin --stdin --max-input-size=<limit>`, with `GIT_OBJECT_DIRECTORY=incoming/<txid>` and `GIT_ALTERNATE_OBJECT_DIRECTORIES=<repo>/objects` (plus the pool's objects once M3 adds pools). Hash the stream with SHA-256 while it goes through.
- Connectivity check over the new tips from the commands: `git rev-list --objects --stdin --not --all --alternate-refs --quiet`.
- fsync the pack, the idx and `incoming/<txid>/`, then return `PREPARED{input_sha256, size}`.
- Admission: at most `prepare_workers_per_disk` running at once. Extra streams wait before reading, so gRPC flow control pushes back on the router.
- Idempotent per `txid`: a repeated `Prepare` for a txid that already prepared returns the stored result, as long as the hash matches.

#### M1.N4 Promote and Abort

**Deps:** M1.N3

- `Promote(txid)`: rename the `.pack` into `objects/pack/`, then the `.idx` (and `.rev` if present), fsync `objects/pack/`, and record that this txid is promoted, so a repeat is a no-op.
- `Abort(txid)`: delete `incoming/<txid>/`. If the txid was promoted, do nothing: promoted objects are left for pruning (design §5.2).

#### M1.N5 Apply

**Deps:** M1.N4

- `Apply(repo, N)`: under the per-repo lock, read `ref_log[N]`, check the local refs against each `old`, run `git update-ref --stdin` with `start`/`prepare`/`commit` in one transaction, then run the PG CAS on `replicas.applied_generation` (N-1 → N).
- If the local refs already equal the `new` values, skip `update-ref` and only run the CAS. That makes a retry after a crash between the two steps safe.
- If the local refs match neither `old` nor `new`, return `FailedPrecondition` and leave it to the reconciler (heal, M2).

#### M1.N6 UploadPack

**Deps:** M1.N2

- Bidirectional stream into `git upload-pack --stateless-rpc` (HTTP) for the repo. The `Git-Protocol` value is passed through as `GIT_PROTOCOL`.
- Counts `active_upload_packs`, reported with each heartbeat (design §7.1).

*As built (N2–N6):* `node.Node` implements `transport.NodeServer` over `gitexec`. PostgreSQL sits behind `node.Store` (`RefLog`, `Applied`, `CASApplied`), and `app.NewNodeStore` provides it over sqlc queries run as the node's login.
- **Repo creation:** built in a temp directory beside its final name, then renamed, so a crash never leaves half a repo. `gc.auto=0` and `transfer.fsckObjects=true` are added to the config list.
- **Transaction record:** `incoming/<txid>/txn.json` (repo, state, input hash, size, pack name), written with temp file, fsync, rename, fsync. Prepare's repeat check and Promote's no-op both read it.
- **Prepare:**
  - a push with no pack body (deletes only) skips index-pack;
  - the input hash covers every byte the router sent, including any after the pack;
  - git failures on the input map to `transport.ErrRejected`, and any failure removes the quarantine;
  - fsync goes through an `os.Root`, so a symlink inside the quarantine can't lead outside it.
- **Promote:** renames `.pack`, `.rev` (if present), then `.idx`.
- **Apply:** returns the current generation when asked for one it already has. It answers `transport.ErrConflict` when the replica is more than one step behind or its local refs match neither side.
- **UploadPack:** checks `MinGeneration` against the node's applied generation. The new `UploadPackHeader.AdvertiseRefs` flag selects `--advertise-refs` for smart-HTTP `info/refs`.
- **New transport errors:** `ErrRepoNotFound`, `ErrConflict` and `ErrRejected`, mapped to NotFound, FailedPrecondition and InvalidArgument in both directions.
- **`ref_log.updates`:** its format lives in `internal/reflog` (hex ids; an empty string means absent).
- **Not yet:** `Heal`, `RunMaintenance` and `InternalFetch` return `errors.ErrUnsupported` until M2/M3. `RunHooks` checks that the txn is prepared and accepts.
- **Wiring and tests:** `RunNode` runs the real node, and testcluster does too unless `Options.StubNodes` is set. `TestRealNodesPushByHand` drives three real nodes through Prepare, Promote and Apply, and checks that RLS stops one node's login from moving another's replica. The node and gitexec tests also pass on Linux (Alpine git 2.54).

Found on the way, in gitexec: once a git process exits, `Run` now waits for its stdin copier while the context is live. Before, the copier could still be reading the caller's reader after `Run` returned, which raced with the caller (caught by `-race` in Prepare).

### Router write path

#### M1.R1 `pktline`

**Deps:** M0

- `internal/pktline`: reader and writer for pkt-lines (including flush `0000`, delim `0001` and response-end `0002`), side-band-64k multiplexing (channel 1 data, 2 progress, 3 error), and capability-list parsing.
- Fuzz tests for the reader. It handles untrusted input before authentication completes.

#### M1.R2 HTTP front end

**Deps:** M1.R1, M1.I1

- `GET /<org>/<repo>[.git]/info/refs?service=git-receive-pack|git-upload-pack`, `POST …/git-receive-pack` and `POST …/git-upload-pack`. Paths are normalised and validated against `repos.path` (lowercase org and name, no `..`, an optional `.git` suffix).
- The content types, the `# service=…` preamble, and the `Git-Protocol` header for v2, as `git http-backend` does them.
- Request bodies with `Content-Encoding: gzip` (git sends them for large negotiations).
- TLS 1.2+ with the certificate from config. HTTP/2 is allowed.

#### M1.R3 receive-pack state machine

**Deps:** M1.R1, M1.R2

- **Advertisement**, from PG's `refs` for the repo (design §5.1 step 2). It advertises `report-status`, `side-band-64k`, `atomic`, `quiet`, `object-format=sha1`, `push-options`, `delete-refs`, `ofs-delta` and `agent=gitdb/<version>`. An empty repo advertises `capabilities^{}`.
- **Command parsing.** The `old` OIDs must match the advertisement's view of the ref or be zero. A command whose `old` is stale is answered with `ng <ref> fetch first`, the way upstream does when the ref has moved.
- **Push options** are read when negotiated and passed to `RunHooks` (a no-op in M1).
- **Pre-checks before the tee:** in M1, only that the ref name is valid (`git check-ref-format` rules) and that nothing pushes `HEAD`. Ref rules arrive in M3.
- **Progress** goes back over side-band channel 2, for example `gitdb: replicated 3/3 (12.4 MiB)`.

#### M1.R4 Write orchestration

**Deps:** M1.R3, M0.7, M1.N3–N5

Implements design §5.1 steps 1–9:

1. Admission: authorize `write` (M1.I2), load the current replicas, require Q of them, and insert the `txns` row (`preparing`). Every PG transaction the router opens goes through `SecureTx`, which sets `gitdb.org_id` to the target repo's org (design §11.7).
2. Tee through `tee.Fanout` to every current replica's `Prepare`, and require Q `PREPARED` results with hashes that match the router's.
3. `RunHooks` on the first replica to reply `PREPARED`, with one retry elsewhere (design §5.1 step 5). It's a no-op in M1, but the call and its error handling are real.
4. `Promote` to the prepared replicas. Once Q report `PROMOTED`, update `txns` (`promoted`, `promoted_nodes`).
5. The CAS transaction from design §4.1, including the `gitdb_effective_role` re-check, the savepoint per command for non-atomic pushes, and all-or-nothing for `--atomic`. Zero rows from the `repos … FOR UPDATE` lock is an internal error, never "stale info" (F33).
6. `Apply(N)` fan-out, waiting for one success within `apply_timeout`.
7. `report-status`, matching upstream's wording for `ok` and `ng`.

A failpoint before and after each step (plan §4.3). Errors map to messages the git client shows. Retryable errors say so in the text.

*As built (R2–R4):* `internal/router` (`http.go`, `protocol.go`, `push.go`), with PostgreSQL behind `router.Store`, implemented by `store.RouterStore` (`internal/store/router.go`). The HTTP front end resolves the path, authenticates, then authorizes. An anonymous caller gets `401` for anything it can't read, an authenticated one gets `404`, and a reader pushing gets `403`. Non-`hot` repos get `503` until archiving lands. TLS comes from `https_cert_file`/`https_key_file` (TLS 1.2 minimum). Without them the router serves plain HTTP and warns, which the test cluster uses. Commands are checked against PG's refs before any pack byte is teed: a bad ref name gets `funny refname`, a stale `old` gets `fetch first`, and deleting `repos.head`'s branch gets `deletion of the current branch prohibited`. Then come admission, tee, hooks, promote, the CAS and Apply. A delete-only push tees an empty body. The CAS runs detached from the client's context, with its own 30s deadline, so a hang-up after promote never leaves the outcome undecided. A pack every replica rejects is reported as `unpack index-pack failed`. Anything else that loses quorum is reported as retryable. `apply_timeout` and `read_wait` run on real time, because they are latency bounds. The injected clock is for TTLs. Failpoints: `router/before-prepare`, `after-prepared`, `before-promote`, `after-promote`, `before-commit`, `after-commit`, `after-apply`, and `router/commit-no-org` for F33. Metrics: `gitdb_pushes_total{outcome}` and `gitdb_push_phase_seconds{phase}`. Node repos are created with `--initial-branch=main`, matching the `repos.head` default. Keeping a node's `HEAD` in step with a changed `repos.head` arrives with the admin API that can change it.

### Router read path

#### M1.R5 Read routing

**Deps:** M1.R2, M1.N6

- Pick a replica per design §6 step 1: current replicas only, a stable `repo_id` hash for locality, the load signals, and `read_locality_slack`.
- `read_wait`: if no replica is current, wait for one (polling `replicas` every 50ms) up to `read_wait`, then serve the highest generation and count it in the freshness-violation metric.
- Proxy the request body and response to the chosen node's `UploadPack` stream without buffering whole packs.

#### M1.R6 Protocol v0 and v2 over HTTP

**Deps:** M1.R5

- **v2:** `ls-refs` and `fetch`. The router issues a session token (design §6 step 4, signed with the current `router_keys` entry; M1 seeds one key at bootstrap) in a response header, and routes later requests that carry it to the pinned replica, falling back to any replica at ≥ the advertised generation.
- **v0:** the advertisement and each negotiation POST are routed to a current replica. That's safe because objects are only added within `prune_grace` (design §6), so no token is needed.
- **A race git already has:** a ref that moves between the advertisement and the fetch can make `upload-pack` answer `not our ref`. Stock `git http-backend` behaves the same way. A differential test checks that the error matches, and the client simply retries.

*As built (R5–R6):* `internal/router/fetch.go`. The replica choice follows design §6 step 1. The router's in-flight count is the per-router signal. After `read_wait` with nothing current, it serves the highest healthy generation and counts `gitdb_read_freshness_violations_total`. Bodies stream through `UploadPack` in both directions, with no buffering. **Deviation:** there is no v2 session token yet. Each request is routed on its own to a current replica, which is at or above any generation advertised earlier (design §6 step 4, "As built"). `router_keys` stays unused until SSH and session tokens need it.

### Identity (minimal)

#### M1.I1 Token authentication

**Deps:** M0.4

- The token format: prefix, 256-bit random body, CRC32 suffix (design §11.2). Generation, parsing and checksum check.
- HTTP Basic (password = token) and `Bearer`. A `401` with `WWW-Authenticate: Basic realm="gitdb"` when there are no credentials, or when the repo isn't `public_read`.
- Look up `sha256(token)` in `credentials`, check expiry, revocation and whether the principal is disabled, and update `last_used_at` lazily (at most hourly).

*As built:* `internal/auth`. Tokens are `gdb_<pat|svc|ses>_` + 43 base62 characters (256 bits) + 6 base62 characters of CRC32 over everything before them. `ParseToken` rejects a wrong prefix, length, alphabet or checksum before any database call. `Authenticator` caches lookups, including failed ones, for `authz_cache_ttl`. A revoked token therefore stops working within that TTL; NOTIFY invalidation arrives in M3. Lookups go through `gitdb.lookup_credential`. `last_used_at` is set through `gitdb.touch_credential` (migration 0002, SECURITY DEFINER). It updates at most hourly, checked both in the router and in SQL. `Authorizer` caches `gitdb_effective_role` per (principal, credential, repo), and gives anonymous callers `read` on `public_read` repos. `store.AuthStore` is the PostgreSQL side, tested as `gitdb_router` against org grants, scopes, a public repo and a revoked token. The router can't read a repo until it knows the org, so it resolves a path in two steps: `GetOrgByName` on the unfenced `orgs`, then `GetRepoByPath` inside `SecureTx` (design §11.7).

#### M1.I2 Authorization

**Deps:** M1.I1

- Call `gitdb_effective_role`, cached for each (principal, credential, repo) for `authz_cache_ttl`. NOTIFY-based invalidation arrives in M3. In M1 the TTL is the only bound, and pushes are re-checked at commit anyway.
- `read` for `upload-pack`, `write` for `receive-pack`. If the principal can't read the repo, the answer is `404` rather than `403`, so repo names don't leak.

#### M1.I3 Admin API, bootstrap and CLI

**Deps:** M1.I2

- `gitdb-admin bootstrap --name <admin>`: creates a site-admin principal and prints a token once.
- `/api/v1` (JSON over HTTPS): `POST/GET /orgs`, `POST/GET/DELETE /orgs/{org}/repos` (create takes the org's `default_protection_level`; changing a repo's level is audited, and lowering it needs a second admin, design §11.6. Create also allocates the replica set: 3 nodes chosen by free capacity, then `CreateRepo` on each), `POST/DELETE /tokens`, `POST/DELETE /grants`, `POST /service-accounts`. Every change writes `audit_log` in the same transaction.
- `gitdb` CLI: `gitdb org create`, `gitdb repo create|list|delete`, `gitdb token create|revoke`, `gitdb grant add|remove`. Config is in `~/.config/gitdb/config.yaml` (server URL and token).

*As built (I3):*
- **PostgreSQL side.** Migration 0003 adds the `gitdb.admin_*` SECURITY DEFINER functions (design §11.4). It also gives `gitdb_owner` read and insert on `audit_log`, and makes `gitdb_migrator` a member of `gitdb_owner`, which bootstrap needs. The functions raise `42501`, `P0002` and `23505`. `store.AdminStore` maps them to 403, 404 and 409.
- **API.** `internal/adminapi` serves `/api/v1` on the router's HTTPS listener, beside git, and shares its authenticator. The routes are `whoami`, `orgs`, `users`, `tokens`, `orgs/{org}/repos`, `…/repos/{repo}/protection`, `orgs/{org}/service-accounts` and `orgs/{org}/grants`. Grants sit under the org rather than at `/grants`, because a repo grant can only be read under its org's context.
- **Repo create.** It picks `replication_factor` active nodes with a fresh heartbeat, most free space first. It writes the repo and replica rows, then calls `CreateRepo` on each node. If a node fails, the repo is soft-deleted again and the API answers 503. Delete is soft and frees the path (`<path>.deleted-<id>`). Removing the replicas' data is M2.
- **Protection levels.** Raising takes a repo admin. Lowering records a request, and a different admin confirms it within a day. Anything involving `regulated` takes a site admin.
- **Bootstrap.** `gitdb-admin bootstrap --name` refuses when a site admin already exists.
- **CLI.** `internal/cli`, used by `cmd/gitdb`. The config is `~/.config/gitdb/config.yaml`, and `gitdb login --server --token` writes it.
- **Tests.** `TestAdminAPIAndCLI` covers the whole flow through the CLI and then git: scoped tokens, revocation, cross-org 404, the second-admin rule, service accounts and audit rows.

### Tests

#### M1.T1 E2E scenarios (`test/e2e`)

Each scenario runs against compose with each client from plan §4.7:

- create a repo, push `main`, clone, fetch an update, `git ls-remote`;
- push a branch and a tag together, both `--atomic` and not, with one ref rejected for a stale `old`;
- `--force-with-lease`, push options, `--quiet`, deleting a branch;
- thin packs (push after a fetch, so the client sends deltas against objects the server has);
- a large push (1 GiB of random blobs) with progress output, then a clone that checks the checksum;
- `public_read`: an anonymous clone works, an anonymous push gets `401`.

*As built (T1):*
- **Where.** `test/e2e` (build tag `e2e`) runs against the compose cluster over HTTPS. Compose now gives the router its certificate (`GITDB_HTTPS_*`). The test mints a site-admin token in PostgreSQL under its own name, so it works on a cluster that is already bootstrapped. It then sets up orgs, users, grants, tokens and repos through the admin API.
- **How it runs.** `make test-e2e` (`scripts/e2e.sh`) runs the compiled test binary in three client containers in the compose `e2e` profile: `e2e-git-oldest` (alpine 3.13, git 2.30.6), `e2e-git-node` (the node image's git, 2.54.1) and `e2e-git-latest` (alpine edge, git 2.56.1). The latest container also runs go-git v5.19 in-process. `gitexec.Options.Client` skips the server-only checks (minimum version, reftable) so 2.30 can run as a client. `go test -tags e2e ./test/e2e` runs the same suite from the host.
- **git scenarios.** Push, clone, fetch and `ls-remote` over v0 and v2, with an `fsck --strict` of the clone. A branch and an annotated tag pushed together with a stale lease on a third ref: `--atomic` changes nothing, and without it the branch and tag land while the stale ref is refused. A lease that holds, push options, `--quiet` (no output at all), and a delete. A thin-pack push after a clone, followed by `fsck` of a mirror. A large push of incompressible blobs with `--progress`, which must show `Writing objects: 100%` and the router's `replicated` line. A clone after it checks every file's sha256. `public_read`: an anonymous clone and `ls-remote` work, an anonymous push fails authentication, and the `receive-pack` advertisement is `401`.
- **go-git scenarios.** Push, clone, fetch and list. Atomic with a stale lease changes nothing. A non-atomic push carries push options. A delete. An anonymous clone of a public repo works, and an anonymous push gets `ErrAuthenticationRequired`.
- **Not covered: JGit and libgit2.** They are moved to [M3.T1](m3-protocol-identity-maintenance.md#m3t1-compatibility-over-ssh), which already runs every client over SSH, and will cover them over HTTPS too. JGit needs a JVM harness, and libgit2's only Go binding (git2go) has been unmaintained since libgit2 1.5. Both bring a second runtime into the test images, which needs a decision of its own.

#### M1.T2 Differential harness

- `test/e2e/diff`: runs each push scenario against `git http-backend` (behind a tiny Go CGI host in the same compose) and against GitDB. It compares the client's exit code, stdout and stderr (normalised: hostnames, timings, the progress lines that are allowed to differ), the resulting refs, and `git fsck` of a fresh clone.

*As built (T2):* `test/e2e/diff` (build tag `integration`) serves stock `git http-backend` through `net/http/cgi` next to a test cluster, instead of in compose, so it runs with `make test-integration`.
- **Push scenarios.** It runs 21: create, multi-ref create, fast-forward as a thin pack, non-fast-forward, force, delete, delete of a missing ref, branch from existing objects, lease holding, stale and absent, atomic all-ok and one-rejected, non-atomic one-rejected, push options, quiet, annotated and lightweight tags, tag update refused, funny refname, a ref outside `refs/`, and deleting the current branch.
- **What it compares.** Each scenario pushes the same objects to both sides. It compares the exit code, the per-ref `--porcelain` status (flag, refspec, summary), `ls-remote` afterwards, and `git fsck --strict` of a fresh mirror clone.
- **Raw report-status.** Hand-built requests with no side-band compare report-status pkt-lines for a stale old, a create over an existing ref, a funny refname, a delete with a wrong old, a mixed push and an atomic mixed push.
- **Fetch.** Mirror clones over v0 and v2 from both sides must hold the same refs, the same HEAD and the same `ls-remote --symref`.
- **Not compared.** `ng` reasons and stderr are logged but don't fail the test. Git only displays them, and stock prints its own internal lock errors there. GitDB says `fetch first` where stock says `incorrect old value provided`, `reference already exists` or `deletion of the current branch prohibited`, depending on which check fires first.
- **What it found.** GitDB rejected deleting a missing ref as `funny refname`, where stock answers `ok`, and its atomic failures named only the failing ref. Both now match stock (design §5.1 step 2).

#### M1.T3 Linearizability (no faults)

- `test/linearizability`: the register-with-CAS model and the session check from plan §4.5. A workload generator uses real `git push` against hand-built commits.

*As built (T3):*
- **Where.** `test/linearizability`. `model.go` is the plan §4.5 model for porcupine. Each repo is a partition, and its state is the whole ref map. A push is a CAS over the refs it names, all of them for `--atomic`. A read must see the whole map. Pushes are classified as applied, rejected (a lease didn't hold), failed (refused before the commit point) or unknown (maybe applied, F7). Unit tests cover stale reads, double CAS wins, a rejection whose lease held, unknown outcomes and atomicity.
- **Workload.** `workload_integration_test.go` runs 16 clients against 2 repos of 4 refs each, through both routers of a 3-node cluster. Each client builds root commits with `commit-tree`, and 5% carry a 1 MiB blob. Pushes use real `git push --force-with-lease` against the client's last view, single-ref or `--atomic` across two refs, with some deletes. Reads use `git ls-remote`.
- **Read-your-writes.** It needs no separate session check. A client's fetch starts after its push returned, so real-time order already puts it later.
- **Result.** The exit run (`LIN_OPS=10000`) passed: 10,000 operations in 4m15s, 39 ops/s on a laptop. They were 1,144 applied pushes, 3,325 rejected (16 clients contending for 8 refs) and 5,531 reads, and the invariant checker was clean afterwards. Routine runs use 1,000 operations.
- **What it found.** An early run showed about 5% of pushes failing with "retry" and no faults injected, because admission demanded Q replicas already at the newest generation while the last commit's Apply was in flight. The same code answered "fetch first" when a commit landed between its ref read and its replica read, which is a false "stale". Admission now re-reads both at one generation and waits up to `read_wait` for Q current replicas (design §5.1 step 1).

#### M1.T4 Fault rows

- **F1:** e2e kills `git push` at 10%, 50% and 99% of the upload. Expect no ref change, the `txns` row aborted, and `incoming/` cleaned when the router's `Abort` runs.
- **F2, F3:** a testcluster failpoint crashes one or two nodes during Prepare. Expect success with Q=2, or a retryable error.
- **F10:** two routers in testcluster race pushes to the same ref, checked by linearizability.
- **F25:** budget exhaustion with 64 concurrent 64 MiB pushes and a small budget. Expect bounded RSS, admission errors after `admission_wait`, and no leaked chunks.

*As built (T4):* `internal/testcluster/fault_integration_test.go` (tags `integration failpoints`), with real git against real nodes. **F1:** raw requests that break off at 10%, 50% and 99% of a 4 MiB pack. Each leaves no ref, an aborted txn and an empty `incoming/` on every node. **F2/F3:** `node/bulk-rpc` crashes one or two nodes as Prepare opens. With one down the push reports `replicated 2/3` and a clone works. With two down the client is told to retry, the txn is aborted, and the push succeeds after a restart. **F10:** two routers, ten rounds of concurrent pushes to `main`. Exactly one wins each round, and PG's ref is the winner's commit. The full linearizability check is M1.T3. **F25:** 16 concurrent 2 MiB pushes with a 2 MiB budget, 64 KiB gRPC windows and nodes slowed by a delay failpoint. Some are admitted, the rest are told the router is busy, and `gitdb_tee_buffer_bytes_in_use` and `gitdb_tee_chunks_outstanding` return to 0. The 64 × 64 MiB run in the plan is for the compose cluster. This row found a deadlock: pushes queued behind a node's `prepare_workers` held budget the running pushes needed. A push in flight now waits at most `tee_drop_after` for budget, then fails with `tee.ErrStalled` (design §5.2). Under `-race`, F1 also found a use-after-free in the gRPC server: a node handler could return while gitexec's stdin copier was still reading the request frame, and the handler's cleanup freed that pooled buffer under it. `frameReader` now frees frames only under its lock, and a frame that arrives after close is dropped. **F33:** `router/commit-no-org` runs the CAS under an org that matches no row. The client sees an internal error, never `stale`, and the refs are unchanged. The CAS is also tested on its own against PostgreSQL (`internal/store/router_integration_test.go`).

#### M1.T6 Tenant isolation tests

- Negative tests run as each database role (design §11.7): a cross-org read returns 0 rows, a cross-org write errors, and a missing org context fails closed. They also cover `SELECT … FOR UPDATE` and `INSERT … ON CONFLICT DO UPDATE` under the policies, both of which the §4.1 CAS uses.
- **F33:** a failpoint drops the org context before the CAS. The push fails as an internal error, and no ref changes.

*As built (T6):* `internal/store/tenant_integration_test.go`. Under org B's context, the router reads 0 of org A's rows in every fenced table, updates 0, and gets `42501` inserting into org A. `FOR UPDATE` on org A's repo locks nothing. `INSERT … ON CONFLICT DO UPDATE` onto org A's existing ref fails whichever `org_id` it claims, and the ref is unchanged. `admin_create_repo` across orgs fails closed. The CAS run under the wrong org returns `ErrNoOrgContext` (F33 at the store level).

The other roles are covered too. A node can't read `refs`, `txns`, `credentials` or `grants`, and can't write `refs`, `repos` or `ref_log`. It does read `repos` across orgs, by design. The reconciler can't write `refs`. Backup can't write at all. The router can't touch `credentials`, `grants` or `principals` except through the definer functions. M0's tests already cover a missing org context and the org fence.

#### M1.T5 Invariant checker, complete for M1

- Add I2 (local refs equal PG refs at `applied_generation`, read with `for-each-ref` on each node) and I1 (objects reachable from PG refs present on ≥ Q replicas, through `cat-file --batch-check`).

*As built (T5):* `invariant.LocalRefs` (I2) and `invariant.ObjectsOnQuorum` (I1) are in the default set. They run when `Env.Nodes` is set.
- **I2** rewinds PG's refs through `ref_log` to each healthy replica's `applied_generation` and diffs them against the replica's refs. If the replica applied while it was being read, it is read again.
- **I1** needs `write_quorum` healthy replicas to hold every object reachable from PG's refs.
- **Unreachable nodes** are skipped rather than failed.
- **Two `Nodes` implementations.** The test cluster's reads node disks with `for-each-ref` and `rev-list --objects`, and every cluster test now ends with I1 and I2. `invariant.Remote`, behind `gitdb-admin check --full`, works over `UploadPack`. Refs come from the v0 advertisement. Closure is proved by fetching a full pack for PG's tips into a scratch repo, then `index-pack --strict` and `rev-list --objects` there. A replica missing an object can't serve that pack.
- **Tests.** `TestReplicaChecks` uses fake nodes, and `TestInvariantsOverRPC` uses real nodes with deleted packs and a moved ref.

---

## First numbers (2026-12-12)

These come from `GITDB_E2E_NUMBERS=1 GITDB_E2E_LARGE=1073741824 GITDB_E2E_IMAGES=e2e-git-node make test-e2e`, using git 2.54.1 in a compose container.
- **Setup.** One laptop running Docker Desktop on macOS (7.9 GB VM). Three nodes share the VM's disk with `core.fsync=all`, and every internal link goes through toxiproxy with no toxics.
- **Push phases.** These come from the router's `gitdb_push_phase_seconds`. Client latency is the whole `git push`, including its HTTP round trips.

| small pushes (one commit) | client p50 / p90 / p99 | prepare p50 / p99 | promote p50 / p99 | commit p50 / p99 | apply p50 / p99 | router total p50 / p99 |
|---|---|---|---|---|---|---|
| 1 client, 50 pushes (15/s) | 55 / 71 / 90 ms | 20 / 60 ms | 5 / 14 ms | 3 / 7 ms | 12 / 29 ms | 43 / 112 ms |
| 8 clients, 400 pushes (40/s) | 157 / 236 / 300 ms | 57 / 154 ms | 13 / 53 ms | 7 / 31 ms | 27 / 77 ms | 110 / 256 ms |

- **Clone throughput** (1 GiB of incompressible blobs, bare clone, 3 runs): v2 median 26 MiB/s (best 40 MiB/s), and v0 median 18 MiB/s.
- **Large push throughput.** 1 GiB pushes ran at 3–4 MiB/s, against about 11 MiB/s for 256 MiB in the same setup. Throughput drops a lot with size. The prime suspects are the Docker Desktop VM disk, with three nodes each fsyncing a 1 GiB pack and `index-pack` on one disk, and toxiproxy in the bulk path. Prepare dominates small pushes too. This is not tuned in M1. The multi-host benchmark (M2.B1) has to say whether the cause is the environment or the tee and prepare path, before any optimisation.

## Exit criteria

- E2E: create, push, clone and fetch over HTTPS with every client in plan §4.7.
- Fault rows F1, F2, F3, F10, F25 and F33 pass.
- Tenant isolation tests (M1.T6) pass for every role.
- Linearizability: 10,000 operations across 16 clients with no violations. The invariant checker is clean after every test.
- The differential harness passes every M1.T1 push scenario.
- First numbers recorded, on the compose cluster only: push latency by phase, and clone throughput.

## Out of scope

SSH, OIDC, ref rules, hooks (the call exists, but no logic), the reconciler's loops, healing, maintenance and backups. A replica that falls behind in M1 stays behind until M2. Tests that would need healing belong to M2.

## Risks for this milestone

- **Matching `receive-pack` output.** Git's own tests check exact strings in places. Start with the differential harness (M1.T2) and grow it before adding features.
- **The `--fix-thin` base lookup through alternates** must see the repo's objects but must never write into them. A test checks that a failed Prepare leaves `objects/` byte-for-byte unchanged.
- **The cgroup setup** needs privileges in compose. Fall back to `nice` and `ionice` with a startup warning when cgroup delegation isn't available.
