# Mirrors

`MirrorService` (M6.X1) fetches from git servers outside gitdb and pushes to them: pull mirrors, push mirrors, and imports from other forges. A node runs each transfer. This page covers what the node may reach and where it reads credentials.

## How a transfer runs

- **FetchMirror** is an API write. A current replica fetches into a scratch repo that borrows the replica's objects. It answers with the ref changes and the objects they need. The router then lands those through the push path, as an atomic push with `via=api`. Ref rules, the force-push check, the secret scan and PolicyHook all apply, and the write is replicated like any push. A refspec without `+` doesn't move a ref that wouldn't fast-forward; the ref is listed as rejected instead. `prune` deletes local refs the remote no longer has. It needs write on the repo.
- **PushMirror** pushes a current replica's refs from a scratch repo. Nothing in gitdb changes. It needs admin on the repo, since it sends the repo's contents out.
- The two refuse rather than queue past `mirror_concurrency` (4) on a node (`RESOURCE_EXHAUSTED`). This admission is separate from the reads', so an import can't starve fetches. `mirror_timeout` (1h) bounds one transfer; a fetch may ask for longer with `timeout`, up to `mirror_max_timeout` (12h). `mirror_concurrency: 0` turns mirrors off on that node (`UNIMPLEMENTED`).

## Imports

`FetchMirror` with `import_history` brings in a repo's existing history from another forge. Whoever brings it can't fix what is already in it, so it differs from a mirror's fetch:

- **Who may.** The authorization provider must allow `OP_IMPORT` for the caller, besides write. It is always asked afresh, when the fetch starts and again as it commits, so cancelling an import stops one under way. Without a provider nobody may import. A provider should allow it only to the forge's own service, and only while the repo is being imported. Its one answer covers every ref, `refs/pull/` and protected branches included; a credential's own ref patterns still apply.
- **Secrets** are recorded, not refused, at every protection level. The scan runs after the commit, in the reconciler's `import-scan` loop, over everything the fetch brought. Findings are stored as `bypassed` with the reason `imported`. A gitdb token that still works is stored as `open`, and is revoked if the repo is `public_read`.
- **`GetImportScan`** tells the forge how the scan went: its state, what it found by rule, and `live_tokens`. The forge should not open the repo to readers until the state is `DONE` (or `NONE`) and `live_tokens` is 0. `gitdb secret-finding list` has the findings themselves. A scan that fails is retried with a growing delay; `last_error` says why.
- **Size.** `mirror_max_input_size` (20 GiB) bounds the pack instead of `max_pack_input_size`, and also what the remote may send, so a hostile remote can't fill the disk. Set the same value on every node.
- **PolicyHook** still runs, and can refuse the import.

An import of about 20,000 refs is the most one call can carry (`FAILED_PRECONDITION` past that). Split a larger one by refspec, for example `refs/pull/1*:refs/pull/1*`.

**`ImportBundle`** is the same import from a git bundle the caller streams, as `ArchiveService.GetBundle` writes one (v2, or v3 for sha256), instead of from a remote: for an org export's repos, say. Everything above applies, `mirror_max_input_size` bounding the whole bundle, and it takes a `mirror_concurrency` slot like a fetch, though it dials nothing. Each ref in the bundle is a forced update, and no ref is deleted; `HEAD` is left out and listed in `rejected` (set it with `SetHead`). A bundle with prerequisites is refused (`FAILED_PRECONDITION`): an import starts from nothing. So is a filtered one, and a malformed bundle or pack is `INVALID_ARGUMENT`. Split a bundle of more than about 20,000 refs with `GetBundle`'s `prefixes`.

**What one costs.** Measured with three replicas on one laptop, over loopback, with packs of random data (`TestMeasureImport`):

| Pack | Time | Disk at peak, on the node that fetches | On the other replicas |
|---|---|---|---|
| 1 GiB | 19 s | 2 GiB | 1 GiB |
| 3 GiB | 60 s | 6 GiB | 3 GiB |
| 6 GiB | 128 s | 12 GiB | 6 GiB |

Both grow in step with the pack, so 10 GiB is about 3.5 minutes and 20 GiB of disk on the fetching node, plus however long the remote takes to send it. Refs cost about 4 ms each: 19,000 took 83 s. The scan comes on top, at roughly 10 MB of text a second for each import.

Keep twice `mirror_max_input_size` free on every node for each import you expect at once (`mirror_concurrency` bounds them), or lower it.

## Egress policy

git on the node never dials out itself. Each transfer gets a proxy on the loopback, with a random credential, and git reaches the remote only through it. The proxy resolves the remote's name and checks every address. It dials only an address that passed, so neither a name that points inside nor DNS rebinding between check and dial gets through.

- **Refused by default:** loopback, private ranges (RFC 1918, ULA), CGNAT, link-local (which includes the cloud metadata services at 169.254.169.254), multicast, and the reserved and documentation ranges. IPv4-mapped IPv6 addresses are checked as IPv4.
- **`mirror_allow`** (comma-separated CIDRs) admits ranges that would be refused, such as an internal git server. **`mirror_deny`** refuses ranges that would pass, and it wins over `mirror_allow`.
- **Ports:** 443 only, plus `mirror_ports`. Plain `http://` is refused unless `mirror_allow_http` is set (port 80, or `mirror_ports`).
- **Protocols:** git is held to `https` (and `http` when allowed) with `protocol.allow`. `file://`, `ssh://` and `ext::` URLs are refused before git starts, and git doesn't follow redirects.

### SSH remotes

`ssh://[user@]host[:port]/path` and `[user@]host:path` (the user defaults to `git`) work on port 22, or a port in `mirror_ports`, under the same address policy.
- **Host keys:** the forge must send them in `MirrorRemote.known_hosts`, as `known_hosts` lines (`[host]:port ...` off port 22). A key is never trusted on first use.
- **Key:** the credential's secret is an unencrypted private key, in OpenSSH or PEM form.
- **How it runs:** git's `core.sshCommand` is the node binary itself, in a pipe mode (`__gitdb-ssh-pipe`) that connects back to the node over the loopback with a one-call token. The node does the SSH: it checks that git asks for exactly the URL's host, port, user and repo; it dials through the policy; then it checks the host key and authenticates. No key or host key is ever written where git or another process could read it, and the node never runs `ssh`.

## Credentials

A forge never sends a mirror's secret through the API. It stores the secret and passes a reference, `MirrorCredential.secret_ref = "<path>#<field>"`. The node reads the secret when it dials and sends it as HTTP Basic authentication, with `username` (default `git`; GitHub takes `x-access-token` with a token). The secret reaches git through environment config, never through arguments, URLs or logs.

- `mirror_secrets: bao:<url>` reads OpenBao or Vault KV v2: `kv/gitdb-mirrors/42#token` is field `token` of mount `kv`, path `gitdb-mirrors/42`. The token in `mirror_secrets_token_file` needs only `read` on `kv/data/gitdb-mirrors/*`.
- `mirror_secrets: file:<dir>` reads JSON objects from files under a directory, for compose and tests.
- `mirror_secret_prefix` (required with `mirror_secrets`) is the only path a reference may name, for example `kv/gitdb-mirrors`. Without it, a forge could have gitdb send any secret the token can read to a host of the forge's choosing.

A remote that refuses the credential fails the call with `FAILED_PRECONDITION`. A store that can't be reached fails it with `UNAVAILABLE`, which the caller may retry.
