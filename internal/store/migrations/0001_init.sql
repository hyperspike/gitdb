-- 0001_init: the whole v1 schema (design §4, §11.5–§11.9), its roles and row-level security
-- (design §11.7).
--
-- Who runs this: `gitdb-admin migrate up`, connected as the migrator. In production that is a
-- login with BYPASSRLS and CREATEROLE that owns the database (and so the public schema); in
-- tests it is the container's superuser. Objects are created as gitdb_owner (NOLOGIN), so no
-- login owns a table and FORCE ROW LEVEL SECURITY applies to the owner too.
--
-- Forward-only (plan §3): there is no Down section.

-- +goose Up

-- ---------------------------------------------------------------------------------------------
-- Roles (design §11.7). Roles are cluster-wide, so they may already exist from another database.
-- Login roles are created without a password; the deployment sets credentials. Per-node logins
-- (node_<id>, members of gitdb_node) are created by deployment tooling (M2).
-- ---------------------------------------------------------------------------------------------

-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN SELECT * FROM (VALUES
      ('gitdb_owner',      'NOLOGIN'),
      ('gitdb_migrator',   'LOGIN BYPASSRLS'),
      ('gitdb_router',     'LOGIN'),
      ('gitdb_node',       'NOLOGIN'),
      ('gitdb_reconciler', 'LOGIN'),
      ('gitdb_backup',     'LOGIN BYPASSRLS')
    ) AS t(name, attrs)
  LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r.name) THEN
      EXECUTE format('CREATE ROLE %I %s', r.name, r.attrs);
    END IF;
  END LOOP;
  -- The migrator must be able to act as the owner.
  IF NOT (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) THEN
    EXECUTE format('GRANT gitdb_owner TO %I', current_user);
  END IF;
  EXECUTE format('GRANT CREATE ON DATABASE %I TO gitdb_owner', current_database());
END
$$;
-- +goose StatementEnd

GRANT USAGE, CREATE ON SCHEMA public TO gitdb_owner;
GRANT USAGE ON SCHEMA public TO gitdb_router, gitdb_node, gitdb_reconciler, gitdb_backup;

SET LOCAL ROLE gitdb_owner;

CREATE SCHEMA gitdb;
GRANT USAGE ON SCHEMA gitdb TO gitdb_router, gitdb_node, gitdb_reconciler, gitdb_backup;

-- ---------------------------------------------------------------------------------------------
-- Schema version (plan M0.4). Each service refuses to start against a newer schema than it
-- knows and warns against an older one. Every migration sets this as its last statement.
-- ---------------------------------------------------------------------------------------------

CREATE TABLE gitdb.schema_version (
  singleton  boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  version    int NOT NULL,
  applied_at timestamptz NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------------------------
-- Context helpers (design §11.7).
-- ---------------------------------------------------------------------------------------------

-- The org whose rows this transaction may touch. Set only by SecureTx, transaction-locally.
-- Raises when unset, so a missing context fails loudly instead of matching nothing.
-- +goose StatementBegin
CREATE FUNCTION gitdb.current_org() RETURNS bigint
LANGUAGE plpgsql STABLE PARALLEL SAFE
SET search_path = pg_catalog
AS $$
DECLARE
  v text := current_setting('gitdb.org_id', true);
BEGIN
  IF v IS NULL OR v = '' THEN
    RAISE EXCEPTION 'gitdb.org_id is not set: open the transaction with SecureTx'
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  RETURN v::bigint;
END
$$;
-- +goose StatementEnd

-- The node this session authenticates as, from its login name node_<id> (design §11.7). This is
-- real authentication (one login and client certificate per node), not a setting.
-- +goose StatementBegin
CREATE FUNCTION gitdb.session_node() RETURNS text
LANGUAGE plpgsql STABLE PARALLEL SAFE
SET search_path = pg_catalog
AS $$
BEGIN
  IF session_user::text NOT LIKE 'node\_%' THEN
    RAISE EXCEPTION 'session user % is not a node login (node_<id>)', session_user
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  RETURN substr(session_user::text, 6);
END
$$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------------------------
-- Cluster tables (design §4).
-- ---------------------------------------------------------------------------------------------

CREATE TABLE nodes (
  id              text PRIMARY KEY,
  control_addr    text NOT NULL,                  -- control listener (design §10.1)
  bulk_addr       text NOT NULL,                  -- bulk listener (design §10.1)
  state           text NOT NULL CHECK (state IN ('active','draining','dead')),
  last_heartbeat  timestamptz NOT NULL,
  capacity_bytes  bigint NOT NULL,
  used_bytes      bigint NOT NULL DEFAULT 0,
  -- Advisory load, written with each heartbeat (§7.1). Used only to rank read replicas.
  active_upload_packs  int NOT NULL DEFAULT 0,
  bulk_queue_depth     int NOT NULL DEFAULT 0
);

-- HMAC keys for protocol v2 session tokens (§6, §10.3). Rotated by the reconciler.
CREATE TABLE router_keys (
  kid             text PRIMARY KEY,
  secret_wrapped  bytea NOT NULL,                 -- wrapped by the platform KEK (§11.8)
  not_before      timestamptz NOT NULL,
  not_after       timestamptz NOT NULL,
  CHECK (not_before < not_after)
);

CREATE TABLE pools (
  id          bigserial PRIMARY KEY,
  created_at  timestamptz NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------------------------
-- Orgs and principals (design §11.5). Identity tables are not readable by the router directly,
-- only through SECURITY DEFINER functions.
-- ---------------------------------------------------------------------------------------------

CREATE TABLE orgs (
  id          bigserial PRIMARY KEY,
  name        text NOT NULL UNIQUE,
  default_protection_level text NOT NULL DEFAULT 'standard'
              CHECK (default_protection_level IN ('standard','restricted','regulated')),  -- §11.6
  kek_ref     text,                                -- Transit key name or KMS key ARN (§11.8)
  erased_at   timestamptz,                         -- §11.10
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE principals (
  id            bigserial PRIMARY KEY,
  kind          text NOT NULL CHECK (kind IN ('user','service')),
  name          text NOT NULL UNIQUE,              -- user login, or "org/name" for a service account
  owner_org_id  bigint REFERENCES orgs(id),        -- service accounts belong to an org
  is_site_admin boolean NOT NULL DEFAULT false,
  disabled_at   timestamptz,
  erased_at     timestamptz,                       -- §11.10: name becomes 'erased-<id>'
  created_at    timestamptz NOT NULL DEFAULT now(),
  CHECK (kind = 'user' OR owner_org_id IS NOT NULL)
);

CREATE TABLE oidc_identities (                    -- links an IdP account to a user
  issuer        text   NOT NULL,
  subject       text   NOT NULL,
  principal_id  bigint NOT NULL REFERENCES principals(id),
  PRIMARY KEY (issuer, subject)
);
CREATE INDEX oidc_identities_principal ON oidc_identities (principal_id);

CREATE TABLE teams (
  id         bigserial PRIMARY KEY,
  org_id     bigint NOT NULL REFERENCES orgs(id),
  name       text   NOT NULL,
  idp_group  text,                                 -- membership synced from the OIDC groups claim
  UNIQUE (org_id, name)
);

CREATE TABLE team_members (
  team_id       bigint NOT NULL REFERENCES teams(id),
  principal_id  bigint NOT NULL REFERENCES principals(id),
  source        text   NOT NULL CHECK (source IN ('manual','idp')),
  PRIMARY KEY (team_id, principal_id)
);
CREATE INDEX team_members_principal ON team_members (principal_id);

CREATE TABLE credentials (
  id            bigserial PRIMARY KEY,
  principal_id  bigint NOT NULL REFERENCES principals(id),
  kind          text   NOT NULL CHECK (kind IN ('token','ssh_key')),
  lookup        bytea  NOT NULL UNIQUE,            -- sha256(token) or SSH key fingerprint
  public_key    bytea,                             -- ssh_key only
  scope         jsonb  NOT NULL DEFAULT '{}',      -- {"repos":[<repo id>...], "max_role":"read", "ref_patterns":[...]}
  description   text,
  expires_at    timestamptz,                       -- required for tokens
  last_used_at  timestamptz,                       -- updated lazily, at most hourly
  revoked_at    timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now(),
  CHECK (kind <> 'token' OR expires_at IS NOT NULL),
  CHECK ((kind = 'ssh_key') = (public_key IS NOT NULL))
);
CREATE INDEX credentials_principal ON credentials (principal_id);

CREATE TABLE trusted_issuers (
  id                 bigserial PRIMARY KEY,
  kind               text NOT NULL CHECK (kind IN ('oidc','ssh_ca')),
  issuer             text NOT NULL UNIQUE,         -- OIDC issuer URL, or the CA key fingerprint
  audience           text,                         -- oidc: required aud
  ca_public_key      bytea,                        -- ssh_ca only
  principal_pattern  text,                         -- ssh_ca: which user names it may certify
  owner_org_id       bigint REFERENCES orgs(id),   -- NULL = site-wide (site admins only)
  login              boolean NOT NULL DEFAULT false, -- oidc: used by `gitdb login`
  CHECK (kind <> 'oidc'   OR audience IS NOT NULL),
  CHECK (kind <> 'ssh_ca' OR ca_public_key IS NOT NULL)
);

CREATE TABLE trust_policies (                      -- federated workload → service account
  id            bigserial PRIMARY KEY,
  issuer_id     bigint NOT NULL REFERENCES trusted_issuers(id),
  claims        jsonb  NOT NULL,                   -- {"repository":"acme/api","ref":"refs/heads/*"}
  principal_id  bigint NOT NULL REFERENCES principals(id),
  scope         jsonb  NOT NULL DEFAULT '{}',
  disabled_at   timestamptz
);
CREATE INDEX trust_policies_issuer ON trust_policies (issuer_id) WHERE disabled_at IS NULL;

CREATE TABLE ssh_revocations (
  issuer_id  bigint NOT NULL REFERENCES trusted_issuers(id),
  key_id     text,
  serial     bigint,
  CHECK (num_nonnulls(key_id, serial) >= 1)
);
CREATE INDEX ssh_revocations_issuer ON ssh_revocations (issuer_id);

-- ---------------------------------------------------------------------------------------------
-- Repos and tenant tables (design §4, §11.7). Every tenant table carries org_id, fenced by a
-- composite FK to repos(id, org_id), so a wrong org_id can't be written.
-- ---------------------------------------------------------------------------------------------

CREATE TABLE repos (
  id             bigserial PRIMARY KEY,
  org_id         bigint NOT NULL REFERENCES orgs(id),
  path           text NOT NULL UNIQUE,              -- e.g. "org/project"
  object_format  text NOT NULL DEFAULT 'sha1' CHECK (object_format IN ('sha1','sha256')),
  pool_id        bigint REFERENCES pools(id),
  generation     bigint NOT NULL DEFAULT 0,         -- bumped on every committed ref change
  head           text NOT NULL DEFAULT 'refs/heads/main',
  read_only      boolean NOT NULL DEFAULT false,
  tier           text NOT NULL DEFAULT 'hot'
                 CHECK (tier IN ('hot','archiving','archived','rehydrating')),  -- §9.3
  archived_generation bigint,                      -- set while tier = 'archived'
  archive_key    text,                             -- s3 prefix of the committed archive
  last_access_at timestamptz NOT NULL DEFAULT now(),  -- updated lazily (at most hourly) by routers
  created_at     timestamptz NOT NULL DEFAULT now(),
  public_read    boolean NOT NULL DEFAULT false,
  protection_level text NOT NULL DEFAULT 'standard'
                 CHECK (protection_level IN ('standard','restricted','regulated')),  -- §11.6
  deleted_at     timestamptz,
  UNIQUE (id, org_id),                             -- target of the org-fence composite FKs
  CHECK (protection_level = 'standard' OR NOT public_read),
  CHECK (generation >= 0)
);
CREATE INDEX repos_org ON repos (org_id);
CREATE INDEX repos_pool ON repos (pool_id) WHERE pool_id IS NOT NULL;

CREATE TABLE refs (
  repo_id  bigint NOT NULL,
  org_id   bigint NOT NULL,                         -- org fence (§11.7)
  name     text   NOT NULL,                         -- "refs/heads/main"
  target   bytea  NOT NULL CHECK (length(target) IN (20, 32)),  -- raw object id
  PRIMARY KEY (repo_id, name),
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);

-- One row per committed generation. Replicas replay this to apply refs locally.
CREATE TABLE ref_log (
  repo_id       bigint NOT NULL,
  org_id        bigint NOT NULL,                    -- org fence (§11.7)
  generation    bigint NOT NULL,
  txid          uuid   NOT NULL,
  updates       jsonb  NOT NULL,                    -- [{"name":..,"old":"hex","new":"hex"}]
  principal_id  bigint NOT NULL REFERENCES principals(id),  -- who pushed (§11)
  credential_id bigint REFERENCES credentials(id),           -- NULL for SSH certificates and federated JWTs
  auth_method   text   NOT NULL
                CHECK (auth_method IN ('token','ssh_key','ssh_cert','oidc_session','federated')),
  committed_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (repo_id, generation),
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);
CREATE INDEX ref_log_org ON ref_log (org_id);

-- Backup bundles in object storage (§9.2). A chain is one full bundle plus its incrementals.
CREATE TABLE backups (
  repo_id          bigint NOT NULL,
  org_id           bigint NOT NULL,                -- org fence (§11.7)
  generation       bigint NOT NULL,                -- refs in the bundle = PG refs at this generation
  kind             text   NOT NULL CHECK (kind IN ('full','incremental')),
  base_generation  bigint,                         -- incremental only
  object_key       text   NOT NULL,
  sha256           bytea  NOT NULL CHECK (length(sha256) = 32),
  bytes            bigint NOT NULL,
  wrapped_dek      bytea  NOT NULL,                -- bundle DEK wrapped by the org KEK (§11.8)
  kek_version      int    NOT NULL,
  cipher           text   NOT NULL DEFAULT 'aes-256-gcm-stream-v1',
  verified_at      timestamptz,                    -- last successful restore test
  created_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (repo_id, generation, kind),
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id),
  CHECK ((kind = 'incremental') = (base_generation IS NOT NULL))
);
CREATE INDEX backups_org ON backups (org_id);

CREATE TABLE replicas (
  repo_id             bigint NOT NULL REFERENCES repos(id),
  node_id             text   NOT NULL REFERENCES nodes(id),
  state               text   NOT NULL CHECK (state IN ('healthy','healing','removing')),
  applied_generation  bigint NOT NULL DEFAULT 0,
  updated_at          timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (repo_id, node_id)
);
CREATE INDEX replicas_lagging ON replicas (node_id) WHERE state <> 'removing';

CREATE TABLE txns (
  id            uuid PRIMARY KEY,
  repo_id       bigint NOT NULL,
  org_id        bigint NOT NULL,                    -- org fence (§11.7)
  router_id     text   NOT NULL,
  state         text   NOT NULL CHECK (state IN ('preparing','promoted','committed','rejected','aborted')),
  base_generation   bigint NOT NULL,
  commit_generation bigint,
  promoted_nodes    text[] NOT NULL DEFAULT '{}',
  started_at    timestamptz NOT NULL DEFAULT now(),
  finished_at   timestamptz,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id),
  CHECK ((state = 'committed') = (commit_generation IS NOT NULL)),
  CHECK ((state IN ('preparing','promoted')) = (finished_at IS NULL))
);
CREATE INDEX txns_repo_open ON txns (repo_id) WHERE finished_at IS NULL;
CREATE INDEX txns_open_age ON txns (started_at) WHERE finished_at IS NULL;  -- txn_ttl sweep
CREATE INDEX txns_org ON txns (org_id);

-- ---------------------------------------------------------------------------------------------
-- Access tables that reference repos (design §11.5).
-- ---------------------------------------------------------------------------------------------

CREATE TABLE grants (
  id            bigserial PRIMARY KEY,
  principal_id  bigint REFERENCES principals(id),
  team_id       bigint REFERENCES teams(id),
  org_id        bigint REFERENCES orgs(id),
  repo_id       bigint REFERENCES repos(id),
  role          text NOT NULL CHECK (role IN ('read','write','admin')),
  CHECK (num_nonnulls(principal_id, team_id) = 1),
  CHECK (num_nonnulls(org_id, repo_id) = 1)
);
CREATE INDEX grants_principal ON grants (principal_id) WHERE principal_id IS NOT NULL;
CREATE INDEX grants_team ON grants (team_id) WHERE team_id IS NOT NULL;
CREATE INDEX grants_org ON grants (org_id) WHERE org_id IS NOT NULL;
CREATE INDEX grants_repo ON grants (repo_id) WHERE repo_id IS NOT NULL;

CREATE TABLE ref_rules (
  id            bigserial PRIMARY KEY,
  org_id        bigint NOT NULL REFERENCES orgs(id),  -- always set: org fence (§11.7)
  repo_id       bigint,                               -- NULL means the rule covers the whole org
  pattern       text   NOT NULL,                      -- "refs/heads/main", "refs/tags/*"
  block_force   boolean NOT NULL DEFAULT true,
  block_delete  boolean NOT NULL DEFAULT true,
  min_role      text   NOT NULL DEFAULT 'write' CHECK (min_role IN ('write','admin')),
  admin_bypass  boolean NOT NULL DEFAULT false,
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);
CREATE INDEX ref_rules_org ON ref_rules (org_id);
CREATE INDEX ref_rules_repo ON ref_rules (repo_id) WHERE repo_id IS NOT NULL;

CREATE TABLE audit_log (
  id            bigserial PRIMARY KEY,
  org_id        bigint REFERENCES orgs(id),         -- NULL = site-level; org fence (§11.7)
  at            timestamptz NOT NULL DEFAULT now(),
  actor_id      bigint REFERENCES principals(id),
  credential_id bigint REFERENCES credentials(id),
  action        text  NOT NULL,                     -- "grant.create", "credential.revoke", ...
  target        jsonb NOT NULL                      -- ids only, never names or emails (§11.8)
);
CREATE INDEX audit_log_org_at ON audit_log (org_id, at);

CREATE TABLE secret_findings (                     -- §11.9
  id            bigserial PRIMARY KEY,
  org_id        bigint NOT NULL,
  repo_id       bigint NOT NULL,
  txid          uuid,
  generation    bigint,                            -- set when committed with a bypass, or by the rescan
  rule_id       text   NOT NULL,
  fingerprint   bytea  NOT NULL,                   -- HMAC-SHA256(finding key, secret); never the secret
  blob_oid      bytea  NOT NULL,
  commit_oid    bytea,
  path          text,
  state         text   NOT NULL CHECK (state IN ('blocked','bypassed','open','resolved','false_positive','used_in_tests','revoked')),
  bypass_reason text,
  principal_id  bigint NOT NULL REFERENCES principals(id),
  created_at    timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (repo_id, org_id) REFERENCES repos(id, org_id)
);
CREATE INDEX secret_findings_repo_state ON secret_findings (repo_id, state);
CREATE INDEX secret_findings_org ON secret_findings (org_id);

-- ---------------------------------------------------------------------------------------------
-- Authorization (design §11.3). SECURITY DEFINER with a pinned search_path, so the router can
-- authorize without reading identity tables directly. It reads `repos` under the caller's org
-- context: the router sets the target repo's org first (design §11.7).
-- ---------------------------------------------------------------------------------------------

-- +goose StatementBegin
CREATE FUNCTION gitdb.role_rank(role text) RETURNS int
LANGUAGE sql IMMUTABLE PARALLEL SAFE
SET search_path = pg_catalog
AS $$
  SELECT CASE role WHEN 'read' THEN 1 WHEN 'write' THEN 2 WHEN 'admin' THEN 3 ELSE 0 END
$$;
-- +goose StatementEnd

-- effective(principal, credential, repo) =
--     min( max(role of every grant to the principal or its teams, on the repo or its org,
--              'read' if repo.public_read),
--          credential scope.max_role )
--     denied if the scope lists repos and doesn't include this one, or the principal is disabled
--
-- Returns 'read', 'write' or 'admin', or NULL for no access. p_credential is NULL for SSH
-- certificates and federated JWTs, which have no credentials row; the router applies a trust
-- policy's scope itself.
-- +goose StatementBegin
CREATE FUNCTION gitdb_effective_role(p_principal bigint, p_credential bigint, p_repo bigint)
RETURNS text
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_repo      record;
  v_scope     jsonb := '{}';
  v_rank      int := 0;
  v_max       int := 3;
BEGIN
  -- The principal must exist and be active.
  PERFORM 1 FROM principals
   WHERE id = p_principal AND disabled_at IS NULL AND erased_at IS NULL;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;

  -- The credential, when there is one, must belong to the principal and be live.
  IF p_credential IS NOT NULL THEN
    SELECT c.scope INTO v_scope FROM credentials c
     WHERE c.id = p_credential AND c.principal_id = p_principal
       AND c.revoked_at IS NULL
       AND (c.expires_at IS NULL OR c.expires_at > now());
    IF NOT FOUND THEN
      RETURN NULL;
    END IF;
  END IF;

  SELECT r.id, r.org_id, r.public_read INTO v_repo
    FROM repos r JOIN orgs o ON o.id = r.org_id
   WHERE r.id = p_repo AND r.deleted_at IS NULL AND o.erased_at IS NULL;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;

  -- Scope: a repo list narrows which repos; max_role caps the role.
  IF v_scope ? 'repos' AND NOT (v_scope->'repos' @> to_jsonb(p_repo)) THEN
    RETURN NULL;
  END IF;
  IF v_scope ? 'max_role' THEN
    v_max := gitdb.role_rank(v_scope->>'max_role');
  END IF;

  SELECT coalesce(max(gitdb.role_rank(g.role)), 0) INTO v_rank
    FROM grants g
   WHERE (g.repo_id = v_repo.id OR g.org_id = v_repo.org_id)
     AND (g.principal_id = p_principal
          OR g.team_id IN (SELECT tm.team_id FROM team_members tm WHERE tm.principal_id = p_principal));

  IF v_repo.public_read THEN
    v_rank := greatest(v_rank, 1);
  END IF;

  v_rank := least(v_rank, v_max);
  RETURN CASE v_rank WHEN 1 THEN 'read' WHEN 2 THEN 'write' WHEN 3 THEN 'admin' END;
END
$$;
-- +goose StatementEnd

-- Credential lookup for tokens and SSH keys (design §11.2, §11.4). The router hashes the token
-- or fingerprints the key and calls this; it never reads `credentials` directly. Returns no row
-- for an unknown, revoked or expired credential, or a disabled principal.
-- +goose StatementBegin
CREATE FUNCTION gitdb.lookup_credential(p_lookup bytea)
RETURNS TABLE (credential_id bigint, principal_id bigint, principal_kind text, kind text,
               scope jsonb, expires_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT c.id, c.principal_id, p.kind, c.kind, c.scope, c.expires_at
    FROM credentials c JOIN principals p ON p.id = c.principal_id
   WHERE c.lookup = p_lookup
     AND c.revoked_at IS NULL
     AND (c.expires_at IS NULL OR c.expires_at > now())
     AND p.disabled_at IS NULL AND p.erased_at IS NULL
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb_effective_role(bigint, bigint, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.lookup_credential(bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb_effective_role(bigint, bigint, bigint) TO gitdb_router, gitdb_reconciler;
GRANT EXECUTE ON FUNCTION gitdb.lookup_credential(bytea) TO gitdb_router;

-- ---------------------------------------------------------------------------------------------
-- Row-level security (design §11.7).
--
-- Tenant tables get the org fence for the router. gitdb_owner gets it too, so the SECURITY
-- DEFINER functions above read tenant rows under the caller's org context instead of widening
-- it. The reconciler gets explicit USING (true) policies table by table rather than BYPASSRLS.
-- nodes and replicas are fenced per node for gitdb_node.
-- ---------------------------------------------------------------------------------------------

-- +goose StatementBegin
DO $$
DECLARE
  t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['repos','refs','ref_log','txns','backups','ref_rules',
                           'secret_findings','audit_log','replicas','nodes']
  LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
  END LOOP;

  FOREACH t IN ARRAY ARRAY['repos','refs','ref_log','txns','backups','ref_rules','secret_findings']
  LOOP
    EXECUTE format(
      'CREATE POLICY org_fence ON %I FOR ALL TO gitdb_router, gitdb_owner '
      'USING (org_id = (SELECT gitdb.current_org())) '
      'WITH CHECK (org_id = (SELECT gitdb.current_org()))', t);
  END LOOP;
END
$$;
-- +goose StatementEnd

-- audit_log is insert-only for the router, under the fence. Site-level rows (org_id NULL) are
-- written by SECURITY DEFINER admin functions (M3).
CREATE POLICY org_fence ON audit_log FOR INSERT TO gitdb_router
  WITH CHECK (org_id = (SELECT gitdb.current_org()));

-- Reconciler: bounded table by table.
CREATE POLICY reconciler_all ON repos           FOR ALL    TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON ref_log         FOR ALL    TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON txns            FOR ALL    TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON backups         FOR ALL    TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON secret_findings FOR ALL    TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON replicas        FOR ALL    TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_all ON nodes           FOR ALL    TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY reconciler_read ON refs           FOR SELECT TO gitdb_reconciler USING (true);
CREATE POLICY reconciler_read ON ref_rules      FOR SELECT TO gitdb_reconciler USING (true);
CREATE POLICY reconciler_insert ON audit_log    FOR INSERT TO gitdb_reconciler WITH CHECK (true);

-- Router: cluster topology is not tenant data.
CREATE POLICY router_read ON nodes    FOR SELECT TO gitdb_router USING (true);
CREATE POLICY router_all  ON replicas FOR ALL    TO gitdb_router USING (true) WITH CHECK (true);

-- Nodes: no org fence (they hold every org's repos on disk), but each node may only write its
-- own rows. The replicas policy is the most valuable one: a compromised node can't advance
-- another node's applied_generation, which I2 and I4 depend on.
CREATE POLICY node_read ON repos   FOR SELECT TO gitdb_node USING (true);
CREATE POLICY node_read ON ref_log FOR SELECT TO gitdb_node USING (true);
CREATE POLICY node_read ON nodes   FOR SELECT TO gitdb_node USING (true);
CREATE POLICY node_self_insert ON nodes FOR INSERT TO gitdb_node
  WITH CHECK (id = (SELECT gitdb.session_node()));
CREATE POLICY node_self_update ON nodes FOR UPDATE TO gitdb_node
  USING (id = (SELECT gitdb.session_node())) WITH CHECK (id = (SELECT gitdb.session_node()));
CREATE POLICY node_read ON replicas FOR SELECT TO gitdb_node USING (true);
CREATE POLICY node_self_update ON replicas FOR UPDATE TO gitdb_node
  USING (node_id = (SELECT gitdb.session_node())) WITH CHECK (node_id = (SELECT gitdb.session_node()));

-- ---------------------------------------------------------------------------------------------
-- Table privileges. RLS narrows rows; these narrow tables and columns.
-- ---------------------------------------------------------------------------------------------

GRANT SELECT ON gitdb.schema_version TO gitdb_router, gitdb_node, gitdb_reconciler, gitdb_backup;

-- Router.
GRANT SELECT                         ON orgs, pools, router_keys, nodes TO gitdb_router;
GRANT SELECT, INSERT, UPDATE         ON repos, txns, secret_findings      TO gitdb_router;
GRANT SELECT, INSERT, UPDATE, DELETE ON refs, ref_rules, replicas         TO gitdb_router;
GRANT SELECT, INSERT                 ON ref_log                           TO gitdb_router;
GRANT SELECT                         ON backups                           TO gitdb_router;
GRANT INSERT                         ON audit_log                         TO gitdb_router;
GRANT USAGE ON SEQUENCE repos_id_seq, ref_rules_id_seq, audit_log_id_seq, secret_findings_id_seq
  TO gitdb_router;

-- Node.
GRANT SELECT ON repos, ref_log, replicas, nodes TO gitdb_node;
GRANT INSERT (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
  ON nodes TO gitdb_node;
GRANT UPDATE (control_addr, bulk_addr, last_heartbeat, capacity_bytes, used_bytes,
              active_upload_packs, bulk_queue_depth)
  ON nodes TO gitdb_node;
GRANT UPDATE (applied_generation, updated_at) ON replicas TO gitdb_node;

-- Reconciler.
GRANT INSERT, UPDATE, DELETE ON repos, ref_log, txns, backups, secret_findings, replicas, nodes,
  router_keys, pools TO gitdb_reconciler;
GRANT INSERT ON audit_log TO gitdb_reconciler;

-- Reading every GitDB table: the reconciler and backup (read-only logical dumps). Limited to
-- gitdb_owner's objects, which leaves out goose's version table.
-- +goose StatementBegin
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN SELECT c.oid::regclass AS rel, c.relkind, n.nspname
             FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE c.relowner = 'gitdb_owner'::regrole AND c.relkind IN ('r','S')
  LOOP
    IF r.relkind = 'r' THEN
      EXECUTE format('GRANT SELECT ON %s TO gitdb_backup', r.rel);
      IF r.nspname = 'public' THEN
        EXECUTE format('GRANT SELECT ON %s TO gitdb_reconciler', r.rel);
      END IF;
    ELSE
      EXECUTE format('GRANT USAGE ON SEQUENCE %s TO gitdb_reconciler', r.rel);
    END IF;
  END LOOP;
END
$$;
-- +goose StatementEnd

INSERT INTO gitdb.schema_version (version) VALUES (1);

RESET ROLE;

