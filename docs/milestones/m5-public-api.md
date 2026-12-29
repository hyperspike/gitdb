# M5 — Public git API for the forge

Status: **Code-complete**. Built 2026-12-20 and tested end to end:
- Phase 1 (R1, R2, R4, E1, S1): the public API's reads, the ref event stream and single-node mode;
- Phase 2 (W1–W5): server-side writes through the push path, with SpeculativeMerge from Hagane spike 4;
- Phase 3: A1 (the forge's AuthzProvider), A2 (the forge's tokens), A3 (acting for a user) and M1 (the repo model, with transfers between orgs);
- T1, the differential tests;
- R3 (the page views, with their latency budgets), from Hagane spike 3;
- the importable Go client: the public contract and a thin dialer in the `github.com/hyperspike/gitdb/api` module;
- `gitdb.admin.v1.AdminService`: orgs, repos (with forks and transfers since M6.A1) and users over gRPC on the public API listener, so the forge needs one protocol (see M5.R1's as-built);
- `gitdbtest`, for the forge's tests: single-node gitdb in-process on a PostgreSQL server the caller runs, with a forge service account (act_as, site admin) and `CreateOrg`, `CreateRepo`, `CreateUser`, `Push`, `PushAs`, `LsRemote`, `PrincipalID`, `Advance` and `Client` helpers (`pgtest.Connect`, `testcluster.Options.Postgres` and `RealTime` underneath). `Options.AuthzProvider` (a unix socket) and `AuthzMaxTTL` put the router under a forge's AuthzProvider; `TestAuthzProvider` runs one on the generated stubs alone.

Still open: T2 and the `upload-pack` p99 exit criterion need benchmark hardware. · Plan: [plan.md §5](../plan.md#m5--public-git-api-for-the-forge) · Previous: [M4](m4-production-readiness.md) · Next: [M6](m6-forge-followups.md)

**Goal:** a forge with no local repos and no `git` binary can render, edit and merge everything through gitdb. Hagane, the Hyperspike forge, is new code, built API-first. Its architecture draft (`hagane/docs/README.md` §4.1, §4.4, §4.5 and §6) chose gitdb as its only storage path. This milestone reverses one v1 non-goal, "a server-side merge or edit API" (design §1). The other v1 non-goals stand: LFS, multi-region, millions of repos, packs of hot repos in object storage, and SHA-256.

**Why it's needed.** Hagane's research (`hagane/docs/research/gitdb.md`, "Forge-relevant gaps") found six gaps between gitdb and a forge:
1. There is no API for reading content: no tree, blob, log, diff, blame, archive or merge-base.
2. There are no server-side writes, so PR merges and web edits are impossible.
3. There are no post-receive hooks or events.
4. gitdb's identity model overlaps the forge's.
5. The repo model lacks a few things: there's no endpoint for setting HEAD, and `refs/pull/*` needs ref rules.
6. gitdb is unproven at scale.

M5 closes gaps 1–5. Gap 6 stays with M2's benchmark and open question 3.

**Gates:**
- **Hardware validation.** M4's hardware validation (the soak, B1, LazyFS and the game day) must finish before anyone outside this team uses M5. Design work and Phase 1 can start now.
- **Read RPCs (R2, R3).** These are designed together with the forge's OpenAPI operations (Hagane spike 3, "page-shaped gitdb RPCs"), not here alone.
- **Token issuer (A2).** The forge issues tokens and gitdb verifies them, or both trust the IdP (Hagane architecture §8 open 2). *Decided 2026-12-20: the forge issues them.*
- **Speculative merge (W3).** Its shape comes from Hagane spike 4: `MergeBranch` and a merge-queue batch on `merge-tree --write-tree`, through Promote and the CAS.

The phases line up with Hagane's build stages. Phase 1 is stage S1, and it runs in parallel with the forge's stage S0. Phase 3's authz work is needed by stage S2. Phase 2 is stage S3.

---

## Work items

### Phase 1: reads, events and single-node mode

#### M5.R1 API package and serving path

**Deps:** M4

- A new proto package, `proto/gitdb/git/v1`, separate from `gitdb.node.v1` and `gitdb.hook.v1`. It is a public contract, so it gets stricter rules than the node protocol:
  - `buf breaking` against the last release;
  - only fields that are added, never renumbered (§8);
  - documented error codes;
  - pagination with opaque page tokens.
- Generated Go clients are published for the forge, Codeboard and forge-operator.
- **To decide here first: where the API is served.**
  - *Proposed:*
    - the router terminates the API, handling authn, authz (M5.A1) and replica selection (M5.R4), and forwards to one node;
    - the node runs it on a **third listener**, beside its control and bulk listeners, with its own cgroup weight and admission limit;
    - this keeps blame or archive load off the control plane (the starvation the [tee spike](../spike-router-tee.md) showed) and bounds its effect on `upload-pack`.
  - *Alternative:* a separate stateless API tier that reads the nodes over `InternalFetch`-style RPCs. It adds a hop and duplicates the router's routing, so it's not preferred.
- **mTLS and role identities** for the new listener, the same as M4.X1.

*As built (R1):* the proposed shape, taken as the decision.

*Added 2026-12-20, AdminService:* `proto/gitdb/admin/v1/admin.proto`, served by the router on `api_listen` next to the git services (`client.Admin` in the Go client).
- **RPCs:** `CreateOrg`, `GetOrg`, `ListOrgs`, `CreateRepo`, `GetRepo`, `ListRepos`, `RenameRepo`, `DeleteRepo`, `CreateUser` and `GetUser`.
- **Same code as REST.** Each RPC runs the same operation as its REST twin (`internal/adminapi/ops.go`): name checks, placement and rollback for `CreateRepo`, and the PostgreSQL admin functions' permission checks.
- **Errors** map to gRPC codes: PERMISSION_DENIED, NOT_FOUND, ALREADY_EXISTS, FAILED_PRECONDITION, INVALID_ARGUMENT, and UNAVAILABLE for too few live nodes.
- **Repos** are named by `gitdb.git.v1.Repository`, an id or a path. `GetRepo`, `RenameRepo` and `DeleteRepo` first check that the caller can see the repo (as `ListRepos` would list it). A repo the caller can't see is NOT_FOUND, where REST's org-scoped routes answer 403.
- **Credentials** are the public API's. `gitdb-acting-for` is refused as INVALID_ARGUMENT, since admin calls are the caller's own.
- **Not under the AuthzProvider.** These calls stay on gitdb's own roles even with an AuthzProvider configured.
- **Not covered:** grants, teams, tokens, issuers and the rest stay REST-only until the forge needs them.
- **Test:** `TestAdminService` in `gitdbtest`.

*Added 2026-12-20, a service account as site admin:* `CreateOrg`, `CreateUser` and `GetUser` need a site admin, and only users could be one. Now `gitdb service-account site-admin <org> <name> on|off` (`PUT /api/v1/orgs/{org}/service-accounts/{name}/site-admin`) turns it on and off for a service account (migration 0034).
- **Who:** site admins only. The change is audited as `principal.site_admin`.
- **Last admin:** turning off the last active site admin is refused (409), so the cluster always keeps one.
- **Scoped JWTs:** a trust policy can map a workload's JWT onto such an account. The admin API (REST and gRPC) now refuses a JWT whose scope narrows it (repos, ref patterns, or a max role below admin), as it already refused scoped tokens; `whoami` still answers. Before this, PostgreSQL's admin checks saw only credential rows' scopes, so a read-scoped trust policy onto an admin account could administer.
- **Test:** `TestServiceSiteAdmin` in `internal/testcluster`. `gitdbtest` now uses the command instead of SQL.

*Added 2026-12-20, identities over AdminService:* `GetIssuer`, `LinkIdentity` and `UnlinkIdentity`, so a forge issuing user tokens (A2) links each user it syncs to its token subject. Without the link, auto-provisioning would refuse the name, which the sync has already taken.
- **Issuer by URL:** the issuer is named by its URL, exactly as registered. Registering one stays on the CLI and REST, as a one-time ops step.
- **GetIssuer** sees what `gitdb issuer list` does: site-wide issuers for any caller, and an org's issuers for its admins.
- **Re-linking:** linking a subject again to the same user is now a no-op, without an audit row (migration 0035, also over REST). A subject linked to another user is ALREADY_EXISTS (409); moving it is an unlink, then a link.
- **Unlinking** takes effect on the next request, since identity lookups aren't cached.
- **Test:** `TestAdminServiceIdentities` in `gitdbtest`.
- **Proto.** `proto/gitdb/git/v1` (common, repository, ref, commit, tree, diff, blame, archive), generated into `internal/gen/gitdb/git/v1` (since 2026-12-20, `api/gen/gitdb/git/v1` in the `api` module), linted with buf's STANDARD rules (every RPC has its own request and response types). Every request's field 1 is a header whose field 1 is the `Repository`, by id or `org/name`; every response's field 1 is a `ResponseHeader` with the generation and repo id. Paths, messages and identities are `bytes`, since git doesn't require UTF-8. `common.proto` documents the status codes.
- **Router.** `api_listen` (default `:9443`) serves gRPC with the HTTPS certificate (`internal/router/api.go`). It authenticates with the git front door's credentials (Bearer or Basic in the `authorization` metadata, so tokens, OIDC sessions and federated JWTs all work) and resolves the repo by path or by id. By id, it gets the org from `gitdb.repo_org` (migration 0025) and then reads the repo under the org fence. Authz is the same as for fetch: a repo the caller can't read is NOT_FOUND, or UNAUTHENTICATED for an anonymous caller. RefService and RepositoryService's Exists and ObjectFormat are answered from PostgreSQL. Every other read is **forwarded as raw frames** through `grpc.UnknownServiceHandler`: the router decodes only the first request's header (protowire), rewrites it to name the repo by id with `min_generation` set to the generation it chose, adds the repo's HEAD and object format as metadata, and copies frames both ways. A new read RPC therefore needs no router change. The router tries up to 3 replicas while nothing has been sent yet (`gitdb_api_replica_retries_total`). Metrics are `gitdb_api_requests_total{method,code}` and `gitdb_api_seconds{method}`, and each call writes one access record with `transport=api`. The router drains the API with the other front doors: GracefulStop within `drain_timeout`, then Stop.
- **Node.** A third listener, `read_listen` (default `:7003`, advertised as `nodes.read_addr`, migration 0025), runs its own gRPC server (`tgrpc.NewReadServer`). On it only router certificates may call `gitdb.git.v1.*` (`rolesFor`). `internal/gitapi` serves the reads. Admission is `read_concurrency` (32) requests at once, each bounded by `read_timeout` (60s). Its git processes are a new resource class, `gitexec.Read`, started in `read_cgroup` when one is set and otherwise under nice/ionice like bulk work. The router reaches the listener through `transport.NodeClient.Reads()`, so the depguard rule that keeps gRPC out of the router exempts only `internal/router/api*.go`.
- **Packaging.** Compose exposes `:9443` and advertises `nodeN:7003`. The chart and gitdb-operator add the `read` (7003) and `api` (9443) ports, the Service port `router.service.apiPort` and the NetworkPolicy rules.
- **Not done:** `buf breaking` against a release (there is no release yet; the Makefile's check against `main` covers the package from the next commit on), published clients, and moving Create, Delete and Fork behind the API (the REST admin API still does them).

#### M5.R2 Read services

**Deps:** M5.R1

These are built on `internal/gitexec`, which already has the `cat-file --batch` ObjectReader, IsAncestor and NewObjects. Each service runs `git` the way the node does today, with the pinned config and no shell. Every RPC has a size or time cap, and a capped response says that it was truncated.

| Service | RPCs |
|---|---|
| `RepositoryService` | Exists, Size, Languages, ObjectFormat. Create, Delete and Fork (pools) move behind the public API from the REST admin API, which keeps working. |
| `RefService` | ListRefs (paginated, by prefix), FindBranch, FindTag, FindDefaultBranch, RefExists. Refs come from PostgreSQL, the source of truth, at the response's generation. |
| `CommitService` | GetCommit(s), ListCommits (path, range, author, pagination), CountCommits, IsAncestor, MergeBase, LastCommitForPaths |
| `TreeService` / `BlobService` | GetTreeEntries (recursive, paginated), GetBlob(s) (streamed, size-capped), path at revision |
| `DiffService` | CommitDiff, CompareDiff, DiffStats, RawPatch, FileList with renames |
| `BlameService` | Blame (range-limited, streamed) |
| `ArchiveService` | GetArchive (tar or zip, streamed). The cache key is the tree id, and the cache sits on the node beside the repo. |

- Commit-graph and bitmaps from maintenance (design §8.1) are expected to be present. LastCommitForPaths and CountCommits depend on the commit-graph for their latency.
- **Tests:** per-service tests against real repos, plus differential tests against the `git` CLI (M5.T1).

*As built (R2):* every RPC in the table except Create, Delete and Fork, in `internal/gitapi`.
- **What a caller can read (F5).** A revision is HEAD, a branch or tag name, a full ref name or a full object id. Expressions (`main~1`, `a..b`), abbreviated ids and anything git's DWIM would read as more than a ref are refused. A name resolves through `refs/heads/` then `refs/tags/`, with one `cat-file --batch-check` for all of a request's revisions. An object id must be a commit some ref reaches (`UnreachableWant`, upload-pack's own rule), so a force-pushed-away commit or another fork's objects in a shared pool are NOT_FOUND. Trees and blobs are addressed by revision and path only, never by bare id. Paths are literal pathspecs (`--literal-pathspecs`), with no `..`, empty segments or NUL.
- **How each RPC runs.**
  - Commits are parsed from `cat-file --batch`: author and committer with time and zone, subject as git's `%s`, body capped at 64 KiB, `signed` from gpgsig headers, and trailers.
  - ListCommits and CountCommits use `git log --format=%H` with the filter (`--fixed-strings` for author), then read the commits.
  - LastCommitForPaths is one path-limited `log --name-only -z` walk that stops when every path has its commit, within 10s (otherwise `truncated`).
  - Diffs run `diff-tree --raw --numstat -z -M` for the file list, then `diff-tree -p` split by `diff --git` headers. A type change is two patch sections and one raw entry, so the sections are joined. Patches are capped per file (512 KiB) and per call (1000 files). Larger diffs stream stats for the rest, with `files_truncated`.
  - Blame runs `blame --porcelain`, 5000 lines per call, joined into ranges, each commit sent once.
  - Archives run `git archive` of the **tree** with `--mtime` set to the commit's time, so the bytes depend only on the cache key (tree, mtime, format, prefix). They are cached under `data_dir/cache/archives` up to `archive_cache_size` (1 GiB), least recently served dropped first.
  - Languages sums blob sizes by extension (a small linguist subset; vendored and generated paths left out), cached by root tree id.
  - Size walks the replica's directory.
- **Tests:** `internal/gitapi` (over bufconn with real git: every RPC, refusals of expressions, abbreviated and unreachable ids, forged page tokens, behind-generation replicas, limits and binary detection). `TestPublicAPIReads` in testcluster runs the whole path.
- **Open:** blob reads by id (the forge has paths for every blob a diff names, so none is planned), SHA-256 repos (the code handles both id lengths; untested), and the M5.T1 differential corpus.

#### M5.R3 Page-shaped composite RPCs

**Deps:** M5.R2, Hagane spike 3

- RPCs shaped around forge pages, so each page needs only a few calls. Examples:
  - `GetTreeWithLastCommits` (repo home and tree);
  - `GetPullRequestView` (merge base, file list with stats, mergeability);
  - `GetBlobView` (blob, last commit, size and language).
- They are defined together with the forge's OpenAPI operations for the repo home, tree, blob, commit, compare, PR files and blame pages.
- Each page gets a latency budget on single-node gitdb, and the budgets go into the exit criteria.

*As built (R3), 2026-12-20, with Hagane spike 3 (`hagane/docs/spikes/page-views`):* a read service, `ViewService` (`proto/gitdb/git/v1/view.proto`, `internal/gitapi/view.go`), forwarded to a replica like the R2 reads. Three RPCs cover the pages that would otherwise take several calls; the rest are one or two existing RPCs.

| Page | RPCs |
|---|---|
| Repo home, tree | `GetTreeView`: the commit, one page of entries (directories first) with each entry's last commit, the commits those name (deduplicated), the README (`README.md`, `README`, `README.*`; up to `readme_limit`, 512 KiB by default) and, with `count_commits`, the commits that change the path (capped at 100,000). Each part can be skipped. |
| Blob | `GetBlobView`: content up to `limit` (1 MiB by default, 4 MiB at most), binary or not, line count, a language from the extension, and the last commit. |
| Compare, PR overview | `GetCompareView`: the merge base, ahead and behind, up to `max_commits` commits (250 by default), the file list with stats, and optionally `CheckMergeable`. |
| PR files | `CompareDiff`, by page |
| Commit | `GetCommit` ∥ `CommitDiff` |
| Blame | `BlameService.Blame` |

- Last commits come from `lastCommitIDs` (`commit.go`), shared with `LastCommitForPaths`. It runs one walk limited to all the paths, bounded to 300 commits, then a walk of its own for each path left (8 at a time). The bound exists because changed-path Bloom filters can't skip a commit that changes *some* path of a big directory: on llama.cpp's root, the unbounded combined walk went 9,322 commits deep for its oldest file and took 494 ms, against 40 ms now.
- The spike found a bug in the combined walk's merge check, now fixed. A walk limited to many paths simplifies history against all of them together, so a merge that kept one side of path p while changing path q is not TREESAME for {p, q}. Both sides then get walked, and a change to p that the merge discarded can come first. The old check asked whether any merge lay outside the ancestry of every answer's parents, so it missed such a merge whenever it sat below another path's newer answer. Now each distinct answer is checked on its own (`rev-list --merges start ^answer^@`), and a path whose answer crosses a merge is walked by itself. The regression test is `TestLastCommitAcrossDiscardingMerge`.
- Complete answers are cached by (commit, paths) in a 4096-entry LRU, so a repeated view is answered without a walk. A view by branch is the same commit until a push.
- **Latency budgets** (single node, one router, Postgres in a container, a laptop's SSD), for repos up to llama.cpp's size (11,711 commits, 58 root entries) with a commit-graph. Cold is the first call after the node starts; warm is p95 of repeats.

| Page | Cold budget | Warm p95 budget | llama.cpp, cold / warm p95 |
|---|---|---|---|
| Repo home (`GetTreeView`, count) | 400 ms | 100 ms | 165 / 44 ms |
| Tree | 400 ms | 100 ms | 110 / 32 ms (forge-operator's `internal/controller`: 256 / 29 ms) |
| Blob | 100 ms | 50 ms | 31 / 26 ms |
| Commit | 150 ms | 100 ms | 50 / 48 ms |
| Compare, PR overview (200 commits, mergeable) | 250 ms | 200 ms | 111 / 116 ms |
| PR files (50 patches) | 300 ms | 250 ms | 132 / 176 ms |
| Blame (5,000 lines) | 500 ms | 500 ms | 238 / 242 ms |

  The numbers come from `TestPageLatency` (`internal/testcluster/pages_integration_test.go`, gated on `GITDB_PAGE_REPO`), run with Xcode's git binary first on `PATH`. Through Apple's `/usr/bin/git` shim, each spawn costs about 9.5 ms against about 4 ms direct, which adds 10 to 60 ms per page. Without a commit-graph, the repo home is 310 ms cold and 96 ms warm, so maintenance's commit-graph matters for cold pages above all.

#### M5.R4 Read consistency

**Deps:** M5.R1

- Reads go only to replicas whose `applied_generation` equals the repo's generation, the same rule fetches follow (I3). This reuses the router's routing and `read_wait`.
- **Every response carries the generation** it was served at. The forge caches by `(repo, generation)` and derives HTTP `ETag`s from it.
- A request may pass `min_generation`, so a caller sees its own API write or push (read-your-writes). The router waits up to `read_wait` for a replica to catch up, then returns a retryable error.
- Reads that span several requests, such as pagination, pin the generation in the page token. A later page that can't be served at that generation fails cleanly, so a list is never mixed across generations.

*As built (R4):*
- **Replica reads.** The node resolves a request's revisions under the repo lock together with its applied generation (`Node.Pin`), so the refs it reads are exactly PostgreSQL's at that generation (I2). The response carries that generation. After the lock, git runs on object ids only, so an Apply that lands meanwhile changes nothing the request reads. The router picks a current replica as fetch does (`pickReplica`, `read_wait`). `min_generation` above the repo's generation is OUT_OF_RANGE. A replica that can't reach `min_generation` in time is UNAVAILABLE.
- **PostgreSQL reads.** RefService reads the refs and `repos.generation` in **one statement** (`RefsPage`). The commit CAS changes both in one transaction, so one snapshot has them agree. The older `Refs` read used for advertisements only guarantees refs at least as new as the generation.
- **Page tokens.** Node lists pin the resolved commit ids, the generation and an offset; every id in a token passes the reachability check again, so a forged token reads nothing a revision couldn't. A ListRefs token pins the generation and the last name. If the repo has moved on, the router rebuilds the refs at the token's generation by undoing `ref_log` rows newest first, up to 1000 generations back; past that the token is NOT_FOUND ("page token expired").
- **Test:** `TestPublicAPIReads` shows read-your-writes after a push, a ListRefs page 2 that still answers for its generation after a push deleted the ref it returns, and reads continuing with two of three replicas killed.

#### M5.E1 Ref event stream

**Deps:** M5.R1

- **Schema:** add a global `seq bigint` to `ref_log` with a forward-only goose migration (§8). It is assigned inside the existing ref CAS transaction. *To decide:* a sequence has gaps when transactions roll back, and it can commit out of order. Consumers need "everything committed before cursor X". So either serialize the assignment, which costs push latency, or have the stream hold back until the gap below the cursor closes or times out. Measure both on the M2 benchmark.
- **`EventService.StreamRefUpdates(cursor, filter)`:**
  - streams `ref_log` rows after the cursor, with a filter by org, repo or ref prefix;
  - within one repo, events are ordered by generation;
  - each event carries the repo, generation, updates (old oid, new oid, ref), `principal_id`, the acting-for principal (M5.A3), `auth_method` and `committed_at`;
  - delivery is at least once, consumers keep their cursor and resume after any restart, and handlers must be idempotent.
- `NOTIFY` is only a wake-up, never the payload. The stream reads from a PG replica where its lag allows.
- **There are no post-receive hooks.** `ref_log` is the outbox, and webhooks are a forge consumer of this stream.
- RLS: a consumer sees only the orgs its identity is fenced to. forge-operator and the forge's own workers use a cross-org role.
- `ref_log` retention (the 1 year audit tail, design §11.10) limits how far back a cursor can resume. An expired cursor gets a distinct error, so a consumer knows to resync.

*As built (E1), 2026-12-20:*
- **Ordering decision: hold back at xmin, not serialize.** Migration 0026 gives every `ref_log` row `seq` (a sequence) and `xid` (`pg_current_xact_id()`), both column defaults, so the push CAS, restore and fork write nothing new and pushes take no new lock. The stream reads in batches: a batch is the rows with `lo ≤ xid < hi`, where `hi` is `pg_snapshot_xmin(pg_current_snapshot())` when the batch began. Every transaction below it has finished and none can start below it, so a batch is final when read and has no gaps to wait out. Rows go in `seq` order within a batch. Within a repo that is generation order: the CAS takes the `repos` row lock before inserting, so the next push's `nextval` comes after this one commits, and generation *n* is final whenever *n+1* is. The cursor is (lo, hi, seq), base64url JSON, opaque to consumers. The cost is latency, not throughput: an event waits for every transaction older than it, so a long-running transaction anywhere in the database (a migration, a stuck session) stalls the stream until it ends, and `TestRefEventStream` holds one open to show this. The M2 benchmark comparison against serialized assignment was not run; serialization was ruled out because it puts a cluster-wide lock in every push.
- **`EventService.StreamRefUpdates`** (`proto/gitdb/git/v1/event.proto`, `internal/router/api_events.go`) is answered by the router from PostgreSQL. The first response carries the starting cursor; later responses carry events (filtered by `ref_prefixes`, events left with no update dropped) or, when only the cursor moved, the cursor alone at most every 10s. Each event has the repo, org, generation, updates (old/new hex, empty for create/delete), `principal_id`, `auth_method`, `committed_at` and the push's txid. `acting_for_principal_id` is the user a service acted for (M5.A3), or 0.
- **Waking:** a statement trigger sends `NOTIFY gitdb_ref_log` with no payload. Each router keeps one LISTEN connection (`store.RefLogListener`, which shares its reconnect loop with the authz listener) and wakes every stream. A caught-up stream also polls every second, for rows held back behind a transaction that sends no NOTIFY and for a lost listener.
- **Who may stream:** a repo's readers for that repo; an org's admins for the org (`gitdb.is_org_admin`, which refuses scoped credentials); a site admin for every org, through `gitdb.ref_events` (a `SECURITY DEFINER` function that checks `is_site_admin` before it reads). A scope the caller can't read is NOT_FOUND, or UNAUTHENTICATED for an anonymous caller; every-org streams by anyone else are PERMISSION_DENIED. Org and repo streams read under the org fence. Forge workers stream as the forge's service account (M5.A2): an org-admin grant streams one org, and every-org streams need a site-admin principal.
- **Cursors:** malformed is INVALID_ARGUMENT. A cursor whose `hi` is above the current horizon (another database, or a restore to an older one) is OUT_OF_RANGE, meaning "resync, then start_at_now". Nothing prunes `ref_log` yet (the retention job comes with design §11.10's audit tail), so cursors don't expire. When pruning lands it must record its horizon, and cursors below it get the same OUT_OF_RANGE.
- **Drain:** a draining router ends its streams with UNAVAILABLE before `GracefulStop` and refuses new ones, so a drain doesn't wait `drain_timeout` on streams that never end. Consumers resume from their cursor on another router. `gitdb_api_event_streams` counts the open streams.
- **Not done:** reading from a PostgreSQL replica (there is no read-replica DSN yet; on a replica, xmin would have to come from the replica's own snapshot, which works the same way).

#### M5.E2 Git access stream

**Deps:** M5.E1, M4.O3

- gitdb is the only component that sees a clone or a fetch, so it records them for the forge's security signals (Hagane's design `security-signals.md` §2.2): every upload-pack exchange, and every refusal at the git front door or of a pushed ref.
- `EventService.StreamGitAccess` streams them with `StreamRefUpdates`' cursor, scope and delivery rules, and `ListGitAccess` pages through them. Only org admins and site admins may read them: they name who read what.

*As built (E2), 2026-12-24:*
- **Table.** Migration 0044 adds `git_access`, a plain table (not partitioned: the stream reads it in id order, and gitdb partitions nothing else). Its `id` and `xid` are column defaults as `ref_log`'s `seq` and `xid` are, so the cursor is E1's: batches `[lo, hi)` of xid below the oldest running transaction, in id order. `org_id` and `repo_id` are NULL for a refusal before the path resolved, with `repo_path` the path asked for. There are no foreign keys: a record outlives the repo and principal it names, for the retention. The router inserts any org's rows (a policy of its own) and reads one org's under the fence; every org's go through `gitdb.git_access_events` and `gitdb.git_access_list`, which check for a site admin. A statement trigger sends `NOTIFY gitdb_git_access`, and each router listens (`store.GitAccessListener`).
- **What is recorded.** Each upload-pack exchange ends in a record from `endRead`, beside its access log line: an HTTP advertisement or POST, each SSH protocol v2 command, and a whole SSH v0 session (one record with the session's totals). A sniffer on the request stream parses its pkt-lines as they pass, without buffering, up to 1 MiB or the `done` line, for the kind: `ls-refs`, `clone` (wants and no haves), `fetch` (haves), or `advertise` (no request, a v0 session that wanted nothing, or another v2 command such as `object-info`). It counts wants (`want-ref` too) and haves and notes `deepen*`/`shallow` and `filter` lines. Refusals before the service ran are `auth` records: invalid credentials and rate limits (`unauthenticated`), a path that isn't there or a repo the caller can't read (`not_found`), and too low a role (`forbidden`), over HTTPS and SSH. An anonymous HTTP request answered with a challenge is parked, keyed by client address and path, for `git_access_challenge_hold` (router, default 30s): git sends one ahead of every authenticated session, and a request with credentials for the same key drops it. If none comes, it is written as a probe, reason `anonymous`, with `detail` "challenges: N" counting the challenges it stood for. At most 10,000 keys are parked; when full, the oldest is written at once, and a drain writes them all. A retry that lands on another router counts as a probe; git usually reuses its keep-alive connection, so this is rare. SSH handshake failures name no repo and aren't recorded either. A push with any ref refused for access (`forbidden`), a ref rule (`ref_rule`, including `block_force`), the policy hook (`policy`) or the secret scan (`secret`) is one `push` record naming the first such ref, its message in `detail` and how many more refs were refused. Stale and fetch-first refs aren't refusals. A push that committed and refused nothing is one `push` record with outcome `ok`, naming its first ref (`detail` "N refs" when it moved more): who pushed, with which credential, from where. What it changed stays in `ref_log`; the record is there so a forge sees where a credential that only pushes is used from (Hagane sights SSH keys from these).
- **Writing.** Records queue (10,000) for a writer that inserts up to 500 in one statement (`jsonb_to_recordset`: PostgreSQL refuses COPY into a table with row security) at least each second. A full queue or a failed write drops records and counts them in `gitdb_git_access_dropped_total`. The writer runs past the drain, so the last exchanges are written. `git_access` (default on) turns it off.
- **Retention.** The reconciler deletes records older than `git_access_retention` (7d) in batches of 5,000, and raises `git_access_pruned.xid` to the highest xid it deleted. A cursor whose `lo` is at or below it has lost records and is OUT_OF_RANGE, at the start and as each batch begins; an empty cursor starts past it.
- **Who may read.** Every org: a site admin. An org, or one of its repositories: an admin of the org (`gitdb.is_org_admin`). A repository's reader who isn't one is PERMISSION_DENIED, and a caller who can't read the repository NOT_FOUND. Lists are newest (highest id) first, `since`/`until` bound `at`, and page tokens carry the last id.
- **Tests.** `TestSniffKind` and `TestSniffBounded` (v0 and v2, shallow and partial, any chunking, the bound), `TestGitAccessWriter` (drops when full, batches, writes what is left), `TestGitAccessFrontDoor`, `TestChallenge*` (retry dropped, probe written, repeats coalesced, full map, drain), `TestGitAccessPushRefused` and `TestGitAccessRead`; `TestGitAccessStore` (fence, site-admin functions, filters, prune and its mark); `TestGitAccessStream` end to end: HTTP clones, fetches, a shallow clone, an SSH v0 clone, a ref-rule refusal and front-door refusals, scopes and who may stream, resume, lists, and a cursor retention passed; `TestGitAccessAnonymousProbe`, anonymous `git ls-remote` of a private repo recorded as `anonymous` after a 1s hold, and authenticated sessions' challenges not.

#### M5.S1 Single-node mode

**Deps:** M4.K1

- One node with one replica, `write_quorum=1` and `replication_factor=1`, for development and small installs. In that shape it is the forge's only storage path.
- **Packaging:**
  - a config profile;
  - a compose target with one node, one router, the reconciler and Postgres;
  - a Helm values preset with a `NodeSet` of one.
- The reconciler skips healing and placement work that can't succeed with one node, without alerting on it.
- **Durability limits, stated plainly:**
  - one disk loss loses every push since the last backup, so RPO is `backup_interval`;
  - the node logs a startup warning, and a `gitdb_single_replica_repos` gauge feeds an info alert in multi-node clusters.
- **Upgrade path:** adding nodes to a single-node install raises RF to 3 through normal healing, with no downtime.

*As built (S1), 2026-12-20:*
- **Profile.** A `profile` setting, common to every service, is a preset layer over the defaults: `single-node` sets `replication_factor` and `write_quorum` to 1 wherever the file, the environment or a flag didn't set them (`config.Profiles`). An unknown profile is a startup error. The node logs a startup warning that it holds the only replica of every repo, with the RPO. The reconciler logs one whenever `replication_factor` is 1, and a stronger one if backups are off too.
- **Packaging.**
  - Compose: `docker-compose.single.yml` (`make dev SINGLE=1`) runs node1, the router and the reconciler in the profile; node2 and node3 go to a `multi-node` profile nothing starts. PostgreSQL keeps its two Patroni members, which the migrate job and the e2e clients name.
  - Helm: `values-single-node.yaml` sets one router, one reconciler, a NodeSet of one and `env.PROFILE`.
  - Docs: [Kubernetes](../ops/kubernetes.md#single-node-mode) covers the install and the growth steps.
- **Reconciler.** With one node, nothing it runs has anything to do: replacements need a dead or draining node, healing a lagging sibling, spread and space moves a second node. `TestSingleNode` advances it for 20 rounds and checks that it logs no warning. The one gap was the **upgrade path**: nothing raised a repo whose replicas were all on active nodes but fewer than `replication_factor`. The new `AddMissingReplicas` does that. It runs on the spread cadence (once a minute, since it aggregates every repo) and reads nothing with fewer than two active nodes. It covers live hot repos with a healthy replica to seed from and none on a dead or draining node (those are the replacement loop's), and places up to `replication_factor` on the best-spread free nodes (`gitdb_reconciler_replicas_moved_total{reason="replication"}`). It also raises repos created while nodes were down, in any cluster.
- **Gauge and alert.** `gitdb_single_replica_repos` counts live repos with exactly one healthy replica. The info alert GitDBSingleReplicaRepos fires after an hour of it with more than one active node, with a runbook.
- **Upgrade path, as tested.** `TestSingleNode` runs one node in the profile (push, clone), adds two nodes, and restarts the reconciler without the profile. Every repo reaches three healthy replicas, and the next push lands on all three. The routers must keep `write_quorum` 1 until the new replicas are seeded, so the growth steps move the reconciler first (`reconciler.env.REPLICATION_FACTOR: "3"`) and drop the preset once `gitdb_single_replica_repos` is 0.
- **Not done:** a compose run of `make dev SINGLE=1` end to end (the override is checked with `docker compose config`; the in-process test covers the behaviour).

### Phase 2: server-side writes

#### M5.W1 Write path for computed objects

**Deps:** M5.R1, M5.R4

This is a second way into the push path's existing steps (design §5.1), not a new commit protocol.
1. The router picks one current replica, the **compute node**.
2. The compute node builds the new objects in a quarantine, using `merge-tree --write-tree`, `commit-tree`, `hash-object` and `mktree` as the operation needs.
3. The other replicas fetch the quarantined objects from it with `InternalFetch` until the write quorum is met. This takes the place of the router's pack tee.
4. **RunHooks**, unchanged: ref rules, the force-push check, secret scanning and PolicyHook. PolicyHook sees an API write as a push with `auth_method=api` and the acting-for principal.
5. Promote, the PG ref CAS and Apply, unchanged.

- **Idempotency:** every write names the expected old oid of each ref it changes. A retry after an unknown outcome either finds the CAS already applied or fails on the old oid. A caller-supplied idempotency key is returned with the result, so the forge can tell its own retry from a concurrent change.
- **Committer identity and signing:** the caller supplies the author and committer. Server-side signing (a forge key, as Forgejo does) is a *to decide*. If it's chosen, the signing key lives in OpenBao, not on the node.

*As built (W1), 2026-12-20:* one change from the steps above: **the pack goes through the router's tee, not a quorum fetch.**
- **Compute.** `gitdb.node.v1.ComputeService/Compute` is on the node's read listener, and only a router certificate may call it. The router picks a current replica (retrying up to three while no file content has been streamed). The node pins the repo, resolves revisions and reads the refs named, all under the repo lock. It checks expected old targets against those refs (ABORTED early) and revisions against F5. Outside the lock, it builds the objects in a **scratch quarantine** (`<data_dir>/scratch/w-*`, the repo's objects as an alternate, a scratch index). It writes commits with `hash-object -t commit` from the caller's signatures, so bytes and timestamps are exact and no env vars are needed. It answers with the ref changes, then a pack (`pack-objects`) of exactly the loose objects in the scratch, then deletes the scratch. A node empties `scratch/` at start.
- **Push path.** The router sends the changes and that pack into `push()` itself as an **atomic push via "api"**: admission against PG's refs, BeginTxn, Prepare on the write quorum through the tee (the compute node included, as one more replica), RunHooks, the secret verdict, Promote, the CAS and Apply, all unchanged. So every Prepare check (`index-pack --strict`, the connectivity check) runs on computed objects too. This replaces the "other replicas fetch from the compute node" step. InternalFetch serves refs, not quarantines, and the tee already handles quorum, stalls and partial failure, so a second replication path would add risk and buy nothing.
- **PolicyHook** gets `via` ("git" or "api") and `auth_method` in `Push` (fields 7 and 8; RunHooksRequest 10 and 11). `ref_log` records `via` and the idempotency key (migration 0027), and the event stream carries both.
- **Idempotency.** A write that fails ABORTED (at compute or at the CAS) and carries a key looks up the newest `ref_log` row with that key on the repo. If that row changed the same refs, the answer is `already_applied` with its generation. A reused key on a different write stays ABORTED.
- **Errors.** Push results map to codes: stale or fetch-first is ABORTED; retryable is UNAVAILABLE; read-only and deleting the default branch are FAILED_PRECONDITION; ref rules, force-push, hooks and the secret scan are PERMISSION_DENIED, with the message. `push()` now keeps the first real reason of an atomic failure (`pushResult.reason`) for this mapping; git clients still see the same per-ref lines.
- **Signing:** none. Signing stays open.
- Tests: `internal/gitapi/compute_test.go` covers every operation against a real repo, landing each pack with `index-pack --strict` and checking connectivity. `TestPublicAPIWrites` runs them end to end on three nodes. Every pre-receive check (ref rule min role and block_delete, the force-push check, the secret scan on a restricted repo, PolicyHook) refuses an API write. The test also covers read-your-writes on each replica, the git view, idempotent retry, losing to a push, and the invariant checker (LocalRefs, ObjectsOnQuorum).

#### M5.W2 Ref updates and HEAD

**Deps:** M5.W1

- `RefService.UpdateRefs`: a multi-ref CAS with no new objects, for creating and deleting branches and tags and moving a ref to an existing commit. It runs the same RunHooks as a push.
- `RepositoryService.SetHead`: this fills the missing endpoint for changing the default branch. HEAD becomes part of the repo's state in PG, bumps the generation, and is applied to the replicas like a ref.

*As built (W2), 2026-12-20:*
- **UpdateRefs** is a compute that builds nothing. The node checks names (full `refs/...`, each once, at most 1000), expected targets, and that each new target is a commit some ref reaches or an annotated tag some ref points at (F5). An object id the repo doesn't serve is NOT_FOUND. The changes then go through the push path with an empty pack, so ref rules and hooks see them as a push. `CreateBranchFromCommit` is the same with one created ref.
- **SetHead** is answered by the router from PostgreSQL: one transaction under the `repos` row lock. It checks read-only, `expected_head` (ABORTED), the admin role (re-checked in the transaction, like the CAS) and that the branch exists. It sets `repos.head`, bumps the generation, and writes a `ref_log` row whose updates are one `{"name":"HEAD","head":"refs/heads/x"}` entry. The router then calls Apply on the replicas that were current, and a node applies a HEAD entry with `git symbolic-ref`. Heal sets HEAD from PG's snapshot (`RepoSnapshot` now returns `head`), so a replica healed past it converges too. Every reader of `ref_log` that undoes or replays refs skips HEAD entries (`reflog.Refs`): RefLogAfter, the invariant checker, restore and recovery's rewind. The event stream shows the change as `RefEvent.head`. Deleting the default branch is FAILED_PRECONDITION, as in git.
- **Admission.** SetHead first waits, as a push's admission does (up to `read_wait`), for Q replicas to be current at PG's generation. Without the wait, a replica still applying the previous write when HEAD commits can't apply HEAD's generation, which has to be applied in order, and is left for heal. Under full-suite load this showed up as the next push finding 1 of 3 replicas current. A write landing between the wait and the commit can still leave replicas for heal, as with any concurrent writes.
- Tested in `TestPublicAPIWrites`: only admins may set HEAD; a missing branch and a moved `expected_head` are refused; `FindDefaultBranch` at the new generation; three clones (one per replica in turn) check out the new default branch; a retry with its key is already applied.

#### M5.W3 Operations

**Deps:** M5.W1, Hagane spike 4

| RPC | Notes |
|---|---|
| `MergeBranch` | merge, squash, rebase or ff-only, with a message template from the caller. Rebase replays commits one by one with `merge-tree`, and git ≥ 2.45's `replay` can be used where it applies. |
| `CherryPick`, `Revert` | onto a branch, or into a new branch |
| `CommitFiles` | create, update, delete, move and chmod actions against a base commit, for web edits, wikis and bot commits. Large content is streamed. |
| `CreateBranchFromCommit` | an `UpdateRefs` shorthand |
| `SpeculativeMerge` | for the merge queue. It computes a stack of merges (base, PR 1, PR 1 and 2, …) and returns their tree and commit ids. It publishes each candidate at a ref the caller names under a namespace only the forge can write (`refs/merge-queue/*`, `refs/pull/<n>/merge`), or nothing for a dry run. Landing the stack is a single `UpdateRefs` with the expected old oid of the base. |

*As built (W3), 2026-12-20:* every RPC above, with SpeculativeMerge shaped by Hagane spike 4 (`hagane/docs/spikes/merge-queue`). Each is a compute on the node (`internal/gitapi/compute.go`, `files.go`) through the W1 path.
- **MergeBranch:** merge (the default) and squash use `merge-tree --write-tree`. Fast-forward needs the target to be an ancestor of the source. A source already in the target is a success that writes nothing. Rebase replays the source's commits since the merge base one by one: `merge-tree --merge-base=<parent>`, keeping each commit's author and message, with the caller as committer. It refuses merge commits and stops at 1000. Conflicts are FAILED_PRECONDITION, with a `ListConflictsResponse` in the status details. A caller message replaces the default "Merge X into Y"; there is no template syntax yet.
- **CherryPick and Revert:** onto `expected_target`, or into a new branch at `start_point`. The picked commit must have exactly one parent. A change already on the branch is FAILED_PRECONDITION. Cherry-pick keeps the original author and message; revert's default message is git's.
- **CommitFiles:** a client stream of the header, then one content per create or update action, in pieces. The router forwards the content to the compute node as it arrives, so a write with content isn't retried on another replica. Each action is checked against the tree as earlier actions left it: create needs an absent path with no file among its parents; update, delete, move and chmod need a file; directories can't be deleted or moved. Paths are bytes; `.git`, `.`, `..` and empty components are refused. With no `expected_target` and no `start_point`, it writes a root commit on a new branch. One file is capped at `MaxFileBytes` (100 MiB); the whole write at the push's `max_pack_input_size`.
- **SpeculativeMerge** (`speculative.go`) stacks up to 100 entries on `expected_target`. Each entry is a PR head with a method (merge, squash, rebase or fast-forward), an optional author and message, and an optional ref to publish its candidate at. Each candidate is built on the previous one that went in. An entry that conflicts, or can't be applied (not a fast-forward, or a rebase over a merge), is **skipped** with its conflicts or reason, and the stack goes on without it. An entry already in the stack is `up_to_date`. Refs must be under `refs/merge-queue/` or be `refs/pull/<n>/merge`, which the router already keeps for the forge (`reservedRefs`). A ref must be absent, or at `ref_old_target`, so a PR's test-merge ref can be moved. A skipped entry leaves its ref alone. With no refs it publishes nothing, a dry run that only reports. The published refs go through the push path like any write, so they appear in the event stream and CI can fetch them. Landing is one `UpdateRefs`: the target from `expected_target` to the last candidate, plus deleting the batch's refs. If the target moved meanwhile, that is ABORTED and the forge rebuilds the batch on the new tip. Rebases share one budget of 1000 commits per call. Tested in `TestSpeculativeMerge` and, through the router, `TestPageViewsAndMergeQueue`: only the forge may call it, retries are already applied, CI fetches a candidate ref, and a hotfix pushed before landing is ABORTED, then rebuilt and landed.

#### M5.W4 Conflicts

**Deps:** M5.W3

- `CheckMergeable`: a quick yes or no, cached by `(base tree, head tree)`.
- `ListConflicts`: structured data, not text. For each path it gives the conflict type (content, rename/delete, mode and so on), the three oids, and the conflict hunks, so an agent can act on them. It uses `merge-tree --write-tree --name-only -z` and the conflicted-file info that command reports.
- `ResolveConflicts`: takes the resolved contents per path and writes the merge commit through M5.W1.

*As built (W4), 2026-12-20:* `ConflictService` is a read service, forwarded to a replica like the R2 reads. `merge-tree --write-tree -z` runs in a scratch quarantine, so a check writes nothing. Without `--name-only`, merge-tree gives each path's stages, so the three oids and modes come from the same call.
- **CheckMergeable** is cached by (target commit, source commit), which is what determines the answer, in a 4096-entry LRU.
- **ListConflicts** gives the merge base, and for each conflicted path its three sides and its type. The type comes from merge-tree's message (content, add/add, binary, modify/delete, file/directory, rename; anything else is OTHER), together with git's message text. Content and add/add conflicts also get hunks, parsed from the markers in the merged file (start line counted in ours, at most 100 hunks, files up to 8 MiB).
- **ResolveConflicts** (OperationService) reruns the merge and takes the caller's content, or a delete, for **every** conflicted path and only those. It writes the merge commit with both parents. A merge with no conflicts is FAILED_PRECONDITION: use MergeBranch.

#### M5.W5 Fault rows and linearizability

**Deps:** M5.W1

- New rows in design §12, from F36 on:
  - the compute node dies after building the objects and before the quorum fetch;
  - the quorum fetch fails partway, leaving a quarantine on some replicas, which the existing sweeper cleans up;
  - the router dies between the quorum and the CAS (like F4 and F5);
  - the CAS loses to a concurrent push (the write fails on its old oid, and no objects leak into refs);
  - the compute node is partitioned from PG mid-write.
- Each row gets a failpoint (`node/compute/after-write-tree`, `router/api/after-quorum` and so on) and an invariant-checker run (I1–I6).
- API writes join the linearizability workload (§4.5) alongside pushes on the same refs.

*As built (W5), 2026-12-20:* four rows, F36–F39 in design §12, each with a test in `internal/testcluster/api_faults_integration_test.go`.
- **F36** (`node/compute/after-write`, crash): the compute node dies after building the objects. The router computes again on another replica and the write lands; the crashed node's scratch is empty after restart.
- **F37** (`router/api/after-compute`): the router fails before the push path. The write is UNAVAILABLE, no txn opens, nothing is left in scratch, and the retry with the same key is a fresh write.
- **F38** (`router/after-promote`, crash, on an API write): as F5. The sweeper aborts the promoted txn, the refs don't move, and the keyed retry commits. A router crash in the API path drops the call as UNAVAILABLE (the `http.ErrAbortHandler` panic is recovered, as SSH does).
- **F39:** a push lands while an API write is held between compute and CAS. The write is ABORTED and the push's ref stands.
- **Not rows of their own:** "the quorum fetch fails partway" no longer exists, since the pack goes through the tee, whose partial failures are F2 and F3. "The compute node is partitioned from PG" fails its Pin (applied generation), and the router moves to another replica.
- **Linearizability:** one write in four in the workload is an `UpdateRefs` through either router's API, on the same refs as the pushes, moving a ref to a commit another ref holds, or deleting it. UNAVAILABLE counts as unknown. `TestLinearizable` (1000 ops) and `TestLinearizableNemesis` pass with API writes in the history.
- The invariant checker runs at the end of `TestPublicAPIWrites`.
- **Heal bug it found.** The nemesis run left a replica that could never heal: "pack signature mismatch" on every retry. The API writes leave refs sharing tips, and heal sent its tips as haves without deduplicating them. Stock upload-pack, without multi_ack, ACKs a repeat of the first common have a second time, and heal read one line and gave index-pack the second ACK.
  - Fixed in `internal/node/heal.go`: haves are deduplicated, and any number of ACK/NAK lines before the pack signature are skipped.
  - `TestHealSharedTips` reproduces it, and fails without the fix.
  - The bug dates from M2.C2 heal, so it may be one cause of the unexplained one-off nemesis failures noted in M2.F3.

### Phase 3: identity and the repo model

#### M5.A1 `AuthzProvider` plugin

**Deps:** M3 (authz cache), forge stage S2

- A gRPC service the forge implements, on the same lines as PolicyHook (design §14, open question 1): `Check(principal, repo, op, ref)` returns allow or deny with a TTL. Here `op` is read, write, force-push, delete-ref or admin.
- The router calls it on git transport and on the public API. Answers are cached for their TTL, and the cache is invalidated by a forge event (membership, grants, protection) as well as by TTL.
- **Failure mode:** if the provider is unreachable, cached answers are used until their TTL runs out, and then the router fails closed with a retryable error. Writes never fail open.
- With a provider configured, gitdb's own grants, teams and ref-rule admission are bypassed for authz. The forge is the single source. Branch protection still runs on the hook runner through PolicyHook, which the forge also implements. gitdb's own identity model stays for **standalone gitdb only**.

*As built (A1), 2026-12-20:*
- **Service.** `gitdb.authz.v1.AuthzProviderService` (`proto/gitdb/authz/v1/authz.proto`) has `Check` and `Watch`.
  - `Check` takes the principal, credential, auth method, org, repo id and path, op (`READ`, `WRITE`, `FORCE_PUSH`, `DELETE_REF`, `ADMIN`), ref, and the acting-for principal, which is reserved for A3. It returns allow, a TTL and a reason.
  - Since 2026-12-20 it also carries `principal_name` (the login), `subject` (the presented JWT's `sub`, for `issuer_token` and `federated`, such as a SPIFFE ID) and `acting_for_principal_name`. The router reads the login through `gitdb.principal_name` (migration 0032) only when it asks the provider, and caches it for `authz_provider_max_ttl`. It forgets the login on a `principals` NOTIFY, since erasure renames. A lookup that fails sends no name rather than failing the call. Cached answers are keyed by subject too, since several subjects can map to one service account. Decide by `principal_id`; the names help the forge map.
  - `Watch` streams invalidations by principal, repo or org, or all at once. On every (re)connect the router clears its whole cache, since events may have been missed. A watcher that falls behind has its stream ended, so it never misses one silently.
  - The Go client and a server helper for providers written in Go are in `internal/authzprovider`.
- **Config.**
  - The router settings are `authz_provider_addr`, `authz_provider_ca_file`, `authz_provider_timeout` (default 2s) and `authz_provider_max_ttl` (default 5m, which caps every TTL).
  - Plaintext is refused except over a unix socket, so a decision can't be forged on the wire.
  - Metrics: `gitdb_router_authz_provider_{cache_hits,calls,errors}_total` (and, since counted exchanges, `..._exchanges_counted_total`).
- **Where it's asked.** The router asks in `role()` (`internal/router/authz.go`). Every repo-level decision goes through `role()`: git over HTTPS and SSH, and every public API call. It asks for admin, write and read in turn and takes the highest allowed.
  - A principal's `OrgLimit` (org CA certificates) and its credential or trust-policy scope still narrow the answer.
  - Anonymous callers are asked as principal 0, so public-read is the forge's call too.
- **Ref admission** (`providerAdmit`) replaces `admitRefs`, and gitdb's ref rules aren't read.
  - Each command needs `WRITE` on its ref, and a delete also needs `DELETE_REF`.
  - An update the provider won't let `FORCE_PUSH` goes to the hook runner's force-push check, as `block_force` does, since only a quarantine can tell whether it fast-forwards.
  - A deny shows the provider's reason when it gives one.
- **Commit-time re-check** (design §11.4). PostgreSQL's `gitdb_effective_role` can't speak for the forge, so the router asks again with `Fresh`, bypassing the cache, after the hooks and right before the CAS: `WRITE` on every ref about to commit, or `ADMIN` for SetHead. The commit then runs with `Authorized`, which skips the PG grant check.
  - A revocation the forge didn't announce still stops the next write. It only waits out the TTL for reads.
  - This is a deviation: the check sits just before the commit transaction, not inside it.
- **Failure.**
  - An unreachable provider serves cached answers until they expire, and after that fails closed. Git over HTTPS gets 503 with `Retry-After`; SSH and push get "gitdb: authorization is unavailable, retry"; the API gets UNAVAILABLE.
  - Writes need the fresh check, so they fail at once.
- **Not under the provider.** These stay on gitdb's roles: the org-wide event stream (an org admin, which is the forge's own service principal in practice), the REST admin API, and site-admin checks.
- **Test.** `TestAuthzProvider` (testcluster) covers:
  - pushes on the forge's word alone, while a gitdb admin grant counts for nothing;
  - a delete refused with the forge's reason, and a force push refused by the hook runner;
  - UpdateRefs, and SetHead only once the forge grants admin and invalidates;
  - a silent revocation caught by the fresh re-check, then reads cut off by an invalidation;
  - with the provider stopped: cached reads, writes failing at once over git and the API, and reads failing with 503 past the capped TTL.
  - Unit tests in `internal/authzprovider` cover the cache, the TTL cap, fail-closed and Watch.

*As built (counted exchanges), 2026-12-29:* for a forge whose security rules count clones, fetches and pushes as they're made (Hagane's in-line threshold rules), which cached role answers would hide.
- **Proto.** `CheckResponse.count_exchanges` marks an allow with no ref: the router then calls `CountExchange` before each exchange that answer admits, never from a cache, for as long as it uses the answer. The answer is cached as before (the mark with it), so the role costs what it did. `CheckRequest.counts_exchanges` says the router does this, so a forge that needs the count can refuse an older router. Without the mark nothing is asked.
- **An exchange** is what `git_access` records one row for, with the kind it records (`clone`, `fetch`, `ls-refs`, `advertise`, `push`), told before anything is served (`internal/router/exchange.go`):
  - an advertisement: `GET info/refs` for upload-pack, or a v2 SSH session's first exchange;
  - an HTTPS upload-pack `POST`, whose request (up to the sniffer's 1 MiB) is read before it goes to the node: each POST of a negotiation;
  - a v2 SSH command, which is read whole already;
  - a v0 SSH session, held at its `done` (the node sends the pack only after it), or at the flush that ends a request that wants nothing; the negotiation before it goes on line by line;
  - a push, after its commit-time re-check, right before the commit, as `git_access` records the pushes that commit.
- **A deny** refuses the exchange: an `ERR` packet over HTTPS (git prints "remote error"), the reason on stderr over SSH, the commands' report for a push. It's recorded as refused, reason `security_rule`. A failure, a provider without `CountExchange` included, fails it as retryable (503, "authorization is unavailable, retry"): never served uncounted.
- **Metric:** `gitdb_router_authz_provider_exchanges_counted_total`.
- **Test.** `TestCountExchange` (testcluster): with no answer marked, nothing is counted; marked, the exchanges counted over HTTPS, SSH v0 and v2 and pushes are the `git_access` records, kind for kind, while the role answers stay cached; refused clones and pushes don't run and are recorded refused; a provider that can't count fails them over both transports. `TestV0Gate` holds a v0 session at its end, and `internal/authzprovider`'s `TestCountExchange` covers the mark's caching and fail-closed.

#### M5.A2 Tokens

**Deps:** M5.A1, the token issuer decision

- gitdb verifies the tokens from the chosen issuer. If that's the forge, it publishes a JWKS and gitdb treats it as one more trusted issuer with its own trust policy. If it's the IdP, gitdb trusts the IdP directly. That path already exists (M3 OIDC).
- SPIFFE JWT-SVIDs for agents and bots use the existing federated trust policies (M3). The forge binds each SPIFFE ID to scopes and a repo list, and the AuthzProvider enforces them.
- The forge's own service identity, which calls the public API, uses mTLS with a SPIFFE ID or a client certificate.

*As built (A2), 2026-12-20:* the forge issues the tokens (Hagane architecture §8 open 2, decided). Setup: [ops/federated-identity.md](../ops/federated-identity.md#a-forge-as-token-issuer).
- **User tokens.** Migration 0031 adds `trusted_issuers.user_tokens`, which an OIDC issuer may have only if it's site-wide (`gitdb issuer add --oidc … --user-tokens`, or `"user_tokens": true` on `POST /api/v1/issuers`).
  - A JWT from such an issuer authenticates the user its `sub` is linked to through `oidc_identities` (`gitdb.issuer_token_user`, SECURITY DEFINER). It's checked exactly as an M3.O2 JWT: JWKS, `aud`, lifetime and clock skew.
  - `gitdb identity link` now takes user-token issuers as well as login issuers.
  - With `auto_provision`, an unlinked subject's first token creates the user from `preferred_username`, audited as `identity.provision`. Team sync is left out, since the forge is the authz source. A login that's invalid or already taken refuses the token.
  - `ref_log.auth_method` is `issuer_token`.
- **Scope.** The `gitdb_scope` claim carries a credential-shaped scope (`repos`, `max_role`, `ref_patterns`), applied as a trust policy's is (`Principal.CapScope`, the ref-pattern check, and the commit-time re-check). An unknown key or role refuses the token.
- **Workloads.** SPIFFE JWT-SVIDs for the forge's service identity, its bots and its agents go through trust policies on the same issuer, as in M3. A token that would be both a linked user and a service account is refused as ambiguous.
- **Revocation.** `oidc_identities` joins the authz NOTIFY tables, so unlinking cuts a user's tokens off on every router at once. Disabling the issuer or the user did so already.
- **User lookup** (2026-12-20, for the forge's user sync): `GET /api/v1/users/{name}` (`gitdb user get`) returns `{id, name, site_admin, disabled}` for site admins, through `gitdb.admin_get_user` (migration 0033). An erased user, or a name that isn't a user, is 404. A sync whose `POST /api/v1/users` succeeded but whose write of the id failed can recover the id this way.
- **Not built:** mTLS client certificates as the forge's identity. A JWT-SVID covers the same need through existing code, so certificates wait until a deployment can't use JWTs.
- **Test.** `TestUserTokens` (unit) covers mapping, scope parsing, ambiguity and an ordinary issuer ignoring links. `TestIssuerTokens` (testcluster) covers:
  - an org-owned user-token issuer refused;
  - a push with a forge token, recorded as `issuer_token`;
  - a read-only token limited to one repo: it can read that repo, but can't push to it or read the other;
  - refusals for a bad username, a taken one, a bad scope and the wrong audience;
  - auto-provisioning, with no access until a grant;
  - the public API through `api/client` with a user token, and with the forge's JWT-SVID acting for alice (recorded as `federated`, acting for alice) and refused for read-only bob;
  - unlinking cutting access through NOTIFY.

#### M5.A3 Acting for a user

**Deps:** M5.A1

- Public API calls from the forge carry both the forge's service identity and the principal it acts for.
- The acting-for principal is checked by the AuthzProvider and recorded in `ref_log` and `audit_log` next to `principal_id`. This is a new nullable column and a forward-only migration.
- Only identities with an explicit `act_as` permission may set it.

*As built (A3), 2026-12-20:*
- **Permission.** Migration 0028 adds `principals.act_as`, which only a service principal may hold (a CHECK constraint).
  - A site admin turns it on and off: `PUT /api/v1/orgs/{org}/service-accounts/{name}/act-as`, or `gitdb service-account act-as <org> <name> on|off`. The change is written to `audit_log` as `principal.act_as`.
- **The call.** A public API call names the user in the `gitdb-acting-for` metadata.
  - After authenticating the caller, the router resolves the name through `gitdb.acting_for` (SECURITY DEFINER). It requires the caller's `act_as`, and the user must be an active user (not disabled or erased). One PG read per call that carries the header.
  - Refusals: without `act_as`, or for an unknown or inactive user, PERMISSION_DENIED; two names, INVALID_ARGUMENT; no credentials, UNAUTHENTICATED.
  - Git over HTTPS and SSH don't take it, since the forge writes through the API.
- **Authorization.**
  - Without a provider, the call gets the lesser of the service's role and the user's. The commit-time re-check in PostgreSQL checks the user too (`write`, or `admin` for SetHead), so neither identity gains anything from the other.
  - With a provider, `CheckRequest.acting_for_principal_id` carries the user, and the forge decides for the pair. Cached answers are keyed by it.
- **Recorded.**
  - `ref_log.acting_for_principal_id`, next to `principal_id` (the service).
  - `RefEvent.acting_for_principal_id` in the event stream, through `gitdb.ref_events` too.
  - `audit_log.acting_for_id` exists for audited actions taken for a user. None of the public API's calls write `audit_log` today, since writes are recorded in `ref_log`.
  - Erasure keeps principal rows under a surrogate name (0018), so the references stay valid.
- **Since built:** the PolicyHook is told the acting-for user (`PushContext.acting_for_id`).
- **Test.** `TestActingFor` (testcluster) covers:
  - refusal before `act_as`;
  - `act_as` refused for a user principal;
  - a write recorded as the service acting for alice, in `ref_log` and the event stream;
  - the lesser role (read-only rita can read but not write, and nora can't see the repo);
  - refusals for an unknown user, a disabled user, two names and no credentials;
  - refusal again once `act_as` is off.

#### M5.M1 Repo model

**Deps:** M5.W2

- `refs/pull/<n>/head` and `refs/pull/<n>/merge` are written only by the forge: a default ref rule denies them to everyone else, and the AuthzProvider allows them for the forge. `refs/merge-queue/*` works the same way.
- **Wikis** are ordinary sibling repos (`<repo>.wiki`). Their lifecycle (create, rename, delete) is tied to the parent repo by the forge, not by gitdb.
- **Forks** keep using object pools (design §8.2).
- **Renames and transfers:** repo ids are stable, so only the `org/name` mapping changes. Old names redirect for a grace period. That window is a forge decision, and gitdb serves the lookup.

*As built (M1), 2026-12-20* (migration 0029):
- **Reserved namespaces.** `refs/pull/` and `refs/merge-queue/` are built into the router's admission rather than stored as a deletable ref-rule row.
  - Without an AuthzProvider, only "the forge" may write them: a service principal holding `act_as` (A3), checked through `gitdb.has_act_as`. Everyone else's commands on them are refused, over git and the API alike, with "refs/pull/ and refs/merge-queue/ are written by the forge".
  - With a provider, the forge's own answer decides, as for every ref.
- **Wikis** need nothing from gitdb: `<repo>.wiki` is a valid repo name, and its lifecycle is the forge's.
- **Renames.** `POST /api/v1/orgs/{org}/repos/{repo}/rename` takes `{name, redirect_seconds}` (CLI: `gitdb repo rename <org>/<name> <new-name> [--redirect 30d]`). It needs an org admin and is audited as `repo.rename`.
  - The repo keeps its id. The old path goes into `repo_redirects` (org-fenced) until `expires_at`, and the forge picks the grace period, at most a year, where 0 means no redirect.
  - Routers resolve an unknown path through the redirects, so clones, fetches, pushes and API calls by the old name keep working, transparently and not as an HTTP redirect, since git over SSH has none.
  - A repo created or renamed onto a redirected path takes it over: a trigger drops the redirect.
  - The admin API itself answers only to current names.
- **Transfers between orgs** (migration 0030), as decided: two approvals, the first releasing the repo and the second accepting it and re-encrypting its backups.
  - **Offer.** An admin of the repo's org: `POST /api/v1/orgs/{org}/repos/{repo}/transfer {to_org, name, expires_seconds}` (CLI: `gitdb repo transfer <org>/<name> <to-org>[/<new-name>] [--expires 7d]`), audited as `repo.transfer.offer`.
    - It freezes the repo: `read_only` (pushes and API writes are refused as read-only), and a trigger refuses any other change to it (ref changes, rename, delete, tier), and any new restore.
    - It is refused for a repo that isn't hot, is being restored, or is restricted or regulated and shares its object pool with forks (those fork only within their org), and when either org is being erased.
    - The offer lapses after `expires_seconds`: default 7 days, a minute to 30 days.
  - **Accept.** An admin of the receiving org: `POST /api/v1/orgs/{org}/transfers/{repo-id}/accept` (CLI: `gitdb transfer accept <org> <repo-id>`), audited as `repo.transfer.accept`. The target path must be free.
  - **Cancel.** Either org's admin, until the acceptance: `DELETE /api/v1/orgs/{org}/transfers/{repo-id}` (CLI: `gitdb transfer cancel`), which withdraws or declines and unfreezes the repo. `GET /api/v1/orgs/{org}/transfers` lists the transfers from or to an org. The reconciler cancels expired offers (`repo.transfer.expire`).
  - **Move.** The reconciler's `transfer` loop:
    - It unwraps every backup's DEK with the old org's KEK and wraps it with the receiving org's (`keys.RewrapTo`).
    - Then, in one transaction, it moves the repo row to the new org and path. The org fence's composite foreign keys now cascade on update, so every row fenced by `(repo_id, org_id)` follows: refs, `ref_log` (the history, and with it the event stream's past), txns, backups, backup and restore jobs, secret-scan findings, queue and bypass approvals, and the repo's own ref rules.
    - The transaction stores the new wrappings, restores `read_only`, raises the protection level to the receiving org's default if that is higher (as a fork does), and is audited in both orgs (`repo.transfer.finish`).
    - It is refused, and retried, if a backup was added or dropped since the re-wrap. The reconciler's KEK rotation now only updates a row it read, so it can't overwrite a moved row's wrapping.
  - **What doesn't move:**
    - grants on the repo, since they named the old org's people;
    - the old org's redirects to it, since a path in one org never resolves to another org's repo;
    - the old org's audit log.
    - The repo id, replicas and object pool stay as they are. Routers drop cached roles for the repo (an authz notification on the org change).
  - **Backups are not re-uploaded.** A bundle's stream stays bound to the org it was written under: its associated data, recorded in `backups.aad_org_id`. Its DEK is wrapped under the owning org's KEK.
    - Once moved, destroying the old org's KEK leaves the repo's backups restorable.
    - Until retention expires those bundles, their in-object headers still carry the old org's wrapping. Only the operator's key store can use it, and restore reads the row's wrapping.
  - **Erasure wins.** Erasing either org (break-glass) drops its transfers, accepted or not, and unfreezes their repos before the erasure closes anything.
- **Tests.** `TestRepoTransfer` covers:
  - the freeze (push, rename and restore refused);
  - a decline, an expiry, and an acceptance attempted by the wrong org's admin;
  - the move: every fenced row in the new org, the history kept, two audit rows;
  - access afterwards: beta's people push to the new path, and acme's lose it under either name;
  - a backup taken under beta's key;
  - a restore of a backup taken in acme, after acme's KEK was destroyed;
  - an erasure of the receiving org dropping a pending transfer.
- `TestRepoModel` (testcluster) covers:
  - reserved refs refused to a user and written by the forge, over git and the API;
  - a wiki repo;
  - a rename serving `FindBranch`, `ls-remote` and a push by the old name with the same id;
  - a new repo taking the old name over;
  - a rename with no grace period.

### Tests

#### M5.T1 Differential tests

**Deps:** M5.R2, M5.W3

- Compare the output of Diff, Blame, MergeBase, LastCommitForPaths, archive contents and every M5.W3 operation with the `git` CLI on a corpus. The corpus covers renames, copies, binary files, submodules, symlinks, mode changes, very large files, non-UTF-8 paths and every conflict type.
- This extends §4.7's compatibility suite.

*As built (T1), 2026-12-20:* `internal/gitapi/differential_test.go` runs against an in-memory API server.
- **References.** Each reference comes from a different git command than the one the API runs, parsed independently, so the comparisons test the API's parsing and presentation:
  - CompareDiff and DiffStats against `git diff --raw/--numstat -z -M`, and each file's patch against the hunks of a blob-to-blob `git diff`;
  - Blame against `git blame --line-porcelain`;
  - MergeBase against `git merge-base`;
  - LastCommitForPaths against `git log -1 -- <path>`, path by path;
  - tar and zip archives, unpacked, against `ls-tree -r` and `cat-file`;
  - merge, squash, rebase, cherry-pick and revert against the porcelain in a clone;
  - CommitFiles against the same edits made in a worktree;
  - ListConflicts and CheckMergeable against `git merge`'s unmerged stages (`ls-files -u`).
- **Corpus.**
  - The read corpus is built with plumbing, with fixed commit dates so walks are reproducible. It holds a rename with an edit, an unchanged copy (git without `-C` lists it as an add, and so does the API), a binary change, a mode change, a symlink retarget, a file turned symlink (type change), a gitlink change, a deletion, a ~1 MiB file past the patch cap, a non-UTF-8 path, a merge, and an unrelated root.
  - The operations corpus has clean merges with file-level changes, and every conflict type: content, add/add, binary, modify/delete, rename/rename and file/directory.
- **Bugs it found, fixed:**
  - Blame's `orig_path` came back C-quoted (`"odd/caf\351.txt"`) for unusual paths: `git blame --porcelain` quotes them, and the parser now decodes them back to the path's bytes.
  - LastCommitForPaths walked all paths in one `git log`, which simplifies history against all of them together. Past a merge that kept one parent's version of a path, the walk could answer with a change the merge discarded, depending on commit dates. Now, when that walk crossed a merge (`rev-list --merges` between the start and what it found), each path is walked on its own, eight at a time, within the same 10s budget; paths it doesn't reach are left out and `truncated` is set. With one path, or no merge in range, the single walk stands, since it is exact there.
- **Differences by design:**
  - A file/directory conflict's file side is named `<path>~<target commit id>`, where the porcelain says `<path>~HEAD`.
  - Copies are reported as adds, since copy detection is off, as in `git diff`.
- **Not covered here:** RawPatch (format-patch output), and submodule content, which gitdb doesn't hold.

#### M5.T2 Load

**Deps:** M5.R3, M2 benchmark hardware

- The M2 load mix plus a forge page mix: repo home, tree, blob, PR view and blame, weighted by expected traffic.
- **Measure:**
  - page latency budgets;
  - the effect of API reads on `upload-pack` p99;
  - control-plane p99;
  - PG time per push with the `ref_log` sequence and stream consumers attached.

---

## Exit criteria

- A forge built only on this API renders the repo home, tree, blob, commit, compare, PR files and blame pages from single-node gitdb, within M5.R3's latency budgets.
- On a 3-replica cluster, API reads keep working through the loss of a node, and read-your-writes holds across a mix of `git push` and API writes.
- The linearizability checker passes with API writes and pushes on the same refs, under every M5.W5 fault row.
- A `StreamRefUpdates` consumer survives a router restart and a PG failover, resumes from its cursor, and loses no event.
- M5.T1's differential tests pass.
- Under the M2 load mix, API reads raise `upload-pack` p99 by no more than 25% (a starting target, like M3's).
- Each pre-receive check (ref rules, force-push, secret scanning, PolicyHook) is shown rejecting an API write.

## Open decisions

| Item | Status |
|---|---|
| Where the API is served: router plus a node listener (proposed), or a separate tier (M5.R1) | Router plus a node read listener, built 2026-12-20 (M5.R1 as-built) |
| A Go client the forge can import: the generated code is under `internal/gen`, which other modules can't import (Hagane spike 3) | Decided 2026-12-20: a separate module, `github.com/hyperspike/gitdb/api`, depending only on gRPC and protobuf. It holds the public contract (`gen/gitdb/{git,authz,hook}/v1`) and `client`, a thin dialer with bearer credentials and `ActingFor`. The node protocol and everything else stays under `internal`. The main module uses it through a `replace`. |
| `ref_log.seq` assignment: serialized, or held back until gaps close (M5.E1) | Held back at the oldest running transaction (xmin), so there are no gaps to wait out and pushes take no new lock (M5.E1 as-built, 2026-12-20) |
| Token issuer (Hagane architecture §8 open 2) | Decided 2026-12-20: the forge issues tokens, and gitdb trusts it as a user-token issuer (M5.A2 as-built) |
| Repo transfers between orgs (M5.M1): what moves with the repo (refs only, or `ref_log` and backups too) and how backups are re-keyed | Decided 2026-12-20: two approvals, one to release the repo and one to accept it and re-encrypt its backups; the whole repo moves, history and backups included, and backup DEKs are re-wrapped under the receiving org's KEK (M5.M1 as-built) |
| Event transport beyond Postgres plus gRPC streams, such as NATS (Hagane architecture §8 open 7) | Decided 2026-12-21: the Postgres outbox with gRPC streams (M5.E1) first; NATS later, fed from the same `ref_log` |
| Server-side commit signing (M5.W1) | Decided 2026-12-21: gitdb signs what it writes with the org's key, or the instance key, held in OpenBao Transit; users' own signatures on pushed commits are kept as they are. Built in [M6.G1](m6-forge-followups.md#m6g1-server-side-commit-signing); until then writes are unsigned |
| Licence for the public API and its clients (Hagane architecture §8 open 8) | Decided 2026-12-21: Apache-2.0 for the `api` module (`api/LICENSE`). The server's licence is a separate decision, still open |

## Risks for this milestone

- **API reads compete with fetches for node CPU.** Blame, diff and archive work is heavy. The mitigations are the separate listener and cgroup (M5.R1), caps, archive caching and the p99 exit criterion.
- **The API grows into a copy of Gitaly.** Add only RPCs a forge page or operation needs, put composite RPCs ahead of fine-grained ones, and run `buf breaking` from the first release.
- **Server-side writes skip a check that pushes get.** M5.W1 sends them through the same RunHooks and CAS as a push, and an exit criterion tests every check.
- **Single-node mode gets used in production without its limits being understood.** M5.S1 documents the RPO and adds the startup warning and the gauge.
- **More load on PostgreSQL**, which is already the named bottleneck, from the `ref_log` sequence, stream consumers and `min_generation` waits. Measure in M5.T2, and send stream reads to a PG replica.
