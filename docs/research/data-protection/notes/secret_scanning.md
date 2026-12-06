# Push-time secret scanning and classification-driven controls (GitDB research notes)

Researched 2026-12-06. Sources are mostly primary vendor docs. Several GitHub doc URLs moved during 2025-2026 (old `/secret-scanning/introduction/...` paths now 404 or redirect into `/code-security/concepts/secret-security/...`). Fetch-budget limits meant some items are search-snippet level; these are flagged.

## 1. How GitHub, GitLab and Bitbucket do push-time secret scanning

### Takeaway
All three platforms scan only what is new in a push. GitHub and GitLab block the push in the pre-receive path, use a deliberately narrow set of high-confidence patterns, and **fail open** on timeouts or very large pushes. Both then scan again asynchronously after the push. Bitbucket Data Center only notifies; it does not block. Every platform records bypasses and skips as audit events.

### Cited Findings
**GitHub push protection**
- It checks four pattern types: partner patterns (provider-specific), generic patterns (private keys, connection strings; must be enabled at org or enterprise level), custom regex patterns (repo, org or enterprise level, with push protection toggled per pattern), and AI-detected generic secrets such as passwords (public preview, "subject to change"). Pushes over the command line, UI commits and file uploads get all four types. The REST API and the MCP server get no AI detection, and those paths are covered for public repos only. — [GitHub: About push protection](https://docs.github.com/en/code-security/concepts/secret-security/about-push-protection)
- Bypass by default: anyone with write access can bypass by choosing a reason, and the reason sets the alert state:
  - "used in tests" closes the alert as used in tests.
  - "false positive" closes it as a false positive.
  - "I'll fix it later" leaves the alert open.
  Every bypass writes an audit log event and emails owners, security managers and repo admins who watch the repo. — [GitHub: About push protection](https://docs.github.com/en/code-security/concepts/secret-security/about-push-protection)
- Delegated bypass is optional. Designated "bypass privileges" users can bypass and also approve other people's bypass requests. "Exempt" users push without being scanned at all. — [GitHub: About push protection](https://docs.github.com/en/code-security/concepts/secret-security/about-push-protection). (I could not fetch the delegated-bypass page itself, so request expiry and the review workflow are unconfirmed; see Gaps.)
- There are two push protection layers:
  - Repository push protection needs a GitHub Secret Protection license, is off by default, and can be enabled at repo, org or enterprise level.
  - User push protection is on by default on GitHub.com. It blocks secrets pushed to *public* repos and creates no alerts unless repo-level push protection is also on.
  — [GitHub: About push protection](https://docs.github.com/en/code-security/concepts/secret-security/about-push-protection)
- Documented limits:
  - Only "a maximum of five secrets at one time" is shown to the pusher.
  - A push containing "over 1,000 existing secrets" is not blocked.
  - Pushes "larger than 50 MB" to public repos are skipped.
  - On very large pushes the scan "may time out" and not block. GitHub still scans after the push and raises alerts.
  - A bypass request with no commit or path details means push protection "ran out of time" (large push or complex history).
  - Only "a subset of the most identifiable patterns" is blocked, and older token formats may not be supported.
  — [GitHub: Troubleshooting secret scanning](https://docs.github.com/en/code-security/secret-scanning/troubleshooting-secret-scanning-and-push-protection/troubleshooting-secret-scanning)
- Pattern pairs (an ID plus its secret) alert only if both are in the same file in the same repo. — [GitHub: Troubleshooting](https://docs.github.com/en/code-security/secret-scanning/troubleshooting-secret-scanning-and-push-protection/troubleshooting-secret-scanning)
- History (flagged as older info): push protection launched in 2022 with 69 high-confidence patterns. GitHub limited it to token types that can be detected accurately so that it would not disrupt development. — [GitHub blog 2022](https://github.blog/news-insights/product-news/push-protection-github-advanced-security/) (search snippet)
- Validity checks:
  - GitHub sends the detected secret to the issuer and tests it against that provider's APIs, periodically and on demand ("Verify secret" button). Statuses are active, inactive or unknown.
  - Partner validity checks are enabled per repo or through an org or enterprise security configuration.
  - Not available for GHE.com data-residency enterprises.
  - Extended metadata checks auto-enable on GHES for repos with validity checks from 2026-02-18.
  — [GitHub: Validity checks](https://docs.github.com/en/code-security/concepts/secret-security/validity-checks), [Evaluating alerts](https://docs.github.com/en/code-security/tutorials/remediate-leaked-secrets/evaluating-alerts) (search snippets)
- False-positive reduction: GitHub reports a 75.76% reduction in customer-confirmed false positives from LLM-based verification of generic findings. — [GitHub engineering blog](https://github.blog/engineering/platform-security/making-secret-scanning-more-trustworthy-reducing-false-positives-at-scale/) (search snippet)

**GitLab secret push protection** (Ultimate tier; GitLab.com, Self-Managed and Dedicated)
- It runs "in the pre-receive hook" and blocks by default. The block message gives the commit ID, file, line and secret type. — [GitLab docs](https://docs.gitlab.com/user/application_security/secret_detection/secret_push_protection/)
- What it scans:
  - Since 17.11, only the diffs of pushed commits.
  - Coverage includes HTTP(S) and SSH pushes plus commits made in GitLab itself: Web IDE, commits API, cherry-pick, rebase, conflict resolution and emailed patches.
  - It uses only high-confidence patterns.
  — [GitLab docs](https://docs.gitlab.com/user/application_security/secret_detection/secret_push_protection/)
- Hard limits:
  - Files or diff patches larger than 1 MiB are not scanned.
  - The whole scan is **skipped** if a push changes more than 3,150 paths or 350,000 lines (counted after exclusions).
  - On scan timeout the push is **accepted** and an audit event is logged.
  - Not scanned: binaries, renames, moves or deletes with no content change, duplicate-content files, the initial push that created the repo, and PATs with custom prefixes.
  — [GitLab docs](https://docs.gitlab.com/user/application_security/secret_detection/secret_push_protection/)
- Skipping:
  - Git CLI: push option `secret_push_protection.skip_all`.
  - Other clients: `[skip secret push protection]` in the commit message.
  - Pipeline secret detection still scans afterwards if it is enabled.
  - Audit events record the skip method, user, time, project, target branch (17.4+) and skipped commits (17.9+).
  - Size-limit skips, blocks, timeouts and errors are also audited.
  — [GitLab docs](https://docs.gitlab.com/user/application_security/secret_detection/secret_push_protection/)
- GitLab also runs validity checks with an Active, Inactive or Unknown model that calls partner APIs. — [GitLab handbook: validity check FAQ](https://handbook.gitlab.com/handbook/engineering/development/sec/security-factory/secret-detection/runbooks/secret-detection-validity-check-faqs/) (search snippet)

**Bitbucket**
- Bitbucket Data Center 10.4 scans "only new commits... as soon as they're pushed" and **notifies**. The docs do not describe blocking.
- Custom rules can be set at system, project or repo level, using a line regex, a path regex, or both. Allowlists take precedence over rules. Repos can be exempted, and all personal repos can be exempted globally. Forks don't inherit rules from their parent.
- Notifications go by email to the commit author, the committer and the pusher, at up to 100 secrets per email. Findings also go to the audit log as JSON records.
- Tunables:
  - `secretscanning.scan.commit.limit` = 10,000 commits per push
  - `secretscanning.scan.batch.size` = 200 commits per batch
  - `secretscanning.scan.timeout` = 1,000 ms to stream each commit's diff
  - `secretscanning.max.threads` = number of CPU cores
- Enabled by default.
— [Atlassian: Bitbucket DC 10.4 secret scanning](https://confluence.atlassian.com/bitbucketserver104/secret-scanning-1822591927.html)
- Bitbucket Cloud: I found no native push-blocking secret scanner. Atlassian points to Pipelines "Pipes" for secret scanning, which is CI-time, not push-time. — [Atlassian blog](https://www.atlassian.com/blog/bitbucket/code-security-cloud) (search snippet; the old support.atlassian.com Cloud page returned 404)

### Inferences
- The industry pattern is: block on a narrow, high-precision rule set; fail open on size or time; then do a full asynchronous scan with alerts afterwards. GitDB's 30 s hook timeout and 2 GiB pushes make fail-open-plus-async-rescan the realistic default for the normal tier.
- A fail-*closed* mode should be reserved for "restricted" repos, where a slow push is acceptable. That fits the classification model in section 5.
- GitLab's caps (1 MiB per file, 3,150 paths, 350k lines) and Bitbucket's caps (10k commits, 1 s per commit diff) are concrete starting values GitDB can copy as configurable limits.
- GitLab's `secret_push_protection.skip_all` shows that push options are an accepted bypass channel. GitDB already has push options, so a bypass option carrying a reason maps directly onto them.

### Gaps
- GitHub does not publish its push-protection timeout or a push-size threshold for private repos. Only the 50 MB public-repo skip is documented.
- I could not fetch GitHub's delegated-bypass page (URL 404). Request expiry, the reviewer workflow and notification details are unverified. From memory, unverified: requests expire after 7 days.
- I found no current count of GitHub partner patterns that support push protection; the 69 figure is from 2022.
- I found no primary engineering post with GitHub or GitLab push-scan latency or throughput numbers.

## 2. Open-source scanners usable from Go, and scanning only new objects

### Takeaway
Gitleaks (MIT, Go) is now feature-complete and receives security fixes only. Its authors moved to **Betterleaks** (MIT, Go, embeddable SDK), which reports about 30x Gitleaks' filesystem throughput (around 1.1-1.5 GB/s). TruffleHog (Go) is AGPL-3.0, says its public API is not stable, and by default verifies secrets by calling the provider. That is an egress and legal problem if done from a storage node inside the push path. For GitDB the best fit is to embed Betterleaks or Gitleaks rules as a library and feed it only the new blobs from the quarantine.

### Cited Findings
- **Gitleaks**
  - Go, MIT.
  - Modes: `git` (runs `git log -p`, takes ranges through `--log-opts="commitA..commitB"`), `dir` and `stdin`.
  - TOML config: `[[rules]]` with `id`, `regex`, `secretGroup`, `entropy`, `path`, `keywords` pre-filter and `tags`. Allowlists (by commit, path, regex or stopword) can be per rule or global. `[extend]` inherits the default config, and `disabledRules` turns rules off. Composite rules with `withinLines` and `withinColumns` are experimental.
  - Baselines: `--baseline-path` suppresses known findings. An inline `gitleaks:allow` comment suppresses a line, and `--ignore-gitleaks-allow` disables that.
  - Limits: `--max-target-megabytes`, `--timeout`. Decoding and archive scanning are off by default.
  - Uses Go's RE2 regex, so no lookaheads.
  - Status: "feature complete", future releases are security patches only, and the maintainer has moved to Betterleaks.
  — [gitleaks README](https://github.com/gitleaks/gitleaks)
- **Betterleaks**
  - Built by the Gitleaks team, including its original author. Go, MIT, with experimental C, Rust and Node bindings.
  - Go SDK `github.com/betterleaks/betterleaks/v2`: scanners are silent by default and reusable across scans.
  - Self-reported benchmarks against Gitleaks v8.30.1 on an Apple M5 with RE2:
    - Filesystem: about 30x Gitleaks' throughput, at 1,158 MB/s on the benchmark directory and 1,460 MB/s on a GitLab checkout.
    - Git history: GitLab repo 315.94 s with Gitleaks vs 41.42 s with Betterleaks; Rails 14.42 s vs 2.38 s.
  - Optional validation: async HTTP checks written in Expr run with `-v`. `-a` resolves identity and scope. Revocation is explicit only and is never triggered by a scan.
  - v2 is still a release candidate; v1 is maintained on a separate branch.
  — [betterleaks README](https://github.com/betterleaks/betterleaks)
- **TruffleHog v3**
  - Go rewrite, AGPL-3.0 since v3.0, contributions need a CLA.
  - Classifies "over 800 secret types" and has "over 700 credential detectors" with active verification. Verification makes network calls to the provider (for example, AWS `GetCallerIdentity`).
  - Result statuses: verified, unverified, unknown (network or API error). `--no-verification` turns verification off, and `--results=` filters by status.
  - Git range scans use `--since-commit` and `--branch`. `--fail` exits with code 183.
  - Default concurrency is 12 workers.
  - "No guarantees can be made on the stability of the public APIs."
  - Pre-commit hooks and CI are documented; pre-receive is not.
  — [trufflehog README](https://github.com/trufflesecurity/trufflehog)
- **Git quarantine semantics**
  - Received objects sit in a temporary "quarantine" directory under `$GIT_DIR/objects`, and are migrated only after pre-receive succeeds. A failed push leaves no data on disk.
  - Objects that the hook creates also land in the quarantine.
  - The hook must not update refs to quarantined objects; such ref updates are auto-rejected.
  — [git-receive-pack docs](https://git-scm.com/docs/git-receive-pack)
  - `GIT_QUARANTINE_PATH` and `GIT_PUSH_OPTION_*` were *not* on that page. They are documented in githooks(5); not verified in this session.
- **detect-secrets** (Yelp, Python): no source fetched this session. See Gaps.

### Inferences
- **New-object enumeration for GitDB.** The hook runner can point `GIT_OBJECT_DIRECTORY` at the quarantine, with `GIT_ALTERNATE_OBJECT_DIRECTORIES` set to the main store, and run:
  - `git rev-list --objects <new-tips> --not <existing ref tips from PG>` to list new commits and blobs
  - `git cat-file --batch-check` to filter to blobs under a size cap
  - `git cat-file --batch` to stream the blob contents into an in-process scanner.

  Scanning blobs rather than `git log -p` diffs avoids diff cost. Each unique blob is scanned once, because the object ID deduplicates it. Commit and line attribution can be recovered only for blobs that produce hits. GitLab's "duplicate-content files are not scanned" rule is consistent with this blob-dedup approach.
- **Throughput against the 30 s budget.** Taking the vendor's self-reported figures at face value, 2 GiB at about 1.1 GB/s is roughly 2 s of regex time with Betterleaks. At Gitleaks' rate (about 1/30 of that, around 40 MB/s) it is about 50 s, which would exceed 30 s. Real packs compress well, though. What matters is new *uncompressed* blob bytes after the size cap, plus zlib inflate time. GitDB should benchmark on its own hardware.
- **Library choice.** Embed the Betterleaks or Gitleaks rule engine as a Go library in-process on the hook runner; the MIT licence is compatible. Avoid TruffleHog as a linked library because of AGPL and its unstable API. Its detector rule ideas can be reused only as data.
- **Verification from the server is risky.** It sends customer secrets to third-party endpoints from storage nodes. That needs egress allowlists, adds latency and failure modes inside a 30 s hook, can trip provider alarms, and leaks the fact that a secret exists. GitHub and GitLab both do validity checks asynchronously, after the alert exists, not in the block path. GitDB should do the same: block on pattern match, then verify in a separate egress-controlled worker.

### Gaps
- I found no independent (non-vendor) throughput benchmarks for gitleaks, betterleaks or trufflehog on server hardware.
- detect-secrets was not researched (Python; less relevant for an in-process Go scanner).
- I did not confirm whether Betterleaks v2 has reached a stable release as of December 2026.

## 3. False positives, bypass workflows, auditing, notification and historical secrets

### Takeaway
Every platform handles false positives three ways: block only on high-precision patterns, let the pusher give a structured reason (which then sets the alert state), and audit and notify on every bypass or skip. Secrets already in history are never blocked at push time. They are handled by asynchronous full scans plus alerts, and by baselines or allowlists so they don't re-block.

### Cited Findings
- GitHub maps each bypass reason (tests, false positive, fix later) to an alert state. It writes an audit event for each bypass and emails watchers who are owners, security managers or admins. Delegated bypass turns self-service bypass into a request that designated reviewers approve. — [GitHub: About push protection](https://docs.github.com/en/code-security/concepts/secret-security/about-push-protection)
- GitHub's push protection does not block pushes containing more than 1,000 *existing* secrets, so historical secrets don't re-block. — [GitHub troubleshooting](https://docs.github.com/en/code-security/secret-scanning/troubleshooting-secret-scanning-and-push-protection/troubleshooting-secret-scanning)
- GitLab audits:
  - every skip (method, user, time, project, branch, commits)
  - size-limit skips, blocks, timeouts and errors.
  Secrets already in files but outside the diff are not detected. — [GitLab docs](https://docs.gitlab.com/user/application_security/secret_detection/secret_push_protection/)
- Bitbucket DC emails the author, committer and pusher, and writes "Secret detected" audit events. Allowlists override rules. — [Atlassian](https://confluence.atlassian.com/bitbucketserver104/secret-scanning-1822591927.html)
- Gitleaks suppresses noise with baselines (`--baseline-path`), inline `gitleaks:allow`, allowlists and stopwords. — [gitleaks](https://github.com/gitleaks/gitleaks)
- GitHub cut customer-confirmed false positives by 75.76% with LLM verification of generic findings. — [GitHub blog](https://github.blog/engineering/platform-security/making-secret-scanning-more-trustworthy-reducing-false-positives-at-scale/) (snippet)

### Inferences
- **GitDB bypass design.**
  - Push option `gitdb.secret-bypass=<reason>`, where reason is one of tests, false_positive or fix_later.
  - The hook records the bypass (pusher, repo, ref, commit and blob IDs, rule ID, reason) in PostgreSQL in the same transaction as the ref commit, so a bypass can never be lost.
  - Repo owners are notified asynchronously.
  - On restricted repos, a reason alone is not enough. The push needs a pre-approved bypass token from a delegated reviewer, for example a short-lived request ID passed as a push option.
- **Never store or log the secret itself.** Store a hash or fingerprint plus its location. Bitbucket's per-email cap and GitHub's 5-shown cap suggest capping how many findings are shown to the pusher.
- **History.** Run a backfill scan once when scanning is first enabled on a repo or when rules change, and save the result as the repo's baseline.

### Gaps
- I found no primary data on real-world bypass rates or false-positive rates at push time for any platform.

## 4. PII and export-control scanning

### Takeaway
No major git host ships built-in PII or export-control detection at push time. GitLab offers custom Secret Detection rulesets that users can point at PII and warns about false positives. Third-party DLP products (Nightfall, Piiano, Private AI) cover the space. Evidence suggests regex PII rules are noisy, so they are better used as alert-only (non-blocking) or opt-in for restricted repos.

### Cited Findings
- GitLab's guidance on PII is to write custom Secret Detection rulesets for PII patterns and to test them against sample data to avoid false positives. — [GitLab blog, Apr 2025](https://about.gitlab.com/blog/enhance-data-security-with-custom-pii-detection-rulesets) (search snippet)
- GitHub push protection deliberately blocks only the "most identifiable" patterns because they have the lowest false-positive rates. — [GitHub troubleshooting](https://docs.github.com/en/code-security/secret-scanning/troubleshooting-secret-scanning-and-push-protection/troubleshooting-secret-scanning)
- Third-party tools exist:
  - Nightfall GitHub DLP ([Nightfall](https://www.nightfall.ai/integrations/github-dlp), marketing page; no false-positive data found)
  - Piiano Flows, which scans code for sensitive-data flows ([The New Stack](https://thenewstack.io/piiano-flows-scans-for-sensitive-data-leaks-in-git-code/))
  - Private AI pre-commit hook ([GitHub](https://github.com/privateai/pai-pre-commit-hook/blob/dev/README.md))

### Inferences
- **For GitDB.** Allow custom rules tagged by category (`secret`, `pii`, `export-control`) with a per-category action (block, alert or off), set per repo classification.
- **Export-control markers** are a better fit for this than general PII. Examples: "ITAR", "EAR99", "ECCN", or a corporate "CONFIDENTIAL – EXPORT CONTROLLED" banner. They are low-entropy literal strings with few false positives. Blocking them could be on by default only for restricted repos.

### Gaps
- I found no platform with built-in export-control marker scanning, and no quantitative PII false-positive data for code repositories.

## 5. How platforms tie controls to repo classification

### Takeaway
GitHub uses org- or enterprise-defined **custom properties** (typed metadata, can be required, can be synced from external systems) as selectors. Rulesets, including push rules, target repos dynamically by property, and **security configurations** bundle scanner enablement per repo group. GitLab uses **compliance framework** labels that scope security policies and enforce requirements and controls. Both support a test-before-enforce mode. A "classification" property is the selector, and policies attach to the selector rather than to individual repos.

### Cited Findings
- GitHub custom properties:
  - Types: string, single-select, multi-select and boolean. Names and values are limited to 75 characters.
  - Properties can be *required*, with defaults, and can require an explicit value at repo creation or transfer.
  - You can choose whether repo actors may set a value. External-system sync is in public preview.
  - Their purpose is "to target repositories with rulesets."
  — [GitHub: custom properties](https://docs.github.com/en/organizations/managing-organization-settings/managing-custom-properties-for-repositories-in-your-organization)
- Enterprise and org rulesets target "all repositories or a dynamic list by custom property". Query-based filters (changelog June 2025) match current *and future* repos by custom or system properties. Evaluate mode monitors violations in "Rule Insights" without enforcing them. — [GitHub Enterprise: code governance policies](https://docs.github.com/en/enterprise-cloud@latest/admin/enforcing-policies/enforcing-policies-for-your-enterprise/enforcing-policies-for-code-governance), [Changelog: filter-based targeting](https://github.blog/changelog/2025-06-24-filter-based-ruleset-targeting) (search snippets)
- Push rules (available in rulesets):
  - Restrict file paths (fnmatch, up to 200 entries)
  - Restrict path length
  - Restrict file extensions (up to 200)
  - Restrict file size
  Push-ruleset bypass applies across the entire fork network, and only bypassers on the root repo can bypass for forks. — [GitHub: available rules](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets)
- GitHub custom security configurations:
  - Collections of scanner settings (including secret scanning and push protection), one per repo group "based on visibility, risk, and impact".
  - Can be the default for new repos by visibility, and can be *enforced*.
  - Enforcement can break in some cases (for example, Actions disabled).
  — [GitHub: custom security configurations](https://docs.github.com/en/code-security/how-tos/secure-at-scale/configure-organization-security/establish-complete-coverage/create-custom-configuration) (search snippet)
- GitLab compliance frameworks:
  - Labels defined on top-level groups. Up to 20 per project.
  - A default framework applies to new and imported projects (not existing ones).
  - On Ultimate they can enforce security policies and compliance pipelines.
  - Requirements hold up to 5 controls. Controls are GitLab-evaluated or external (via the External Controls API).
  - Templates include CIS, FedRAMP, ISO 27001:2022, NIST, PCI DSS and SOC 2.
  - Managing frameworks needs Owner, Security Manager, or the custom permission `admin_compliance_framework`.
  — [GitLab: compliance frameworks](https://docs.gitlab.com/user/compliance/compliance_frameworks/)
- Data residency changes what features exist: GitHub validity checks are not available for GHE.com data-residency enterprises. — [GitHub: validity checks](https://docs.github.com/en/code-security/concepts/secret-security/validity-checks) (snippet)

### Inferences
- **GitDB model.**
  - A required, admin-only `classification` property per repo (public, internal, confidential, restricted), stored in PostgreSQL. Repo actors cannot change it, mirroring GitHub's "allow repository actors to set" toggle.
  - Policy bundles, like security configurations or rulesets, select on it, with an evaluate (dry-run) mode that logs would-be violations.
- **Candidate controls for "restricted" repos:**
  - mandatory push protection that fails closed on timeout
  - bypass only through delegated approval
  - PII and export-control rules set to block
  - no forks (or forks must inherit the classification)
  - no public visibility
  - IP or network allowlist at the router
  - every push and bypass streamed to audit
  - pinned storage-node placement for data residency
  - no outbound validity checks
- **Classify tightening vs loosening.** Changing a repo's classification should itself be an audited, privileged event. Downgrades should need two-person approval.

### Gaps
- This session did not fetch primary docs for GitHub IP allow lists, fork policies, enterprise audit-log streaming or data residency (GHE.com), or for how GitLab security policies (scan execution, approval, pipeline execution) are scoped to frameworks. These are known platform features, but their exact behaviour and limits are unverified here.
- I found no confirmation that GitHub security configurations can target repos by custom property directly. The sources only show manual or filtered application and visibility-based defaults; rulesets are the property-targeted mechanism.
