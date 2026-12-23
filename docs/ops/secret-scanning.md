# Secret scanning

Every push is scanned for secrets before it commits (design §11.9). The scan reads only the blobs the push adds, each once, on the storage node that runs the push's hooks. The router then decides what each finding means for the repo's protection level (§11.6).

| Finding | `standard` | `restricted` | `regulated` |
|---|---|---|---|
| Live GitDB token (`gdb_pat_`, `gdb_svc_`, `gdb_ses_`) | Block, no bypass | Block, no bypass | Block, no bypass |
| Revoked or expired GitDB token | Alert | Alert | Alert |
| Credential (provider-specific rule) | Block | Block | Block |
| Generic high-entropy credential, PII, export-control marker | Alert | Block | Block |
| Scan over a cap or the time budget | Accept, audit, rescan | Reject; push in smaller parts | Reject |

A blocked push prints what was found, never the secret:

```
! [remote rejected] main -> main (gitdb: secret scan found aws-access-token in config.env:1 (commit 3f2a…); remove it from history, or bypass with -o gitdb.secret-bypass=<tests|false_positive|fix_later>)
```

**Bypass.** If the finding is a test fixture or a false positive, or you'll rotate it later, push again with a reason:

```sh
git push -o gitdb.secret-bypass=false_positive origin main
```

On `restricted` repos a bypass also needs a single-use approval from a repo admin other than the pusher, `-o gitdb.secret-bypass-approval=<id>`; `regulated` repos don't accept `fix_later`. The admin issues it with `gitdb secret-bypass approve <org>/<repo> [--note <why>] [--expires 24h]` (at most 7 days). Every bypass is recorded in `secret_findings` with the reason and audited as `secret_scan.bypass`, in the same transaction as the refs.

**Findings.** `gitdb secret-finding list <org>[/<repo>] [--state open]` lists them for org and repo admins; `gitdb secret-finding resolve <org> <id> --as resolved|false_positive|used_in_tests|revoked` closes one.

**Caps.** `secret_scan_max_paths` (3,150 new blobs), `secret_scan_max_lines` (350,000) and `secret_scan_budget` (20s) bound the push-time scan. A blob over `secret_scan_max_blob` (1 MiB) isn't scanned at all, on any level, at push time or by the rescan: large blobs are almost always generated or binary. On a `standard` repo, a push over a cap is accepted, audited as `secret_scan.skipped`, and queued; the reconciler rescans it within `30s` and records what it finds as `open`. A live GitDB token the rescan finds in a `public_read` repo is revoked at once (`credential.revoke_leaked`).

**Imports.** History that a forge imports ([Mirrors](mirrors.md#imports)) isn't scanned as it lands, at any level. The reconciler scans all of it afterwards and records findings as `bypassed`, with the reason `imported`; a live GitDB token is recorded as `open`.

**Rules.** The engine is Gitleaks (MIT) with its default rules, plus GitDB's: its own CRC-checked token format, labelled US SSNs and Luhn-checked card numbers (PII), and ITAR, EAR/ECCN, "export controlled" and CUI markings. When a release changes the rule set, the reconciler re-scans every repo's full history once; findings already recorded aren't recorded again.

**Fingerprints.** A finding stores an HMAC-SHA256 of the secret, keyed by `secret_finding_key_file` on the nodes, so the same secret can be matched across repos and pushes without being stored. Every node must have the same key file; without one, a node uses a random key and its fingerprints match nothing else.

## Responding to a leaked secret

A secret that reached a repo is compromised from the moment it was pushed. Clones and forks may already hold it. Act in this order:

1. **Rotate it at its source**: the cloud key, database password or API token. This is the step that removes the risk. The rest is clean-up.
2. **Revoke GitDB credentials it exposes.** A leaked GitDB token found in a `public_read` repo is revoked automatically (`credential.revoke_leaked`). Otherwise use `gitdb token revoke <id>`, `gitdb ssh-key remove <id>` or `gitdb ssh-cert revoke`. Revocation reaches every router's cache at once through `NOTIFY gitdb_authz`, or within `authz_cache_ttl` if a notification is missed.
3. **Record the finding** as `revoked` (`gitdb secret-finding resolve <org> <id> --as revoked`).
4. **Rewrite history** only if the secret must not stay readable: regulated data, or a secret that can't be rotated. The repo's owners rewrite it (for example with `git filter-repo`) and force-push past the ref rules that block it. Everyone with a clone must re-clone.
5. **Purge it.** After the force-push, nothing reaches the old objects. Maintenance removes them from the replicas after `prune_grace`, and the backup chain that holds them ages out. That takes about 44 days in all ([Erasure](erasure.md#history-inside-a-repo)). Forks in other orgs keep their own copies.

