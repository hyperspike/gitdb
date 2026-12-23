# M6 — Forge follow-ups

Status: **Code-complete** (drafted and built 2026-12-21). A1 built 2026-12-21, wikis included; D1 and H1 built 2026-12-21; P1 built 2026-12-21 (`Replay` as MergeBranch rebase modes), R1 and W1 built 2026-12-21; G1 built 2026-12-21 (SSH and OpenPGP signing, org keys and modes); X1 mirrors built 2026-12-21, SSH remotes included · Plan: [plan.md §5](../plan.md#m6--forge-follow-ups) · Previous: [M5](m5-public-api.md)

**Goal:** close the gaps between gitdb and Hagane that M5 left open, so Hagane's stage S3 (issues, PRs and reviews) and later stages need nothing outside gitdb's gRPC API. Also: server-side commit signing, and restoring deleted repos.

**Why it's needed.**
- Hagane's architecture draft (`hagane/docs/README.md` §4.1) lists "From the inventory" and "From the repos inventory" rows that M5 did not build. Hagane needs them from S3 on.
- Hagane's inventory (`hagane/docs/research/inventory/README.md`, "Gaps this inventory adds to the plan", and `repos-code.md`, "What this needs from gitdb") adds PR-specific reads and the PolicyHook's PR-merge context.
- Hagane is gRPC-only (Hagane `f020b6d`), so admin operations that exist only on the REST admin API (forks, transfers) are gaps too.
- Two decisions were left open in M5 and settled on 2026-12-21: commit signing (M6.G1) and restoring deleted repos (M6.D1).

**Gates:**
- M4's hardware validation still gates use outside this team, as for M5.
- New RPCs follow M5's rules: added only when a Hagane page or operation needs one, `buf breaking`, fields added and never renumbered.

The phases are ordered by when Hagane needs each item. Phase 1 blocks S3. Phase 2 is needed before anyone else uses gitdb. Phase 3 is needed by S5 (migration import).

---

## Work items

### Phase 1: what Hagane's S3 needs

#### M6.A1 AdminService parity

**Deps:** M5 AdminService

- Add to `gitdb.admin.v1.AdminService` what only the REST admin API has today:
  - `ForkRepo`: the source's pool is created on its first fork, and the fork is placed on the pool's nodes (M3.M2, `internal/adminapi/forks.go`);
  - the two approvals of a transfer between orgs (M5.M1);
  - `RestoreRepo` (M6.D1).
- **Wikis.** A wiki is an ordinary sibling repo (M5.M1). *To decide here:* whether `CreateRepo` takes a `with_wiki` flag, or Hagane creates `<name>.wiki` itself and gitdb only reserves the suffix. The flag is suggested, so rename, transfer and delete move both together.
- Each RPC is checked by the same role and site-admin rules as its REST counterpart.

*As built (forks and transfers, 2026-12-21):*
- `ForkRepo` (source, optional org and name; returns the fork, its source's path and the pool) and `DetachFork`. They share their code with the REST handlers, which now call the same `fork` and `detach` operations.
- Transfers keep the REST names: `OfferTransfer` (with `expires`, 7 days by default), `ListTransfers`, `AcceptTransfer` and `CancelTransfer`, the last two by the org's name and the repo id. `OfferTransfer` returns the pending `Transfer` as `ListTransfers` lists it, with its offer and expiry times.
- The source is looked up with `GetRepo`'s visibility check, so forking a repo the caller can't read is NOT_FOUND, not PERMISSION_DENIED.
- `gitdbtest.Options.Reconciler` runs the reconciler on the wall clock, so an accepted transfer moves (within about 10s) in a forge's tests. Helpers weren't needed: the client's `Admin` calls are as short.
- Tests: `TestAdminServiceForksAndTransfers` (gitdbtest) forks into another org and into the same org, detaches, declines and re-offers a transfer, checks the repo is frozen meanwhile, and waits for the reconciler to move it under its id. `TestForks` and `TestRepoTransfer` cover the REST side unchanged.
- `RestoreRepo` and `ListDeletedRepos` came with M6.D1.
- *Wikis, as built (2026-12-21):* `CreateRepoRequest.with_wiki` creates `<name>.wiki` on the same nodes in the same transaction, linked by `repos.wiki_of` (migration 0038).
  - Access: `gitdb_effective_role` gives a wiki its repo's grants and visibility, and a credential scoped to the repo reaches its wiki.
  - Lifecycle: the store carries the wiki through rename (with the same redirect), delete, restore and transfer (offer, accept and cancel). A wiki can't be renamed or transferred on its own. Deleting it alone turns the wiki off, and restoring it alone needs its repo live.
  - Names: a `<name>.wiki` made directly stays an ordinary sibling repo (M5.M1), and keeps `<name>` from taking a wiki (`ALREADY_EXISTS`).
  - `Repo.wiki` and `Repo.wiki_of` show the link.
  - Forks don't get wikis.
  - Test: `gitdbtest.TestWikis`.

#### M6.H1 PR-merge context in PolicyHook

**Deps:** M5.A3, M3.H2

- A server-side merge carries the context Forgejo passes through environment variables today:
  - the pusher, and the user it acts for (M5.A3 already has both);
  - the deploy key, when the write came through one;
  - "this is a server merge for PR N", with the PR's base and head oids.
- New optional fields in `gitdb.hook.v1`'s check request, filled from new optional fields on `OperationService` requests (`MergeBranch`, `SpeculativeMerge` publish, `UpdateRefs`). Only callers with `act_as` may set them, so a user can't claim a PR merge.
- Pushes leave them empty. A PolicyHook can then tell "merged through PR 12" from "pushed straight to main".
- The context goes into `audit_log`, not `ref_log`, so the event stream's schema doesn't change.

*As built (2026-12-21):*
- **Where the context goes in.** `WriteHeader.pull_request` (`PullRequestMerge`: `number`, `head_oid`, `base_oid`, `head_repository_id`), so every write that goes through the push path carries it: `MergeBranch`, `SpeculativeMerge`, `CherryPick`, `Revert`, `CommitFiles`, `ResolveConflicts`, `CreateBranchFromCommit` and `UpdateRefs`. `SetHead` ignores it. The router refuses it with PERMISSION_DENIED unless the call acts for a user (`gitdb-acting-for`, which already needs `act_as`), so a user can't claim a PR merge, and the forge can't claim one without naming who merged. `number` is required; the oids, when given, must be hex object ids (INVALID_ARGUMENT).
- **What PolicyHook sees.** `gitdb.hook.v1.Push` gains `acting_for_id`, `credential_id`, `deploy_key` and `pull_request`. The first three are on every check, pushes included: a deploy key is an SSH key scoped to repos. Pushes never carry `pull_request`. The node protocol's `RunHooksRequest` carries all four.
- **Recorded in `ref_log`, not `audit_log`** (a change from the plan above). Migration 0037 adds `ref_log.pull_request jsonb`, written by the CAS in the commit's own transaction, so the record can't disagree with what landed. A separate `audit_log` row would have been a second write that could fail after the commit. The ref event stream doesn't return the column, so its schema is unchanged.
- **Tests.** `TestPRMergeContext` (testcluster) runs a hook that lets `main` change only through a PR merge. The forge's merge of PR 7 for alice lands, and the hook saw the forge as pusher, alice as acting-for, the forge's credential and PR 7. The same merge without the context is refused with the hook's message, and so is a `git push` to `main`. A caller not acting for anyone, a missing number and a bad oid are refused before anything is computed. `ref_log` holds PR 7 on the merge's generation only. Over SSH, a key scoped to the repo arrives as a deploy key and a user's own key doesn't. `TestCheckProtocol` (policyhook) and `TestHookRequestRoundTrip` (transport) now compare whole structs across the wire. That caught the hook server dropping the new fields.

#### M6.P1 Reads for pull requests

**Deps:** M5.R2

From Hagane's `pull-requests.md` deep dive:
- **Patch-id** (`git patch-id --stable`) per commit and for a range, so the forge can tell which reviews went stale after a force-push.
- **`ChangedPaths`** between two commits: paths and change types only, with no hunks. Cheaper than `FileList` for CODEOWNERS and path rules.
- **`ListNewCommits`**: the commits in a range that no ref other than the ones named already reaches. Used for signature checks and per-commit policy.
- **`ListAncestryMerges`**: whether a branch was merged into the base outside the forge, so the PR can be closed as manually merged.
- **`BlameReverse`**: where a line from an old commit ended up, so review comments can be moved forward or marked outdated.
- **Fork heads in the base repo.** `refs/pull/N/head` in the base can point at a commit pushed only to a fork. A fork and its source share a pool (M3.M2), so the objects are there. The work is a write path for the forge (`act_as`) that sets the ref without receiving a pack, after checking that the object is in the pool.
- **`Replay`** (rebase) is already `MergeBranch`'s rebase mode. *Check with Hagane* that this covers it before adding an RPC.
  - *As built (2026-12-21):* Hagane's PR inventory (`docs/research/inventory/pull-requests.md`) needs three rebases, so no new RPC:
    - `MERGE_METHOD_REBASE` with `message` replaces the last replayed commit's message, for a merge-message template.
    - `MERGE_METHOD_REBASE_MERGE` replays, then makes a merge commit of the target and the replayed tip. It also works in `SpeculativeMerge`.
    - `MERGE_METHOD_REBASE_ONTO_SOURCE` is "update branch by rebase": the target's (the head's) own commits are replayed onto the source (the base), which may be in the upstream (`source_repository_id`).
    - `upstream` (added 2026-12-22, for Hagane's stacked pull requests) narrows `REBASE_ONTO_SOURCE` to `git rebase --onto source upstream`: commits reachable from `upstream` aren't replayed. After a base pull request is squash- or rebase-merged, the forge restacks the one above it with `upstream` at the base's old tip, so only its own commits move instead of conflicting with their squash.
    - Tests: `TestRebaseModes`, and the fork case in `TestForkPullHead`.

*As built (2026-12-21), reads:* no new services; the reads are new RPCs and fields on the existing ones, which the router forwards like the rest (its forwarded set is built from the service descriptors).
- **Patch-id** is `DiffService.PatchID`: `git patch-id --stable` of base..head's diff (`merge_base` as a pull request diffs), and with `per_commit` of each non-merge commit in the range, oldest first, up to 1000. A change with no diff (an empty commit, an empty range) has an empty patch id.
- **`ChangedPaths`** is `FileListRequest.paths_only`: `diff-tree --raw` without `--numstat`, so git reads no blobs except for rename detection. Line counts are 0.
- **`ListNewCommits`** is `CommitFilter.exclude_all_refs` and `keep_refs` on `ListCommits` and `CountCommits`: the walk stops at every commit a ref reaches, except refs matching a `keep_refs` glob. For a pull request that's its head ref kept, giving the commits no other branch has. It walks `--glob=refs/*`, not `--all`, since `--all` adds `HEAD`, which `--exclude` can't drop. The refs are read again on each page, so a page token isn't pinned to the refs of the first page (the commits are).
- **`ListAncestryMerges`** is `CommitService.ListAncestryMerges`: whether the commit is in the branch, and the merges on `rev-list --ancestry-path commit..branch`, oldest first. The first merge is where the commit came in; merged with no merges is a fast-forward.
- **`BlameReverse`** is `BlameRequest.reverse_until`: `git blame --reverse revision..reverse_until`, which names, for each line of the file at `revision`, the last commit up to `reverse_until` that still had it. A line whose commit is `reverse_until` survives; any other has been changed or removed after that commit. `reverse_until` must descend from `revision`.
- **Fork heads** are `RefChange.source_repository_id` on `UpdateRefs`. A fork's new push sits in the fork's own objects until a pool sync, so the base can't see it through alternates, and the write copies the objects in. The router checks that the caller can read the source and that it shares the target's pool (else `FAILED_PRECONDITION`), and passes the source's id and generation to the compute node. That node pins its copy of the source at that generation, checks that each sourced target is a commit the source's refs reach, and adds the source's objects as a second alternate of the quarantine. The write's pack then carries `rev-list --objects <targets> --not --glob=refs/*` (what the target's refs don't reach), which Prepare indexes and checks on every replica as for a push. No copy is made without the pack, so Prepare refuses it, as `TestForkPullHead` checks. The usual rules still apply: `refs/pull/` is the forge's namespace (M5.M1), the expected old target, PolicyHook. One source per request. A compute node without the source (a fork on only some of the pool's nodes) answers `UNAVAILABLE`, and the router tries the next replica.

#### M6.R1 Other reads

- **`Grep`** at a revision: `git grep` with a pattern, path filters and caps on matches and time, streamed.
- **`CheckAttributes`**, batched: `.gitattributes` values for many paths at one revision (`git check-attr --stdin -z`). Used for linguist overrides, LFS pointers and `linguist-generated` in diffs.
- **Bundles from `GetArchive`**: `git bundle create`, streamed. Archives already stream and cache by tree id; a bundle is cached by the set of ref values.

*As built (2026-12-21):*
- **`TreeService.Grep`** runs `git grep -z -n --column -I` at a commit, with ERE patterns, or fixed strings with `fixed_strings`, `ignore_case` and literal path filters. Matches stream in batches of 100. The search stops at `max_matches` (default 1000, at most 10000) or after 10 seconds, and marks the last message `truncated`. Lines are cut at 1 KiB (`line_truncated`), and binary files are skipped. A pattern git can't compile is `INVALID_ARGUMENT`. git names the pattern in its error ("-e option"), whatever the regex library says, and that is what the check matches.
- **`TreeService.CheckAttributes`** pipes up to 1000 paths through `git check-attr --source=<commit> -z --stdin`, for named attributes (up to 100) or with `-a` for all. Unspecified attributes are left out. `--source` works only in a bare repo, which every replica is. The unit fixture serves a bare mirror for this reason.
- **`ArchiveService.GetBundle`** bundles refs under `prefixes` (default `refs/heads/` and `refs/tags/`) with `git bundle create - --stdin`. The bundle is cached in the archive cache under a hash of the object format and the `for-each-ref` output read under the pin. The built bundle's own header is checked against those refs, so a ref that moved during the build can't leave a bundle under the wrong key: that case is `UNAVAILABLE`, retry. The first message carries the refs. It needs the archive cache, which every node has.
- **`RepositoryService.ListLFSPointers`** (added 2026-12-23, for the forge's importers) streams the Git LFS files a repository names, each once: SHA-256, size, and a path it has or had. It covers the whole history, since `Grep` sees one revision and an old commit's file is needed to check that commit out. `git rev-list --objects --all`, filtered to blobs under 1 KiB, feeds `git cat-file --batch`, and what matches the pointer format is kept. It may run for 30 minutes, two at a time on a node, apart from the other reads' admission. Beyond that it's `RESOURCE_EXHAUSTED`. It lists at most a million files, and says so in `truncated`.

#### M6.W1 Other writes

Each one goes through M5.W1's path: computed on one current node, fetched to the quorum, then RunHooks and the CAS.
- **`ApplyPatch`**: a 3-way `git apply --3way` of a patch or a series (`git am`) in the quarantine, onto a branch with an expected old oid. Conflicts are reported the way `ConflictService` reports them.
- **`CreateTag`**: an annotated tag with the caller as tagger, signed under M6.G1.
- **`SyncFork`**: fast-forward a fork's branch to its source's, or merge it when it has diverged. Both repos are in one pool, so nothing needs to be fetched.

*As built (2026-12-21):*
- **`ApplyPatch`** is `OperationService.ApplyPatch`, a client stream: the header, then the series as content (mbox, as `git format-patch` or `RawPatch` writes it). `git am` needs a work tree, so the node does what it does in the quarantine and its own index. `git mailsplit` and `git mailinfo` take the series apart, then for each patch it runs `read-tree` of the last commit, `git apply --cached --3way` and `write-tree`, and commits with the patch's author, date and message and the caller as committer. A patch whose context moved goes through the 3-way merge. One that still conflicts returns its conflicts as merges do (from `ls-files -u`, with the patch named in each message). A patch with nothing to merge is `FAILED_PRECONDITION`, and so is an empty patch. Up to 1000 patches, and the series is capped like any content (`max_file_bytes`). The response lists each commit.
- **`CreateTag`** is `OperationService.CreateTag`: `git mktag` of an annotated tag of a commit, which checks the object as fsck would, with the caller's tagger and message. The tag must not exist. Signing waits for G1.
- **`SyncFork`** is `MergeBranchRequest.source_repository_id`, not an RPC of its own. The source revision resolves in another repo of the fork network, through the same router check and node borrowing as fork heads (P1). Syncing a fork is a merge into the fork with the upstream as the source (`FAST_FORWARD` or a merge). The same field merges a fork's pull request straight into the upstream with no `refs/pull/` ref, in every merge method.

### Phase 2: signing and deletion

#### M6.G1 Server-side commit signing

**Deps:** M5.W1, M4.B1 (`internal/keys`, design §11.8)

**Decided 2026-12-21:** gitdb signs every commit and tag it creates, with the org's key, or the instance key when the org has none. The private keys live in OpenBao Transit.

- **What gets signed.** Merge, squash and rebase commits, cherry-picks, reverts, `CommitFiles`, `ApplyPatch`, conflict resolutions and `CreateTag`. A rebase or squash rewrites the user's commits, so their signatures can't survive; the server's signature says "gitdb wrote this for user X" (committer is the caller, as today).
- **Commits users sign themselves are already handled.** Pushed commits keep their gpgsig header byte for byte, and `GetCommit` reports `signed`. Checking those signatures against the user's keys, and showing "Verified", stays in Hagane, which holds the users' keys.
- **Keys.**
  - One instance key, and optionally one per org. Each is a Transit key (`ed25519`), named by config like the backup KEKs (design §11.8). Nodes ask Transit to sign; no private key is ever on a node.
  - A `Signer` interface in `internal/keys`, beside `KEK`, with a Transit backend and a local file backend for compose and `gitdbtest`. AWS KMS only if a tenant asks, since KMS has no ed25519.
  - The org's key is chosen by the repo's org at signing time, so a transfer (M5.M1) signs later commits with the new org's key and leaves old ones alone.
- **Formats.** SSH signatures (`gpg.format=ssh`, the `SSHSIG` wrapper around a raw ed25519 signature) first, since git checks them natively with an allowed-signers file. OpenPGP second, built in Go with no `gpg` binary: a v4 EdDSA signature packet over the commit, with Transit signing the digest.
- **Public keys.** `AdminService.ListSigningKeys` returns the instance and org keys, every Transit version, with the time ranges each was current. Hagane shows "Verified (org)" from them, and can publish them like GitHub's web-flow key.
- **Rotation.** Rotating a Transit key adds a version. Old versions stay listed so old commits still verify. Removing a version is an explicit admin action, and the API says that commits signed with it no longer verify.
- **Failure.** When Transit is unreachable, writes that must be signed fail with `UNAVAILABLE`, retryable. A per-org setting `signing: required|best_effort` chooses between that and writing unsigned with a metric (`gitdb_commits_unsigned_total`). The default is `required`. Pushes are unaffected (F32 stays off the hot path).
- **Later, if Hagane asks:** commits a user signs through the API. `CommitFiles` builds the commit on the server, so this needs two steps: one RPC returns the unsigned commit object, the client signs it, and a second writes it with the signature, under the same expected old oid.
- **Tests:** a signed merge verifies with `git verify-commit` against the published key; rotation keeps old commits verifying; Transit down under `required` fails retryably; a transfer switches keys.

*As built (2026-12-21), SSH signatures:*
- **`keys.Signer`** has `Sign(org, msg)`, which falls back to the instance key when the org has none, plus `Keys(org)` and `Orgs()`.
  - `FileSigner` keeps seeds as `<name>.<version>.key` in a directory every signer shares, and makes the instance key on first use.
  - `TransitSigner` signs with Transit's `sign/<name>`, raw ed25519 with no prehash. It reads public keys from `keys/<name>`, caches them per version, and checks each signature against the version that made it, so a signature can never name the wrong key.
  - An org without a key costs one miss a minute. Transit answers a missing key with 400 "key not found", which the client maps to not found.
  - The instance key is created on first use if the token may.
  - Settings: `signing_keys` (`file:` or `transit:`, the `kek_store` syntax) and `signing_token_file`.
- **Format**: `keys.SSHSign` builds `SSHSIG` (OpenSSH's PROTOCOL.sshsig, namespace `git`, SHA-512) and armors it as `ssh-keygen -Y sign` does. A commit gets a `gpgsig` header after its other headers. A tag gets the armored signature after its message. git checks both natively: `TestServerSigning` and `TestServerSigningCluster` run `git verify-commit` and `git verify-tag`, and `TestFileSignerSSHSig` and `TestTransit` (on OpenBao) run `ssh-keygen -Y verify`.
- **Where**: every commit and tag a write makes goes through `work.commit` or `createTag`, so merges, squashes, rebases, cherry-picks, reverts, `CommitFiles`, conflict resolutions, speculative candidates, `ApplyPatch` and `CreateTag` are all signed. `ComputeHeader.org_id`, set by the router from the repo, picks the key at signing time, so a transferred repo signs with its new org's key from then on.
- **Failure**: `signing_mode` is a node setting (`required` by default, or `best_effort`) rather than a per-org one for now. Under `required` a signing failure is `UNAVAILABLE`. Under `best_effort` the write goes on unsigned and `gitdb_commits_unsigned_total` counts it.
- **Public keys**: `AdminService.ListSigningKeys` (gRPC only) returns every version of the instance key and of every org's key, or of one org's. Each entry has the authorized-keys form, the OpenSSH fingerprint and the creation time. Routers need `signing_keys` too, read-only. `gitdbtest.Options.SigningKeyDir` turns signing on for a forge's tests.
- **Org keys and modes (2026-12-21)**:
  - `AdminService.RotateSigningKey(org)` creates the org's key, or adds a version (`keys.KeyAdmin`: Transit `keys/<name>` and `rotate`, or a new file). Org admins may rotate their org's key; only site admins may rotate the instance key. `gitdb.admin_authorize_signing_key` checks this and audits it.
  - `SetOrgSigningMode` stores `orgs.signing_mode` (migration 0039; `required`, `best_effort` or `off`). The router reads it with the repo, and `ComputeHeader.signing_mode` carries it to the node, overriding the node's setting.
  - Tests: `TestServerSigningCluster` and `TestTransit`.
- **OpenPGP (2026-12-21)**: `keys.PGPSign` builds v4 EdDSA signatures (SHA-512, issuer fingerprint and key-id subpackets) as detached binary-document signatures, the same ed25519 keys signing the digest.
  - `PGPPublicKey` builds the public key, a user ID (`gitdb`, or `gitdb (<org>)`) and a positive self-certification. Certifying any version goes through `keys.VersionSigner` (Transit `sign` with `key_version`).
  - A key's creation time is its version's, so fingerprints agree everywhere.
  - Node `signing_format` takes `ssh` (the default) or `openpgp`. `ListSigningKeys` adds `openpgp_fingerprint` and, when the router can sign, `openpgp_public_key`.
  - Verified with gpg 2.2: `TestFileSignerOpenPGP` and `TestTransit` run `gpg --verify`; `TestServerSigningOpenPGP` and `TestOpenPGPSigningCluster` run `git verify-commit` and `verify-tag`.
- **Per-org format (2026-12-21)**: `orgs.signing_format` (migration 0040) and `SetOrgSigningFormat`; the router passes it in `ComputeHeader.signing_format`, overriding the node's. `TestServerSigningCluster` switches an org to OpenPGP on ssh nodes and `TestOpenPGPSigningCluster` the reverse.
- **Not yet**: a test of a real transfer switching keys (covered by construction, since the org comes with each write).

#### M6.D1 Restoring deleted repos

**Deps:** M4.B2, M4.B5

**Decided 2026-12-21:** a deleted repo is kept whole for a grace period (30 days by default) and can be restored instantly during it. After that it's purged.

Today a delete soft-deletes the repo and frees its name, `purge-deleted` wipes its replicas within about a minute, and only its backups remain, for `backup_retention`. Restoring a deleted repo into a new row was left open in M4.B2.

- **Grace.** `purge-deleted` purges only repos deleted longer than `delete_grace` (new, default 30d) ago. Until then the replicas stay, and maintenance and backups skip the repo. Nothing is served from it.
- **`RestoreRepo`** (M6.A1, and the REST admin API): a metadata change that keeps the repo id, generation and `ref_log`. It takes the old name back if it's free, or a name the caller gives. An event goes on the stream so the forge sees it.
- **Bounds checked at start.** The reconciler refuses to start unless `delete_grace` ≤ `backup_retention`, so a restore point always exists for the whole grace period.
- **Erasure skips the grace.** An erasure request, an org erasure or an explicit "delete now" goes straight to the purge, since `erasure_window` (7d) is shorter than the grace. `TestHistoryRewriteErasure` and the crypto-shred tests keep passing.
- **After the grace**, restoring from backup into a new row (the M4.B2 open item) is the fallback, while bundles are still inside retention.
- **Space.** A repo in grace still takes its disk. Admins can purge early with "delete now".

*As built (2026-12-21):*
- **Schema (migration 0036).** `repos.purge_now` and `repos.purge_started_at`. Each pass of `purge-deleted` first claims, under the row lock, the repos deleted for `delete_grace` by the reconciler's clock (or marked `purge_now`), setting `purge_started_at`; only claimed repos lose replicas. `admin_restore_repo` takes the same row lock and refuses a claimed repo, so a restore and a purge never interleave. Orgs being erased are still left to the erasure. No backfill: repos deleted before 0036 were already purged, so restore finds no healthy replica and refuses them.
- **Delete.** A new 4-argument `admin_delete_repo(…, now)`. The 3-argument one stays for the previous release's routers and means "with the grace". The admin API's rollbacks (a failed `CreateRepo` or fork) delete with `now`.
- **Restore.** `admin_restore_repo` needs an org admin, an unclaimed repo and a healthy replica on a node that isn't dead (otherwise FAILED_PRECONDITION: restore from backup). It returns the repo at the path it had (the `.deleted-<id>` suffix stripped) or at a new name in the org; a path in use is ALREADY_EXISTS. Grants, refs, `ref_log` and the generation are untouched, and the heal loop brings the replica count back up if a node went meanwhile. The definer functions read `nodes` now (a new `owner_read` policy, as 0014 gave `replicas`).
- **Surfaces.** gRPC: `DeleteRepoRequest.now`, `RestoreRepo`, `ListDeletedRepos` (path, `deleted_at`, `restorable`). REST: `DELETE …/repos/{repo}?now=true`, `GET /api/v1/orgs/{org}/deleted-repos`, `POST …/deleted-repos/{id}/restore`. CLI: `repo delete --now`, `repo deleted`, `repo restore <org> <id> [--name]`.
- **Config.** `delete_grace` (30d) in design §13; the reconciler refuses to start when it exceeds `backup_retention`.
- **No stream event on restore.** `ref_log` doesn't change, and the forge made the call, so it knows.
- **Tests.** `TestDeleteGrace` (testcluster, replacing `TestPurgeDeletedRepo`): an hour into a 2h grace the replicas are all there and listed as restorable; a non-admin can't restore; the restore keeps the id, and pushes work; past the grace every node's copy is gone, the row stays, and restore says "being purged"; `--now` purges on the next pass. `TestAdminService` (gitdbtest) restores over gRPC onto a new name after a path clash, and checks `now` leaves nothing to restore.
- **Gauge and alert.** The status loop exports `gitdb_repos_deleted_pending{state}`: `grace` counts deleted repos still restorable, and `purging` those due (past the grace, or deleted `--now`) that still have replicas on nodes that aren't dead. GitDBDeletedRepoPurgeStuck (a warning) fires when `purging` stays above 0 for an hour, with a runbook entry. `TestDeleteGrace` watches the gauge rise and clear, `TestMetricsLintAndPresence` requires it, and `alerts_test.yml` covers the alert.

### Phase 3: mirrors

#### M6.X1 Mirrors

**Deps:** M6.W1

The largest item, needed by S5 (migration import from Forgejo, Gitea and GitHub) and by pull and push mirrors.
- `MirrorService.Fetch` and `Push`: refspecs, prune, and a credentials handle. The forge keeps the credentials in OpenBao and passes a reference, never the secret.
- **Host policy at dial time**: an allow and deny list checked on the resolved address, not the name, so a mirror can't be pointed at internal services (SSRF).
- A fetched pack goes through the push path (quarantine, quorum, RunHooks, CAS), so mirrored refs get the same checks.
- Runs on the node's bulk listener with its own admission limit, so an import can't starve fetches.

*As built (2026-12-21):*
- **`MirrorService.FetchMirror` and `PushMirror`** (`mirror.proto`).
  - Refspecs are `[+]src:dst`: full ref names with at most one `*`. The default is heads and tags, forced. A refspec without `+` lists a ref that wouldn't fast-forward as rejected rather than moving it.
  - `prune` is available in both directions.
  - Push answers with git's per-ref outcome (`--porcelain`).
- **Compute** runs both as `ComputeHeader` ops on a current replica.
  - Fetch works in a scratch bare repo whose alternate is the replica's objects, so negotiation knows what the replica has and the replica never changes. The pack carries `rev-list --objects <new tips> --not --alternate-refs`. The router lands it through `push()`, so the push path's checks apply: `TestMirrors` shows the secret scan refusing a mirrored secret.
  - Push copies the pinned refs into a scratch repo and pushes from there. The repo lock is held only to read the refs.
  - Fetch needs write; push needs admin.
- **Egress** (`internal/egress`): a proxy on the loopback for each call, with a random credential.
  - It checks every resolved address against the policy and dials only one that passed, which covers rebinding.
  - Refused by default: private, loopback, link-local and metadata, CGNAT, reserved and multicast ranges.
  - Settings: `mirror_allow`, `mirror_deny`, `mirror_ports`, and `mirror_allow_http` (off by default).
  - git is pinned to `protocol.allow` https (and http when allowed), `http.followRedirects=false` and no credential helpers.
- **Credentials**: `MirrorCredential{secret_ref "<path>#<field>", username}` is resolved by `keys.Secrets`.
  - Backends: OpenBao KV v2 (`bao:`) or a JSON file directory (`file:`).
  - A reference must sit under `mirror_secret_prefix`, which is required, so a forge can't have gitdb send arbitrary readable secrets to a host of its choosing.
  - The secret is sent as an HTTP Basic `http.extraHeader` through environment config (`gitexec.Cmd.Config`), never in argv, URLs or errors (`TestCmdConfig`).
- **Admission**: `mirror_concurrency` (4; 0 turns mirrors off) is refused rather than queued, apart from the reads' admission. `mirror_timeout` is 1h.
  - Deviation: this runs through Compute on the read listener, not the bulk listener. Its own semaphore and the `Bulk` git class give the separation the plan asked for.
- **SSH remotes (2026-12-21)**: `ssh://` and scp-like URLs; `MirrorRemote.known_hosts` is required.
  - `egress.SSHBridge`: git's `core.sshCommand` is the running binary as a pipe. An `init` hook on `PipeArg` covers the node binary and test binaries, `gitdbtest` users included.
  - The bridge checks git's destination and command against the URL, dials through the `Dialer`, checks the host key with `knownhosts` and authenticates with the credential's private key.
  - Tests: `TestMirrorSSH` (fetch and push against an SSH git server; a wrong host key; a missing host key; bad URLs; the port and address policy) and `TestSSHBridgeRefuses`.
- **Since**: imports with limits of their own; see below. **Not yet**: scheduling (the forge calls the RPCs on its own schedule).

### Since: asked for by Hagane's UI work

- **`CommitService.ListTags` (2026-12-21)**, for a tags or releases page, instead of one `GetTag` a tag.
  - Each `Tag` has `GetTag`'s fields (peeled through nested tags, the tag message and tagger, the commit) and `created`.
  - Orders: `name` (byte order, as `ListRefs`) or `created` (newest first: the tagger date, or a lightweight tag's committer date; ties by name). `contains` filters names.
  - The page token is the last tag's sort key, not a generation: a replica's refs move on every push, so a generation-pinned token would expire all the time. A page lists the tags after the key as the replica then has them.
  - Served by the node from `for-each-ref`, so a page costs a walk of the repo's tag refs.
  - Tests: `TestListTags` (orders, paging a tag at a time, a nested and a lightweight tag, a 2020 tag made with `mktag`, `contains`, a token from another order refused) and a check through the router in `TestCreateTagApplyPatch`.

### Since: asked for by Hagane's retention

- **`AdminService.EraseUser` and `EraseOrg` (2026-12-21)**, so a forge can erase the users and orgs its own retention has expired, which until now only `gitdb-admin` could, as the migrator.
  - Migration 0041 adds site-admin wrappers around 0018's `erase_principal` and `request_org_erasure`, run as the router and audited with the caller (`principal.erase`, `org.erase`). Erasing yourself is refused.
  - `EraseUser` takes an id, not a name, since an erased user's name is free for someone else. `EraseOrg` returns the org's id; the reconciler carries out the rest (replicas, pools, backups, the KEK) as before, and `gitdb-admin org erasure <id>` follows it.
  - Repeating either is NOT_FOUND, which a forge's retry reads as done.
  - Tests: `TestAdminServiceErasure` (non-admins refused, the name reusable, the erased org's repos closed at once, repeats NOT_FOUND).

### Since: asked for by Hagane's importers

- **`import_history` and `timeout` on `FetchMirror`, and `GetImportScan` (2026-12-23)**, so a forge can bring in twenty years of history: a repo with a leaked key somewhere in it, or one over 2 GiB. How they behave is in [Mirrors](../ops/mirrors.md#imports).
  - `OP_IMPORT` is new in the provider's API. A provider must deny operations it doesn't know, and must not compare them by number: 6 isn't "more than admin".
  - Migration 0042: `import` jobs in `secret_scan_queue`; `txns.open_for`, since the sweep aborts a transaction by when it started, and replicating a large pack can outlast `txn_ttl`; `gitdb.import_scan`, since the router can't read the queue.
  - The reconciler scans imports in a loop of its own, four at a time, with 12h each. The rescan loop is serial, so one import would have held up every push's rescan. A repo's baseline waits for its import's scan, or it would record the same findings as `open`.
  - Finding the commit each finding came in with had 30s for the whole scan, and running out failed the scan. A rescan now has 10 minutes, and findings it doesn't get to keep no commit.
  - The commit's deadline grows with the refs (30s, plus 5 ms each).
  - One call's changes must fit a gRPC message, about 20,000 refs. The limit was 100,000, but the message failed first.
  - Tests: `TestImportHistory` (each level; not importing, not the importer, and cancelled midway; findings and live tokens; a later push as strict as before), `TestImportLimits`, and `TestMeasureImport`, run by hand.

### Since: asked for by Hagane's signed commits and conflict editor

- **`include_signature` on `GetCommit` and `GetCommits` (2026-12-21)**, so a forge can verify a commit's signature against its users' keys and show "Verified".
  - A signed commit then carries `signature` (armored, continuation lines unfolded) and `signed_payload` (the object less that one header, which is what `git verify-commit` checks).
  - A sha256 repo takes `gpgsig-sha256` first, a sha1 repo `gpgsig`; the other header, if there is one, stays in the payload, as git has it.
  - Off by default: list and page reads don't carry signatures.
  - Tests: `TestCommitSignature` (unfolding, a `mergetag` kept, sha256's choice) and `TestGetCommitSignature` (an SSH-signed commit that `ssh-keygen -Y verify` accepts over the returned payload, through `GetCommit` and `GetCommits`).
- **`include_merged` on `ListConflicts` (2026-12-21)**, so a forge can offer each conflicted file for editing and send it back through `ResolveConflicts`.
  - Each content or add/add conflict then carries `merged`: the file as `merge-tree` leaves it, with git's conflict markers, and the other side's clean changes to it. The hunks alone can't rebuild that file.
  - Over 1 MiB, `merged` is empty and `merged_too_large` is set.
  - Tests: `TestConflicts` (absent without the flag; the markers with it).

---

## Exit criteria

- Hagane's S3 builds on gitdb's gRPC API alone: forks, transfers, PR heads from forks, stale-review detection and manual-merge detection work with no REST call.
- A PolicyHook rejects a PR merge using the PR-merge context, and the same push without it is told apart.
- Every commit and tag gitdb writes verifies with `git verify-commit` or `git verify-tag` against the published key, across a key rotation and an org transfer.
- A repo deleted 29 days ago restores with its id and history. One deleted 31 days ago is purged. An erasure request purges at once.
- A mirror fetch to a denied address is refused before connecting.

## Open decisions

| Item | Status |
|---|---|
| Wikis: a `with_wiki` flag on `CreateRepo`, or the forge creates `<name>.wiki` (M6.A1) | Done 2026-12-21: the flag |
| Whether `MergeBranch`'s rebase mode covers Hagane's `Replay` (M6.P1) | Done 2026-12-21: Hagane's inventory needs three rebases; `REBASE` with `message` amending the tip, `REBASE_MERGE`, `REBASE_ONTO_SOURCE` |
| Commits users sign through the API, with a two-step RPC (M6.G1) | Deferred until Hagane asks |
| Signing in AWS KMS for tenants that bring their own keys (no ed25519) | Deferred |

## Risks for this milestone

- **Signing adds OpenBao to the write path.** A Transit outage stops server-side writes under `signing: required`. Pushes are unaffected. Mitigations: retryable errors, the per-org setting, and an alert on Transit errors.
- **The grace period keeps data longer.** Repos in grace use disk and count against quota, and they must never delay an erasure. The erasure path skips the grace, and a test proves it.
- **Mirrors open outbound connections from nodes.** Host policy on the resolved address, and a separate admission limit.
