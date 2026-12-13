# Keys and certificates

Each kind of key, where it lives, and how to rotate it without an outage. The table in design §10.3 lists every secret and who holds it.

GitDB reads certificate and key files at start, so a rotation means replacing the file and restarting the service. Roll one instance at a time: routers drain ([Nodes and routers](nodes-and-routers.md)), nodes stop gracefully, and the reconciler hands the lock to a spare. `gitdb_tls_cert_expiry_timestamp_seconds` reads the files on every scrape, so the expiry alerts clear as soon as a file is replaced, before the restart.

## mTLS certificates

Every service has one (`tls.cert_file` and `tls.key_file`), issued by the cluster CA with `serverAuth` and `clientAuth`. A node's certificate carries its node id as a DNS SAN. To renew one, issue a new certificate under the same CA and names, replace the files, and restart that service. Peers need no change.

## The cluster CA

`tls.ca_file` may hold several CAs, and services trust all of them. Rotate in three rolling passes, waiting for each to finish:

1. **Trust both.** Put the old and new CA in every service's `ca_file`, and restart everything.
2. **Reissue.** Issue every service's certificate from the new CA, and restart everything.
3. **Drop the old CA.** Remove it from `ca_file`, and restart everything.

Steps 1 and 3 must reach every service before the next step starts. A service with a certificate from the new CA can't talk to a peer that doesn't trust it yet.

PostgreSQL's server certificate follows the same pattern through the `sslrootcert` in each service's DSN. The nodes' PostgreSQL client certificates (CN `node_<id>`) follow it through PostgreSQL's `ssl_ca_file`.

## The HTTPS certificate

The routers' `https_cert_file` is the certificate git clients see. It usually comes from a public or corporate CA, not the cluster CA. Replace the file on every router and roll the restarts. GitDBCertExpiringSoon covers it with `cert="https"`.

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

## Credentials

A leaked token, SSH key or certificate is revoked through the CLI (`gitdb token revoke`, `gitdb ssh-key remove`, `gitdb ssh-cert revoke`). See [Secret scanning](secret-scanning.md#responding-to-a-leaked-secret). Revocation reaches every router's cache through `NOTIFY gitdb_authz`, or within `authz_cache_ttl` if a notification is missed (F31).
