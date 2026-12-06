# Application-level field encryption, blind indexes, tokenization and key management for GitDB metadata (Go)

Scope: which GitDB PostgreSQL metadata fields (repos.path, refs.name, ref_log, principals.name, oidc_identities, credentials, audit_log, idp group names) should be encrypted, blind-indexed or tokenized, and how per-tenant (per-org) keys are managed, rotated and shredded. Go only. Research date 2026-12-06.

## 1. Blind indexes: construction, CipherSweet design, leakage, rotation, prefix/glob search

### Takeaway
A blind index is a truncated keyed hash (HMAC) of normalized plaintext, stored next to randomized ciphertext. It supports exact-match lookup only, and its leakage is equality and frequency within whatever key or partition scope it is computed in. Truncation trades false positives for less leakage. Prefix search works only if you precompute an index per prefix (or per n-gram) at write time, and each extra index adds structural leakage. Glob patterns like `refs/heads/release-*` cannot be evaluated over blind indexes unless the specific prefix boundary is known in advance.

### Cited Findings
- **CipherSweet construction.** A blind index is "a deterministic, one-way, keyed hash of the plaintext (or a transformed version of it), truncated to L bits." The FIPS backend uses HMAC-SHA384 for fast indexes. BoringCrypto uses keyed BLAKE2b, and the older ModernCrypto backend is deprecated. Slow indexes use PBKDF2-SHA384 or Argon2id. — [CipherSweet security](https://ciphersweet.paragonie.com/security)
- **Per-index keys.** Each blind index gets its own key, derived by HKDF-HMAC-SHA256 from the master key with domain-separation constants, so guessing one index key does not yield the others. — [CipherSweet security](https://ciphersweet.paragonie.com/security)
- **Functional and multiple indexes.** "Functional" indexes apply a transform (normalization, substring, etc.) before hashing. A field can have any number of indexes, and an index need not cover the whole value. — [CipherSweet security](https://ciphersweet.paragonie.com/security)
- **Coincidence formula.** Per-index coincidence probability is 2^-min(L_i, K_i), where L is output bits and K is input keyspace bits. Expected coincidences per plaintext are C = R / 2^(Σ min(L_i, K_i)) for R records.
  - Recommended target: 2 ≤ C < √R.
  - If C > √R, the indexes add no benefit.
  - Example: indexes of (16-bit, 24-bit keyspace) plus (8-bit) with R=2^24 give C≈1.
  - — [CipherSweet security](https://ciphersweet.paragonie.com/security)
- **No false negatives.** CipherSweet deliberately allows false positives but never false negatives: "the shorter the output size of your blind index, the more coincidences." — [CipherSweet FAQ](https://ciphersweet.paragonie.com/faq)
- **Where leakage comes from.** Because encryption is randomized, equality leaks only through blind indexes. Fewer and shorter indexes leak less. Many indexes on one field that all match can de-facto identify plaintext (the 100-index example). — [CipherSweet security](https://ciphersweet.paragonie.com/security)
- **Rotation.** CipherSweet's security page does not cover blind-index key rotation. — [CipherSweet security](https://ciphersweet.paragonie.com/security)
- **AWS beacons (same idea).** AWS Database Encryption SDK "beacons" are truncated HMAC tags of plaintext.
  - A full-length HMAC preserves the frequency distribution (equivalence classes), which enables frequency-analysis attacks. AWS mitigates this with truncation (controlled collisions) and partitioning.
  - With partitioning, a partition number is hashed in, so the same value produces different beacons across partitions. The cost is N queries per lookup for N partitions, and single-item lookups see "near-linear slowdown."
  - — [AWS DB-ESDK beacons](https://docs.aws.amazon.com/database-encryption-sdk/latest/devguide/beacons.html)
- **AWS compound beacons and virtual fields.** Compound beacons concatenate standard beacons and plaintext literals for multi-field queries. Virtual fields allow segment/prefix-style equality.
  - Example: `IPSegment = Segments('.', 0, 3)` lets you query all IPs starting with "192.0.2" by indexing the precomputed segment, not by doing LIKE.
  - Signed beacons can be built from plaintext signed fields.
  - — [AWS DB-ESDK beacons](https://docs.aws.amazon.com/database-encryption-sdk/latest/devguide/beacons.html)
- **Prefix and n-gram leakage.** Prefix/n-gram blind indexes leak structure ("these two records have the same first three characters"), but not the characters themselves without the key. N-gram matches give false positives that must be resolved by decrypting. — [adimyth essay: The Blind Index](https://adimyth.github.io/essays/the-blind-index)
- **Prefix vs substring cost.** Prefix search is built by generating prefix tokens at write time (for `LIKE 'renew%'`). Substring search needs every n-gram, which makes the token table much larger. — [adimyth essay](https://adimyth.github.io/essays/the-blind-index)
- **Frequency analysis on tokens.** Frequency analysis of hashed tokens is the main attack on encrypted search indexes. Mixing n-gram tokens with word tokens makes it harder, but the options must be fixed at index time. — [IronCore Labs Cloaked Search FAQ](https://ironcorelabs.com/docs/cloaked-search/faq/)

### Inferences
- **repos.path (hot path, exact match).** A blind index of the normalized lowercase "org/project" works mechanically: `WHERE path_bidx = $1`, then decrypt the candidates and compare.
  - The org must be resolved before you know which tenant key to use. Options: (a) store org slug in clear and blind-index only the project part with the per-org index key; or (b) use a global index key.
  - Option (a) gives per-tenant equality scoping and lets crypto-shredding also kill the index.
  - The truncation rule targets ~2 ≤ C. For a unique-key lookup you would typically use a long (e.g., 64–128 bit) index and accept full equality leakage. Truncation is meant for frequency-hiding on low-cardinality fields, and repo paths are unique per tenant, so frequency leakage is minimal anyway.
- **refs.name with glob rules.** Ref rules like `refs/heads/release-*` need prefix matching.
  - Blind indexes could support this only by indexing every prefix of every ref name, or every `/`- or `-`-delimited segment prefix, which multiplies rows and leakage.
  - More practical: evaluate ref rules in the application after decrypting the (tenant-scoped, small) ref set, or leave ref names in plaintext.
  - Refs are also stored in plaintext in the git data itself (packed-refs and loose refs on disk). Encrypting them in PG alone buys little unless git storage is also encrypted with the same tenant key. That is a judgment, not sourced.
- **HMAC in Go.** HMAC-SHA256 via `crypto/hmac` + `crypto/sha256`, with HKDF (`golang.org/x/crypto/hkdf`, or `crypto/hkdf` in Go ≥1.24) for per-tenant/per-column index keys, is a simple CipherSweet-equivalent construction in Go. No official CipherSweet Go port was found (see Gaps).
- **Blind-index rotation.** Rotating an index key requires recomputing every index entry from plaintext, which means decrypting every row. The standard pattern is dual-write (old and new index columns) with a backfill job, then dropping the old column. Cost is O(rows) decrypt + HMAC. This is inferred from the construction, since no source covered it explicitly.

### Gaps
- I found no official CipherSweet Go implementation in this session. CipherSweet has PHP/JS/Java implementations per Paragon, but this was not verified.
- No primary source on blind-index key-rotation procedures (CipherSweet "key rotation" docs were not fetched).
- No formal leakage-abuse paper specifically on prefix blind indexes was retrieved.

## 2. Deterministic encryption (AES-SIV, Tink DAEAD, AWS beacons, Vault convergent) vs blind index + randomized encryption

### Takeaway
Deterministic AEAD (AES-SIV) leaks equality and length directly in the ciphertext column, and well-known inference attacks recover plaintext from deterministic columns given auxiliary data. Blind index + randomized AEAD leaks the same equality only through a separate, truncatable, independently keyed column. That is strictly more flexible, so it is generally preferred for searchable fields. Tink Go's `daead` (AES-SIV) is the standard Go option if you want deterministic encryption.

### Cited Findings
- **What Tink DAEAD protects.** Tink deterministic AEAD uses AES256_SIV and is recommended for all deterministic use cases. AES128_SIV is not offered because it lacks 128-bit multi-user security.
  - Secrecy excludes plaintext length and equality of repeated plaintexts.
  - Associated data is authenticated but not encrypted.
  - Recommended uses: key wrapping and some encrypted-search schemes.
  - — [Tink Deterministic AEAD](https://developers.google.com/tink/deterministic-aead)
- **Tink Go package.** Go package `github.com/tink-crypto/tink-go/v2/daead` provides `AESSIVKeyTemplate()`, `New(handle)` and `NewWithConfig`, and is "not semantically secure." Version v2.9.0 was published Oct 15, 2026, and pkg.go.dev indicates a newer module version exists. — [pkg.go.dev tink-go daead](https://pkg.go.dev/github.com/tink-crypto/tink-go/v2/daead)
- **Vault convergent encryption.** With key derivation, Vault Transit's convergent mode gives the same ciphertext for the same plaintext + context, enabling equality lookups.
  - v2 was vulnerable to offline plaintext-confirmation attacks. v3 is current and resists them.
  - Derivation is supported for AES-GCM, ChaCha20 and Ed25519 key types.
  - — [Vault Transit docs](https://developer.hashicorp.com/vault/docs/secrets/transit)
- **Inference attacks on deterministic columns.** Naveed, Kamara and Wright (CCS 2015) recovered plaintext from deterministic- and order-preserving-encrypted columns using only the encrypted column plus public auxiliary data, via frequency analysis, sorting and combinatorial-optimization attacks. On data from 200 US hospitals, OPE-encrypted attributes were recovered for >80% of records at 95% of hospitals. — [Microsoft Research: Inference Attacks Against Property-Preserving Encrypted Databases](https://www.microsoft.com/en-us/research/publication/inference-attacks-property-preserving-encrypted-databases/)
- **Follow-up.** Grubbs et al. extended leakage-abuse attacks to order-revealing encryption. — [Microsoft Research page / search results](https://www.microsoft.com/en-us/research/publication/inference-attacks-property-preserving-encrypted-databases/)
- **AWS framing.** AWS beacons note that full-length deterministic HMAC "preserves the original frequency distribution," so frequency analysis applies. This is the same leakage as deterministic encryption, and is why AWS truncates and partitions. — [AWS DB-ESDK beacons](https://docs.aws.amazon.com/database-encryption-sdk/latest/devguide/beacons.html)

### Inferences
- **Recommendation for GitDB.** Use randomized AEAD (AES-256-GCM, or XChaCha20-Poly1305 for random nonces at scale) for the value, plus a separate HMAC blind index only where lookup is needed. Prefer this over AES-SIV, because:
  - (a) the index key can be rotated independently;
  - (b) the index can be truncated or omitted;
  - (c) ciphertext stays semantically secure for non-searchable fields such as ref_log and audit_log jsonb.
- **Where AES-SIV is reasonable.** It is acceptable for unique identifiers whose equality leakage is inherent anyway (e.g., OIDC (issuer, subject) pairs, which are unique per row). Use the tenant id as associated data to bind rows to tenants.
- **Fields with natural skew leak the most under deterministic schemes.** In GitDB that means pusher principal id in ref_log, idp group names and the "refs/heads/main" ref name.

### Gaps
- AWS Database Encryption SDK languages: no evidence of a Go implementation was found (search only returned the separate AWS Encryption SDK for Go). Treat beacons as a design reference, not a Go library.

## 3. Tokenization and format-preserving encryption (FF1, FF3-1 status, vault tokenization)

### Takeaway
NIST's SP 800-38G Rev. 1 second public draft (Feb 2025) removes FF3/FF3-1 entirely and leaves FF1 as the only approved FPE mode. FF3-1 should be treated as deprecated. FPE and tokenization exist mainly to preserve formats for legacy systems or for PCI-style scope reduction. GitDB has no such constraint, so they are not a good fit except possibly a vault-style token for PII (principal names/emails) to centralize erasure.

### Cited Findings
- **FF3 removed.** The SP 800-38G Rev. 1 second public draft (released Feb 3, 2025) no longer specifies FF3. This follows Beyne's discovery of a weakness in the tweak schedule affecting FF3 and FF3-1 but not FF1.
  - Earlier, the Rev. 1 initial draft had responded to Durak–Vaudenay by shrinking FF3's tweak to 56 bits (FF3-1).
  - — [NIST CSRC 2PD announcement](https://csrc.nist.gov/news/2025/comment-on-the-2nd-draft-of-sp-800-38g-rev-1); [SP 800-38G Rev.1 2PD](https://csrc.nist.gov/pubs/sp/800/38/g/r1/2pd); [SP 800-38G Rev.1 IPD](https://csrc.nist.gov/pubs/sp/800/38/g/r1/ipd)
- **Original standard.** The original SP 800-38G (2016) remains the final publication listing FF1 and FF3. — [SP 800-38G final](https://csrc.nist.gov/pubs/sp/800/38/g/final)
- **Vault Transit as a tokenization-like service.** Vault Transit does not store ciphertext. The caller stores `vault:v<N>:<base64>` values, so Transit is "encryption as a service" rather than a token vault. — [Vault Transit](https://developer.hashicorp.com/vault/docs/secrets/transit); [OpenBao Transit](https://openbao.org/docs/secrets/transit/)

### Inferences
- **Ref names have no format constraint.** FPE on ref names would buy nothing, because git requires plaintext ref names on the wire anyway, and FPE is deterministic (same leakage as DAEAD).
- **Vault-style tokenization for PII.** Replace principals.name/email in operational tables (ref_log, audit_log jsonb) with an opaque principal id. Keep PII only in a single principal/PII table encrypted under the tenant DEK (or a per-user key). This is the pattern that makes GDPR erasure tractable: shred or delete one row or key, and historical logs keep only pseudonymous ids.
  - GitDB already references principals by id in ref_log, which is effectively tokenization.
- **FPE libraries.** If FPE were ever needed, only FF1 should be used. Go FF1 implementations exist in third-party libraries (e.g., capitalone/fpe), but these were not verified in this session.

### Gaps
- Whether the final SP 800-38G Rev. 1 has been published by late 2026 was not confirmed. The search results showed only the 2PD.
- No vendor tokenization service with a Go SDK (e.g., Vault Enterprise Transform) was researched in depth. Transform/tokenization is a Vault Enterprise feature, which is unverified here.

## 4. Envelope encryption with per-tenant DEKs: KMS options and Go libraries

### Takeaway
Standard pattern: one DEK (or Tink keyset) per org, wrapped by a KEK in AWS KMS / GCP KMS / Vault-or-OpenBao Transit, stored wrapped in PG, unwrapped once and cached in memory, with fields encrypted locally.
- KMS calls per field are "prohibitively slow," so per-tenant DEK caching is mandatory for the repos.path hot path.
- Go options:
  - Tink Go (aead, daead, KMS envelope AEAD, keysets with key IDs for rotation);
  - gocloud.dev/secrets (multi-KMS keeper, small messages only);
  - AWS Encryption SDK for Go (GA Jan 2025, no data-key caching);
  - Vault/OpenBao Transit (datakey, rewrap, versioned ciphertext).

### Cited Findings
- **Tink envelope AEAD.** Tink's KMS envelope AEAD generates a fresh DEK per encryption, wraps it with the KMS KEK, and stores it with the ciphertext.
  - Every encrypt/decrypt does a KMS RPC.
  - The alternative is to encrypt a Tink keyset with the KMS and limit KMS calls.
  - Go API: `aead.NewKMSEnvelopeAEAD2`.
  - — [Tink client-side encryption](https://developers.google.com/tink/client-side-encryption)
- **gocloud.dev/secrets.** Supports `awskms`, `gcpkms`, `azurekeyvault`, `hashivault` (Transit) and `localsecrets` (NaCl secretbox).
  - It is designed for messages <10 KiB.
  - For larger data, generate a data key locally and encrypt only it with the keeper, since KMS calls are high-latency and "prohibitively slow" for bulk.
  - Rotation is not documented beyond "decryption requires the same key".
  - — [gocloud.dev secrets how-to](https://gocloud.dev/howto/secrets/)
- **AWS Encryption SDK for Go.** GA January 2025; requires Go 1.23+.
  - No data-key caching and no streaming.
  - The hierarchical keyring is offered as the caching alternative.
  - — [AWS ESDK for Go docs](https://docs.aws.amazon.com/encryption-sdk/latest/developer-guide/go.html); [AWS What's New](https://aws.amazon.com/about-aws/whats-new/2025/01/aws-encryption-sdk-go-available)
- **Vault Transit capabilities.**
  - Key types: aes256-gcm96 (default), aes128-gcm96, chacha20-poly1305, plus RSA, ECDSA and Ed25519.
  - FIPS 140-3 mode: chacha20-poly1305 and ed25519 are not certified.
  - Key versioning; `min_decryption_version` archives old versions.
  - `rewrap` re-encrypts with the newest version without returning plaintext, so policy can allow rewrap-only.
  - `datakey` returns a wrapped high-entropy key (plaintext optional).
  - BYOK import via an RSA-OAEP 4096 wrapping key + AES-KWP.
  - Ciphertext format `vault:v<N>:...`.
  - Guidance: rotate AES-GCM keys before ~2^32 encryptions per version (NIST SP 800-38D).
  - — [Vault Transit](https://developer.hashicorp.com/vault/docs/secrets/transit)
- **Conflict: is `datakey` Enterprise-only?** The fetched summary of the HashiCorp page stated datakey generation is an Enterprise feature. Against that, OpenBao (the open-source fork) documents datakey generation in its transit engine, and Vault API docs list datakey among standard transit operations.
  - My reading is that datakey is available in OSS Vault/OpenBao, but this needs verification.
  - — [OpenBao transit](https://openbao.org/docs/secrets/transit/); [Vault Transit API](https://developer.hashicorp.com/vault/api-docs/v1.21.x/secret/transit)
- **OpenBao.** OpenBao Transit (docs v2.6.x) uses the same `vault:v1:` versioned ciphertext prefix and does not store data. — [OpenBao transit](https://openbao.org/docs/secrets/transit/)

### Inferences
- **Suggested GitDB design.** Per org, a Tink keyset (AES256-GCM for fields, plus an HMAC-SHA256 keyset or HKDF-derived index keys) encrypted by a KEK, stored in an `org_keys` table.
  - KEK options: a GitDB-wide KMS key, or a customer-managed KMS key for BYOK tenants.
  - At startup or first use, unwrap and cache in memory with TTL.
  - The repos.path hot path then costs one HMAC plus one AES-GCM decrypt, both microseconds in Go's `crypto/aes` (hardware AES-NI), with no KMS RPC. Not benchmarked here.
- **Tink's built-in rotation.** Tink keysets carry multiple keys with a primary and a key-ID ciphertext prefix. That gives "key version stored with ciphertext" for free; old keys decrypt, the primary encrypts. This is from general Tink design knowledge, not fetched in this session.
- **Prefer wrapping a per-tenant keyset over Tink's per-message KMSEnvelopeAEAD**, because the latter does a KMS RPC per decrypt, which is unacceptable on the git request path.

### Gaps
- No benchmark numbers for KMS latency, or for Go AES-GCM/HMAC throughput, were gathered.
- Tink Go KMS extension module names (tink-go-awskms, tink-go-gcpkms, tink-go-hcvault) were not confirmed in this session.
- The official Vault Go client (`github.com/hashicorp/vault/api` and the newer `vault-client-go`) was not reviewed.

## 5. Crypto-shredding: tenant deletion and GDPR erasure

### Takeaway
Encrypting each tenant's (or data subject's) data under a dedicated key and destroying that key renders ciphertext unreadable, including in PG WAL archives, base backups and replicas. Regulators such as the UK ICO accept "putting data beyond use" for backups. But it fails silently if plaintext exists anywhere else:
- blind indexes under a global key;
- logs;
- caches;
- search indexes;
- and, for GitDB, the git object store itself.

KMS key deletion is often delayed or reversible, so destruction must be final and verified.

### Cited Findings
- **Mechanism.** Encrypt each data subject's data with a dedicated key and destroy the key on erasure; ciphertext can remain in backups and replicas. — [Medium: Crypto shredding (B. Robinson)](https://medium.com/@brentrobinson5/crypto-shredding-how-it-can-solve-modern-data-retention-challenges-da874b01745b); [Wikipedia: Crypto-shredding](https://wikipedia.com/wiki/Crypto-shredding)
- **Regulator position on backups.** The UK ICO's core concern for backups is putting data "beyond use" when it cannot be immediately overwritten. Crypto-shredding is presented as a strong route to that, with the caveat to confirm your regulator's position. — [NHI crypto-shredding guide](https://nhimg.org/crypto-shredding-guide); [Redgate Simple Talk](https://red-gate.com/simple-talk/data-security-privacy-compliance/how-to-delete-personal-data-gdpr-ccpa-compliance)
  - These are secondary sources; the ICO primary text was not fetched.
- **Keys must be deleted securely too.** Physical key erasure depends on the storage medium, and any surviving key copy means data is recoverable and erasure is not met. — [NSF PAR paper on purging database backups](https://par.nsf.gov/servlets/purl/10310753); [NHI guide](https://nhimg.org/crypto-shredding-guide)
- **Cloud KMS deletion can be reversible.** Deleting only imported key material is temporary if it can be re-imported, and deletion is final only after the purge/retention window. — [NHI guide](https://nhimg.org/crypto-shredding-guide)
- **Plaintext copies defeat it silently.** Caches, search indexes, analytics exports and logs written before encryption can all hold plaintext. — [NHI guide](https://nhimg.org/crypto-shredding-guide)
- **Atlassian as a real-world case.** Customer-key revocation does not cover Confluence search data stored in Elasticsearch. That data is instead purged on revocation, showing that derived indexes need separate handling. — [Atlassian BYOK FAQ/search results](https://support.atlassian.com/security-and-access-policies/docs/byok-frequently-asked-questions)
- **Vault archiving.** `min_decryption_version` archives old versions, but versions can be restored by lowering it. That means rotation is not destruction; you must delete the key or key version. — [Vault Transit](https://developer.hashicorp.com/vault/docs/secrets/transit)

### Inferences
- **What tenant deletion via crypto-shredding requires in GitDB:**
  - (a) Every tenant-identifying field encrypted under the org DEK.
  - (b) Blind indexes keyed by a per-org index key derived from the org keyset. Otherwise index values under a global key remain linkable and, for low-entropy values, brute-forceable after deletion.
  - (c) No plaintext copies in application logs, OpenTelemetry spans, caches (e.g., a repo-path → repo-id cache), or the plaintext `org` slug if it is itself personal data.
  - (d) The wrapped DEK deleted from PG and from all PG backups. Backups contain the wrapped DEK, so destroying the KEK version (or a per-tenant KEK) is what actually shreds backups. That argues for a **per-tenant KEK**, or a per-tenant wrapping layer, rather than a single global KEK, if you want backup-proof erasure without rewriting backups.
  - (e) Git object data (packfiles, refs on disk) encrypted with the same tenant key or physically deleted. Otherwise shredding metadata alone leaves source code, ref names and author emails readable in git storage.
- **PG WAL and base backups** contain whatever was written. Encrypted columns stay encrypted there, but any plaintext column (e.g., refs.name, if left plaintext) persists until backup retention expires.
- **GDPR erasure for individuals** (vs whole tenants): a per-principal key for the PII table (name, email, OIDC subject) allows erasing one person without re-encrypting the org. Git commit author emails are embedded in immutable, content-addressed git objects and cannot be shredded without rewriting history. This is a fundamental limit; flag it to the report writer.

### Gaps
- No EDPB-level guidance on crypto-shredding was found; only ICO (via secondary sources). The EDPB position on whether encrypted data with a destroyed key counts as "erased" under Art. 17 remains unconfirmed.
- No primary source on PostgreSQL-specific behavior (WAL, pg_basebackup, replicas) with application-level encryption.

## 6. Key rotation patterns: versions in ciphertext, lazy re-encryption, rewrap

### Takeaway
Store a key identifier/version with every ciphertext (Vault's `vault:vN:`, Tink's key-ID prefix). Rotate by adding a new primary version. Re-encrypt lazily on read/write or via a background job. Rewrap only the DEKs (cheap) when rotating the KEK. Raise the minimum decryption version, or delete old versions, only after re-encryption completes. Blind-index key rotation is the expensive case, since it requires decrypting and rehashing every row.

### Cited Findings
- **Vault Transit versions.** Rotation adds a new version for new encryptions while old ciphertext remains decryptable. `rewrap` upgrades ciphertext to the latest version server-side without exposing plaintext. `min_decryption_version` retires old versions.
  - Frequent rotation can bloat the archive, so time-bounded named keys are suggested as an alternative.
  - Rotate AES-GCM keys before ~2^32 encryptions per version.
  - — [Vault Transit](https://developer.hashicorp.com/vault/docs/secrets/transit)
- **KEK rotation in Tink.** The KEK stays in the cloud KMS, where it can be rotated, deactivated or destroyed independently of data. — [Tink client-side encryption](https://developers.google.com/tink/client-side-encryption)
- **GitLab Dedicated** only supports AWS-generated key material (origin AWS_KMS, not imported) "due to key rotation requirements." — [GitLab Dedicated encryption](https://docs.gitlab.com/administration/dedicated/encryption/)
- **AWS beacon partitions** can be increased over time "without rewriting existing items," showing a forward-compatible index-evolution design. — [AWS DB-ESDK beacons](https://docs.aws.amazon.com/database-encryption-sdk/latest/devguide/beacons.html)

### Inferences
- **Rotation runbook for GitDB:**
  1. **KEK rotation** (KMS/Vault): rewrap each org's wrapped keyset. This is O(orgs) and does not touch field data.
  2. **DEK rotation** (per org): add a new primary key to the org keyset, then a background job decrypts and re-encrypts that org's rows. Tink's key-ID prefix means mixed-version rows work during migration.
  3. **Blind-index key rotation:** add a new index column, backfill (decrypt + HMAC), switch reads, drop the old column. Do this rarely.
- **Pin the tenant in associated data.** Include the org id (and table/column name) as AEAD associated data so ciphertext can't be swapped across tenants or columns. Tink's DAEAD page describes this "bind to context" use of associated data. — [Tink DAEAD](https://developers.google.com/tink/deterministic-aead)

### Gaps
- NIST SP 800-57 Part 1 cryptoperiod recommendations were not fetched. The report writer should not cite specific cryptoperiods from it without verification.

## 7. Real-world customer-managed keys in code hosting / SaaS

### Takeaway
Vendor BYOK/CMK offerings encrypt at the **storage/infrastructure layer** (RDS, EBS, S3, backups, search) or for **content** (issues, pages, attachments). They typically **exclude** identity and configuration metadata: user names, emails, project configuration, URLs and attachment file names. For DevOps data in Atlassian's case, commits, branches and pull requests are explicitly out of scope. None found encrypts git ref names or repo paths at the application-field level.

### Cited Findings
- **GitLab Dedicated BYOK** uses AWS KMS keys in the customer's account.
  - Covered services: Backup, EBS, RDS, S3 and Advanced Search. Keys need not be unique per service, and selective enablement is not supported.
  - BYOK must be enabled at onboarding and cannot be disabled.
  - Only the AWS_KMS key origin is allowed (no imported material).
  - TLS in transit is out of scope.
  - — [GitLab Dedicated encryption](https://docs.gitlab.com/administration/dedicated/encryption/)
- **GitLab's revocation claim.** A GitLab blog claims revoking the key means GitLab cannot access encrypted data. This is marketing; treat it with care. — [GitLab blog, Sep 2026](https://about.gitlab.com/blog/gitlab-dedicated-compliance/)
- **Atlassian BYOK → CMK.** BYOK enrollment has closed in favor of CMK, which uses AWS KMS. It is available only on new Cloud Enterprise sites. — [Atlassian BYOK/CMK search results](https://support.atlassian.com/security-and-access-policies/docs/what-is-cmk-encryption/)
- **Atlassian: what the customer key covers and what it excludes.**
  - In scope for Jira: attachments, comments, work-item/field content, search data, permissions config.
  - Out of scope for Jira: attachment file names, project configuration (workflows, field config, board config), app analytics, and connected DevOps data (commits, branches, PRs, builds, deployments).
  - Out of scope for Confluence: page/blog URLs and attachment metadata.
  - User account info (name, email, avatar) is not in scope.
  - Cached content is held up to 30 days.
  - — [Atlassian: Data managed with encryption](https://support.atlassian.com/security-and-access-policies/docs/data-managed-with-byok-encryption)
- **GitHub (GHE.com).** GitHub Enterprise Cloud with data residency (EU, Australia, US, Japan; on Azure) states that code is encrypted in transit and at rest. — [GitHub docs: data residency](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/about-github-enterprise-cloud-with-data-residency)
  - Git data has been encrypted at rest by default on GitHub.com since 2019. — [GitHub changelog 2019](https://github.blog/changelog/2019-05-22-git-data-encryption-at-rest/)

### Inferences
- **Industry practice.** Vendors protect metadata like repo paths and ref names with storage-level encryption (disk/RDS/S3 under a CMK) plus access control, not with field-level blind indexes.
- **Suggested design for GitDB.**
  - Use a per-tenant envelope key, with optional customer KEK, for sensitive free-form content: audit_log targets and ref_log jsonb details, PII and OIDC identities.
  - Keep routing keys (repos.path, refs.name) in plaintext or minimally blind-indexed.
  - Rely on PG/storage encryption with a tenant-scoped KEK for the rest.
- **Field-by-field sketch** (for the report writer to weigh):
  - **repos.path:** plaintext, or per-org blind index + AES-GCM. The hot path favors plaintext; shredding favors encrypted.
  - **refs.name:** plaintext. Glob/prefix rules plus git on-disk plaintext make encryption low-value.
  - **ref_log updates jsonb:** randomized AEAD under org DEK; pusher id kept as an opaque id.
  - **principals.name/email:** AEAD under org DEK (or a per-principal key for individual erasure), plus a blind index if login-by-name is needed.
  - **oidc_identities (issuer, subject):** a blind index on HMAC(issuer‖subject) for login lookup, plus AEAD of subject. Lookup happens before the tenant is known, so this index key is global or per-issuer, not per-org.
  - **credentials:** already SHA-256 of 256-bit random tokens. That is adequate as-is, since high-entropy input means a plain hash is not brute-forceable. HMAC adds little. SSH fingerprints are public-key derived and low-sensitivity.
  - **audit_log targets jsonb:** AEAD under org DEK. Note that audit logs may need to outlive tenant deletion for legal reasons, so consider a separate retention key.
  - **idp group names:** AEAD + blind index under org DEK. These are low-cardinality and skewed, so use a truncated index or no index (resolve in app).

### Gaps
- **GitHub CMK not found.** I could not find primary documentation for customer-managed keys on GitHub Enterprise Cloud with data residency (GHE.com), so it is unknown whether such a feature exists by late 2026 and what it covers. Searches of GitHub docs and the changelog returned nothing; the only "BYOK" hit was for GitHub Models (AI API keys), which is unrelated.
- Bitbucket Cloud's coverage under Atlassian CMK is not documented on the page fetched.
- GitLab Dedicated's handling of Gitaly (git repository storage) under BYOK was not confirmed beyond "EBS". Presumably the repositories sit on EBS volumes encrypted with the customer key, but that is unverified.
