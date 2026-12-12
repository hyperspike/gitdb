# M3 — Full protocol, identity and maintenance

Status: **In progress**. S1–S3, O1, O2, A0–A4, H1, H2, M1 and M2 are done; A3's engine benchmark waits on M2 hardware. ·  Plan: [plan.md §5](../plan.md#m3--full-protocol-identity-and-maintenance) · Previous: [M2](m2-failure-handling.md) · Next: [M4](m4-production-readiness.md)

**Goal:** everything a developer or a CI system needs every day, and repos that stay fast as they age. This milestone adds SSH, the rest of the identity model (design §11), ref rules and hooks, maintenance and fork networks.

**Gate:** open question 1 (custom hook packaging) is settled (2026-12-12): plug-in RPC, shape (a) in M3.H2.

---

## Work items

### SSH

#### M3.S1 SSH server

**Deps:** M1

- `internal/sshserver` on `golang.org/x/crypto/ssh`. Host keys (ed25519 and ECDSA) come from files mounted from the secret store (design §10.3). It offers only modern algorithms: curve25519 key exchange, ed25519/ECDSA/RSA-SHA2 host and user keys (no `ssh-rsa` with SHA-1), and AEAD ciphers.
- The username must be `git`. The server accepts only `exec` requests for `git-upload-pack '<path>'` and `git-receive-pack '<path>'`. Shells, PTYs, port forwarding and agent forwarding are rejected.
- The upload-pack and receive-pack paths reuse the router's HTTP machinery, minus HTTP. SSH is stateful (one connection for the whole exchange), so protocol v2 sessions need no token: the connection is pinned to one replica for its lifetime.
- Drain behaviour from design §10.3: refuse new channels and let the running command finish.

*As built (S1):* `internal/sshserver` serves only `session` channels, an `env` request for `GIT_PROTOCOL` alone, and one `exec` of `git-upload-pack` or `git-receive-pack` (either spelling, path quoted as git's `sq_quote` does or bare). A `shell` request gets a one-line message and exit 1, so `ssh -T` says something useful; PTYs, subsystems, agent and port forwarding, and `direct-tcpip` are refused. Algorithms: `mlkem768x25519-sha256` and curve25519 key exchange, ChaCha20-Poly1305 and AES-GCM, SHA-2 RSA signatures only. Host keys come from `ssh_host_key_files` (comma-separated); with none, the router serves no SSH. `scripts/dev-certs.sh` makes ed25519 and ECDSA keys for compose.
- **Fetch, protocol v0/v1:** the router opens one upload-pack stream with a new `Stateful` flag, and the node runs `git upload-pack` without `--stateless-rpc` for the whole session. upload-pack checks wants against the refs it advertised on that same connection, so the F5 check isn't needed.
- **Fetch, protocol v2:** the router serves it as stateless exchanges, one per command, all on the replica that served the capability advertisement and at that generation. The connection is the session, so no session token is needed, and every fetch still goes through the node's want check (F5).
- **Push:** the advertisement comes from PG and the request goes through the same `push` as HTTPS. git closes its side after sending a pack, so the router drains to EOF before the report unless every command was a delete (no pack is sent then). A client asking for protocol v1 gets `version 1` first. A crash failpoint drops the SSH connection without an exit status, as HTTP drops the request.
- **Tests:** `TestSSHPushFetch` (real git and OpenSSH: push, clone and fetch under v0, v1 and v2, delete-only push, stale push, reader push, unknown repo vs no access, unregistered key, user other than `git`, shell and other commands) and `internal/sshserver` unit tests (command parsing, refused requests and channels, drain).

#### M3.S2 SSH authentication

**Deps:** M3.S1

- **Public keys:** look up the SHA-256 fingerprint in `credentials` (`kind='ssh_key'`). A key's scope applies, which is how a deploy key is limited to one repo.
- **Certificates:** the signing CA must be in `trusted_issuers` (`kind='ssh_ca'`). Checks: `valid_after`/`valid_before` within `clock_skew`, the valid principals name a GitDB user allowed by `principal_pattern`, the CA's `owner_org_id` limits it to that org's users, `source-address` is honoured if present, the key ID and serial aren't in `ssh_revocations`, and `force-command` is rejected.
- Both the "key not registered" and the "no access" error say the same thing, so neither existence nor access leaks.

*As built (S2):* migration `0005_ssh` adds `gitdb.lookup_ssh_ca`, `gitdb.lookup_ssh_cert_user` and admin functions for SSH keys, CAs and revocations; the router still has no grant on the identity tables. A key is looked up by the raw SHA-256 of its wire form through `gitdb.lookup_credential`, so its scope applies exactly as a token's; a token's lookup can't be presented as a key or the reverse. Certificates: the CA is found by its key's fingerprint (`trusted_issuers.issuer`), the validity window is checked with `clock_skew` either side, `force-command` and any critical option other than `source-address` refuse the certificate, and the CA signature is checked by `ssh.CertChecker`. The first valid principal naming an active user that the CA's `principal_pattern` (a `path.Match` glob) allows is used; revocation by key ID or serial is checked with it. **Org CAs:** an org's CA certifies only the org's members (A0, checked in `gitdb.lookup_ssh_cert_user`), and its certificates reach only that org's repos (`Principal.OrgLimit`), so the CA can't vouch for a member in their other orgs. Every refusal at login is the same `Permission denied (publickey)`; after login, a missing repo and one the user can't read both say `repository not found`. Lookups are cached for `authz_cache_ttl`. Admin: `POST/GET /api/v1/ssh-keys`, `DELETE /api/v1/ssh-keys/{id}` (revokes, like a token; `ref_log` keeps the row), `POST /api/v1/issuers` (`kind: ssh_ca` for now; O2 adds OIDC), `POST /api/v1/issuers/{id}/revocations`, and `gitdb ssh-key add|list|remove`, `gitdb issuer add --ssh-ca`, `gitdb ssh-cert revoke`. Rate limiting of failures is A2. Tests: `TestSSHDeployKey`, `TestSSHCertificates` (valid, second principal, skew, pattern, unknown user, expired, `force-command`, `source-address` both ways, org limit, untrusted CA, revocation by key ID and serial), `TestSSHAdmin` (the CLI path, authority and audit).

#### M3.S3 Host key rotation

**Deps:** M3.S1

- After authentication, the server sends the `hostkeys-00@openssh.com` global request listing every current and upcoming host key, and answers `hostkeys-prove-00@openssh.com` (design §10.3). A rotation runbook comes in M4.

*As built (S3):* upcoming keys are configured with `ssh_announce_key_files`; they are announced and proved but don't sign handshakes. `TestHostKeyRotationOpenSSH` runs OpenSSH with `UpdateHostKeys=yes` and a `known_hosts` holding only the current key, and checks that the announced ECDSA key is added. OpenSSH processes the proof asynchronously and may exit first on a very short session, so the test's command waits for the proof; real sessions get the same race as with sshd.

### OIDC and federation

#### M3.O1 `gitdb login` and the credential helper

**Deps:** M1.I3

- `gitdb login [--issuer]`: the OIDC device authorization grant against the `trusted_issuers` entry with `login=true`. GitDB is a public client. The CLI shows the verification URL and code, polls for the result, then sends the ID token to `POST /api/v1/sessions`, which checks it, maps `(iss, sub)` to a principal through `oidc_identities`, and returns a `gdb_ses_` token valid for `session_ttl`.
- First login: a user is created only if the issuer has auto-provisioning on (a new `trusted_issuers.auto_provision` column; added to design §11.5 in the same commit). Otherwise an admin links the identity first.
- **Team sync:** for teams with `idp_group`, `team_members` rows with `source='idp'` are set from the token's `groups` claim on each login.
- `git-credential-gitdb`: answers `get` with the current session token for GitDB hosts, runs a login when the session has expired (if a terminal is attached), and does nothing on `store` and `erase` for other hosts. Install with `gitdb credential install`, which sets `credential.https://<host>.helper`.

*As built (O1):* migration `0010_login`. `gitdb.login_session(issuer, subject, username, groups, lookup, expires)` maps `(iss, sub)` through `oidc_identities`; on an unlinked identity it creates the user through `gitdb.new_user` when the issuer has `auto_provision` (login from `preferred_username`, else the local part of `email`, lowercased; a name that isn't a valid login, or is taken, fails), and refuses with 403 otherwise. It then sets the user's `source='idp'` team places to the teams whose `idp_group` is in the `groups` claim (adding places adds org membership through the A0 trigger, and NOTIFY flushes the routers' roles), stores the session credential and audits `session.create`. A login issuer must be site-wide, so one org's admins can't mint sessions for every user. API: `GET /api/v1/login` (unauthenticated: the login issuers and their client ids) and `POST /api/v1/sessions` (`{"id_token"}`, verified exactly as an O2 JWT and then required to come from a login issuer; rate-limited like any credential; 201 with a `gdb_ses_` token valid for `session_ttl`, which isn't shortened to the ID token's lifetime). A session authenticates as `auth_method = oidc_session` in `ref_log`. The CLI's `gitdb login` without `--token` runs the device grant (RFC 8628: `authorization_pending`, `slow_down`, `access_denied`, `expired_token`) with the issuer's audience as the public `client_id` and scopes `openid profile email` (`--scope` adds others, such as `groups` where the IdP wants it), prints the verification URL and code to stderr, and saves the token, its expiry and the issuer in the config file; `--token` still saves a PAT instead. `git-credential-gitdb` answers `get` only when `protocol` and `host` match the saved server, with `password_expiry_utc`; with an expired session it runs the device login on the terminal (`/dev/tty`) or fails with "run gitdb login"; `erase` forgets a session git reports rejected; `store` does nothing. `gitdb credential install` resets and sets `credential.<scheme>://<host>.helper` in the global git config, so a general helper doesn't answer with a stale token. Teams had no admin API, and IdP sync needs one: `gitdb team create <org> <team> [--idp-group]`, `team list`, `team member add|remove` (manual teams only), `grant add --team`; and `gitdb identity link|unlink` for site admins. Tests: `TestLogin` against `internal/oidctest`: auto-provisioned first login with team sync, a push recorded as `oidc_session`, the helper in-process and the built binary through `git clone`, losing the group on the next login cuts the team's grant, a denied login, a second issuer needing `--issuer`, an unlinked identity refused until linked, wrong audience and unknown issuer refused, and after `session_ttl` the session refused and the helper logging in again. The exit criterion's real IdP (Keycloak, Okta or Entra) is left for the M3 sign-off.

#### M3.O2 Federated JWTs

**Deps:** M1.I1

- Accept a JWT as the Basic password or a Bearer token (recognised by its three dot-separated parts, as opposed to the `gdb_` prefix).
- Check it per design §11.2: JWKS caching with refresh on an unknown `kid`, `iss` and `aud`, `exp`/`nbf`/`iat` within `clock_skew`, and the `federated_token_max_ttl` limit. Match trust policies (exact and glob claim matchers, all of which must match). If policies for more than one service account match, reject the token.
- An admin API and CLI: `gitdb issuer add|list|remove`, `gitdb trust-policy add|list|disable`.
- Documented setups for GitHub Actions (`token.actions.githubusercontent.com`), GitLab CI (`id_tokens`) and Kubernetes projected service-account tokens (the cluster's issuer, with `aud=gitdb`).

*As built (O2):* `internal/auth` verifies JWTs with go-jose v4 (asymmetric algorithms only: RS, PS, ES and EdDSA). `auth.KeySets` caches each issuer's JWKS from its discovery document, refreshes it every `jwks_refresh`, and refetches for an unknown `kid`; every fetch waits a minute after the last attempt, so neither a rotation storm nor a dead issuer is fetched per request. A token whose key can't be fetched is `ErrIssuerUnavailable`, HTTP 503, and isn't counted as an authentication failure (F30). Checks: `iss` an enabled OIDC issuer, `aud` contains the issuer's audience, `exp`/`nbf`/`iat` within `clock_skew` and `iat` not in the future, `exp` and `iat` present and `exp − iat` ≤ `federated_token_max_ttl`. Trust policies: every claim matcher must match (exact, or the ref-pattern glob when the value has `*?[`; list claims match on any element); a policy with no matchers never matches; policies of two service accounts matching is refused; the principal is the service account with `Method: federated` and the policy's scope, which the router applies itself (`Principal.CapScope`, also at the commit re-check) since there's no credentials row. Results are cached per token hash until `min(exp, authz_cache_ttl)`; NOTIFY on `trust_policies` and `trusted_issuers` flushes them. Migration `0009_federation`: `trusted_issuers.auto_provision` (O1) and `disabled_at` (issuers are disabled, not deleted, so revocations and audit rows keep their target; a disabled SSH CA authenticates no one), `trust_policies.description`/`created_at`, lookups `gitdb.lookup_oidc_issuer` and `lookup_trust_policies` (an org's issuer maps only to that org's active service accounts), and audited admin functions. API: `POST /api/v1/issuers` with `kind: oidc`, `GET /api/v1/issuers`, `DELETE /api/v1/issuers/{id}`, `POST/GET /api/v1/orgs/{org}/trust-policies`, `DELETE /api/v1/orgs/{org}/trust-policies/{id}`; CLI `gitdb issuer add --oidc … --audience …`, `issuer list|remove`, `trust-policy add|list|disable`. Issuer URLs must be https, or http on loopback for tests. Setups: [CI and workload identity](../ops/federated-identity.md). `internal/oidctest` is a fake IdP (discovery, rotating JWKS, device flow). Tests: `TestFederatedJWT` (every check, matching, ambiguity, rotation, refetch limit, F30) and `TestFederatedJWTs` (a GitHub-Actions-shaped token pushes within its ref pattern, a Kubernetes-shaped token clones read-only, Bearer header, wrong repo/audience/key refused, F30 against the router, and disabling a policy or issuer cuts access through NOTIFY). The exit criterion's real GitHub, GitLab and Kubernetes runs need those platforms and are left for the M3 sign-off.

### Access control

#### M3.A0 Org membership

**Deps:** M1.I3

Added 2026-12-12 at the user's request: users belong to orgs (design §11.1).

- `org_members` and `orgs.personal_principal_id`. Every user gets a personal org named after their login, which they administer. Users and orgs share one namespace.
- Membership comes from an admin, an org-level grant or a team place, and leaving takes the org's grants and team places along. Membership grants no repo access.
- An org's SSH CA certifies only members.
- Admin API and CLI: `gitdb org member list|add|remove`, `gitdb org leave`.

*As built (A0):* migration `0006_org_members`. Triggers keep the invariants: an org-level grant to a user or a team place inserts the membership (`source` `grant`, `team` or `idp`), only users are members, a personal org takes no other member, and deleting a membership deletes the user's grants on the org and places on its teams (repo grants stay: outside collaborators). `gitdb.new_user` creates the user, the personal org, the membership and the admin grant; the admin API and `gitdb-admin bootstrap` both use it, and O1's auto-provisioning will. A login already taken as an org name is refused (409), and so is an org named like a user. `admin_list_orgs` also lists orgs the caller belongs to or, for a service account, is owned by. Backfill: a personal org for every user whose login is free as an org name, and membership from existing org grants and teams. Tests: `TestOrgMembership` (CLI and git), `TestOrgMembersBackfill` (migrating from version 5), and a non-member case in `TestSSHCertificates`.

#### M3.A1 Ref rules

**Deps:** M1.R3

- **At admission** (design §11.3): `ref_rules` patterns matched against each command, checking `min_role`, `block_delete`, and the credential's `ref_patterns`. A command that fails gets `ng <ref> <reason>` before any pack bytes are teed. For `--atomic`, the whole push is rejected.
- **Force-push check on the hook runner:** for updates to refs with `block_force`, run `git merge-base --is-ancestor <old> <new>` against the quarantine plus the repo's objects. A non-fast-forward update is rejected unless the pusher is `admin` and the rule has `admin_bypass`.
- The admin API and CLI: `gitdb ref-rule add|list|remove`.

*As built (A1):* patterns are `/`-separated globs (`auth.MatchRef`): `*`, `?` and `[...]` match within one segment, and a whole `**` segment matches any number of segments, so `refs/tags/v*` doesn't reach `refs/tags/v1/x` but `refs/heads/**` covers every branch. Rule and credential patterns use the same matcher. The router reads the repo's and its org's rules once per push (`RouterStore.RefRules`, under the org fence) and applies them after the PG pre-check on every admission pass: a credential's `ref_patterns` (nobody bypasses those), then each matching rule's `min_role` and `block_delete`; an admin passes a rule with `admin_bypass`. Refs whose updates (not creates or deletes) need the fast-forward check go to the hook runner as `block_force`. Hook rejections are per ref: a non-atomic push commits the commands that passed, an atomic one fails every command, and a rejection with no ref fails the whole push, like a failing pre-receive. Migration `0007_ref_rules` adds `gitdb.admin_create_ref_rule`, `admin_list_ref_rules` and `admin_delete_ref_rule` (audited as `ref_rule.create`/`.delete`): org admins manage any rule, repo admins their repo's; anyone who can read a repo may list the rules that apply to it. A credential with `ref_patterns` now counts as scoped and can't administer. API: `POST/GET /api/v1/orgs/{org}/ref-rules`, `DELETE /api/v1/orgs/{org}/ref-rules/{id}`; CLI `gitdb ref-rule add <org>[/<repo>] --pattern … [--allow-force] [--allow-delete] [--min-role admin] [--admin-bypass]`, and `gitdb token create --ref-pattern`. The commit-time re-check (design §11.4) re-checks the role, not the rules: a rule added mid-push applies from the next push. Test: `TestRefRules`.

#### M3.A2 Authz cache invalidation, rate limits and audit

**Deps:** M1.I2

- `NOTIFY gitdb_authz` from triggers on `grants`, `team_members`, `credentials`, `principals`, `trust_policies` and `ssh_revocations`, with the affected ids as payload. Routers keep one LISTEN connection. When it reconnects they flush the whole cache (F31).
- Rate limits for authentication failures per source address and per credential prefix (design §11.4), with token buckets in each router.
- `audit_log` writes for every identity and access change (M1 started this; M3 covers the new tables).

*As built (A2):* migration `0008_authz_notify` puts a row trigger on `grants`, `team_members`, `credentials`, `principals`, `trust_policies`, `ssh_revocations`, `trusted_issuers` and `org_members`, and on `repos` for `public_read` and deletion. Each change sends `NOTIFY gitdb_authz` with `{"t": table, "p": principal, "c": credential, "tm": team, "r": repo}` for the old and the new row; a credential whose only change is `last_used_at` sends nothing. The router holds one hijacked pool connection on `LISTEN` (`store.AuthzListener`), reconnecting with backoff, and flushes both caches on every connect (F31). Invalidation is targeted where the payload allows it (a principal's roles, a credential's entries, one repo's roles, a member's certificate logins) and a full flush otherwise, such as a team's grant. Failures are rate-limited by `auth.FailureLimiter`, a token bucket per source address and per secret prefix (first 16 bytes of a token) or SSH key fingerprint: `auth_failure_burst` 50, then one per `auth_failure_refill` (1s), counting only failures. A blocked HTTP caller gets 429 with `Retry-After`, a blocked SSH client the usual denial. The source address is the TCP peer until the front door's PROXY protocol support lands (M4). Audit: the M3 admin functions (A0 members, A1 ref rules, S2 keys and CAs) already write `audit_log` in their transaction; O1 and O2 add theirs. Tests: `auth` unit tests (limiter, targeted invalidation) and `TestAuthzNotify` (revocation and re-grant through NOTIFY with the fake clock stopped; then F31 with the LISTEN backend killed and held down by the `router/authz-listen` failpoint: reads keep the cached role until the TTL, the push is refused by the commit re-check, and the reconnect flushes).

#### M3.A3 Secret scanning

**Deps:** M3.H1

Design §11.9:

- New-blob enumeration over the quarantine (`rev-list --objects <new> --not <PG tips>`, `cat-file --batch-check` size filter, `cat-file --batch` stream). Each unique blob is scanned once, and commit and path are attributed only for hits.
- `internal/scan`: an interface over the Betterleaks or Gitleaks rule engine (MIT). Pick the engine by benchmarking both on M2 hardware against the 2 GiB worst case within `secret_scan_budget`. Rules are tagged by category (credential, PII, export marker) so each protection level can set block or alert per category.
- The GitDB token detector, with a live-credential check against `credentials` and no outside calls.
- The caps and budget. Fail open (`standard`) or closed (`restricted`) per design §11.6.
- Findings go back to the router and into `secret_findings` inside the CAS transaction. Bypass push options are parsed, and each bypass is audited and notified.
- The reconciler's rescan loop: rescan audited skips after commit, and run a baseline scan when scanning is enabled or rules change. Findings land as `open`. A live GitDB token found in a `public_read` repo is revoked automatically.
- **F34:** pushes over each cap, on `standard` and on `restricted` repos.

*As built (A3):* `internal/scan` is the scanner: `Engine` (rules), `Scanner` (caps, budget, HMAC fingerprints) and `Source` (where blobs come from). The engine is Gitleaks v8 (`scan.Gitleaks`: its 222 default rules plus GitDB's rules in the Gitleaks format, loaded on a private viper instance, its zerolog silenced). Categories: `credential` (provider rules; block everywhere), `generic` (`generic-api-key`, entropy-based; alert on standard), `pii` (labelled US SSN, Luhn-checked card numbers) and `export_marker` (ITAR, EAR99/ECCN, "export controlled", `CUI//`), both alert on standard and block on restricted, and `gitdb_token` (a regexp confirmed by `auth.ParseToken`'s CRC). One secret in one blob is one finding, under the first rule (GitDB's token detector runs first). Blobs over `secret_scan_max_blob` and binary blobs (a NUL in the first 8000 bytes) aren't scanned; over `max_paths`, `max_lines` or `secret_scan_budget` the scan stops with a skip reason, keeping hits already made. Commit attribution (`gitexec.CommitWithObject`, `git log --find-object`) runs only for hits. Throughput on source-like text is about 11.5 MB/s on one core of an M-series laptop (`BenchmarkGitleaks`), so a scan at the line cap (roughly 15 MB) fits the budget; the Betterleaks comparison on M2 hardware is still open, and `Engine` is the seam for it. The node runs the scan in `RunHooks` after the force-push check, on the standing commands, and returns findings (rule, category, blob, commit, path, line, fingerprint, and for a GitDB token `sha256(token)`, its lookup key) and the skip reason. Fingerprints are keyed by the node's `secret_finding_key_file` (a new node setting; `secret_scan_disabled` turns scanning off). The router decides (`router.secretVerdict`): a live GitDB token (`gitdb.lookup_leaked_credential`) blocks with no bypass; other blocking findings need `-o gitdb.secret-bypass=<tests|false_positive|fix_later>`, plus on restricted repos `-o gitdb.secret-bypass-approval=<id>` checked against `secret_bypass_approvals` (created in A4) and consumed in the CAS transaction; `regulated` refuses `fix_later`; a skipped scan is refused on restricted and accepted on standard. A blocked push's findings are recorded as `blocked` (no generation); a committed push's findings (`open` or `bypassed`), its `secret_scan.bypass`/`secret_scan.skipped` audit rows, its rescan job and a `pg_notify('gitdb_secret_findings')` all commit in the CAS transaction. Notifying owners is that NOTIFY plus the audit rows; delivery (mail, chat) is M4 alerting. Migration `0011_secret_scan`: `secret_findings` gains `category`, `line`, `credential_id`, `resolved_by`/`resolved_at`, and an optional `principal_id`; `secret_scan_queue`, `secret_scan_baselines` and `secret_bypass_approvals`, org-fenced; `gitdb.revoke_leaked_credential`. A new `ScanRepo` node RPC scans committed objects (only the blob cap applies). The reconciler's `secret-rescan` loop (every 30s) queues a full-history baseline for each repo whose baseline predates the binary's rule-set version, works queued jobs on a live replica at the job's generation (backing off on failure), records new findings as `open` unless the same blob and fingerprint is already recorded, and revokes a live GitDB token found in a `public_read` repo. User docs: [Secret scanning](../ops/secret-scanning.md). Tests: `scan` unit tests (each rule category, CRC, dedupe, binary, caps, budget, attribution only for hits, fingerprint keyed) and integration `TestSecretScan` (block, bad reason, bypass audited, PII alert, live token unbypassable, revoked token alert, restricted PII block and approval required), `TestSecretScanCaps` (F34: max_paths, max_lines and budget accepted and queued on standard, refused on restricted; an oversize blob accepted on both) and `TestSecretRescan` (a skipped push's live token revoked in a public repo, a re-baseline adding nothing already recorded).

#### M3.A4 Protection levels

**Deps:** M3.A1, M3.A3

- Enforce the control bundle per level (design §11.6): `public_read` forbidden on `restricted`, cross-org forks forbidden and forks inheriting the level, bypass approvals on `restricted`, two-admin downgrade.
- An admin API and CLI: `gitdb repo protection set`, `gitdb org protection-default set`, `gitdb secret-finding list|resolve`.

*As built (A4):* much of the bundle was already in the schema: repos inherit `orgs.default_protection_level` (0003), `public_read` above standard is a CHECK constraint (0001, a 400 from the API), and `gitdb.admin_set_protection` lets a repo admin raise a level, needs a second admin within a day to lower it, and a site admin for anything involving `regulated`. Migration `0012_protection` adds `gitdb.admin_set_org_protection_default` (org admin; site admin for `regulated`; existing repos keep their level), `admin_create_bypass_approval` (a repo admin, on restricted or regulated repos only, valid at most 7 days, the random `apr_` id generated by the API), `admin_list_secret_findings` (org admin, or repo admin for one repo; never the secret) and `admin_resolve_secret_finding` (repo admin; `open` or `bypassed` to `resolved`, `false_positive`, `used_in_tests` or `revoked`, recording who and when), all audited. The router accepts an approval only from someone other than the pusher (`approved_by <> pusher`), unused and unexpired, and the CAS transaction consumes it (a concurrent use loses with "the bypass approval was used by another push"). API: `PUT /api/v1/orgs/{org}/protection-default`, `POST /api/v1/orgs/{org}/repos/{repo}/bypass-approvals`, `GET /api/v1/orgs/{org}/secret-findings?repo=&state=`, `POST /api/v1/orgs/{org}/secret-findings/{id}/resolve`. CLI: `gitdb repo protection set` (`repo protect` stays as an alias), `org protection-default set`, `secret-bypass approve`, `secret-finding list|resolve`. Forks don't exist yet: M3.M2 enforces "same org only, inheriting the level" when it creates them. Test: `TestProtectionLevels` (org default inherited, `regulated` default refused to an org admin, `--public` refused on restricted, approvals refused on standard and to writers, one's own approval refused, an approval used once, findings listed and resolved by admins only, two-admin lowering, `regulated` by a site admin).

### Hooks

#### M3.H1 Hook runner plumbing

**Deps:** M1.R4

- `RunHooks(txid, commands, push_options, pusher)` on the node runs the built-in force-push check (M3.A1), the built-in secret scan (M3.A3) and then the custom hooks, against the quarantine. It returns secret findings alongside the verdict. The result is `OK`, or `REJECT{ref, message}`, which is shown to the user over side-band, as in upstream pre-receive.
- A timeout of `hook_timeout` (new default 30s). A timeout counts as an infrastructure failure (one retry on another prepared node), not a rejection.

*As built (H1):* `node.RunHooks` (`internal/node/hooks.go`) checks the txn is prepared on this node for this repo, runs the force-push check (`git merge-base --is-ancestor` with the quarantine as the object directory and the repo as its alternate), then the custom hook on the commands still standing. The secret scan slots in between when A3 lands. The router bounds each call with `hook_timeout` (router config, in the design §13 table) and treats an error or timeout as "try the next prepared replica, then refuse as retryable". `RunHooksRequest` gained `push_options`, `pusher` and `repo_path`, and the router now sends PG's tips at the admitted generation as `known_tips`. `gitexec` gained `IsAncestor`, `NewObjects` (`rev-list --objects` plus `cat-file --batch-check`) and `ObjectReader` (one long-running `cat-file --batch`), which A3 will reuse.

#### M3.H2 Custom hooks

**Deps:** M3.H1, open question 1

Open question 1 chose **(a)** (2026-12-12). (b) is kept here for the record.

- **(a) Plug-in RPC:** a `PolicyHook` gRPC service run by the operator. The node calls it with the commands and a way to read objects from the quarantine (an `ObjectReader` stream backed by `cat-file --batch`). Sandboxing is the operator's concern, and the hook can be written in any language.
- **(b) Scripts on the node:** `pre-receive`-style executables in a configured directory, run by `gitexec` in a locked-down sandbox (no network, a read-only bind mount of the quarantine and repo, CPU, memory and time limits). Existing git hooks carry over, but every node needs the scripts deployed.

Either way, hooks see the same environment as upstream pre-receive (`GIT_PUSH_OPTION_*`, quarantine object directories), so existing hooks port over easily.

*As built (H2):* `proto/gitdb/hook/v1/policy.proto` defines `PolicyHookService.Check`, one bidirectional stream per push. The node sends `Push` (repo id and path, the ref updates with hex ids, push options, pusher id, object format); the hook asks for `ReadObject` (chunked at 1 MiB, optional `max_bytes`) or `ListNewObjects` (objects reachable from the new tips and not from PG's tips, with type, size and first path), and ends with a `Verdict` of per-ref or whole-push rejections. Node config: `policy_hook_addr` (any gRPC target, e.g. `unix:///run/gitdb-hook.sock`) and `policy_hook_ca_file` for TLS; unset runs no hook. A hook that errors, is down or overruns `hook_timeout` makes the push retryable, never accepted. `internal/policyhook` has the node's client and `Register`/`Handler` for writing a hook in Go, plus `MaxBlobSize`, a reference hook that reads only headers. A rejection naming a ref not in the push rejects the whole push. Not built: the adapter that runs upstream `pre-receive` scripts inside a hook service; it needs a local object store and waits for a user who asks. Tests: `internal/policyhook` (the protocol over bufconn: chunking, caps, missing objects, paging, errors) and `TestCustomHook` (a hook on a unix socket sees the push and its options, rejects a large blob, and a stopped hook makes the push retryable).

### Maintenance and fork networks

#### M3.M1 Per-node maintenance

**Deps:** M2

- The scheduler on each node implements the triggers in design §8.1. It is limited to `maint_workers_per_disk`, and its `git` processes run in the maintenance cgroup.
- The reconciler tells nodes which repos need a weekly cruft repack and prune, and staggers the replicas of each repo, so at most one of a repo's replicas is doing a heavy repack at any time.
- **Prune guard (I5):** under the per-repo lock, confirm `applied_generation = repos.generation` from PG immediately before `git prune`, and abort if not. A failpoint between the check and the prune drives the F15 test.

*As built (M1):* `internal/node/maint.go`. Every successful Apply marks the repo; a scheduler on the node's clock (every 10s) runs, at most `maint_workers_per_disk` at a time and one task per repo at a time: once writes pause for 10s, `multi-pack-index write --bitmap`, or a geometric repack if `count-objects` shows more than 15 packs or 1,000 loose objects (the design's table runs only a commit-graph for loose objects, which wouldn't pack them, so this does both); hourly a geometric repack and daily a split commit-graph, each only for repos written since the last one. That state is in memory: a repo nobody writes needs no light maintenance, and the weekly run is driven from PostgreSQL. The git commands live in `internal/gitexec/maint.go` and run in the `Maintenance` class. Geometric repacks pass `-l` already, for M2's pools. `RunMaintenance` is now implemented: `MaintFullRepack` and `MaintPrune` do the weekly cruft repack (`-a -d -l --cruft --cruft-expiration=<prune_grace>`) then `prune --expire=<prune_grace>`, MIDX, commit-graph and reftable compaction. The prune guard (`Store.PruneGuard`, one statement reading `applied_generation` and `repos.generation`) runs before the repack and again under the per-repo lock immediately before the prune, with failpoint `node/maint-before-prune` between the check and the prune. The repack itself runs without the lock: it deletes only the packs that existed when it started, and objects it found unreachable keep their mtime in the cruft pack. `pack-refs` takes the lock because a reftable compaction fails on the stack lock an Apply holds. Migration `0013_maintenance` adds `replicas.maintained_at` (default `now()`, so a new replica's first heavy repack comes a week later) and `maint_started_at`; the reconciler's `maintenance` loop (every minute) leases up to 4 replicas per pass that are healthy, current, on live nodes and due (`MaintenanceEvery`, 7 days), at most one per repo and none of a repo whose other replica holds a lease younger than `MaintenanceTimeout` (2h). A failed run keeps its lease as its backoff. Metric `gitdb_maintenance_runs_total{result}`. Tests: `TestMaintenance` (MIDX written after writes, 16 pushes trigger a geometric repack, the weekly run visits all three replicas with never more than one lease at a time, drops a deleted branch's commit past `prune_grace` and keeps main), `TestPruneGuard` (a replica lagging through a failed Apply is refused with `ErrConflict` and prunes once healed), `TestF15PruneRacesPush` (three pushes while the prune is held at the failpoint; every replica applies them and I1/I2 hold). Ops page: [Repository maintenance](../ops/maintenance.md).

#### M3.M2 Fork networks and pools

**Deps:** M3.M1

- The fork API (`POST /orgs/{org}/repos/{repo}/forks`): create the pool on the upstream's replica set on the first fork, link members through `objects/info/alternates`, and enforce the placement constraint in M2.C3 (a fork's replicas must be on its pool's nodes). Forks of `restricted` repos stay in the same org and inherit the level (M3.A4).
- Pool sync, repacks of pool members with `-l`, and leaving a fork network (design §8.2).
- Healing and connectivity checks look through alternates. Tests cover that a fork's I1 check counts pool objects.

*As built (M2):* migration `0014_forks` adds `pools.object_format`, `repos.forked_from`, `pool_replicas (pool_id, node_id, synced_at, maintained_at)` (no org_id and no RLS, like `pools`: pools span orgs and name no repo) and an owner read policy on `replicas`. `gitdb.admin_create_fork` reads the source under its own org's context and the target under the caller's, and enforces the rules: read access to the source, org admin of the target, a restricted or regulated source forks only within its org, the fork's level is the higher of the source's and the target org default, and an empty repo can't be forked. On the first fork it creates the pool on the upstream's replica set. The fork starts in PostgreSQL at generation 1 with the source's refs and a `ref_log` row (audited `repo.fork`). `AdminStore.CreateFork` places the fork's replicas on the pool's live nodes only, so too few live pool nodes is a 503 and never another node. `POST /api/v1/orgs/{org}/repos/{repo}/forks` (`gitdb repo fork <org>/<repo> [--to <org>] [--name <n>]`) then has each pool node run `SyncPool` (partial: fetch the upstream only, drop nobody's refs) and `Heal` the fork: Heal now links `objects/info/alternates` (relative path) whenever `Snapshot.PoolID` names a pool on the node, so it finds every object in the pool and fetches nothing; any failure deletes the fork again. The new node RPCs are `SyncPool` (each listed member present on the node is fetched into `refs/members/<id>/*` with `--prune`, and members no longer listed lose their refs; with `repack` it then runs the cruft repack and prune and the MIDX, otherwise a geometric repack past 15 packs) and `LeavePool` (under the repo lock, `repack -a -d` without `-l`, then remove the alternates file). The reconciler's `pool-sync` loop (every minute, one job at a time, so a pool never has two replicas repacking) syncs pool replicas on live nodes every `PoolSyncEvery` (10m) and repacks each weekly, with metric `gitdb_pool_syncs_total{result}`. Every member's refs are in the pool, so an object the pool's repack drops is unreachable in every member and past `prune_grace`. `POST .../detach` (`gitdb repo detach`) runs `LeavePool` on every replica before `gitdb.admin_detach_fork` clears `pool_id`, so a replica that couldn't leave keeps the pool's protection, and retrying is safe. Replacement (M2.C3) adds the new node to the fork's pool replica set. Until the pool sync builds the pool there, the replica heals with its own full copy, which a sibling's upload-pack serves through alternates. **Deviation:** the upstream gets a pool but never links to it, so it keeps its objects and losing a pool can't hurt it. That costs one extra copy of the upstream per node, against one per fork without pools. Test: `TestForks` (4 nodes; restricted fork refused cross-org and inherits its level in-org; non-reader refused; the fork lands on the upstream's nodes, is linked, holds no objects and clones the upstream's tip; a push to the fork; I1/I2 pass through alternates; the upstream force-rewinds and the weekly pool repack past `prune_grace` keeps the fork's commits; the pool holds both members' refs; detach unlinks every replica and the next sync drops the fork's refs).

### Compatibility and fault rows

#### M3.T1 Compatibility over SSH

- Add JGit and libgit2 to the M1.T1 suite (they were left out of M1; see its As-built note), over HTTPS and SSH.
- Run every M1.T1 scenario over SSH with every client in plan §4.7. Add SSH-only cases: certificate login, deploy-key scope, revoked certificate, host key rotation seen by OpenSSH (`UpdateHostKeys yes`).

#### M3.T2 Fault rows

F13 (wipe a node's disk; measure re-replication time against repo count and size), F14 (the documented-limit test), F15, F30 and F31.

#### M3.T3 Maintenance under load

Run the M2 load mix with maintenance forced on every repo. `upload-pack` p99 must rise by no more than 25% (plan §5; revisit with the M2 benchmark numbers).

---

## Exit criteria

- Fault rows F13, F14, F15, F30, F31 and F34 pass.
- A push with a planted secret is blocked on `restricted` and on `standard`. The same secret pushed past the caps is accepted on `standard`, found by the rescan, and recorded as `open`.
- The compatibility suite passes over HTTPS and SSH, for every listed client.
- Maintenance under load stays within the target.
- A GitHub Actions or GitLab CI job pushes using only its platform's OIDC token, and a Kubernetes pod clones using only its projected service-account token.

## Out of scope

Backups and restore (M4), a GitDB-run SSH CA (design §11 left it for later), SHA-256 repos, and a web UI.

## Risks for this milestone

- **Hook sandboxing** was the risk of option (b); choosing (a) leaves it to the operator's hook service.
- **Prune safety** is the riskiest code in the project after the commit path. Prunes need a second reviewer and the F15 test before they're enabled anywhere.
- **IdP differences** in claims such as `groups` and `email_verified`. Add claim mapping per issuer only when a real IdP needs it.
