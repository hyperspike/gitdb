# Mirrors

`MirrorService` (M6.X1) fetches from git servers outside gitdb and pushes to them: pull mirrors, push mirrors, and imports from other forges. A node runs each transfer. This page covers what the node may reach and where it reads credentials.

## How a transfer runs

- **FetchMirror** is an API write. A current replica fetches into a scratch repo that borrows the replica's objects. It answers with the ref changes and the objects they need. The router then lands those through the push path, as an atomic push with `via=api`. Ref rules, the force-push check, the secret scan and PolicyHook all apply, and the write is replicated like any push. A refspec without `+` doesn't move a ref that wouldn't fast-forward; the ref is listed as rejected instead. `prune` deletes local refs the remote no longer has. It needs write on the repo.
- **PushMirror** pushes a current replica's refs from a scratch repo. Nothing in gitdb changes. It needs admin on the repo, since it sends the repo's contents out.
- The two refuse rather than queue past `mirror_concurrency` (4) on a node (`RESOURCE_EXHAUSTED`). This admission is separate from the reads', so an import can't starve fetches. `mirror_timeout` (1h) bounds one transfer. `mirror_concurrency: 0` turns mirrors off on that node (`UNIMPLEMENTED`).

## Egress policy

git on the node never dials out itself. Each transfer gets a proxy on the loopback, with a random credential, and git reaches the remote only through it. The proxy resolves the remote's name and checks every address. It dials only an address that passed, so neither a name that points inside nor DNS rebinding between check and dial gets through.

- **Refused by default:** loopback, private ranges (RFC 1918, ULA), CGNAT, link-local (which includes the cloud metadata services at 169.254.169.254), multicast, and the reserved and documentation ranges. IPv4-mapped IPv6 addresses are checked as IPv4.
- **`mirror_allow`** (comma-separated CIDRs) admits ranges that would be refused, such as an internal git server. **`mirror_deny`** refuses ranges that would pass, and it wins over `mirror_allow`.
- **Ports:** 443 only, plus `mirror_ports`. Plain `http://` is refused unless `mirror_allow_http` is set (port 80, or `mirror_ports`).
- **Protocols:** git is held to `https` (and `http` when allowed) with `protocol.allow`. `file://`, `ssh://` and `ext::` URLs are refused before git starts, and git doesn't follow redirects.

SSH remotes aren't supported yet.

## Credentials

A forge never sends a mirror's secret through the API. It stores the secret and passes a reference, `MirrorCredential.secret_ref = "<path>#<field>"`. The node reads the secret when it dials and sends it as HTTP Basic authentication, with `username` (default `git`; GitHub takes `x-access-token` with a token). The secret reaches git through environment config, never through arguments, URLs or logs.

- `mirror_secrets: bao:<url>` reads OpenBao or Vault KV v2: `kv/gitdb-mirrors/42#token` is field `token` of mount `kv`, path `gitdb-mirrors/42`. The token in `mirror_secrets_token_file` needs only `read` on `kv/data/gitdb-mirrors/*`.
- `mirror_secrets: file:<dir>` reads JSON objects from files under a directory, for compose and tests.
- `mirror_secret_prefix` (required with `mirror_secrets`) is the only path a reference may name, for example `kv/gitdb-mirrors`. Without it, a forge could have gitdb send any secret the token can read to a host of the forge's choosing.

A remote that refuses the credential fails the call with `FAILED_PRECONDITION`. A store that can't be reached fails it with `UNAVAILABLE`, which the caller may retry.
