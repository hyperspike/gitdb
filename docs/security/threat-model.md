# Threat model

Status: written for M4.X2, 2026-12-13, against `main` after M4.X1. Review it when a trust boundary moves (a new listener, a new role, a new outside call) and at each milestone.

This document lists what GitDB protects, who it protects it from, where those parties touch the system, and what stops them. Each threat names the control that answers it and the test or check that shows the control works. Risks that remain are collected in [Open items](#open-items), each with an owner milestone.

The design is the source for the controls: [design §10](../design.md#10-node-api-and-transport) (transport, front door), [§11](../design.md#11-identity-access-and-data-protection) (identity, authorization, data protection) and [§12](../design.md#12-failure-modes) (failure modes, cited as F*n*).

## What is protected

The data classes are design §11.6's. In short:

| Asset | Class | Where it lives |
|---|---|---|
| Git objects, repo paths, ref names, `ref_log` updates | Restricted | node disks, PostgreSQL, backup bundles, PG WAL, router memory in flight |
| Ref integrity (which commit a ref names) | Restricted, integrity High | PostgreSQL `refs`; replicas follow `ref_log` |
| KEKs, `router_keys` secrets, TLS and SSH host keys, the secret-finding HMAC key | Restricted | secret store, KEK store, service memory |
| Principals, credentials (hashes), trust policies, `audit_log`, access logs, `secret_findings` | Confidential | PostgreSQL, the access log stream |
| Metrics, service logs, traces (ids only) | Internal | Prometheus, log pipeline, trace backend |

Integrity is the high-water mark (design §11.6): a tampered ref ships malware downstream. Most controls below protect refs before they protect secrecy.

## Actors

- **Anonymous internet client.** Reaches the front door only: HTTPS and SSH on the routers.
- **Authenticated user or workload** of one org, possibly a member or outside collaborator of others, holding a token, SSH key or certificate, or a federated JWT. May be malicious toward other tenants.
- **Org admin** of one org. Trusted within that org, not beyond it.
- **Compromised service:** an attacker with code execution on one router, node or reconciler, holding that service's certificate, keys and PostgreSQL login.
- **Malicious or compromised dependency** in the Go module graph, a base image, or git itself.
- **Operator** with shell access. Trusted, but their tools should leave a trail and not need standing secrets.

Out of scope: a compromised PostgreSQL superuser or KEK store administrator (they hold the roots of trust), physical attacks on a running node (LUKS2 covers powered-off disks only), and denial of service by a volumetric network attack (the front door's provider handles that).

## Trust boundaries

```
 internet ──▶ front door (L4, PROXY v2) ──▶ router ──mTLS, role per RPC──▶ node ──▶ git (subprocess)
                                              │                              │
                                              ├── PostgreSQL (role gitdb_router, org fence)
                                              │                              ├── PostgreSQL (node_<id>, cert)
 reconciler ──mTLS, role per RPC──▶ node      │                              └── bucket (write-only)
     ├── PostgreSQL (gitdb_reconciler)        └── OIDC issuers (JWKS, HTTPS)
     ├── bucket (read, delete)                
     └── KEK store (Transit / KMS)            node ──mTLS, node role──▶ node (InternalFetch)
```

1. **Internet → router.** Everything a client sends is untrusted until the router has authenticated and authorized it.
2. **Router → node, reconciler → node, node → node.** mTLS with per-role identities (M4.X1). A node trusts only the RPCs its caller's role allows.
3. **Services → PostgreSQL.** A login per role, a login per node; the org fence for the router.
4. **Node → git.** Git runs on attacker-supplied packs and protocol bytes.
5. **Services → bucket and KEK store.** Credentials per role; object lock; envelope encryption.
6. **Router → OIDC issuers.** The router fetches JWKS from issuers the site trusts.

## 1. The router as the internet-facing parser

The router is the only component the internet reaches. It parses HTTP, SSH, pkt-line, receive-pack commands, repo paths and every credential format, and it is the receive-pack server itself (design §5.1).

| Threat | Control | Evidence |
|---|---|---|
| Malformed pkt-line (bad lengths, oversize payloads, control packets with data) crashes or wedges the router | `pktline.Reader` caps payloads at `MaxPayload` and rejects bad lengths before allocating | `FuzzReader`, `FuzzParseCapabilities` (`make fuzz`) |
| Crafted receive-pack commands (bad ids, odd ref names, `..`, `@{`, control bytes, `.lock`) reach git or the CAS | `readPushRequest` checks id length and hex; `checkRefName` applies check-ref-format's rules before any pack byte is teed | `FuzzReadPushRequest` and `FuzzCheckRefName` check every accepted name against an independent restatement of git's rules |
| Path traversal or aliasing through repo paths (`/acme/../x`, case, `.git` suffixes, `~`) over HTTP or SSH | One normaliser for both transports: exactly `org/name`, lower case, `[a-z0-9][a-z0-9._-]*` segments, no `..`; nodes address repos by numeric id, never by path | `FuzzNormalizeRepoPath` (idempotent, and `parseGitPath` agrees), `FuzzParseCommand` |
| Credential parsing bugs let a malformed token or JWT through | `gdb_` tokens: prefix, fixed length, alphabet and CRC32 before any lookup. Session tokens: HMAC over body and kid, constant-time compare. JWTs: go-jose with a fixed algorithm list, one signature, issuer from `trusted_issuers`, audience, `exp`/`nbf`/`iat` within `clock_skew`, lifetime cap | `FuzzParseToken`, `FuzzRingVerify`, `FuzzVerifyJWT`: only the issued token verifies |
| Brute-forcing tokens or SSH keys | Tokens are 256-bit random; per-source and per-credential-prefix failure limits (`auth_failure_burst`); SSH `MaxAuthTries` 6 | `TestFailureLimiter` |
| A push larger than the cluster can hold, or a stream of slow pushes, exhausts memory | `max_pack_input_size`; the tee's `tee_buffer_budget` with `admission_wait` and a typed retryable rejection (F25); one SSH session holds at most 4 channels | tee budget tests, F25 row |
| Slow clients hold connections open (slowloris) | `ReadHeaderTimeout` 30s on the git server; the drain closes everything after `drain_timeout` | Partial: see [TM-3](#open-items) |
| Admin API abuse (`/api/v1`) | Same authentication as git; every change is a `SECURITY DEFINER` `gitdb.admin_*` function that checks the actor's authority itself and writes `audit_log` in the same transaction; scoped credentials can't administer; the router role has no grant on identity tables | `adminapi` tests; `store/members_integration_test.go`, `store/auth_integration_test.go` |
| Spoofed client addresses defeat per-source limits | PROXY protocol v2 only on a listener restricted to the front door's ranges | Not built: D1, [TM-4](#open-items) |
| SSRF through JWKS fetches | Only issuers in `trusted_issuers` (site or org admin configured) are fetched; refresh is rate-limited per unknown `kid` | `TestFederatedJWT` |
| Information leak through errors | 404 rather than 403 for repos the caller can't read (design §11.3); errors to clients carry no SQL or paths | `store/router_integration_test.go` |
| Public git API (`api_listen`, M5) reads objects the caller has no ref to: unreachable commits, another fork's objects in a shared pool, git revision expressions | Same authentication and authz as fetch, with NOT_FOUND for repos the caller can't read. The router forwards only frames whose header it rewrote to a repo id it authorized. On the node, revisions are names or full ids only (no expressions, no abbreviations); every id from a request or a page token must pass upload-pack's own reachability check (F5); trees and blobs are reachable only by revision and path; paths are literal pathspecs. The node read listener accepts only router certificates | `internal/gitapi` tests, `TestReadAPIRouterOnly`, `TestPublicAPIReads` |
| Public API writes (M5.W1) skip a check pushes get, publish objects no check saw, or point a ref at an object the caller can't read | A write is computed in a scratch quarantine and then sent through `push()` as an atomic push: the same admission, ref rules, force-push check, secret scan, PolicyHook (told `via=api`), Promote and CAS, with the commit-time access re-check. The computed pack is indexed with `index-pack --strict` and connectivity-checked on every replica, like a pushed one. New targets must be commits some ref reaches or tags a ref points at (F5). ComputeService accepts only router certificates. SetHead needs admin, re-checked in its transaction | `TestPublicAPIWrites` (each check refusing an API write), `internal/gitapi` compute tests, F36–F39 |
| `FetchMirror` with `import_history` is used to slip secrets past the scan or to write protected refs, or a remote fills a node's disk through it | Only a caller the authorization provider allows `OP_IMPORT`, asked afresh at the start and at commit; refused without a provider. Its scan is queued in the CAS transaction and audited (`secret_scan.skipped`, reason `import`), and `GetImportScan` reports live tokens, so the forge can keep the repo closed until they are revoked. The egress proxy cuts a remote off at `mirror_max_input_size` | `TestImportHistory`, `TestImportLimits` |
| The AuthzProvider (M5.A1) is forged or replayed, an outage turns into fail-open, or a stale allow outlives a revocation | TLS with a pinned CA, or a unix socket: plaintext over TCP is refused. Every error past the cache fails closed and retryable. Writes are re-asked afresh (no cache) right before the commit. TTLs are capped by `authz_provider_max_ttl`, and the forge's Watch invalidations apply at once, with a full flush on every reconnect. Residual: reads can outlive an unannounced revocation by up to the capped TTL | `TestAuthzProvider`, `internal/authzprovider` tests |
| A service acting for a user (M5.A3) escalates, either beyond its own access or beyond the user's, or the user it acted for is lost | Only service principals can hold `act_as`, and only a site admin grants it, audited. The call gets the lesser of the two roles (or the provider's answer for the pair), and the commit-time re-check covers the user too. The user must be active. Both identities are recorded in `ref_log` and the event stream | `TestActingFor` |
| Someone other than the forge writes a pull request or merge-queue ref (M5.M1), or a stale redirect sends a client to the wrong repo | `refs/pull/` and `refs/merge-queue/` are built into admission, writable only by an `act_as` service, or by the provider's answer when one is configured. Redirects live under the org fence, expire, and give way to any repo created or renamed onto the path | `TestRepoModel` |
| Public API reads exhaust a node | `read_concurrency` and `read_timeout` per node; a separate `read_cgroup` (or nice/ionice); caps on diff files and bytes, blame lines, blob batches and the archive cache | `internal/gitapi` limit tests |

Git's own parsers sit behind the router on the nodes: upload-pack request bytes are passed through to `git upload-pack`, and pushed packs go through `git index-pack --strict --fix-thin`. Nodes run git under `gitexec` with a pinned environment, an isolated `HOME`, no hooks, `uploadpack.allow*SHA1InWant` off for clients, and a version floor of 2.45. A git CVE is therefore a node vulnerability reached through the router; [TM-6](#open-items) covers keeping git current.

## 2. Multi-tenant authorization

| Threat | Control | Evidence |
|---|---|---|
| A user reads or writes another org's repo | `gitdb_effective_role` decides every request (HTTP) or command (SSH); a push re-checks write access inside the CAS transaction (design §4.1, §11.4) | `store/auth_integration_test.go`, `TestTenantIsolationRouter`, `TestTenantIsolationOtherRoles` |
| A query forgets its org filter, or uses a `repo_id` from the wrong org | The org fence: `FORCE ROW LEVEL SECURITY` on every tenant table, `gitdb.current_org()` raises when unset, composite FKs make a wrong `org_id` unwritable, the context is transaction-local (`SecureTx`), and session `SET` is banned by lint | CI checks `relforcerowsecurity` and compares `pg_policies` with a snapshot; negative tests per role; `gitdblint` |
| A revoked credential or removed grant keeps working | `NOTIFY gitdb_authz` drops router cache entries within milliseconds; `authz_cache_ttl` bounds a missed notification (F31); a long clone already authorized finishes, a push can't | F31 row, `TestAuthzNotify`, `TestInvalidate` |
| A scoped token does more than its scope | Scope narrows only: repo list, max role, ref patterns for writes; a scoped credential can't administer | `TestCapScope`, `refmatch_test.go` |
| An org's SSH CA or OIDC issuer vouches for another org's users | Org-scoped issuers certify only their org's members and reach only that org's repos (design §11.5) | `TestSSHCertificates`, `TestFederatedJWT` |
| Cross-org data through forks and object pools | A pool holds objects of every repo in its fork network, across orgs; reads go through the member repo's refs only, `allow*SHA1InWant` is off, so a client can't ask for an object by id. Restricted repos fork within their org only | `TestForks`; disclosed in design §11.10 |
| A pusher hides a secret from the scan | Caps and timeouts reject on `restricted`; on `standard` the skip is audited and rescanned (design §11.9) | `TestSecretScanCaps`, `TestSecretRescan` |

## 3. Node compromise

An attacker with code execution on one node holds its mTLS certificate, its PostgreSQL login `node_<id>`, its write-only bucket credentials and every repo on its disk, of every org. Nodes hold plaintext by design (§11.11): what follows limits what the attacker can *change* and where they can *reach*.

| Threat | Control | Evidence |
|---|---|---|
| Advance another node's `applied_generation`, so the router reads a stale or forged replica as current (F35) | Per-node PostgreSQL login with the `replicas` policy `node_id = gitdb.session_node()`; a refused update is counted (`gitdb_node_identity_violations_total`) and alerted; a node refuses to start under another node's login | F35 row, `TestRealNodesPushByHand` (F35 step), `TestNodeIdentityMismatch` |
| Delete or overwrite backups (F23) | Write-only bucket credentials (put under `repos/` and `pools/` only) and compliance-mode object lock | F23 row, `TestF23NodeCantDeleteBackups` |
| Call other nodes' control RPCs: `Apply`, `Promote`, `DeleteRepo`, `Backup`, `Restore` | **M4.X1:** nodes authorize each RPC by the caller's role; a node identity may call only `InternalFetch` | `TestRolesPerRPC`; testcluster runs every integration test under the role checks |
| Fetch another node's repos while claiming to be a node that holds a replica | `InternalFetch`'s requester must equal the caller's certificate identity | `TestRolesPerRPC` ("internal fetch as another node") |
| Impersonate another node toward routers | Routers dial with the node ID as TLS server name and require the certificate's `spiffe://<td>/node/<id>` identity | `TestNodeIdentityChecked` |
| Corrupt refs | Refs live in PostgreSQL; a node can't write `refs` or `ref_log`; peers heal from `ref_log` tips, not from a sibling's claims | role grants in `0001_init.sql`, I2/I4 checks |
| Serve tampered data to readers | Git verifies object ids by hash, so objects can't be altered undetected; but the ref advertisement of a read comes from the node's `upload-pack`, not from PostgreSQL | **Not covered:** [TM-1](#open-items) |
| Read every tenant's code on its disk | Not preventable on a node that serves plaintext; LUKS2 covers the disk at rest | Accepted (design §11.8) |

**Other services.** A compromised **router** can read any repo it can authorize for itself, since it holds `gitdb_router` and can set any org context (design §11.7: the fence stops bugs, not a hostile router), and can push through the normal path. It can't take backups, run maintenance or fetch as a node (M4.X1). A compromised **reconciler** can delete repos and destroy KEKs: it is the most privileged service and runs as a single leader with a hot spare. Both are mitigated by keeping them off the internet (the reconciler has no client listener) and by `audit_log`.

## 4. Supply chain

| Threat | Control | Evidence |
|---|---|---|
| A known-vulnerable Go dependency | `govulncheck` over every package, failing on reachable *and* imported findings | `make audit` (M4.X2 fixed GO-2026-7051 in `x/net`, GO-2025-3922 in `ulikunitz/xz`, GO-2025-4020 in `rardecode`) |
| A licence that obliges source release (AGPL) or restricts distribution | `go-licenses check` over the shipped binaries (linux/amd64), refusing forbidden, restricted and unidentified licences; every linked module's licence is recorded in [licences.csv](licences.csv) and a change fails the audit until reviewed | `make audit`; design §10.4 (no Mimir or Loki code, no TruffleHog) |
| A tampered module download | `go.sum` pins every module; `GOFLAGS` defaults verify against the checksum database | Go toolchain |
| A tampered build tool | Tools (buf, sqlc, goose, govulncheck, go-licenses) pinned in `tools/go.mod`; `make generate` must leave the tree unchanged | `make generate` in CI |
| A tampered base image or downloaded binary | Release base images (`golang`, `alpine`) pinned by digest; WAL-G pinned by SHA-256. The dev-only images (Patroni, e2e clients) are pinned by tag | Dockerfile (M4.K1) |
| Debug code in release builds | Failpoints exist only with `-tags failpoints` (dev and e2e images); pprof listens on loopback only | Dockerfile `GO_TAGS=""` default; `PprofServer` refuses non-loopback |
| Unsigned images, no SBOM | Every release image is multi-arch, carries an SPDX SBOM and SLSA provenance as BuildKit attestations, and is signed with cosign by digest; the script verifies each signature and SBOM after pushing. Clusters check signatures at admission | `scripts/images.sh`, [Kubernetes](../ops/kubernetes.md#images) (M4.K1); keyless signing needs the release workflow (open, TM-10) |
| A compromised Kubernetes operator | `gitdb_operator` (migration 0022) reads node and replica counts and repo generations, changes node states, and creates `node_*` logins: `CREATEROLE` manages only roles it created (PostgreSQL 16), and `gitdb_node` is granted with `ADMIN OPTION, INHERIT FALSE, SET FALSE`, so it can't act as a node. It can drain or kill nodes (availability), never read a repo's name, a ref or data. In Kubernetes it may create pods and certificates in its namespace only | `TestOperatorStore` lists what it may not do |

## 5. Data classes in flight and at rest

| Path | Control |
|---|---|
| Client ↔ router | HTTPS (TLS 1.2+, the certificate reloads on change) or SSH |
| Service ↔ service | TLS 1.3 mTLS with role identities, rotated without restarts (M4.X1) |
| Service ↔ PostgreSQL | `sslmode=verify-full`; nodes authenticate by client certificate; the root CA and client certificates reload on change (M4.X1) |
| Logs, metrics, traces | Ids only, never paths or ref names: the slog handler scrubs `path`/`ref`-like attributes, a lint rule and a registry test refuse such metric labels, span attributes carry ids and counts (M0.3, M4.O3) |
| Access logs | Confidential, their own stream, 90-day retention by the shipper (M4.O3) |
| Node disks, PG volumes | LUKS2 (`aes-xts-plain64`, 4K sectors), unlocked by Clevis (Tang and/or TPM2): `deploy/host/luks-provision.sh`, [Disk encryption](../ops/disk-encryption.md) (K1) |
| Backup bundles | Per-org KEK envelope encryption, AES-256-GCM bound to org, repo, generation and kind (M4.B1) |
| PG WAL and base backups | WAL-G with libsodium; a test checks the bucket holds ciphertext (M4.B3) |
| Secrets on disk | Files from the secret store; services refuse any that other users can read (M4.X1) |

## 6. Roles that bypass row-level security

Every role that can see past the org fence, and why:

| Role or path | Reach | Why it is acceptable |
|---|---|---|
| PostgreSQL superuser (`postgres`) | Everything | Patroni, bootstrap and DBA access only; no service logs in as it. Out of scope as a root of trust |
| `gitdb_migrator` | `BYPASSRLS` | Runs migrations and backfills only, from `gitdb-admin migrate`, not from a long-running service |
| `gitdb_backup` | `BYPASSRLS`, read-only | Logical dumps; physical backups and replication don't involve RLS. Its output is Restricted (WAL-G encrypts it) |
| `gitdb_reconciler` | Explicit `USING (true)` policies on the 16 tables it needs (`repos`, `replicas`, `refs`, `ref_log`, `txns`, `backups`, `secret_findings`, …), not `BYPASSRLS` | The reconciler works across orgs by nature (heal, maintenance, backups, erasure); its reach is listed table by table and compared with the `pg_policies` snapshot |
| `gitdb_node` (`node_<id>`) | No org fence on `repos`, `ref_log`, `nodes`; `refs` only for repos it holds a replica of; `replicas` only its own rows | A node already holds every org's data on disk; what matters is that it can't write another node's state (F35) |
| `gitdb_router` on `nodes`, `replicas` | `USING (true)` on two non-tenant-content tables | Placement and replica state carry ids only |
| `SECURITY DEFINER` functions (about 80, owned by `gitdb_owner`) | Run as the owner, which `FORCE` keeps inside the caller's org context | Pinned `search_path`; each admin function checks the actor's authority itself; identity tables are reachable only through them |

## 7. Erasure paths

Design §11.10 defines three. The threats are that erasure leaves a readable copy, or that it erases the wrong tenant.

| Path | Leftovers that could defeat it | Control |
|---|---|---|
| Principal erasure (`gitdb-admin principal erase`) | Names or emails in `audit_log` or `ref_log`; OIDC subjects; credentials | History holds only `principal_id`; the function renames the principal, deletes its identities and credentials, and stamps `erased_at`, in one audited transaction ([erasure.md](../ops/erasure.md)) |
| History rewrite by the tenant | Unreachable objects on replicas; old backups; forks | Prune after `prune_grace` on every replica; backups age out within retention; forks in other orgs keep their copies (disclosed) |
| Tenant erasure (reconciler procedure) | Repos on any replica, pool memberships, backup bundles under object lock, KEK snapshots, PG backups, logs | Deletes on every replica and leaves pools, then destroys the org KEK, so locked bundles become unreadable; `kek_snapshot_retention` must be shorter than `erasure_window` (the reconciler refuses to start otherwise); PG backups expire within `pg_backup_retention`; logs and traces never held paths |
| Erasing the wrong org | A bug in the org id handed to the procedure | Erasure is an explicit, audited admin call per org (`gitdb-admin org erase`) with a completion record; `TestRotationAndShredding` and `TestOrgErasure` check that only the target org's keys and repos go |

## Open items

| Id | Risk | Proposed control | Milestone |
|---|---|---|---|
| TM-1 | A compromised node can advertise false ref tips to readers (upload-pack advertisement passes through) | Router checks a v2 `ls-refs` / v0 advertisement against PostgreSQL `refs` at the pinned generation and drops the replica on mismatch | M5 |
| TM-2 | The policy hook can be dialled in plaintext over TCP when `policy_hook_ca_file` is unset | Allow plaintext only for `unix://` targets | M5 |
| TM-3 | Slow-body clients hold router connections; HTTP has no read or idle timeout beyond headers | `IdleTimeout` on the git server, per-source connection limits at the front door | D1 |
| TM-4 | Per-source auth limits use the TCP peer, which is the front door until PROXY v2 is on | PROXY protocol v2 on a listener restricted to the front door's ranges | D1 |
| TM-5 | ~~Base images by tag, no image signatures or SBOM~~ | Done in K1: release bases by digest, signed images with SBOM and provenance | K1 (done) |
| TM-6 | Git itself parses attacker input on nodes | Track git security releases; raise `gitexec.MinVersion` and the node image's git with each | ongoing (runbook) |
| TM-7 | One shared OpenBao AppRole issues every role's certificate in compose. On Kubernetes, a cert-manager CA issuer signs any identity a `Certificate` in the namespace asks for, so namespace RBAC is the bound | cert-manager approver-policy with one policy per role, each bound to its service account (the operator alone for `spiffe://<td>/node/*`) | after K1 (needs approver-policy in the rehearsal) |
| TM-10 | Release images are signed with a key until a release workflow with an OIDC identity exists | Keyless signing from the release workflow; admission policy on the workflow identity | with CI |
| TM-8 | A compromised reconciler can destroy KEKs and delete repos | Two-person approval for tenant erasure; KEK destruction delayed by the KMS pending-deletion window | after M4 (regulated level) |
| TM-9 | A gRPC connection opened before a certificate was revoked or its CA dropped keeps working until it closes | `MaxConnectionAge` on node servers, with a grace longer than the longest bulk stream, so every connection re-handshakes within a bound | G1 (measure stream lengths first) |
