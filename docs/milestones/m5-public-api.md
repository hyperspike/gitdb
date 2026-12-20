# M5 — Public git API for the forge

Status: **Planned** 2026-12-20. Nothing built yet. · Plan: [plan.md §5](../plan.md#m5--public-git-api-for-the-forge) · Previous: [M4](m4-production-readiness.md)

**Goal:** a forge with no local repos and no `git` binary can render, edit and merge everything through gitdb. The Hyperspike forge is new code, built API-first. Its architecture draft (`architecture/sdlc`, README §4.1, §4.4, §4.5 and §6) chose gitdb as its only storage path. This milestone reverses one v1 non-goal, "a server-side merge or edit API" (design §1). The other v1 non-goals stand: LFS, multi-region, millions of repos, packs of hot repos in object storage, and SHA-256.

**Why it's needed.** The SDLC research (`research/gitdb.md`, "Forge-relevant gaps") found six gaps between gitdb and a forge:
1. There is no API for reading content: no tree, blob, log, diff, blame, archive or merge-base.
2. There are no server-side writes, so PR merges and web edits are impossible.
3. There are no post-receive hooks or events.
4. gitdb's identity model overlaps the forge's.
5. The repo model lacks a few things: there's no endpoint for setting HEAD, and `refs/pull/*` needs ref rules.
6. gitdb is unproven at scale.

M5 closes gaps 1–5. Gap 6 stays with M2's benchmark and open question 3.

**Gates:**
- **Hardware validation.** M4's hardware validation (the soak, B1, LazyFS and the game day) must finish before anyone outside this team uses M5. Design work and Phase 1 can start now.
- **Read RPCs (R2, R3).** These are designed together with the forge's OpenAPI operations (SDLC spike 3, "page-shaped gitdb RPCs"), not here alone.
- **Token issuer (A2).** The forge issues tokens and gitdb verifies them, or both trust the IdP (SDLC §8, open 2; the forge is recommended). This must be settled before A2.
- **Speculative merge (W3).** Its shape comes from SDLC spike 4: `MergeBranch` and a merge-queue batch on `merge-tree --write-tree`, through Promote and the CAS.

The phases line up with the SDLC build stages. Phase 1 is stage S1, and it runs in parallel with the forge's stage S0. Phase 3's authz work is needed by stage S2. Phase 2 is stage S3.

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

#### M5.R3 Page-shaped composite RPCs

**Deps:** M5.R2, SDLC spike 3

- RPCs shaped around forge pages, so each page needs only a few calls. Examples:
  - `GetTreeWithLastCommits` (repo home and tree);
  - `GetPullRequestView` (merge base, file list with stats, mergeability);
  - `GetBlobView` (blob, last commit, size and language).
- They are defined together with the forge's OpenAPI operations for the repo home, tree, blob, commit, compare, PR files and blame pages.
- Each page gets a latency budget on single-node gitdb, and the budgets go into the exit criteria.

#### M5.R4 Read consistency

**Deps:** M5.R1

- Reads go only to replicas whose `applied_generation` equals the repo's generation, the same rule fetches follow (I3). This reuses the router's routing and `read_wait`.
- **Every response carries the generation** it was served at. The forge caches by `(repo, generation)` and derives HTTP `ETag`s from it.
- A request may pass `min_generation`, so a caller sees its own API write or push (read-your-writes). The router waits up to `read_wait` for a replica to catch up, then returns a retryable error.
- Reads that span several requests, such as pagination, pin the generation in the page token. A later page that can't be served at that generation fails cleanly, so a list is never mixed across generations.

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

#### M5.W2 Ref updates and HEAD

**Deps:** M5.W1

- `RefService.UpdateRefs`: a multi-ref CAS with no new objects, for creating and deleting branches and tags and moving a ref to an existing commit. It runs the same RunHooks as a push.
- `RepositoryService.SetHead`: this fills the missing endpoint for changing the default branch. HEAD becomes part of the repo's state in PG, bumps the generation, and is applied to the replicas like a ref.

#### M5.W3 Operations

**Deps:** M5.W1, SDLC spike 4

| RPC | Notes |
|---|---|
| `MergeBranch` | merge, squash, rebase or ff-only, with a message template from the caller. Rebase replays commits one by one with `merge-tree`, and git ≥ 2.45's `replay` can be used where it applies. |
| `CherryPick`, `Revert` | onto a branch, or into a new branch |
| `CommitFiles` | create, update, delete, move and chmod actions against a base commit, for web edits, wikis and bot commits. Large content is streamed. |
| `CreateBranchFromCommit` | an `UpdateRefs` shorthand |
| `SpeculativeMerge` | for the merge queue. It computes a stack of merges (base, PR 1, PR 1 and 2, …) into the quarantine and returns their tree and commit ids, **publishing nothing**. CI runs against a temporary ref the forge creates under a namespace only it can write, such as `refs/merge-queue/*`. Landing the stack is a single `UpdateRefs` with the expected old oid of the base. |

#### M5.W4 Conflicts

**Deps:** M5.W3

- `CheckMergeable`: a quick yes or no, cached by `(base tree, head tree)`.
- `ListConflicts`: structured data, not text. For each path it gives the conflict type (content, rename/delete, mode and so on), the three oids, and the conflict hunks, so an agent can act on them. It uses `merge-tree --write-tree --name-only -z` and the conflicted-file info that command reports.
- `ResolveConflicts`: takes the resolved contents per path and writes the merge commit through M5.W1.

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

### Phase 3: identity and the repo model

#### M5.A1 `AuthzProvider` plugin

**Deps:** M3 (authz cache), forge stage S2

- A gRPC service the forge implements, on the same lines as PolicyHook (design §14, open question 1): `Check(principal, repo, op, ref)` returns allow or deny with a TTL. Here `op` is read, write, force-push, delete-ref or admin.
- The router calls it on git transport and on the public API. Answers are cached for their TTL, and the cache is invalidated by a forge event (membership, grants, protection) as well as by TTL.
- **Failure mode:** if the provider is unreachable, cached answers are used until their TTL runs out, and then the router fails closed with a retryable error. Writes never fail open.
- With a provider configured, gitdb's own grants, teams and ref-rule admission are bypassed for authz. The forge is the single source. Branch protection still runs on the hook runner through PolicyHook, which the forge also implements. gitdb's own identity model stays for **standalone gitdb only**.

#### M5.A2 Tokens

**Deps:** M5.A1, the token issuer decision

- gitdb verifies the tokens from the chosen issuer. If that's the forge, it publishes a JWKS and gitdb treats it as one more trusted issuer with its own trust policy. If it's the IdP, gitdb trusts the IdP directly. That path already exists (M3 OIDC).
- SPIFFE JWT-SVIDs for agents and bots use the existing federated trust policies (M3). The forge binds each SPIFFE ID to scopes and a repo list, and the AuthzProvider enforces them.
- The forge's own service identity, which calls the public API, uses mTLS with a SPIFFE ID or a client certificate.

#### M5.A3 Acting for a user

**Deps:** M5.A1

- Public API calls from the forge carry both the forge's service identity and the principal it acts for.
- The acting-for principal is checked by the AuthzProvider and recorded in `ref_log` and `audit_log` next to `principal_id`. This is a new nullable column and a forward-only migration.
- Only identities with an explicit `act_as` permission may set it.

#### M5.M1 Repo model

**Deps:** M5.W2

- `refs/pull/<n>/head` and `refs/pull/<n>/merge` are written only by the forge: a default ref rule denies them to everyone else, and the AuthzProvider allows them for the forge. `refs/merge-queue/*` works the same way.
- **Wikis** are ordinary sibling repos (`<repo>.wiki`). Their lifecycle (create, rename, delete) is tied to the parent repo by the forge, not by gitdb.
- **Forks** keep using object pools (design §8.2).
- **Renames and transfers:** repo ids are stable, so only the `org/name` mapping changes. Old names redirect for a grace period. That window is a forge decision, and gitdb serves the lookup.

### Tests

#### M5.T1 Differential tests

**Deps:** M5.R2, M5.W3

- Compare the output of Diff, Blame, MergeBase, LastCommitForPaths, archive contents and every M5.W3 operation with the `git` CLI on a corpus. The corpus covers renames, copies, binary files, submodules, symlinks, mode changes, very large files, non-UTF-8 paths and every conflict type.
- This extends §4.7's compatibility suite.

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
| Where the API is served: router plus a node listener (proposed), or a separate tier (M5.R1) | Open |
| `ref_log.seq` assignment: serialized, or held back until gaps close (M5.E1) | Open; measure both |
| Token issuer (SDLC §8 open 2) | Open; the forge is recommended |
| Event transport beyond Postgres plus gRPC streams, such as NATS (SDLC §8 open 7) | Open; Postgres is recommended to start |
| Server-side commit signing (M5.W1) | Open |
| Licence for the public API and its clients (SDLC §8 open 8) | Open |

## Risks for this milestone

- **API reads compete with fetches for node CPU.** Blame, diff and archive work is heavy. The mitigations are the separate listener and cgroup (M5.R1), caps, archive caching and the p99 exit criterion.
- **The API grows into a copy of Gitaly.** Add only RPCs a forge page or operation needs, put composite RPCs ahead of fine-grained ones, and run `buf breaking` from the first release.
- **Server-side writes skip a check that pushes get.** M5.W1 sends them through the same RunHooks and CAS as a push, and an exit criterion tests every check.
- **Single-node mode gets used in production without its limits being understood.** M5.S1 documents the RPO and adds the startup warning and the gauge.
- **More load on PostgreSQL**, which is already the named bottleneck, from the `ref_log` sequence, stream consumers and `min_generation` waits. Measure in M5.T2, and send stream reads to a PG replica.
