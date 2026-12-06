# PostgreSQL Row-Level Security (RLS) as defense-in-depth tenant isolation for GitDB

Scope: PostgreSQL 16+ behaviour; GitDB context is a Patroni cluster with a synchronous standby, a stateless Go router (pgx/v5 pool, no PgBouncer), storage nodes, a cross-tenant reconciler and an admin API. Tenants are orgs (`repos.org_id`). Researched 2026-12-06.

## 1. How RLS works in practice for multi-tenant SaaS (tenant GUC per transaction, pools, leaked settings)

### Takeaway
The standard pattern is to put a tenant column on each table and give it a policy like `org_id = NULLIF(current_setting('app.org_id', true), '')::uuid`. The app sets that value per transaction with `set_config(..., true)` (the same as `SET LOCAL`), so it resets at COMMIT or ROLLBACK and cannot leak to the next borrower of a pooled connection. Session-level `SET` is the classic leak vector with pgx pools and PgBouncer.

### Cited Findings
- **Defaults once RLS is on.** All normal row access must be allowed by a policy. With no policy, the table is "default-deny" and no rows are visible or modifiable. `TRUNCATE` and `REFERENCES` are not subject to row security — [PG16 docs: Row Security Policies](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)
- **USING vs WITH CHECK.** `USING` decides which existing rows are visible or actionable. `WITH CHECK` decides which new or modified rows are allowed. A policy with only `USING` implicitly uses the same expression as its `WITH CHECK` — [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)
- **Combining policies.** Permissive policies, the default, are OR-ed together. `AS RESTRICTIVE` policies are AND-ed with them — [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html). Bytebase lists "permissive policy OR-ing" widening access as a footgun and recommends restrictive policies for mandatory conditions — [Bytebase: Common Postgres RLS footguns](https://www.bytebase.com/blog/postgres-row-level-security-footguns/)
- **Crunchy Data's recommended pattern for apps** (Craig Kerstiens, Apr 2024):
  - A policy scoped `TO application` with `USING (org_id = NULLIF(current_setting('rls.org_id', TRUE), '')::uuid)`; `current_setting(..., true)` returns NULL or empty instead of erroring when unset.
  - A database user per tenant is rejected because it conflicts with connection pooling and management tooling.
  - The post sets the value with plain `SET`, has no benchmarks, and does not discuss pooling leaks, FORCE or `WITH CHECK`.
  - [Crunchy Data: Row Level Security for Tenants in Postgres](https://www.crunchydata.com/blog/row-level-security-for-tenants-in-postgres)
- **Svix production pattern** (Rust/Axum):
  - A `current_account()` helper reads the request setting and returns `-1` when unset, so it fails safe.
  - Policies are `FOR ALL TO PUBLIC` with `account_id = current_account()`, and RLS is ENABLEd and FORCEd.
  - `set_config('current_request.account_id', ..., true)` runs at the start of every DB transaction. It is transaction-local, so poolers such as PgBouncer or ProxySQL cannot carry context between auth contexts.
  - A `SecureTransaction` extractor hands handlers a transaction that is already bound. Using a plain connection by mistake returns no customer data rather than leaking it.
  - [Svix: Row level security as defense in depth](https://www.svix.com/blog/row-level-security-defense-in-depth/)
- **Leak vector (practitioner reports).**
  - A plain `SET` survives on the pooled connection and leaks one tenant's context into the next request.
  - Passing `false` as `set_config`'s third argument under PgBouncer transaction mode leaks context to the next client.
  - Background workers often reuse a pooled connection and forget to set tenant context.
  - These are anecdotal blog accounts, consistent with documented GUC semantics: [DEV: two traps that silently disable your policies](https://dev.to/wenceslaudev/postgres-rls-multi-tenancy-two-traps-that-silently-disable-your-policies-5gn8), [DEV: why tenant context must be scoped per transaction](https://dev.to/m_zinger_2fc60eb3f3897908/why-tenant-context-must-be-scoped-per-transaction-3aop), [Encore: Postgres RLS multi-tenant (Nov 2026)](https://encore.dev/articles/postgres-row-level-security-multi-tenant)
- **`SET LOCAL` lifetime.** Its effect lasts only until the end of the current transaction. Outside a transaction block it issues a warning and has no effect — [PG16 docs: SET](https://www.postgresql.org/docs/16/sql-set.html)
- **pgx/v5 pool hooks.**
  - `AfterRelease` runs before a connection returns to the pool; returning false destroys the connection.
  - `BeforeAcquire` is deprecated in favour of `PrepareConn`.
  - One Stack Overflow pattern sets a member id in `BeforeAcquire` and clears it in `AfterRelease`. That clean-up is only as reliable as the release-time Exec succeeding.
  - [pgxpool godoc](https://godocs.io/github.com/jackc/pgx/v5/pgxpool), [SO: pgxpool and multi-tenancy BeforeAcquire/AfterRelease](https://kiwix.lema.org/stackoverflow.com_en_all_2023-11/questions/74581814/pgxpool-and-multi-tenancy-beforeacquire-afteracquire)
- **PgBouncer.** It hides client identity, so the workaround is `SET LOCAL` per transaction. This works in session or transaction pool mode but not in statement mode — [PlanetScale: RLS sounds great until it isn't (Apr 30 2026)](https://planetscale.com/blog/rls-sounds-great-until-it-isnt)
- **Nile.** It builds tenant awareness into its Postgres: a `tenant_id uuid` column plus a `nile.tenant_id` session parameter or the SDK. It markets this as isolation without hand-written RLS policies — [Nile: Tenant isolation](https://thenile.dev/docs/tenant-isolation), [Nile blog: Shipping multi-tenant SaaS using Postgres RLS](https://thenile.dev/blog/multi-tenant-rls)

### Inferences
- **The leak-safe design for GitDB's router.** Every tenant-scoped DB interaction is already a transaction, including the ref compare-and-swap (CAS) and the commit-time write re-check. Make the first statement `SELECT set_config('gitdb.org_id', $1, true), set_config('gitdb.principal_id', $2, true)` and never use session-level `SET`. A pgx `tx.Commit`/`Rollback` clears the setting. If a context cancel or network error leaves the transaction in an unknown state, pgx closes the connection rather than returning it, so no stale state is reused.
- **Single-statement reads.** Autocommit reads outside an explicit transaction would have no tenant set. With a fail-closed policy (NULL compares false), they return zero rows rather than leaking. That is the desirable failure mode, but it will show up as "silent empty results" bugs. Wrapping reads in `pgx.BeginFunc` or a `SecureTx` helper, as Svix does, avoids it.
- **Optional clean-up.** Since GitDB has no PgBouncer, an `AfterRelease` hook running `RESET ALL` or `DISCARD ALL` adds belt-and-braces protection at the cost of one round trip per release. It is not required if only transaction-local settings are used.
- **Custom GUCs are not authentication.** Any SQL the router role can run can call `set_config('gitdb.org_id', ...)`. RLS with a GUC therefore protects against forgotten WHERE clauses and logic bugs, not against arbitrary SQL injection as the router role. This follows from GUC semantics; I found no single primary doc stating it for this pattern. A stronger variant sets the context via a `SECURITY DEFINER` function that validates a signed token. That costs complexity.

### Gaps
- I found no official pgx documentation on RLS tenant-context handling. The guidance above is derived from pgxpool API docs and PostgreSQL GUC semantics.
- The AWS Database Blog post "Multi-tenant data isolation with PostgreSQL Row Level Security" did not render, and the AWS Prescriptive Guidance RLS page returned 404. AWS's specific recommendations could not be verified in this pass.

## 2. Performance cost: hot-path predicates, plans, index use, leakproof, function calls in policies

### Takeaway
A simple `org_id = <per-query constant>` policy on an indexed column behaves like an extra index qual, and measured overhead is in the low single digits. The overhead explodes, by orders of magnitude, when a policy calls a function per row or does a correlated join. It also hurts when user predicates use non-LEAKPROOF operators, which cannot be pushed ahead of the policy. Fine-grained permission functions such as `gitdb_effective_role(...)` inside a policy are the dangerous case.

### Cited Findings
- **Evaluation order.** Policy filter conditions are generally enforced before user-query qualifications, so untrusted user functions never see protected rows. Only functions and operators marked `LEAKPROOF` may run before policy expressions — [PG16 CREATE POLICY](https://www.postgresql.org/docs/16/sql-createpolicy.html), [PG16 Row Security](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)
- **Policy privileges.** Policy expressions run with the privileges of the querying user. Tables and functions referenced in a policy must be accessible to that user, or the query fails with permission denied — [PG16 CREATE POLICY](https://www.postgresql.org/docs/16/sql-createpolicy.html)
- **Supabase benchmarks** (100K-row table; their troubleshooting guide):

  | Change | Before | After |
  |---|---|---|
  | Index on the RLS column | 171 ms | <0.1 ms |
  | Wrap `auth.uid()` in `(select ...)` (initPlan caching) | 179 ms | 9 ms |
  | Wrap a join-based `is_admin()` | 11,000 ms | 7 ms |
  | Wrap `has_role()` | 178,000 ms | 12 ms |
  | Wrap `user_teams()` in `array(select ...)` | 173,000 ms | 16 ms |
  | Compare the row column against a precomputed set instead of joining per row | 9,000 ms | 20 ms |
  | Add `TO authenticated` (role scoping) | 170 ms | <0.1 ms |

  - **Team test (1M rows, 1K-row team table):** unwrapped `=ANY(user_teams())` took more than 2 min. Wrapped and unindexed it took 170, 700 and 3,300 ms for 10, 100 and 500 teams. Wrapped and indexed it took 2–3 ms.
  - [Supabase: RLS performance and best practices](https://supabase.com/docs/guides/troubleshooting/rls-performance-and-best-practices-Z5Jjwv), [Supabase: Row Level Security performance](https://supabase.com/docs/guides/database/postgres/row-level-security-performance)
- **Supabase's rules of thumb.**
  - Index policy columns.
  - Wrap functions whose result does not depend on the row in `(select fn())` so the planner caches them as an InitPlan.
  - Use `SECURITY DEFINER` helper functions to avoid cascading RLS on lookup tables.
  - Add explicit app-side filters as well as RLS, since they help the planner.
  - Scope policies to roles.
  - [Supabase](https://supabase.com/docs/guides/troubleshooting/rls-performance-and-best-practices-Z5Jjwv)
- **PlanetScale** (Apr 2026):
  - EXPLAIN total cost fell from about 34,829 to about 10,096 when the policy's function was wrapped in a subquery.
  - The author says the real latency gap is larger than the 3x cost gap. Latency results appear only in a chart, with a repository at github.com/planetscale/rls-latency-benchmark.
  - Marking a function STABLE alone does not enable caching; the subquery wrapper is needed.
  - PlanetScale is a vendor arguing against RLS, so read the framing with that in mind.
  - [PlanetScale](https://planetscale.com/blog/rls-sounds-great-until-it-isnt)
- **Simple tenant-equality benchmark** (single author, PG version not stated; treat as indicative):
  - 1M rows, one tenant owning about 100K rows, 50 runs.
  - Without an index, p95 overhead was under 2% for all query types; COUNT(*) went from 73.3 to 74.9 ms.
  - With a `tenant_id` index, COUNT(*) took about 2.2 ms with RLS bypassed vs about 2.7 ms with RLS active (under 25% overhead on a tiny absolute base).
  - Join and subquery policies were not tested.
  - [DEV: Does Postgres RLS actually ruin performance?](https://dev.to/ashwin_sridhar_koto7/does-postgres-rls-actually-ruin-performance-lets-look-at-the-data-24jf)
- **Other overhead figures.** An unverified "5–15% overhead on simple queries" figure circulates on DEV Community with no methodology; flag it as anecdote — [DEV: why we stopped using RLS after 1M rows](https://dev.to/canu/why-we-stopped-using-row-level-security-after-1m-rows-4dpb). ClickHouse's engineering article argues that a `current_setting`-vs-indexed-`tenant_id` policy reduces to a normal index lookup with negligible overhead. That is an argument, not a measurement — [ClickHouse: multi-tenant SaaS Postgres architecture](https://clickhouse.com/resources/engineering/multi-tenant-saas-postgres-architecture)
- **Bytebase.** Non-LEAKPROOF functions in policies or user quals block index pushdown and can force full scans. Multi-table subqueries in policies run per candidate row. Composite indexes such as (tenant, owner) are recommended for AND-ed conditions — [Bytebase](https://www.bytebase.com/blog/postgres-row-level-security-footguns/)
- **Svix.** A policy on `transactions` used an `EXISTS` subquery against `wallets`, which produced a seq scan plus a per-row SubPlan. Their fix was to denormalise the account ids onto `transactions` — [Svix](https://www.svix.com/blog/row-level-security-defense-in-depth/)
- **PostgreSQL community history.** A 2019 commitfest patch by Joe Conway, "Row Level Security, leakproof-ness, and performance implications", was rejected. The leakproof limitation, where non-leakproof operators such as many text and LIKE operators cannot be pushed below the policy, is long-standing — [commitfest 2038](https://commitfest.postgresql.org/patch/2038)
- **Timing side channel (SIGMOD '23).** Dar, Hershcovitch and Morrison showed that query execution time can leak RLS-protected data on managed PostgreSQL and SQL Server on AWS. They propose a data-oblivious scheme for unique keys with minimal overhead in a PostgreSQL benchmark. I could not extract exact numbers from the PDF — [RLS Side Channels, SIGMOD '23](https://www.cs.tau.ac.il/~mad/publications/sigmod2023-rls.pdf), [summary](https://rmarcus.info/dbscholar/papers/h681a13807454480e)

### Inferences
- **For GitDB's hot paths,** a tenant-equality policy should cost little if each protected table has an index whose leading column is `org_id`, or whose key implies it.
  - Hot-path queries are point lookups such as `refs WHERE repo_id=$1 AND name=$2` and `repos WHERE id=$1 FOR UPDATE`. The policy adds `org_id = (select current_setting(...)::uuid)`, which is only a recheck on a row already found by its primary or unique key.
  - Because these lookups are primary-key based, the extra cost is mostly evaluating the expression per returned row, which is microseconds. That is negligible next to the synchronous-replication commit latency (a network round trip) that dominates the CAS transaction. This is reasoning, not a measurement.
- **`refs` and `ref_log` have no `org_id` column.** A policy like `EXISTS (SELECT 1 FROM repos r WHERE r.id = refs.repo_id AND r.org_id = ...)` is a correlated subquery per row. It is fine for single-row PK lookups but bad for listing thousands of refs, the ls-refs advertisement on a large repo. Svix hit exactly this. The options are:
  - denormalise `org_id` onto `refs`, `ref_log`, `replicas` and `txns` (immutable if repo transfer between orgs is disallowed or handled as a migration), or
  - use `repo_id IN (SELECT id FROM repos WHERE org_id = current_org())`, the "compare against precomputed set" form that Supabase measured as 9 s → 20 ms. That set may be large for big orgs.
- **Do not put `gitdb_effective_role(principal, credential, repo)` in a policy on hot tables.** It is a multi-table permission join that depends on the row (repo), so it cannot be InitPlan-cached. Supabase's numbers (11 s–178 s → ms only once the function is made row-independent) show the risk. Keep fine-grained authz in the app plus the existing in-transaction re-check.
- **Always wrap the GUC read** in a scalar subquery or a `STABLE` helper used as `(select gitdb.current_org())`, and cast once.
- **Non-leakproof operators in user predicates.** Text pattern matches on `refs.name` (prefix scans for ls-refs `ref-prefix`) are an example. Under RLS they may lose index pushdown, because the policy qual must be applied first, unless the operator is leakproof. Measure ref-prefix listing with and without RLS. This is a specific risk worth benchmarking; I did not find a measured example for `LIKE 'refs/heads/%'`.

### Gaps
- I found no rigorous, published pgbench-style TPS study of a write-heavy OLTP workload (short `FOR UPDATE` + `UPDATE` transactions) with and without RLS. GitDB must measure this itself.
- The PlanetScale latency numbers are only in a chart and the linked repo, which I did not fetch.
- I could not extract quantitative results from the SIGMOD '23 PDF in this pass.

## 3. Pitfalls: owner/superuser bypass, BYPASSRLS, FKs, unique side channels, FOR UPDATE, views, pg_dump, replication

### Takeaway
RLS is easy to silently disable. Superusers, `BYPASSRLS` roles and table owners (unless FORCE is set) skip it. Integrity checks (FK, PK, unique) bypass it and form covert channels. `SELECT ... FOR UPDATE` needs both SELECT and UPDATE policies. Views run as their owner unless `security_invoker`. `pg_dump` needs bypass rights by default. Logical replication apply runs as the table owner. Physical streaming replication is unaffected.

### Cited Findings
- **Who bypasses RLS.** "Superusers and roles with the `BYPASSRLS` attribute always bypass the row security system." Table owners normally bypass it too unless `ALTER TABLE ... FORCE ROW LEVEL SECURITY` is set — [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)
- **Tests that pass for the wrong reason.** Tests run as the owner or a superuser can pass while RLS is not in effect. Policies also drift from migrations because they live in `pg_policies` — [PlanetScale](https://planetscale.com/blog/rls-sounds-great-until-it-isnt), [Bytebase](https://www.bytebase.com/blog/postgres-row-level-security-footguns/)
- **Integrity checks bypass RLS.** Unique, primary key and foreign key checks "always bypass row security to ensure that data integrity is maintained… care must be taken… to avoid 'covert channel' leaks" — [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)
  - A duplicate-key error reveals that a hidden value exists.
  - An insert into a referencing table succeeds only if a hidden referenced value exists.
  - The suggested mitigations are policies that block such probing inserts, or generated surrogate keys instead of keys with external meaning.
  - [PG16 CREATE POLICY](https://www.postgresql.org/docs/16/sql-createpolicy.html)
- **Bytebase's advice on constraints.** Scope uniqueness to tenant (`UNIQUE (tenant_id, ...)`) to avoid cross-tenant duplicate probing. It also reports FK checks failing when the parent table lacks a suitable SELECT policy, an anecdotal claim that conflicts in emphasis with the docs saying RI checks bypass RLS; see Gaps. Its other points: blocked writes return 0 rows affected with no error; RLS is row-only, so use column privileges for sensitive columns; materialized views and exports escape RLS — [Bytebase](https://www.bytebase.com/blog/postgres-row-level-security-footguns/)
- **FOR UPDATE and other commands.** `SELECT FOR UPDATE/SHARE` is filtered by both the SELECT/ALL `USING` and the UPDATE/ALL `USING` expressions, so the role needs both. `UPDATE` that reads columns (WHERE or RETURNING) also needs a SELECT/ALL policy. `INSERT ... ON CONFLICT DO UPDATE` checks the existing row against the UPDATE `USING` and errors rather than silently skipping — [PG16 CREATE POLICY](https://www.postgresql.org/docs/16/sql-createpolicy.html)
- **Race conditions.** Under READ COMMITTED, a policy whose sub-SELECT reads another table can race. A concurrent `SELECT ... FOR UPDATE` may see an updated row while the policy sub-SELECT sees an old snapshot, which allows information leakage. The mitigations are `FOR SHARE` in the sub-SELECT (requires UPDATE privilege on the referenced table), `ACCESS EXCLUSIVE` locks for rare updates, or a security-definer function — [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)
- **Views.** Permission checks and policies on a view's base tables use the view owner's rights, "except if the view is defined using the `security_invoker` option" (PG15+) — [PG16 CREATE POLICY](https://www.postgresql.org/docs/16/sql-createpolicy.html). Bytebase: use `security_invoker = true` on PG15+ — [Bytebase](https://www.bytebase.com/blog/postgres-row-level-security-footguns/)
- **`row_security = off`.** It does not bypass RLS. Instead it raises an error if any query result would be filtered by a policy, so backups cannot silently omit rows — [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)
- **pg_dump.** By default it sets `row_security` to off, and errors if the user cannot bypass RLS. `--enable-row-security` dumps only visible rows and should be used with INSERT-format output, because `COPY FROM` on restore does not support row security — [PG16 pg_dump](https://www.postgresql.org/docs/16/app-pgdump.html)
- **Logical replication, publisher side.** If the replication role lacks SUPERUSER or BYPASSRLS, publisher RLS policies can execute. Adding `options=-crow_security=off` makes replication halt rather than run a newly added policy — [PG16 Logical replication security](https://www.postgresql.org/docs/16/logical-replication-security.html)
- **Logical replication, subscriber side.** The apply worker switches to the table owner for each insert, update or delete, unless `run_as_owner = true` — [PG16 Logical replication security](https://www.postgresql.org/docs/16/logical-replication-security.html)
- **Timing side channels** exist even with correct policies: [SIGMOD '23](https://www.cs.tau.ac.il/~mad/publications/sigmod2023-rls.pdf). CVE-2019-10130 let crafted operators read planner statistics from hidden rows; it affected 9.5–11 and is fixed — [Bytebase](https://www.bytebase.com/blog/postgres-row-level-security-footguns/)

### Inferences
- **Patroni physical streaming replication** (the synchronous standby) replicates WAL, not queries, so RLS has no effect on it. Read-only queries against a replica are subject to the same policies, since the catalogs are identical.
- **Logical replication and CDC.** Any future logical replication or CDC feed (e.g., Debezium for audit_log) must run as a BYPASSRLS role or as owner. Treat that role as a cross-tenant superuser-equivalent.
- **The push CAS.** `SELECT generation FROM repos WHERE id=$1 FOR UPDATE` needs the router role to have both a SELECT and an UPDATE policy on `repos`. The `INSERT ... ON CONFLICT DO UPDATE` statements on `refs` need SELECT, INSERT and UPDATE policies, and a mismatch errors rather than silently no-ops.
- **CAS updates that report "0 rows".** GitDB treats 0 rows affected from `UPDATE refs ... WHERE target = $old` as a CAS conflict. Under RLS, a missing or incorrect tenant context also yields 0 rows, so a context bug could be misreported as a "concurrent update" and retried forever.
  - The CAS path must distinguish the two cases, e.g. assert `current_setting('gitdb.org_id', true)` is non-empty before running the CAS, or have the policy raise.
  - This is a GitDB-specific hazard, derived from the "silent failure" behaviour above.
- **Global unique constraints leak existence across tenants.** Examples are `repos(name)` and `teams(slug)`, if they are globally unique. If names are meant to be globally unique (GitHub-style `org/repo` paths), existence is effectively public anyway. Do not rely on RLS to hide existence, and use surrogate UUID keys.

### Gaps
- Bytebase's claim that FK inserts fail when the parent lacks a SELECT policy seems to conflict with the docs' statement that RI checks bypass RLS. The RI trigger queries run with bypass, but an application `INSERT ... RETURNING` or an explicit parent lookup would be filtered. I did not test this; verify in a GitDB integration test.
- There is no documented interaction between Patroni and RLS beyond the generic replication behaviour above, and none is expected.

## 4. Does RLS make sense when authz is per-principal per-repo? Coarse vs fine-grained patterns; what others do

### Takeaway
Most practitioners recommend RLS as a coarse tenant-boundary safety net under app-level authorization, not as the authorization engine.
- Supabase is the exception: RLS is its primary authz because clients query PostgREST directly. Even Supabase's perf guidance is about keeping per-user policies cheap.
- GitLab, the closest analogue to GitDB (a git host, org isolation for Cells), enforces org isolation in the application/ORM layer, not with Postgres RLS.
- For GitDB, an org-level RLS net on the identity and metadata tables, with fine-grained per-repo authz kept in `gitdb_effective_role` in the app, is the defensible design.

### Cited Findings
- **GitLab.**
  - Organization data isolation uses the `gitlab-database-data_isolation` gem. It rewrites ActiveRecord/Arel queries to inject `organization_id = X` on tables with a sharding key, checked per query.
  - It shipped in GitLab 19.0 behind the `data_isolation` feature flag, off by default.
  - Known limitations: only ActiveRecord-processed queries are covered, and UPDATE, DELETE and INSERT are not isolated. There is an explicit `without_data_isolation` bypass for admin tooling and for poorly performing queries.
  - The page does not mention Postgres RLS.
  - [GitLab docs: Organization data isolation](https://docs.gitlab.com/development/organization/query_scoping/)
- **GitLab's isolation blueprint.** Cell-local data must never cross Organization boundaries, and every org-level table needs a sharding key. The sharding guidance says to add `organization_id` only on root models (namespaces), not leaf models (issues), because denormalised org ids make group transfer inefficient — [GitLab blueprint: Organization isolation](https://docs.GitLab.com/ee/architecture/blueprints/organization/isolation.html), [GitLab: Sharding guidelines](https://docs.gitlab.com/development/organization/sharding), [Epic: Organization Isolation Enforcement](https://gitlab.com/groups/gitlab-org/-/epics/11838)
- **Svix** uses tenant-level RLS explicitly as defense in depth beneath app filters: "a forgotten filter or injected SQL can't expose another customer's rows" — [Svix](https://www.svix.com/blog/row-level-security-defense-in-depth/)
- **PlanetScale** advises against relying on RLS and prefers app-layer authorization ("Your database is more like a warehouse. Don't treat it like your house."). Its concerns are per-row cost, debugging difficulty, policy drift, owner bypass in tests and SECURITY DEFINER maintenance. Vendor opinion — [PlanetScale](https://planetscale.com/blog/rls-sounds-great-until-it-isnt)
- **Supabase**
  - Supabase's per-user and per-team policies (`auth.uid()`, `has_role()`, `user_teams()`) are fine-grained. They are performant only when the function result is row-independent and cached, and the compared column is indexed — [Supabase](https://supabase.com/docs/guides/troubleshooting/rls-performance-and-best-practices-Z5Jjwv)
  - Supabase also has a multi-tenant isolation FAQ: [Supabase KB: multi-tenant isolation](https://supabase.com/kb/faqs/database/multi-tenant-isolation)
- **Other practitioners.**
  - Bytebase's "limitations and alternatives" piece and several practitioner posts frame RLS as an infrastructure safety net, not the primary authz gate — [Bytebase: RLS limitations and alternatives](https://www.bytebase.com/blog/postgres-row-level-security-limitations-and-alternatives/), [Encore](https://encore.dev/articles/postgres-row-level-security-multi-tenant)
  - Nile builds tenant-level (not principal-level) isolation into the database — [Nile](https://thenile.dev/docs/tenant-isolation)

### Inferences
- **Why coarse RLS fits GitDB.**
  - Per-principal, per-repo grants (teams, grants, credentials) change often and need joins. Pushing them into policies would put `gitdb_effective_role` on every row read of `refs`, which is the worst case in Supabase's measurements.
  - Org-level RLS is a cheap equality check that catches the bug class that matters most: a query missing `AND org_id = ...`, or a repo_id from tenant A used under tenant B's context. It is also stable, since orgs rarely change.
- **A hybrid.** Policies grant access when `org_id = current_org()`. A second RESTRICTIVE policy on write paths could require `current_setting('gitdb.write_ok', true) = 'on'`. The router sets that flag only after `gitdb_effective_role` returns writer inside the same transaction. This turns the app-level re-check into a DB-enforced invariant without a per-row join. It is a suggestion; I found no external precedent for this exact pattern.
- **Cross-org repo access** (public repos, forks across orgs, outside collaborators) breaks a pure "context org = row org" rule. A public-repo read from another org's principal needs either `OR repos.visibility = 'public'` in the SELECT policy or a context of "acting on repo X's org". The latter means setting the context to the target repo's org after the app authz check. That keeps the policy simple but weakens the net to "the app picked the right org". Decide this before writing policies.

### Gaps
- I found no public GitLab issue explicitly evaluating and rejecting Postgres RLS for Cells or Organizations. The evidence only shows that they chose ORM-level scoping.
- I found no source describing a git-hosting product (GitHub, Gitea, Forgejo, Sourcehut) that uses Postgres RLS.

## 5. Recommendation inputs: roles, protected tables, what to measure

### Takeaway
Use separate, non-owner, non-superuser login roles per client class.
- Tables are owned by a migration role with RLS ENABLEd and FORCEd.
- The router and admin roles are subject to tenant policies.
- The storage-node role gets narrow column grants plus a policy suited to its non-tenant identity.
- Only the reconciler (and backup/CDC) gets BYPASSRLS.

Benchmark the push CAS transaction, ls-refs listing and the authz function, with and without RLS.

### Cited Findings
- Owner and superuser bypass, and the need for FORCE and non-owner app roles: [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html), [Bytebase](https://www.bytebase.com/blog/postgres-row-level-security-footguns/), [Svix](https://www.svix.com/blog/row-level-security-defense-in-depth/)
- Scoping policies `TO <role>` is cheap and excludes other roles (Supabase test 6: 170 ms → <0.1 ms for excluded roles) — [Supabase](https://supabase.com/docs/guides/troubleshooting/rls-performance-and-best-practices-Z5Jjwv), [Crunchy Data](https://www.crunchydata.com/blog/row-level-security-for-tenants-in-postgres)
- pg_dump needs a bypass role (or superuser) by default — [PG16 pg_dump](https://www.postgresql.org/docs/16/app-pgdump.html)
- The logical replication role needs SUPERUSER or BYPASSRLS, or must accept that policies run — [PG16 Logical replication security](https://www.postgresql.org/docs/16/logical-replication-security.html)
- `row_security = off` is a guard for jobs that must see all rows: it errors rather than silently filtering — [PG16 docs](https://www.postgresql.org/docs/16/ddl-rowsecurity.html)

### Inferences

**Role layout (proposal):**

| Role | Attributes | RLS | Notes |
|---|---|---|---|
| `gitdb_owner` (migrations) | NOLOGIN or login only from the migration job; owns tables | Bypasses as owner, so FORCE on all tables | FORCE means migrations that touch data must run as a BYPASSRLS role or set context. Use a separate `gitdb_migrator BYPASSRLS` for data backfills |
| `gitdb_router` | LOGIN, NOBYPASSRLS, not owner | Subject to `org_id = current_org()` policies on all tenant tables | Sets `gitdb.org_id` and `gitdb.principal_id` via `set_config(..., true)` per transaction |
| `gitdb_node` (storage nodes) | LOGIN, NOBYPASSRLS | Not tenant-scoped; identity is the node | Grant only `UPDATE (applied_generation)` on `replicas`, plus SELECT on what it needs. Policy `replicas.node_id = current_node()` (node id via GUC or `current_user` mapping) so a compromised node cannot advance another node's applied_generation. Column-level GRANTs cover what RLS cannot |
| `gitdb_reconciler` | LOGIN, BYPASSRLS | Bypasses | Cross-tenant by design; keep its credentials separate and audited. Alternative: NOBYPASSRLS plus a dedicated policy `TO gitdb_reconciler USING (true)` on just the tables it needs. That bounds its reach to those tables, unlike BYPASSRLS, which is global |
| `gitdb_admin_api` | LOGIN, NOBYPASSRLS | Tenant policies plus an explicit permissive policy `TO gitdb_admin_api` gated on a `gitdb.admin = on` context, set only after admin authn | Avoids handing the admin API global BYPASSRLS |
| `gitdb_backup` | LOGIN, BYPASSRLS, read-only | Bypasses | Required for pg_dump without `--enable-row-security`. Patroni or pgBackRest physical backups do not need it |

**Tables to protect (tenant RLS):**
- **Tenant-keyed, with org_id directly or via denormalisation:**
  - `repos`
  - `refs`, `ref_log`, `txns` (via repo, with `org_id` denormalised or an `IN (select ... repos)` form)
  - `teams`, `grants` (org-scoped)
  - `audit_log` (org-scoped rows; consider insert-only: INSERT policy, no UPDATE or DELETE grants)
- **Identity tables are global.** `principals` and `credentials` span orgs, since a principal belongs to many orgs. A pure org-equality policy does not fit them. Options:
  - Leave them without RLS but with no direct SELECT grant to the router, and access them only via `SECURITY DEFINER` functions (`gitdb_effective_role`, credential verification). This is the stronger control for credential hashes.
  - Or add a principal-scoped policy (`principal_id = current_principal()`) for self-service reads.
- **`gitdb_effective_role` must be `SECURITY DEFINER`,** owned by a role that can read the identity tables. Otherwise RLS on `grants`/`teams` applies inside it, which changes its semantics and cost. Set `search_path` on it explicitly.
- **Not protected:** `replicas` uses node-scoped policies instead of tenant policies.

**What to measure (benchmark plan):**
1. **Push CAS transaction.** BEGIN; set_config ×2; `SELECT ... FROM repos WHERE id=$1 FOR UPDATE`; `gitdb_effective_role` re-check; `UPDATE refs ... WHERE target=$old`; `INSERT ref_log`; `UPDATE repos SET generation=...`; COMMIT.
   - Measure p50/p99 latency and max TPS on a hot single repo and across many repos.
   - Compare RLS off, RLS tenant-equality with a direct `org_id`, and RLS via a `repos` subquery.
   - Expect the difference to sit under the synchronous-replication commit RTT; verify.
2. **ls-refs / ref advertisement** for repos with 10, 10K and 1M refs, including `ref-prefix` filters (text LIKE / `starts_with`, which may be non-leakproof). Check EXPLAIN for lost index pushdown or seq scans.
3. **`replicas` applied_generation CAS** throughput from N storage nodes, with and without the node policy.
4. **`gitdb_effective_role` cost** in a policy vs in the app, to justify keeping it out of policies (Supabase-style).
5. **Planning overhead** with prepared statements in pgx (its statement cache is on by default). Policies are part of the plan, and `current_setting` inside `(select ...)` becomes an InitPlan. Confirm generic plans still use the indexes.
6. **Negative tests**, run as each role:
   - cross-org reads return 0 rows;
   - cross-org writes error (WITH CHECK);
   - a missing context fails closed;
   - a CAS with a missing context is distinguishable from a CAS conflict;
   - a `pg_policies` snapshot matches the migrations;
   - every tenant table has `relrowsecurity` and `relforcerowsecurity` true (a CI check on the `pg_class` flags).

### Gaps
- I found no published numbers for RLS overhead specifically on `SELECT ... FOR UPDATE` plus UPDATE write transactions under synchronous replication. GitDB must measure this.
- Generic-plan behaviour with pgx's prepared statement cache and RLS InitPlans is not documented in any source I found. It needs empirical verification on PG16/17.
