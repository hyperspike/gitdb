# Encryption at rest for GitDB git data, PostgreSQL and object-storage backups (per-tenant keys, crypto-shredding)

Scope: storage nodes with bare git repos on local NVMe/XFS (3 replicas), unmodified git binary, pools/alternates for fork networks, `incoming/<txid>` quarantine; backups, PG WAL and base backups in S3/R2/MinIO with versioning and 30-day compliance-mode Object Lock. Research date: 2026-12-06.

## 1. Full-disk / block encryption (LUKS2/dm-crypt, SEDs, unlock, threat coverage)

### Takeaway
LUKS2/dm-crypt with AES-XTS is the realistic baseline for git data on NVMe. It is transparent to unmodified git and XFS. On modern x86 the remaining cost is mostly dm-crypt's queuing, and since Linux 5.9 the `no_read_workqueue`/`no_write_workqueue` flags remove it. Since Linux 6.10, VAES/AVX-512 AES-XTS code makes the cipher itself much faster. FDE only protects powered-off media and disposed or stolen drives. It gives one key per device, so it cannot do per-tenant crypto-shredding. Don't rely on SED/Opal hardware encryption alone.

### Cited Findings
- Cloudflare measured dm-crypt with fio, 4K sequential I/O on a RAM disk: about 1126 MB/s unencrypted vs about 147 MB/s read / 148 MB/s write with default dm-crypt, roughly 7x slower. The `same_cpu_crypt` option was slightly worse (~136 MB/s) and `submit_from_crypt_cpus` slightly better (~166 MB/s). — [Cloudflare blog](https://blog.cloudflare.com/speeding-up-linux-disk-encryption/)
- Cloudflare's patch bypasses the dm-crypt workqueues and uses a synchronous AES-NI "xtsproxy". It more than doubled throughput to ~640 MB/s against an estimated ceiling of ~696 MB/s, and roughly halved `await` latency. In production, the patched servers were "indistinguishable from not using encryption at all" on p99 cache-hit latency. `cryptsetup benchmark` on that hardware showed aes-xts-256 at 1823 MiB/s encrypt and 1900 MiB/s decrypt. — [Cloudflare blog](https://blog.cloudflare.com/speeding-up-linux-disk-encryption/)
- The workqueue bypass was merged into mainline and is available from Linux 5.9. Mainline exposes separate read and write bypass flags. — [Cloudflare blog (Oct 2020 update)](https://blog.cloudflare.com/speeding-up-linux-disk-encryption/)
- Kernel docs for these flags:
  - `no_read_workqueue`: "Bypass dm-crypt internal workqueue and process read requests synchronously". `no_write_workqueue` is the same for writes, and it is set automatically on host-managed zoned devices.
  - `high_priority` raises the priority of the workqueues and writer thread.
  - `sector_size` (512..PAGE_SIZE) sets the encryption unit. Sizes above 4096 are not portable and can leave a sector partly written after a power failure.
  - [kernel dm-crypt docs](https://docs.kernel.org/admin-guide/device-mapper/dm-crypt.html)
- Linux 6.10 added new AES-XTS implementations (VAES/AVX2/AVX-512) by Eric Biggers. AES-256-XTS on 4096-byte messages was up to ~155% faster on AMD Zen 4. VAES paths also help Zen 3 and newer Intel CPUs. — [Phoronix: Linux 6.10 faster AES-XTS](https://Phoronix.com/news/Linux-6.10-Faster-AES-XTS); [Phoronix: Linux 6.10 crypto](https://phoronix.com/news/Linux-6.10-Crypto)
- Phoronix on a Zen 4 laptop (Ryzen 7 PRO 7840U, NVMe): no encryption was fastest in FS-Mark and kernel compile, a few workloads were faster encrypted, and the CPU power difference was minimal. — [Phoronix Fedora 38 encryption review](https://Phoronix.com/review/fedora-38-encryption)
- SEDs: Meijer and van Gastel (Radboud, IEEE S&P 2019) found that on several Crucial and Samsung drives the data could be fully recovered "without knowledge of any secret". In some cases there was no cryptographic binding between the password and the DEK, so JTAG/RAM patching of the password check unlocked the drive. — [paper](https://www.ieee-security.org/TC/SP2019/papers/310.pdf)
- CERT VU#395981 covers vulnerabilities in ATA Security / TCG Opal implementations on SEDs. Its recommended mitigation is software encryption. Seagate said its TCG Enterprise/Opal devices have certified mitigations. BitLocker used to defer entirely to drive hardware encryption when it was advertised, so it inherited the flaws. — [CERT VU#395981](https://kb.cert.org/vuls/id/395981/); [The Hacker News](https://thehackernews.com/2018/11/self-encrypting-ssd-hacking.html?hl=en)

### Inferences
- For GitDB: use LUKS2, aes-xts-plain64 with a 512-bit key (AES-256), `--sector-size 4096` to match NVMe/XFS 4K blocks, and `--perf-no_read_workqueue --perf-no_write_workqueue` persisted in the LUKS2 header. With a ≥6.10 kernel on VAES-capable Xeon/EPYC, expect low single-digit to low double-digit percent overhead on IO-heavy git operations (index-pack, repack, upload-pack pack reads). These are mostly CPU-bound on zlib/delta work rather than raw IO. This is an inference: no git-specific benchmark was found, and it should be measured in the multi-host benchmark.
- The Cloudflare 7x figure was a RAM-disk microbenchmark with workqueues enabled on an older kernel. It is a worst case and does not predict NVMe + modern kernel behavior.
- Threats FDE covers: drive theft, RMA/disposal, and reading of a powered-off node's disks. Threats it does not cover: a compromised running node or root user, kernel memory disclosure, application-level access bugs, operator access, and replicas or backups in other places. FDE also does not give per-tenant erasure, because every tenant on a device shares one volume key.
- Unlock: Clevis with Tang (network-bound disk encryption) and/or TPM2 is the standard unattended-boot pattern for fleets. Tang ties unlock to being on the datacenter network, and TPM2 ties it to the machine and measured boot. No source was fetched for this (see Gaps).
- SED/Opal can be used as an extra layer, but should not be the only one. cryptsetup 2.7 added LUKS2 `hw-opal` support, which can layer dm-crypt on top of Opal. That is from background knowledge and was not confirmed by a fetched source.

### Gaps
- No primary-source benchmark of git index-pack/upload-pack/repack under dm-crypt or fscrypt was found. GitDB should run its own fio and git-workload comparison.
- The Clevis/Tang/TPM2 docs and cryptsetup 2.7 hw-opal release notes were not fetched. Searching "cryptsetup 2.7 hw-opal" returned only the SED research.
- No recent (2024–2026) independent audit of enterprise NVMe SED firmware was found.

## 2. fscrypt for per-directory / per-tenant keys (XFS status, renames, hard links, crypto-shredding)

### Takeaway
As of the kernel docs for v7.4-rc2 (late 2026), fscrypt supports ext4, F2FS, UBIFS and CephFS only. XFS is not supported and no XFS fscrypt patchset was found. The active new-filesystem work is btrfs, through extent-based fscrypt. Per-tenant fscrypt keys would therefore force a switch to ext4 (or F2FS). They also clash with GitDB's layout. fscrypt refuses with EXDEV any rename or hard link into an encrypted directory from outside its policy. That breaks quarantine renames across policies, and fork-network pools whose objects are shared across orgs can't belong to one tenant's key. Key removal is not instant erasure either: in-use inodes and page caches survive it.

### Cited Findings
- Supported filesystems: "currently ext4, F2FS, UBIFS, and CephFS". XFS is not listed. — [kernel fscrypt docs](https://docs.kernel.org/filesystems/fscrypt.html); [v7.4-rc2 docs](https://www.kernel.org/doc/html/v7.4-rc2/filesystems/fscrypt.html)
- Upstream fscrypt work in 2026:
  - Daniel Vacek's btrfs fscrypt series (v6 Feb 2026, v7 Jun 2026, 43 patches) adds "per-extent encryption support" and requires inline block crypto (blk-crypto) for extent-based encryption.
  - Linux 7.3 has fscrypt cleanup "to open door for more features like Btrfs encryption".
  - Eric Biggers is standardizing on blk-crypto and removing fs-layer contents en/decryption from ext4 in favor of the common path.
  - [LKML btrfs v7](https://lkml.iu.edu/2606.1/06607.html); [LKML per-extent patch](https://lkml.iu.edu/hypermail/linux/kernel/2602.0/09613.html); [Phoronix Linux 7.3 fscrypt](https://phoronix.com/news/Linux-7.3-FSCRYPT); [LWN blk-crypto series](https://lwn.net/Articles/1079381/); [git log fs/crypto](https://git.zx2c4.com/linux-rng/log/fs/crypto?showmsg=1)
- XFS-adjacent work found in 2026 is fs-verity for XFS (Andrey Albershteyn, v10–v15, reviewed by Darrick Wong and Christoph Hellwig), not fscrypt. A 2022 series added direct I/O for fscrypt via blk-crypto and touched XFS-list discussion. — [fs-verity for XFS v15](https://ratatoskr.run/linux-btrfs/2026/08/17411807/t); [DIO fscrypt series on linux-xfs](https://www.spinics.net/lists/linux-xfs/msg58535.html)
- The 2023 extent-based fscrypt design was meant to be "usable by other filesystems". XFS came up only in an LWN reader comment. — [LWN](https://lwn.net/Articles/936821/)
- Rename/link rule: files that are unencrypted or under a different policy "cannot be renamed or linked into an encrypted directory" (EXDEV). Without the key, creating or linking in an encrypted directory fails with ENOKEY, and regular files cannot be opened or truncated. — [kernel fscrypt docs](https://docs.kernel.org/filesystems/fscrypt.html)
- Key removal: FS_IOC_REMOVE_ENCRYPTION_KEY "can wipe a master encryption key from kernel memory". However, "Per-file keys for in-use files will not be removed or wiped", and decrypted contents and filenames in VFS caches "are freed but not wiped". Userspace must wipe its own copy of the key. v2 keys are claim-counted per user. — [kernel fscrypt docs](https://docs.kernel.org/filesystems/fscrypt.html)
- Threat model: fscrypt protects file contents and filenames only. It "does not protect the confidentiality of non-filename metadata": sizes, permissions, timestamps, xattrs and hole locations stay visible. Once a key is added, other local users are kept out only by normal access control. — [kernel fscrypt docs](https://docs.kernel.org/filesystems/fscrypt.html)
- Performance notes from the docs:
  - Use platform AES acceleration.
  - Adiantum is only for CPUs without AES acceleration.
  - Small data units reduce performance.
  - Direct I/O must be block-aligned or it falls back to buffered.
  - DAX is unsupported.
  - `inlinecrypt` (blk-crypto) is supported on ext4/f2fs.
  - IV_INO_LBLK_64 is for UFS/eMMC inline-crypto hardware.
  - Hardware-wrapped keys work only with IV_INO_LBLK_64 + inlinecrypt.
  - [kernel fscrypt docs](https://docs.kernel.org/filesystems/fscrypt.html)

### Inferences
- XFS is a hard blocker: per-tenant fscrypt means ext4 (or F2FS) on storage nodes. The btrfs extent-based work does not suggest XFS support before 2027.
- Git and quarantine: `incoming/<txid>` would have to sit inside the same encryption policy as the destination repo, i.e. a per-tenant quarantine dir under the tenant's encrypted tree. Otherwise git's rename of the quarantined pack/objects into `objects/` fails with EXDEV. That covers git's own `tmp_objdir` migrate and GitDB's txid rename. The design should keep quarantine per tenant tree, or per repo inside the repo dir as git's default `objects/tmp_objdir-*` does.
- Fork networks spanning orgs: a pool's shared objects can be under only one policy. Per-tenant fscrypt is then either impossible for cross-org pools or requires a "network key" not owned by any single org. Shredding one org's key would not erase objects it contributed to a shared pool. Alternates are path references, which fscrypt allows if the reader has the key loaded, but hard-linking into pools across policies is forbidden.
- Crypto-shredding under fscrypt is not clean on a live, 3-replica system:
  - The key must be removed on every replica node, and long-lived git processes hold inodes open, so their per-file keys persist.
  - Destroying the master key in the KMS achieves the durable shred.
  - Plain `rm -rf` of a tenant tree on all replicas is simpler and nearly as strong on FDE disks, apart from the NVMe/flash remanence the key destruction is meant to cover.
- Operationally, all tenant keys must be loaded on every storage node nearly all the time, since any repo can be served at any moment. So fscrypt adds little runtime confidentiality over FDE. Its main value is per-tenant erasure of offline media and remnants.

### Gaps
- No fscrypt performance numbers on server NVMe were found.
- XFS maintainers have not stated any plan for fscrypt. "No patchset found" is based on searches, not a definitive list.

## 3. Application-level encryption of git objects with unmodified git

### Takeaway
No approach found encrypts git objects at the application layer while letting unmodified server-side git (index-pack, upload-pack, repack, bitmaps, MIDX) work on them. Client-side tools (git-crypt, git-remote-gcrypt) make the server see opaque blobs or opaque packs, which defeats server-side delta compression, packing, diffs, merges and search. The major hosts rely on disk/volume encryption. The realistic options are FDE (plus fscrypt only if switching to ext4) on nodes, and envelope encryption on backups, which GitDB itself writes.

### Cited Findings
- GitHub.com: "Source code stored on GitHub.com will be encrypted at rest, by default". Previously stored code "has been converted over to hosts with encrypted disks". For GHES, at-rest encryption "is dependent on the host". No cipher or key detail was given. — [GitHub changelog 2019-05-23](https://blog.github.com/changelog/2019-05-23-git-data-encryption-at-rest/)
- GitLab Dedicated describes infrastructure-level envelope encryption (EBS volumes, RDS, S3) with AES-256 via AWS KMS. It does not describe any Gitaly application-level object encryption. — [GitLab Dedicated encryption](https://docs.gitlab.com/administration/dedicated/encryption/)

### Inferences
- With unmodified git reading plaintext files, encryption has to sit below git (block or filesystem layer) or outside the node (backups). A FUSE encrypting layer such as gocryptfs could work with git but adds FUSE overhead and still has the cross-directory rename and pool problems. This is an inference; it wasn't benchmarked here.
- Backup bundles are produced by GitDB code, so they can be envelope-encrypted per repo/tenant before upload. That is where per-tenant keys are cheap and practical.

### Gaps
- No primary source was found on how GitHub, Gitaly or Bitbucket structure per-tenant keys internally (if they do at all). The git-crypt and git-remote-gcrypt limitations are from general knowledge and were not fetched.

## 4. What hosted git vendors say about encryption at rest

### Takeaway
Industry practice for git repository data is disk/volume encryption with provider-held keys. Customer-managed keys (CMK/BYOK), where they exist, are an envelope over the volume or service encryption. Examples are AWS CodeCommit's KMS CMK and GitLab Dedicated's per-service KMS keys on single-tenant instances. None found offers per-repository app-level encryption on a shared multi-tenant git fleet.

### Cited Findings
- GitHub.com: encrypted disks on hosts, default since 2019; GHES depends on the host. — [GitHub changelog](https://blog.github.com/changelog/2019-05-23-git-data-encryption-at-rest/)
- GHE.com (data residency) runs on Azure with "enhanced security to protect your code both in transit and at rest". No customer-managed key option was found in the docs searched. — [GitHub blog: EU GA](https://github.blog/changelog/2024-10-29-github-enterprise-cloud-data-residency-in-the-eu-is-generally-available/?wt.mc_id=MVP_376528); [GitHub data residency docs](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/about-github-enterprise-cloud-with-data-residency)
- GitLab Dedicated BYOK:
  - Customer-owned AWS KMS keys, either one multi-region key or per-region/per-service keys (backup, EBS, RDS, S3, advanced search).
  - The key must be configured at onboarding and "cannot be disabled or changed after provisioning".
  - Only AWS-generated key material is accepted (no imported material) because of rotation.
  - Envelope encryption with AES-256.
  - [GitLab Dedicated encryption](https://docs.gitlab.com/administration/dedicated/encryption/)
- AWS CodeCommit: repositories are encrypted at rest with KMS, either the `aws/codecommit` managed key or a customer managed key. CMK support became available in December 2023. — [AWS What's New](https://aws.amazon.com/about-aws/whats-new/2023/12/customer-managed-key-support-aws-codecommit/); [CodeCommit encryption docs](https://docs.amazonaws.cn/en_us/codecommit/latest/userguide/encryption.html)
- Bitbucket Cloud: Atlassian says repositories are encrypted at rest with AES-256. Older community posts saying otherwise predate the completed rollout. — [Atlassian Bitbucket cloud security](https://www.atlassian.com/software/bitbucket/features/cloud-security); [Atlassian community: encryption at rest](https://community.atlassian.com/forums/Trust-Security-discussions/Product-Update-Encryption-at-rest-is-here/m-p/1111081#M31)
- Azure Repos: Microsoft's security overview was found but no platform at-rest mechanism detail was retrieved. — [Azure DevOps security overview](https://learn.microsoft.com/en-us/azure/devops/organizations/security/security-overview?view=azure-devops)

### Inferences
- Shipping FDE on all nodes plus per-tenant envelope keys on backups would match or exceed what multi-tenant GitHub.com and Bitbucket document. Per-tenant CMK on live git data is a single-tenant/dedicated-deployment feature in the industry (GitLab Dedicated, and CodeCommit per repo via its managed service).

### Gaps
- Azure Repos at-rest details and any CMK option were not verified from a primary source.
- No Bitbucket CMK offering was found.
- GitHub Enterprise Cloud CMK status for git data was not found.

## 5. Object storage encryption and crypto-shredding of locked backups

### Takeaway
On AWS, per-tenant SSE-KMS keys combined with S3 Bucket Keys give per-tenant crypto-shredding at low KMS request cost. Under compliance-mode Object Lock, deleting or scheduling deletion of the tenant's KMS key (7–30 day wait) is the only way to make locked object versions unreadable before retention expires. On R2 (SSE-S3-like default plus SSE-C only) and on MinIO, the portable approach is client-side envelope encryption by GitDB with per-tenant KEKs in its own KMS or Vault. That approach is backend-agnostic and makes shredding a key-delete in a system GitDB controls. SSE-C is now off by default on new S3 buckets.

### Cited Findings
- SSE-KMS without a Bucket Key uses an individual data key per object and calls KMS on every request. Bucket Keys can reduce KMS request costs "by up to 99 percent". Savings vary with requesters, request patterns and object age. Bucket Keys are not supported with DSSE-KMS. — [S3 Bucket Keys docs](https://docs.aws.amazon.com/AmazonS3/latest/userguide//bucket-key.html); [AWS Storage blog](https://aws.amazon.com/blogs/storage/reducing-aws-key-management-service-costs-by-up-to-99-with-s3-bucket-keys)
- SSE-C on S3:
  - AWS gave notice in Nov 2025 and began the rollout on April 6, 2026: SSE-C is disabled by default on new general-purpose buckets, and on existing buckets in accounts with no SSE-C objects.
  - Re-enabling requires `PutBucketEncryption`, and `BlockedEncryptionTypes` can block SSE-C.
  - [AWS What's New Apr 2026](https://aws.amazon.com/about-aws/whats-new/2026/04/s3-default-bucket-security-setting); [SSE-C default FAQ](https://docs.aws.amazon.com/AmazonS3/latest/userguide/default-s3-c-encryption-setting-faq.html); [advance notice](https://aws.amazon.com/blogs/storage/advanced-notice-amazon-s3-to-disable-the-use-of-sse-c-encryption-by-default-for-all-new-buckets-and-select-existing-buckets-in-april-2026)
- AWS KMS key deletion:
  - Deletion is irreversible, and data encrypted under the key "becomes unrecoverable". Exceptions: multi-Region replicas, and asymmetric/HMAC keys with imported material.
  - A waiting period of 7–30 days is mandatory, 30 by default, and it can run up to 24h longer. During it the key is "Pending deletion" and unusable for crypto operations, and deletion can be cancelled.
  - Scheduling deletion "might not immediately affect data keys" already decrypted by services.
  - Deleting a primary multi-Region key requires deleting its replicas first.
  - Deleting imported key material is "temporary and reversible" by re-import. But a deleted symmetric key cannot be recreated even with the same material, because key metadata is bound into the ciphertext.
  - CloudHSM backups may retain deleted material.
  - [AWS KMS: deleting keys](https://docs.aws.amazon.com/kms/latest/developerguide/deleting-keys.html)
- Cloudflare R2:
  - All objects are encrypted at rest with AES-256 (GCM preferred) and TLS in transit.
  - SSE-C (customer-provided keys) is available via the Workers and S3-compatible APIs. The MD5 of the key is for identification only.
  - [R2 data security](https://developers.cloudflare.com/r2/reference/data-security/index.md); [R2 SSE-C example](https://developers.cloudflare.com/r2/examples/ssec/); [R2 release notes](https://developers.cloudflare.com/r2/platform/release-notes/index.xml)
- MinIO:
  - Supports SSE-KMS with per-bucket keys: `mc admin kms key create`, then `mc encrypt set sse-kms <key> <alias/bucket>`. Clients can override the key per write, and the key must already exist in the root KMS.
  - KES is described as legacy but supported, and "MinIO KMS" is recommended for new deployments (naming varies between MinIO and AIStor docs).
  - The encryption configuration can't be undone later.
  - [MinIO SSE-KMS](https://docs.min.io/community/minio-object-store/administration/server-side-encryption/server-side-encryption-sse-kms.html); [MinIO KES](https://min.io/docs/minio/linux/operations/server-side-encryption/configure-minio-kes.html)

### Inferences
- Per-tenant SSE-KMS on S3: one CMK per org, with the key ID in the PutObject header (or a bucket per tenant with a bucket default) and Bucket Keys on. Shredding is then `ScheduleKeyDeletion` (min 7 days) and works even on compliance-locked versions, since Object Lock prevents version deletion, not key deletion.
- Cost: AWS KMS bills each CMK monthly. Thousands of orgs means thousands of CMKs, so a hierarchy may be preferable. KMS pricing was not fetched.
- Recommended portable pattern: GitDB encrypts each backup bundle client-side with a random DEK (AES-256-GCM, or age/libsodium streaming), and wraps the DEK with a per-tenant KEK held in Vault/OpenBao Transit, AWS KMS, or similar. The wrapped DEK goes in object metadata or a header.
  - Shred = destroy the KEK. Locked ciphertext becomes inert even though Object Lock compliance mode keeps it for 30 days.
  - This works the same on S3, R2 and MinIO. It does not depend on R2 lacking SSE-KMS, MinIO KMS licensing churn, or SSE-C being blocked by default.
  - Caveat: the KEK store must not have its own backups that keep the key beyond the shred SLA. The CloudHSM-backup caveat above is the AWS example. A deletion pending window (KMS 7–30 days) adds to the time to erasure.
- Cross-org fork networks: pool backups contain objects from several orgs. Either encrypt pool backups under a network-scoped key, or accept that shredding one org does not erase objects it contributed to a shared pool. Erasure then has to be through rewriting the pool, which locked versions prevent until retention ends.
- PG WAL and base backups are platform-wide, not per tenant. Shredding an org cannot crypto-erase its rows inside platform WAL/base backups without per-tenant DB encryption. Within 30 days plus backup retention they age out, which is a common, documented-erasure-window approach.

### Gaps
- Whether R2 supports SSE-KMS or customer-managed KMS keys was not confirmed. Only default AES-256 and SSE-C were found.
- MinIO's community edition licensing/maintenance status in 2025–2026 and KES availability were not verified.
- AWS KMS per-key pricing and request pricing were not fetched.

## 6. PostgreSQL at rest

### Takeaway
Community PostgreSQL still has no native TDE as of late 2026. Options are FDE on the PG hosts plus encrypted backups: pgBackRest `aes-256-cbc` repo encryption, or WAL-G libsodium/OpenPGP. Percona pg_tde is GA but needs Percona's patched server. Its WAL encryption was beta at GA (June 2025). TDE also does not give per-tenant keys unless tenants are split per table.

### Cited Findings
- PostgreSQL wiki history: a cluster-wide single-key TDE patch was proposed in 2016, table-level with key management in 2018, and a patch submitted in 2019. No 2026 commit to core was found. — [PG wiki TDE](https://wiki.postgresql.org/wiki/Transparent_Data_Encryption)
- Percona pg_tde:
  - GA announced June 30, 2025, with per-table encryption of table data, indexes, TOAST and temp tables, plus online key rotation.
  - WAL encryption was still beta.
  - It requires a patched PostgreSQL in Percona Distribution for PostgreSQL 17+, with one patch pending upstream.
  - Key providers: KMIP and Vault kv2, tested with Thales CipherTrust, Fortanix, HashiCorp Vault and OpenBao.
  - Table metadata is not encrypted.
  - [Percona blog](https://www.percona.com/blog/the-pg_tde-extension-is-now-ready-for-production/); [pg_tde docs](https://docs.percona.com/pg-tde/index.html); [pg_tde features](https://docs.percona.com/pg-tde/features.html)
- A PGConf.DE 2026 status talk outline lists plans to make pg_tde work with community PostgreSQL, encrypt temp files, and add backup-tool integrations. — [PGConf.DE 2026 slides](https://www.postgresql.eu/events/pgconfde2026/sessions/session/7747/slides/871/03%20Jan%20Wieremjewicz%20-%20Status%20update%20on%20TDE%20in%20PG.pdf)
- Other: Miriade's pg_vault_tde v1.7.1 (Sept 2026) supports PG 17/18 with keys in Vault/OpenBao, PKCS#11 HSM or a local wallet. — [postgresql.org news](https://www.postgresql.org/about/news/pg_vault_tde-171-postgresql-17-18-3376/)
- pgBackRest: `repo-cipher-type` is either `none` (default) or `aes-256-cbc`, with a `repo-cipher-pass` passphrase. — [pgBackRest command reference](https://pgbackrest.org/prior/dev/command.html); [EDB recommended settings](https://www.enterprisedb.com/docs/supported-open-source/pgbackrest/04-recommended_settings/)
- WAL-G encryption options and history:
  - libsodium: `WALG_LIBSODIUM_KEY` / `_KEY_PATH`, a 32-byte key, with a `_KEY_TRANSFORM` of hex/base64/none.
  - OpenPGP: `WALG_PGP_KEY`.
  - Envelope PGP via KMS: `WALG_ENVELOPE_PGP_KEY`, Yandex Cloud KMS only.
  - No encryption by default.
  - CVE-2021-38599: non-libsodium builds silently uploaded cleartext. WAL-G 1.1 now fails hard instead.
  - [WAL-G docs](https://wal-g.readthedocs.io); [WAL-G GitHub](https://github.com/wal-g/wal-g); [WAL-G 1.1 release](https://www.postgresql.org/about/news/wal-g-11-released-2278/)

### Inferences
- For GitDB's metadata DB: FDE (LUKS2) on PG volumes, plus pgBackRest `aes-256-cbc` (or WAL-G libsodium) with the passphrase from Vault/KMS. On S3 add SSE-KMS for defense in depth. Avoid pg_tde unless willing to run Percona's patched server.
- pgBackRest's single repo passphrase is platform-scoped, so per-tenant shredding of DB backups isn't possible. Rely on retention aging, and keep tenant secrets out of PG or app-encrypt the sensitive columns with per-tenant keys.

### Gaps
- Whether pg_tde WAL encryption reached GA by late 2026 (v2.x release notes exist) was not confirmed.
- pgBackRest key-derivation details were not fetched.

## 7. Performance impact numbers for IO-heavy workloads

### Takeaway
No published measurements of git index-pack/upload-pack/repack under dm-crypt or fscrypt were found. The available data:
- Cloudflare: default dm-crypt about 7x slower on a RAM-disk microbenchmark, near-zero p99 impact in production after the workqueue bypass.
- Linux 6.10+: AES-XTS up to ~2.5x faster on Zen 4.
- Phoronix NVMe laptop tests: small or negligible differences.

Expect FDE overhead on git workloads to be small, and verify it with a benchmark.

### Cited Findings
- Cloudflare: 1126 → 147 MB/s with default dm-crypt (RAM disk), about 640 MB/s with the workqueue bypass, and production latency "indistinguishable" from unencrypted. — [Cloudflare](https://blog.cloudflare.com/speeding-up-linux-disk-encryption/)
- Linux 6.10 AES-256-XTS 4 KiB: about +155% on Zen 4. — [Phoronix](https://Phoronix.com/news/Linux-6.10-Faster-AES-XTS)
- Zen 4 + NVMe: unencrypted was fastest on FS-Mark and kernel compile, and some workloads ran faster encrypted. — [Phoronix](https://Phoronix.com/review/fedora-38-encryption)
- A 2017 Ryzen 5 + SATA SSD test showed a measurable impact, which the author expected to be much less noticeable on NVMe. — [Phoronix](https://www.phoronix.com/review/ryzen-disk-encrypt)

### Inferences
- A per-core AES-XTS throughput of several GB/s on VAES CPUs is high compared with git's zlib inflate/deflate and delta resolution. So index-pack and repack should be CPU-bound on compression, not encryption. upload-pack serving from pack and bitmap reads mostly hits the page cache, where data is already decrypted. Workloads most exposed: cold-cache full clones of large repos, and repack/gc writing GBs. Benchmark matrix for GitDB: {plain, LUKS2 default, LUKS2 + no_*_workqueue + 4K sectors} × {cold clone, push index-pack of a 1 GB pack, `git repack -adb`, fio 4K randread at QD32}.

### Gaps
- No fscrypt-vs-dm-crypt server benchmark was found.
- No numbers were found for NVMe Gen4/Gen5 saturation, where dm-crypt CPU cost could become visible (>5 GB/s per device).
