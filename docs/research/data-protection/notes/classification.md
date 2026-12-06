# Data classification for multi-tenant source code hosting (input to GitDB scheme)

Research date: 2026-12-06. Sources marked **[fetched]** were read in full during this session. Sources marked **[search-only]** were seen only as search-result titles or snippets. Sources marked **[not re-verified]** are well-known primary texts that were cited from prior knowledge, not re-read this session; the report writer should treat those as lower confidence.

## 1. What data classes does a Git hosting/storage service hold, and which are most sensitive?

### Takeaway
A Git host holds three broad kinds of data. The first is customer content: source code, plus any secrets or PII embedded in it. The second is identity-linked metadata: author and committer name/email in every commit, repo and ref names, and pusher identity. The third is service and operational data: credentials, audit logs, telemetry, and billing. Platforms rank customer content (and the credentials that protect it) highest. In GitDB, repo names and commit author emails are both customer content and personal data, and they cannot be cleanly separated from the content-addressed objects.

### Cited Findings
- A commit object contains `tree`, `parent`(s), `author Name <email> timestamp tz`, `committer Name <email> timestamp tz`, and the message. Git computes the object ID as SHA-1 over `"<type> <size>\0" + content`, so the author and committer fields are inside the hashed bytes. [fetched] — [Pro Git, Git Internals – Git Objects](https://git-scm.com/book/en/v2/Git-Internals-Git-Objects)
- GitHub's data residency docs treat **"Repositories, including repository name and source code"** as customer content stored in-region. "Email addresses, usernames, names, and IP addresses" are listed separately as data identifying a person. Repo names are therefore explicitly customer content, not mere metadata. [fetched] — [GitHub: About storage of your data with data residency](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/about-storage-of-your-data-with-data-residency)
- GitHub's same page lists the data that **may leave the region**:
  - pseudonymous telemetry and logs ("integer user IDs or unsalted hashes");
  - billing, contact and license data;
  - support case notes;
  - Copilot data (by default);
  - secret-scanning validity-check data;
  - TLS certificate info sent to CAs and CT logs. Because of CT, a tenant subdomain name becomes public.

  This is a de facto "lower tier" of data. [fetched] — [GitHub data residency storage](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/about-storage-of-your-data-with-data-residency)
- Azure DevOps splits its data three ways, and that split drives "usage scenarios, geo-location requirements, access restrictions, and retention requirements":
  - **Customer data** ("what you upload");
  - **Organization data** (submitted at sign-up and administration);
  - **Microsoft data** (collected through operating the service).

  It notes that blob storage holds "potentially sensitive or private information, like the contents of source files". Azure SQL holds "project metadata, the versioned source-control history". [fetched; page updated 2026-11-03] — [Azure DevOps data protection overview](https://learn.microsoft.com/en-us/azure/devops/organizations/security/data-protection)
- GitHub's private-information removal policy (for content in public repos) treats some items as *not* private on their own: "Internal server names, IP addresses, and URLs", and "mere mentions of your company's identity, name, brand, domain name". To qualify for removal, content must create a specific security risk. Credentials and secrets are the canonical in-scope items. [fetched] — [GitHub Private Information Removal Policy](https://docs.github.com/en/site-policy/content-removal-policies/github-private-information-removal-policy)
- GitHub's guidance is that once sensitive data is pushed, it should be considered compromised. Credentials should be rotated. Support will only purge cached references where "the risk can't be mitigated by rotating affected credentials". Forks and clones retain the data. [search-only snippets of the docs page] — [GitHub: Removing sensitive data from a repository](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/removing-sensitive-data-from-a-repository)
- Credential storage practice at Azure DevOps (a model for GitDB's hashed tokens and SSH fingerprints):
  - PATs are stored only as an HMAC-SHA256 of the raw token, keyed with a 64-byte key held in Key Vault. The raw token is never stored.
  - SSH keys are stored as an HMAC-SHA256 of (org ID + public key).
  - OAuth JWTs are not stored at all. [fetched] — [Azure DevOps data protection](https://learn.microsoft.com/en-us/azure/devops/organizations/security/data-protection)

### Inferences
- GitDB data inventory by store:

  | Store | Data |
  |---|---|
  | NVMe (bare repos) | Object data: code, embedded secrets, author/committer PII, GPG/SSH signatures |
  | PostgreSQL | Ref names; repo paths (`org/project`); `ref_log` pusher identity; identity tables (OIDC iss/sub, which is PII); hashed tokens; SSH key fingerprints; audit log |
  | Object storage | Backup bundles (a full copy of object data); PG WAL (a full copy of all PG data, including identity and audit rows) |

- **Backups and WAL inherit the highest class of anything they contain.** This follows GitLab's rule that a system takes the highest classification of the data it stores (Section 2). Bundles and WAL are therefore Restricted/RED-equivalent, not "ops data".
- Ref and branch names (e.g. `customer-acme-migration`, `cve-2026-xxxx-fix`) and repo paths can leak customer names or embargoed vulnerabilities. Following GitHub's precedent, they should be treated as customer content, not as lower-tier metadata. This matters for logs and metrics: putting repo paths or ref names into Prometheus labels or plaintext logs moves customer content into a lower-tier system.
- The most sensitive items are:
  1. Plaintext credentials or secret material, both platform-held (signing keys, KMS keys, the HMAC pepper) and embedded in customer code.
  2. Customer source code and its metadata.
  3. Export-controlled or CUI repositories (a regulated sub-tier).
  4. Personal data (identity tables, author emails, IP addresses in audit logs).

### Gaps
- No platform publicly documents how it classifies **ref names** specifically. The inference above is by analogy to GitHub's treatment of repo names.
- Bitbucket Cloud/Atlassian, Gitea and Forgejo classification statements were not fetched in this session (budget). Atlassian's Trust Center would be the source.

## 2. How do real platforms classify and protect these data?

### Takeaway
GitLab publishes the most explicit scheme: four colour tiers, with customer data at RED. Other vendors mostly publish a customer/organization/provider split plus encryption-at-rest and residency statements. The common protections are:
- at-rest encryption, with optional customer-managed KMS keys (CodeCommit, GitLab Dedicated);
- in-region storage of customer content and PII, with lower-tier telemetry allowed out of region (GitHub GHE.com, Azure DevOps);
- JIT, logged operator access (Azure DevOps);
- hashed credentials (Azure DevOps).

### Cited Findings
**GitLab Data Classification Standard** [fetched via handbook source markdown; no date on the page] — [handbook page](https://handbook.gitlab.com/handbook/security/policies_and_standards/data-classification-standard/), [raw source](https://gitlab.com/gitlab-com/content-sites/handbook/-/raw/main/content/handbook/security/policies_and_standards/data-classification-standard.md)

| Tier | Definition | Examples | Handling |
|---|---|---|---|
| RED | "Restricted and must remain confidential" | **Customer's Data**: data created or uploaded by customers and labelled Private, Confidential or Internal, e.g. private projects and groups, confidential issues, internal comments. Sub-tiers **REGULATED-CUI** (NIST SP 800-171) and **REGULATED-FEDRAMP** (Moderate/High). Customer contact and billing data are excluded (they are ORANGE). | Access must be explicitly approved. No transmission from a RED source to other systems without Privacy and Security approval. Vendors need legal and factual analysis. Not shared with third parties except approved sub-processors or where legally required. |
| ORANGE | "Data subject to laws and regulation that should not be made generally available" | Personal Data, GitLab IP, non-public financials, customer contracts | Vendors holding Personal Data need a DPA |
| YELLOW | "Should not be made publicly available" | Internal comms, asset registers, runbooks. Team-member names, work emails and usernames are an explicit exception: YELLOW, not ORANGE. | — |
| GREEN | "Publicly shareable" | — | — |

Additional rules in the standard:
- Credentials (passwords, PATs, encryption keys, session cookies) **take the classification of the data they protect**.
- A data set containing any Personal Data is ORANGE as a whole. Public sourcing does not lower the class, and aggregation can raise it.
- A system takes the highest classification of any data it stores, transmits or processes.
- Labelling is encouraged, not required. Training is mandatory.
- Encryption and MFA requirements are not specified in the standard itself.
- Related: GitLab support guidance says RED logs must not be pasted into ORANGE systems such as Slack, and RED data is not allowed in the Data Platform. [search-only] — [GitLab Support: Handling data](https://handbook.gitlab.com/handbook/support/workflows/data_handling)

**GitHub (GHE.com / Enterprise Cloud with data residency)**
- Customers choose the region where code and data are stored. github.com is US by default. EU went GA on 2024-10-29 and US went GA on 2025-05-12. Each tenant gets a dedicated GHE.com subdomain. [search-only] — [GitHub data residency docs](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/about-github-enterprise-cloud-with-data-residency); [EU GA changelog](https://github.blog/changelog/2024-10-29-github-enterprise-cloud-data-residency-in-the-eu-is-generally-available/); [US GA changelog](https://github.blog/changelog/2025-05-12-github-enterprise-cloud-data-residency-in-the-us-is-generally-available/)
- GitHub states the residency product, built on Azure, protects code "in transit and at rest". A 2019 changelog announced Git data encryption at rest. [search-only] — [GitHub blog: GHE Cloud with data residency](https://github.blog/engineering/engineering-principles/github-enterprise-cloud-with-data-residency/); [2019-05-22 changelog](https://github.blog/changelog/2019-05-22-git-data-encryption-at-rest/)
- The residency storage page itself has no encryption-at-rest detail. GitHub "does not notify you when transfers occur" out of region. [fetched] — [GitHub data residency storage](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/about-storage-of-your-data-with-data-residency)

**GitLab Dedicated** [fetched] — [GitLab Dedicated docs](https://docs.gitlab.com/subscriptions/gitlab_dedicated/)
- Described as "a single-tenant SaaS solution that is: Fully isolated", deployed in the customer's chosen AWS region. AWS is the only provider.
- "Data is encrypted at rest and in transit". Customers can optionally bring their own AWS KMS key for data at rest.
- A separate "GitLab Dedicated for Government" offering exists. The docs page does not mention FedRAMP.

**AWS CodeCommit** [fetched] — [CodeCommit encryption](https://docs.aws.amazon.com/codecommit/latest/userguide/encryption.html)
- Repo data is encrypted at rest on push and decrypted on pull. Keys are either the AWS-managed `aws/codecommit` KMS key or a customer-managed symmetric KMS key in the same region.
- Git objects under 6 MB use AES-GCM-256. Objects from 6 MB to 2 GB use AES-CBC-256.
- The **KMS encryption context is the repository ID**, which binds ciphertext to the tenant/repo and is auditable via CloudTrail.
- The fetched page did not mention CodeCommit's 2024 closure to new customers. Its later re-opening was not verified; see Gaps.

**Azure DevOps** [fetched; updated 2026-11-03] — [data protection](https://learn.microsoft.com/en-us/azure/devops/organizations/security/data-protection)
- Encryption at rest: SQL via TDE (covering backups and transaction logs), and blobs via service-side encryption.
- Blobs have 3 copies in-region plus asynchronous geo-replication to a paired region in the same geography.
- Customer data is never moved outside the chosen geography (8 geographies). The exception is Brazil, which replicates to South Central US for DR.
- Backups are immutable and retained for 28 days. Deletion can take up to 70 days.
- Operator access is JIT with a separate approval system, and unapproved access raises alerts. Remote access requires 2FA. Operators use hardened admin workstations. Staff with customer-data access are background-checked.
- Certifications: ISO 27001:2022, ISO 27018, SOC 2 Type 2 (including the confidentiality criteria), C5, IRAP, HIPAA BAA.

### Inferences
- GitDB can adopt CodeCommit's pattern of binding encryption context to the repo/tenant ID for any object-store backup bundle: an envelope data key per repo, with the repo ID as AAD. A bundle restored to the wrong tenant would then fail to decrypt.
- Azure DevOps's 28-day immutable backups and 70-day deletion window are a disclosed precedent for erasure latency. GitDB should state an equivalent bound for backup bundles and WAL.
- GitLab's "credentials inherit the class of what they protect" rule means hashed tokens are lower risk than raw tokens. The HMAC key or pepper, however, is RED/Restricted.

### Gaps
- Atlassian (Bitbucket Cloud), Gitea and Forgejo were not researched this session.
- GitHub's public docs give no per-tenant key or tenant-isolation mechanism for GHE.com.
- CodeCommit's 2024 deprecation and later status were not verified.

## 3. What do the frameworks require (NIST SP 800-60 / FIPS 199, ISO/IEC 27001/27002, SOC 2, FedRAMP, CMMC/CUI)?

### Takeaway
None of these frameworks prescribes a specific tier scheme. ISO 27002 5.12/5.13 require that a scheme exist, that it is applied, and that labelling is defined. FIPS 199 rates impact (Low/Moderate/High) per security objective. FedRAMP's hard technical requirement relevant here is FIPS-validated cryptography (now FIPS 140-3) for data at rest and in transit. CUI (NIST SP 800-171 / CMMC) is a regulated sub-tier, as GitLab models it.

### Cited Findings
- FedRAMP SC-13's parameter is "FIPS-validated or NSA-approved cryptography". SC-13 applies to crypto used for SC-28(1) (at rest), SC-8(1) (in transit), CP-9(8) (backups), IA-5(1), AU-9(3) and others. [search-only snippets; third-party mirrors of the FedRAMP baseline] — [Cloudaware FedRAMP High SC-28](https://ce.prod.cloudaware.com/frameworks/fedramp-high-security-controls/sc/28/); [Cloudaware SC-13](https://ce.prod.cloudaware.com/frameworks/fedramp-low-security-controls/sc/13/)
- FedRAMP's Policy for Cryptographic Module Selection v1.1.0 was approved January 2025, per a vendor summary. An August 2024 FedRAMP post says FedRAMP enforces FIPS 140-3. FIPS 140-2 certificates move to historical status by September 2026, so new builds should target 140-3 modules. [search-only] — [FedRAMP Cryptographic Module Selection policy PDF](https://www.fedramp.gov/assets/resources/documents/FedRAMP_Policy_for_Cryptographic_Module_Selection_v1.1.0.pdf); [FedRAMP 2024-08-09 post](https://www.fedramp.gov/archive/2024-08-09-strengthening-the-use-of-cryptography-to-secure-federal-cloud-systems/); [FedRAMP Rev5 FIPS page](https://www.fedramp.gov/rev5/fips); [FedRAMP 2026 Cryptographic Module Use](https://www.fedramp.gov/2026/providers/rev5/c/cryptographic-module-use/)
- GitLab classifies REGULATED-CUI (per NIST SP 800-171) and REGULATED-FEDRAMP data as sub-tiers of RED. [fetched] — [GitLab Data Classification Standard source](https://gitlab.com/gitlab-com/content-sites/handbook/-/raw/main/content/handbook/security/policies_and_standards/data-classification-standard.md)
- Azure DevOps says its SOC audit "covers controls for data security, availability, processing integrity, and confidentiality". That is the Trust Services Criteria set, including Confidentiality. [fetched] — [Azure DevOps data protection](https://learn.microsoft.com/en-us/azure/devops/organizations/security/data-protection)
- FIPS 199 defines a security category as {confidentiality, integrity, availability}, each rated Low, Moderate or High. Moderate is "serious adverse effect" and High is "severe or catastrophic". The system is categorised by the high-water mark (per FIPS 200). [not re-verified] — [FIPS 199](https://csrc.nist.gov/pubs/fips/199/final); NIST SP 800-60 Vol. 1 Rev. 1 maps information types to provisional impact levels [not re-verified] — [SP 800-60](https://csrc.nist.gov/pubs/sp/800/60/v1/r1/final)
- ISO/IEC 27002:2022 controls [not re-verified; standard is paywalled]:
  - 5.12 *Classification of information*: classify according to confidentiality, integrity, availability and interested-party requirements.
  - 5.13 *Labelling of information*: develop and implement labelling procedures aligned with the scheme.
  - 5.10, 5.14, 8.24 (*Use of cryptography*) and 8.11 (*Data masking*) are adjacent controls.
- CMMC Level 2 maps to the 110 requirements of NIST SP 800-171 Rev. 2 for CUI. SP 800-171 3.13.11 requires FIPS-validated crypto when it protects CUI confidentiality. 3.13.16 requires protecting CUI at rest. [not re-verified] — [NIST SP 800-171r2](https://csrc.nist.gov/pubs/sp/800/171/r2/final)

### Inferences
- For GitDB, a single-region multi-tenant service, a pragmatic FIPS 199 categorisation is:

  | Objective | Rating | Why |
  |---|---|---|
  | Confidentiality | Moderate for general customer code; High where tenants hold CUI or ITAR data | — |
  | Integrity | High | Source code integrity is a supply-chain risk; tampered refs ship malware |
  | Availability | Moderate | — |

  The high-water mark is therefore High for integrity. Integrity of the `refs` and `ref_log` tables and of audit logs (AU-9) deserves equal weight with confidentiality.
- Go crypto: to claim FedRAMP or CUI readiness, GitDB would need FIPS 140-3 validated modules for TLS, at-rest encryption and backup encryption. Go 1.24+ ships a native FIPS 140-3 module (`GOFIPS140`); its CMVP validation status should be checked.
- Do not rely on SHA-1 object IDs as an integrity control. They are content addresses, not FIPS-approved integrity protection. Git's SHA-256 object format is the forward path.

### Gaps
- ISO 27002:2022 and FIPS 199 text were not fetched this session. They are paywalled or not re-read, and the wording above is from prior knowledge.
- The CMVP status of the Go Cryptographic Module was not checked.
- FedRAMP 20x specifics for code-hosting SaaS were not explored.

## 4. GDPR: how does the right to erasure interact with immutable git history and commit author emails?

### Takeaway
Commit IDs are hashes over bytes that include the author and committer name/email. Any pseudonymisation or erasure of those fields therefore rewrites the commit and every descendant. That breaks signatures, every clone, fork, PR reference and pinned SHA. In-place pseudonymisation that preserves hashes is not feasible. GitHub's historical position relies on legitimate interest ("integrity of the Git commit record") and on users choosing their own commit email (noreply addresses). Its current privacy statement offers deletion only "barring a few exceptions". Practical erasure for a storage service is:
- tenant-driven history rewrite plus GC;
- platform erasure of PII it controls outside objects (identity tables, ref_log pusher identity, audit logs past retention);
- bounded expiry in backups and WAL.

### Cited Findings
- Commit hashes cover author and committer fields: object ID = `SHA-1("commit <size>\0" + content)`, where content includes the `author` and `committer` lines. [fetched] — [Pro Git: Git Objects](https://git-scm.com/book/en/v2/Git-Internals-Git-Objects)
- GitHub's history-rewriting guidance:
  - Rewriting "will change the hashes of the commits that introduced the sensitive data and all commits that came after".
  - Forks keep the data, and owners must be coordinated with.
  - The tools are git-filter-repo or BFG, followed by a force-push.

  [search-only snippets] — [GitHub: Removing sensitive data](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/removing-sensitive-data-from-a-repository)
- In a 2018 git mailing-list thread, GitHub was quoted as saying it does not process commit history on the basis of consent. It relies on a legitimate business purpose, "to maintain the integrity of the Git commit record", and its privacy statement explains personal data in commit history cannot be deleted once recorded. GitHub pointed to users being able to set their own commit email to stay pseudonymous. Peter Backes disputed that a privacy statement justifies ignoring Art. 17. **This is a 2018 secondary quotation, so treat it as historical.** [search-only] — [git mailing list thread (lore.kernel.org)](https://lore.kernel.org/all/20180612191219.GA17935@helen.PLASMA.Xg8.DE/); [GDPR best practices thread](https://lore.kernel.org/all/5587534.o6tcmYBVvN@mfick-lnx/T/)
- The 2018 GitHub privacy statement offered erasure through a contact form only "of data we process on the basis of consent". [search-only] — [Wayback: GitHub privacy statement 2018-06](https://webcf.waybackmachine.org/web/20180611152123/https://github.com/site/privacy)
- GitHub's current General Privacy Statement (effective **2026-04-27**) does not mention commit history or noreply emails. It says deletion is available "barring a few exceptions", including where "we are required to retain data to comply with legal obligations". It also says GitHub "may retain certain data as necessary for legal obligations or for establishing, exercising, or defending legal claims". It lists "information related to your contributions to repositories" as Service Usage Information. [fetched] — [GitHub General Privacy Statement](https://docs.github.com/en/site-policy/privacy-policies/github-general-privacy-statement)
- GitLab's public issue on the "GDPR Right to be Forgotten" frames capturing name and email as "necessary in order to maintain the version control feature of Git". [search-only] — [gitlab-org/gitlab#20994](https://gitlab.com/gitlab-org/gitlab/-/work_items/20994)
- Research on GDPR/CCPA-era commit activity exists, as an academic secondary source. [search-only] — [arXiv 2505.22234](https://arxiv.org/html/2505.22234v1)
- GDPR Art. 17(3) exempts processing needed for (among others) the exercise of freedom of expression, compliance with a legal obligation, archiving in the public interest, and the establishment or defence of legal claims. [not re-verified] — [GDPR Art. 17 (EUR-Lex)](https://eur-lex.europa.eu/eli/reg/2016/679/oj)
- GitHub lets users set a `ID+username@users.noreply.github.com` commit email and block pushes that expose a private email. [not re-verified this session] — [GitHub: Setting your commit email address](https://docs.github.com/en/account-and-profile/setting-up-and-managing-your-personal-account-on-github/managing-email-preferences/setting-your-commit-email-address)

### Inferences
- **Pseudonymising author emails inside objects is infeasible without breaking hashes. This is confirmed by the object format.** Even `git replace` or mailmap only affect display: the original bytes remain in packfiles, bundles and every replica. `.mailmap` gives display-level remapping only.
- GitDB, as a storage layer, is most likely a **processor** for object content: the tenant org is the controller of commit metadata in its repos. It is a **controller or processor** for identity tables and audit logs, depending on contract.
- A defensible erasure model for GitDB:
  1. **Platform PII outside objects** must be erasable or pseudonymisable. That covers OIDC subject, email in identity tables, ref_log pusher identity and audit-log actor. One design: store a per-identity surrogate ID in ref_log and audit rows, and keep PII in one table that can be crypto-shredded or tombstoned.
  2. **In-object PII** is handled by tenant-initiated rewrite plus force-push, followed by **unreachable-object GC across all 3 replicas** within a stated SLA.
  3. **Backups and WAL** are aged out by retention. Alternatively, per-tenant data keys in bundles allow crypto-shredding of a whole tenant on offboarding. Per-person shredding inside bundles is not possible.
  4. Document that object IDs and signatures change on rewrite, and that forks and clones outside GitDB are out of scope. This mirrors GitHub's disclosure.
- GitDB should not let an audit log or ref_log keep raw email or IP addresses indefinitely. Set a retention period and justify it under legitimate interest (security logging).

### Gaps
- No EDPB guidance specific to version-control history was found. It was not searched in depth.
- GitHub's current official position on erasure of commit metadata (post-2018) was not found in primary docs. The 2026 privacy statement is silent on it.
- GitLab's current handbook statement on GDPR deletion was not fetched.

## 5. Export control: what do ITAR and EAR mean for hosted source code?

### Takeaway
Both the EAR and ITAR have a carve-out for cloud storage. Storing or sending unclassified controlled technology, software or technical data is "not an export" if it is all of:
- end-to-end encrypted;
- protected with FIPS 140-2 (or successor) modules, or equivalent (AES-128 minimum for ITAR);
- not decryptable by any third party, including the host;
- not stored in proscribed countries.

Server-side at-rest encryption where the provider holds the keys does **not** meet "end-to-end". GitHub explicitly says github.com is not designed for ITAR data and steers such users to self-hosted GHE Server. Source code (not object code) released to a foreign person is a deemed export under the EAR, which is why US-persons-only operator access is the typical control.

### Cited Findings
- **15 CFR 734.18(a)(5)**: sending, taking or storing "technology" or "software" is not an export if it is all of:
  - (i) unclassified;
  - (ii) secured using end-to-end encryption;
  - (iii) secured with modules compliant with FIPS 140-2 or successors, or "equally or more effective cryptographic means";
  - (iv) "not intentionally stored in a country listed in Country Group D:5".

  **734.18(b)**: end-to-end means data "is not in unencrypted form" between originator and recipient, and "the means of decryption are not provided to any third party". [fetched] — [15 CFR 734.18 (Cornell LII)](https://www.law.cornell.edu/cfr/text/15/734.18)
- **22 CFR 120.54(a)(5)** (ITAR): the same structure, with these conditions:
  - FIPS 140-2 or successors, or means at least comparable to AES-128 strength;
  - "Not intentionally sent to a person in or stored in a country proscribed in § 126.1";
  - "Not sent from a country proscribed in § 126.1".

  The end-to-end definition in 120.54(b)(1) allows endpoints at an "in-country security boundary". [fetched] — [22 CFR 120.54 (Cornell LII)](https://www.law.cornell.edu/cfr/text/22/120.54)
- GitHub on trade controls:
  - "GitHub.com has not been designed to host data subject to the ITAR" and cannot restrict repository access by country.
  - GitHub recommends GitHub Enterprise Server (self-hosted) for ITAR or export-controlled collaboration.
  - GHE and Copilot are ECCN 5D992.c.
  - Users are responsible for EAR and ITAR compliance of their content.
  - Access is blocked for SDNs and for sanctioned regions (Cuba, Iran, North Korea, Crimea, Donetsk, Luhansk; with OFAC licences for Iran and Cuba).

  [fetched] — [GitHub and Trade Controls](https://docs.github.com/en/site-policy/other-site-policies/github-and-trade-controls)
- A deemed export under the EAR is the release of technology or **source code (but not object code)** to a foreign person in the US. [search-only; university summaries of 15 CFR 734.13] — [Stony Brook EAR guide](https://www.stonybrook.edu/research-security/export-controls/reference_guides/ear.html); [UW guide on software export](https://www.washington.edu/research/wp-content/uploads/Guide-for-Export-of-Computers-Software-and-Associated-Data.pdf)
- GitLab's trade compliance page states that GitLab EE and related services are subject to the EAR. [search-only] — [GitLab Trade Compliance](https://handbook.gitlab.com/handbook/legal/trade-compliance/)
- Downstream redistributors of non-public modified open-source code must evaluate their own EAR compliance. [search-only] — [Linux Foundation: Understanding US export controls with open source](https://www.linuxfoundation.org/blog/2020/07/understanding-us-export-controls-with-open-source-projects/)

### Inferences
- GitDB's planned design does **not** satisfy the 734.18/120.54 end-to-end carve-out for ITAR or EAR-controlled tenants. Under that design the service decrypts, serves git protocol and holds keys. The two typical paths are:
  - **(a)** declare export-controlled data out of scope in the ToS, as GitHub does for github.com;
  - **(b)** offer a regulated tier with US-region-only storage (including object-store backups and WAL replicas), US-persons-only operators and support (no foreign-person access to plaintext or keys), FIPS 140-3 crypto, and per-tenant keys. GitLab Dedicated for Government is an example of this pattern.
- Single-region deployment helps residency. "Not intentionally stored in D:5 / §126.1 countries" also applies to backup buckets and any DR copies.
- Model this as a RESTRICTED-REGULATED sub-tier (ITAR, EAR-controlled, CUI), mirroring GitLab's REGULATED-CUI and REGULATED-FEDRAMP sub-tiers. A tenant-level flag would drive operator-access policy and storage placement.

### Gaps
- DDTC and BIS official FAQs on cloud (e.g. the BIS advisory opinions on cloud computing from 2009 and 2014) were not fetched. The eCFR site blocked automated access; Cornell LII was used instead.
- No vendor statement was found describing a "US persons only operator" control in published docs. This is common practice in GovCloud and FedRAMP High offerings, but it was not verified with a citation this session.

## 6. Recommended mapping of data classes to sensitivity levels for GitDB

### Takeaway
A four-tier scheme (Public / Internal / Confidential / Restricted), plus a Restricted-Regulated overlay, aligns with GitLab's GREEN/YELLOW/ORANGE/RED and with the Azure DevOps customer/organization/provider split. Customer repository content and all its metadata are Restricted. Backups and WAL inherit Restricted.

### Cited Findings
- Tier semantics and the "system = highest class it holds" and "credentials inherit protected-data class" rules come from GitLab. [fetched] — [GitLab Data Classification Standard](https://gitlab.com/gitlab-com/content-sites/handbook/-/raw/main/content/handbook/security/policies_and_standards/data-classification-standard.md)
- Repo name is customer content (in-region). Pseudonymous telemetry, billing and support data may leave the region. This comes from GitHub. [fetched] — [GitHub data residency storage](https://docs.github.com/en/enterprise-cloud@latest/admin/data-residency/about-storage-of-your-data-with-data-residency)
- The customer / organization / provider data split comes from Azure DevOps. [fetched] — [Azure DevOps data protection](https://learn.microsoft.com/en-us/azure/devops/organizations/security/data-protection)

### Inferences
Proposed mapping. This is synthesis, not a vendor's published table.

| Level (GitLab analogue) | GitDB data | Key controls (from the precedents above) |
|---|---|---|
| **Restricted-Regulated** (RED-REGULATED) | Repos of tenants flagged CUI, ITAR or EAR-controlled; their backups and WAL segments | US-only placement, including the backup bucket. US-persons-only operator access. FIPS 140-3 modules. Per-tenant CMK. The end-to-end carve-out is not met unless the tenant holds the keys. |
| **Restricted** (RED) | Git objects (code, embedded secrets, author/committer PII, signatures). Repo paths and ref names. `refs` and `ref_log` contents. Backup bundles. PG WAL and base backups. Platform secrets: KMS/root keys, the HMAC pepper for token hashes, TLS private keys, the OIDC client secret. | Encryption at rest with the repo/tenant ID as encryption context (CodeCommit pattern). JIT, approved and logged operator access (Azure DevOps). Never placed in metrics labels or plaintext logs. Backup retention bounded and disclosed. |
| **Confidential** (ORANGE) | Identity tables (OIDC iss/sub, emails, display names). Audit log (actor, IP, action, repo). Hashed PATs and SSH key fingerprints. Customer contact and billing data. Tenant contracts. | GDPR-erasable or pseudonymisable via a surrogate ID. Defined retention. Credentials stored only as HMAC hashes (Azure DevOps pattern). Audit-log integrity (AU-9). |
| **Internal** (YELLOW) | Pseudonymous telemetry (integer tenant/repo IDs, no names). Aggregate capacity metrics. Runbooks. Node topology and hostnames. | May leave the primary store and region if pseudonymous (GitHub precedent). Must use IDs, not `org/project` paths. |
| **Public** (GREEN) | Docs, the status page, public API schemas. Contents of repos the tenant made public (downgraded by the tenant's own choice). Tenant subdomain names, which become public via Certificate Transparency. | — |

Notes:
- Hashed tokens are Confidential rather than Restricted because, under GitLab's inheritance rule, a properly peppered HMAC hash does not grant access. The pepper itself is Restricted.
- Signatures (GPG/SSH) in commits contain key IDs and possibly email UIDs. They are personal data and stay in Restricted object data.
- Integrity is the main concern for refs, ref_log and audit (FIPS 199 integrity High), independent of the confidentiality tier.

### Gaps
- No vendor publishes a code-host-specific mapping table at this granularity. The table above is synthesis, and it should be validated against the tenant contract model (controller vs processor) and any FedRAMP target.
