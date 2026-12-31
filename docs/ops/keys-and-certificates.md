# Keys and certificates

Each kind of key, where it lives, and how to rotate it without an outage. The table in design §10.3 lists every secret and who holds it.

Certificates, keys and CA bundles are files that the secret store delivers. GitDB services reload their TLS files when the files change, checking every 5 seconds, so certificates rotate **without a restart** (M4.X1): the mTLS certificate and CA bundle, the routers' HTTPS certificate, and the PostgreSQL client certificate and `sslrootcert`. Each reload is logged (`mTLS certificate reloaded`). New connections use the new files. Connections already open keep the certificate they started with until they close, because TLS doesn't check a certificate again mid-connection. To cut off a revoked identity at once, also stop the service that holds it. SSH host keys, KEK files and the bucket secret are still read at start, so rotating those means a rolling restart: routers drain ([Nodes and routers](nodes-and-routers.md)), nodes stop gracefully, and the reconciler hands the lock to a spare.

`gitdb_tls_cert_expiry_timestamp_seconds` reads the files on every scrape, so the expiry alerts clear as soon as a file is replaced. `gitdb_tls_reloads_total{cert,outcome}` counts reloads, and GitDBTLSReloadFailing fires when a changed file couldn't be loaded and the service kept its old certificate.

## Service identities

Every service's mTLS certificate names what it is with a URI SAN, `spiffe://<trust domain>/<role>/<name>`:

| Role | Name | Example |
|---|---|---|
| `node` | the node id (`node_id`) | `spiffe://gitdb/node/node1` |
| `router` | the instance | `spiffe://gitdb/router/router1` |
| `reconciler` | the instance | `spiffe://gitdb/reconciler/reconciler1` |
| `admin` | the operator or tool | `spiffe://gitdb/admin/ops` |

The trust domain is `tls.trust_domain` (default `gitdb`), the same on every service. A certificate must carry exactly one such URI. It needs both `serverAuth` and `clientAuth` (nodes are servers to routers and clients of each other); DNS SANs are optional and ignored by GitDB.

Two checks use the identity ([design §10.2](../design.md#102-transport)):

- **A caller checks the node.** Routers, the reconciler, nodes and `gitdb-admin` dial a node with its node id as the TLS server name and require `spiffe://<td>/node/<that id>`, so a proxy in the path changes nothing and one node can't answer for another.
- **A node checks the caller's role per RPC.** Routers may call the push, read and admin-API RPCs; the reconciler the commit, heal, maintenance, scan, backup, restore and erasure RPCs; `gitdb-admin` only `UploadPack` (for `check --full`); a node only `InternalFetch`, and only for itself. A refused call returns `PermissionDenied` and fires GitDBRPCRefused.

## Issuing certificates

GitDB doesn't issue certificates itself: any issuer that writes PEM files and renews them does, as long as it can put a URI SAN in the certificate.

**OpenBao or Vault PKI with an agent (bare metal).** A PKI mount is the cluster CA. One role per GitDB role restricts the URI SANs it signs, e.g. for nodes:

```sh
bao write pki/roles/node allowed_uri_sans="spiffe://gitdb/node/*" allow_any_name=true \
    enforce_hostnames=false server_flag=true client_flag=true key_type=ec key_bits=256 ttl=24h max_ttl=72h
```

Each host runs an agent that logs in as that host only (an AppRole per node, or TLS-certificate or Kubernetes auth) and renders the certificate with `pkiCert`, which issues a new one as the old nears expiry:

```hcl
template {
  contents    = "{{ with pkiCert \"pki/issue/node\" \"common_name=node1\" \"uri_sans=spiffe://gitdb/node/node1\" }}{{ .Cert }}{{ .Key }}{{ end }}"
  destination = "/run/gitdb/tls.pem"
  perms       = "0400"
}
template {
  contents    = "{{ with secret \"pki/cert/ca\" }}{{ .Data.certificate }}{{ end }}"
  destination = "/run/gitdb/ca.pem"
}
```

Point `tls.cert_file` and `tls.key_file` at the same `tls.pem` (certificate, then key) and `tls.ca_file` at `ca.pem`. Bind each login to its own identity, so a stolen node login can't request `router` or another node's name: with a policy per node, or `allowed_uri_sans_template` on the role. Compose runs this setup with short-lived certificates; see [Compose](#compose) below.

**cert-manager (Kubernetes).** A `Certificate` per pod identity; cert-manager writes `tls.crt`, `tls.key` and `ca.crt` into a Secret and renews before `renewBefore`:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: gitdb-node-0}
spec:
  secretName: gitdb-node-0-tls
  issuerRef: {name: gitdb-ca, kind: Issuer}
  duration: 24h
  renewBefore: 8h
  privateKey: {algorithm: ECDSA, size: 256, rotationPolicy: Always}
  usages: [server auth, client auth]
  uris: ["spiffe://gitdb/node/gitdb-node-0"]
```

Mount the Secret with `defaultMode: 0440` (the default 0644 is refused, see below). The kubelet updates mounted Secrets in place, and the services pick up the change. On Kubernetes the chart creates these for routers and the reconciler, and gitdb-operator one per node ([Kubernetes](kubernetes.md)); cert-manager's csi-driver-spiffe is an alternative that issues per pod without Secrets.

**step-ca or another ACME server** works the same way, with `step ca certificate --san spiffe://gitdb/node/node1` and `step ca renew --daemon`.

## mTLS certificates

To renew one by hand, issue a new certificate under the same CA and identity and replace the files. Replace them by writing new files and renaming them over the old ones, as the agents above and Kubernetes do, so a service never reads half a file. If a service does catch a certificate without its new key, it keeps the old pair and loads the new one at the next change.

## The cluster CA

`tls.ca_file` may hold several CAs, and services trust all of them. Rotate in three passes, waiting for each to reach every service before starting the next. No pass needs a restart:

1. **Trust both.** Put the old and new CA in every service's `ca_file`.
2. **Reissue.** Issue every service's certificate from the new CA.
3. **Drop the old CA.** Remove it from `ca_file`.

A service with a certificate from the new CA can't talk to a peer that doesn't trust it yet, which is why steps 1 and 3 must reach every service first. `TestRotationWithoutRestart` runs these passes against a live node and client.

PostgreSQL's server certificate follows the same pattern through the `sslrootcert` in each service's DSN, which also reloads (with `sslmode=verify-full`). The nodes' PostgreSQL client certificates (CN `node_<id>`) follow it through PostgreSQL's `ssl_ca_file`; pgx re-reads `sslcert` and `sslkey` for each new connection.

## The HTTPS certificate

The routers' `https_cert_file` is the certificate git clients see. It usually comes from a public or corporate CA (ACME through cert-manager or certbot), not the cluster CA. Replace the files on every router; each reloads them. GitDBCertExpiringSoon covers it with `cert="https"`.

## Secret files

Every key, password and credential reaches a service as a file from the secret store: TLS keys (`tls.key_file`, `https_key_file`), SSH host keys, the bucket's `secret_key_file`, `platform_kek_file`, `secret_finding_key_file`, `kek_token_file`, and the `sslkey` and `passfile` named in `pg.dsn`. No setting takes key material inline.

A service **refuses to start** if any of these files can be read, written or executed by other users (any `o` permission bit), or isn't a regular file (a symlink to one is fine). Owner-only (0600, 0400) and group-readable (0640, 0440) both pass, so a Kubernetes Secret mounted with `defaultMode: 0440` and an `fsGroup` works, and so do systemd credentials. The error names the setting and the file:

```
secret files: tls.key_file: /certs/node1-key.pem is accessible by others (mode -rw-r--r--); chmod o-rwx it, or set the Secret's defaultMode to 0440
```

A PostgreSQL password written into the DSN still works, but logs a warning at start. Use a client certificate or a `passfile` instead.

## Compose

`deploy/compose/certs` holds development keys from `scripts/dev-certs.sh`. The bind mount can't give the services' uid a private file on every host, so the `secrets` service copies them into a volume owned by uid 10001, keys at 0400, and the GitDB services mount that. To rotate a file there, reissue it in `deploy/compose/certs` and run `docker compose -f deploy/compose/docker-compose.yml run --rm secrets`; the services reload. The router and reconciler read their PostgreSQL passwords from a `passfile`.

For automated issuance, add the PKI override:

```sh
docker compose -f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.pki.yml up -d --wait
```

OpenBao becomes the cluster CA for internal gRPC, and an OpenBao agent issues every service a certificate that lives `PKI_TTL` (default 5m) and renews it before it expires. The services log `mTLS certificate reloaded` each time. PostgreSQL keeps the dev CA.

## SSH host keys

The routers share their host keys (`ssh_host_key_files`, ed25519 and ECDSA), so a client sees one identity whichever router it reaches. A host key doesn't expire. Rotate it when it may have leaked, or as policy requires. Announce the new key first, so clients learn it before it signs:

1. **Announce.** Generate the new key and list it in `ssh_announce_key_files` on every router, then roll the restarts. Each connection now gets every current and announced key through OpenSSH's `hostkeys-00@openssh.com` extension. Clients with `UpdateHostKeys` on (OpenSSH's default for `known_hosts` it manages) add the new key to `known_hosts`.
2. **Wait** `hostkey_overlap` (30d), so regular users connect at least once.
3. **Switch.** Move the new key into `ssh_host_key_files`, and the old one out, then roll the restarts. Publish the new fingerprint for clients that didn't connect during the overlap: they get a host key mismatch, and must check the fingerprint and replace the line.

After a suspected leak, skip the wait: switch at once and publish the fingerprint.

## Session signing keys

`router_keys` sign the v2 session tokens. The reconciler rotates them every `session_key_rotation` (24h), and the routers pick the new key up within a minute. The previous key keeps verifying through its overlap (F29). The keys are wrapped by the platform KEK, which the reconciler and the routers both hold. With Transit or KMS, the key store rotates that KEK by versions. The compose file KEK (`v1 <base64>` per line) takes a new `vN` line: the highest version wraps, and every listed version unwraps.

## Org KEKs (backups)

The reconciler's `rotate-keks` loop rotates each org's KEK every `kek_rotation` (90d) and re-wraps that org's `backups` rows (design §11.8). Nothing needs doing by hand. Keep `kek_rotation` longer than `backup_retention`, because the reconciler refuses to start otherwise. Never destroy an org KEK by hand: destroying one crypto-shreds every backup of that org ([Erasure](erasure.md)). A KEK store outage only delays backups (F32, GitDBKEKErrors).

## Commit signing keys

The commits and tags that API writes make (merges, web edits, cherry-picks, `ApplyPatch`, `CreateTag` and so on) are signed with SSH signatures (M6.G1). Each org can have an ed25519 key of its own, `gitdb-signing-org-<id>`. Orgs without one use the instance key, `gitdb-signing`. Commits users push keep their own signatures, untouched.

- **Nodes** sign. Set `signing_keys` to `transit:<url>[#<mount>]` with a token (`signing_token_file`) that may `sign` on `transit/sign/gitdb-signing*` and `read` on `transit/keys/gitdb-signing*`, so no private key is ever on a node. If the instance key is missing, the first write creates it, which also needs `create` on `transit/keys/gitdb-signing`. `file:<dir>` keeps seeds in a directory shared by every node, for compose and tests. Empty `signing_keys` writes unsigned.
- **Routers** list the public keys (`AdminService.ListSigningKeys`) for forges. Give them the same `signing_keys` with a token that may only `read` and `list` the keys.
- **An org's own key** is `gitdb-signing-org-<id>`. Its org admins create it, and add versions, with `AdminService.RotateSigningKey`; a site admin does the same for the instance key, with an empty org. For that, the routers' token must also be allowed to `create` on `transit/keys/gitdb-signing*` and `update` on `transit/keys/gitdb-signing*/rotate`. Without those permissions, create the Transit key yourself, of type `ed25519`. Nodes find a new org key within a minute. Commits written before then stay signed by the instance key.
- **Rotation** is Transit's `rotate`. New writes sign with the newest version, and every version stays listed, so old commits keep verifying. Trimming old versions (`min_decryption_version` and friends) means commits they signed no longer verify against the listed keys.
- **Per org**, `AdminService.SetOrgSigningMode` overrides the nodes' `signing_mode` with `required`, `best_effort` or `off` (API writes unsigned); empty goes back to the nodes'.
- **Transit down.** With `signing_mode: required` (the default), writes fail `UNAVAILABLE` and are retryable. With `best_effort`, they are written unsigned and `gitdb_commits_unsigned_total` counts them. Pushes never sign, so they are unaffected.

**OpenPGP.** With `signing_format: openpgp` on the nodes, signatures are OpenPGP (EdDSA over Ed25519, SHA-512), which git checks with gpg by default. The keys are the same. `ListSigningKeys` adds each key's `openpgp_fingerprint` and, if the routers' token may also `sign` (certifying a key needs its private half), an armored `openpgp_public_key` for `gpg --import`. A key's OpenPGP creation time is its version's creation time, and part of its fingerprint. A file key's is the Unix seconds in `<name>.<version>.created` beside its `.key`, which gitdb writes when it makes a key. Without that file it's the `.key` file's modification time, so copy both files together, or keep modification times (`cp -p`). A Kubernetes Secret's volume can't keep them, since its files are as new as the pod, so put the `.created` file in the Secret too. Set the same `signing_format` on every node. An org admin can override it for their org with `SetOrgSigningFormat` (`ssh`, `openpgp`, or empty for the nodes'), say for a forge whose users verify with gpg; since the keys are the same, switching changes only new signatures, and old ones keep verifying in their own format.

To verify SSH signatures in git: put `<principal> namespaces="git" <public_key>` lines from `ListSigningKeys` in an allowed-signers file, then run `git -c gpg.ssh.allowedSignersFile=<file> verify-commit <id>`.

## Credentials

A leaked token, SSH key or certificate is revoked through the CLI (`gitdb token revoke`, `gitdb ssh-key remove`, `gitdb ssh-cert revoke`). See [Secret scanning](secret-scanning.md#responding-to-a-leaked-secret). Revocation reaches every router's cache through `NOTIFY gitdb_authz`, or within `authz_cache_ttl` if a notification is missed (F31).
