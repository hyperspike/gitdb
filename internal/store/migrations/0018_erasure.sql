-- ---------------------------------------------------------------------------------------------
-- 0018_erasure: erasure procedures (M4.B5, design §11.10).
--
-- Principal erasure renames the principal to erased-<id>, sets erased_at and deletes its
-- OIDC identities and credentials; history (ref_log, audit_log, secret_findings) keeps only the
-- surrogate principal id, so their credential references become NULL. A personal org is
-- renamed with it, since its name is the user's login.
--
-- Tenant erasure is requested here (the org and its repos are closed at once, its memberships,
-- teams and grants deleted) and carried out by the reconciler, which records when each step
-- finished in org_erasures.
--
-- Both are break-glass operations for gitdb-admin, run with the migrator's DSN.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- NOT VALID: the rows already satisfy the same constraint, and validating would scan the
-- org-fenced tables without an org context. New rows are checked as before.
ALTER TABLE ref_log DROP CONSTRAINT ref_log_credential_id_fkey,
  ADD CONSTRAINT ref_log_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES credentials(id) ON DELETE SET NULL NOT VALID;
ALTER TABLE audit_log DROP CONSTRAINT audit_log_credential_id_fkey,
  ADD CONSTRAINT audit_log_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES credentials(id) ON DELETE SET NULL NOT VALID;
ALTER TABLE secret_findings DROP CONSTRAINT secret_findings_credential_id_fkey,
  ADD CONSTRAINT secret_findings_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES credentials(id) ON DELETE SET NULL NOT VALID;

CREATE TABLE org_erasures (
  org_id             bigint PRIMARY KEY REFERENCES orgs(id),
  requested_at       timestamptz NOT NULL DEFAULT now(),
  requested_by       text   NOT NULL,
  repos_closed_at    timestamptz,                  -- repos deleted, credentials revoked (at the request)
  replicas_purged_at timestamptz,                  -- every replica's data deleted from the nodes
  pools_released_at  timestamptz,                  -- pool refs dropped, or pools deleted
  backups_dropped_at timestamptz,                  -- backup rows and objects deleted where allowed
  kek_destroyed_at   timestamptz,                  -- the org KEK destroyed: bundles unreadable
  completed_at       timestamptz,
  last_error         text
);
ALTER TABLE org_erasures ENABLE ROW LEVEL SECURITY;
ALTER TABLE org_erasures FORCE ROW LEVEL SECURITY;
CREATE POLICY reconciler_all ON org_erasures FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);
CREATE POLICY owner_all ON org_erasures FOR ALL TO gitdb_owner USING (true) WITH CHECK (true);
GRANT SELECT, INSERT, UPDATE ON org_erasures TO gitdb_reconciler;

-- +goose StatementBegin
CREATE FUNCTION gitdb.erase_principal(p_principal bigint) RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_kind text;
  v_personal bigint;
  v_prev text;
BEGIN
  SELECT kind INTO v_kind FROM principals WHERE id = p_principal AND erased_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no principal % to erase', p_principal USING ERRCODE = 'no_data_found';
  END IF;
  IF v_kind = 'system' THEN
    RAISE EXCEPTION 'principal % is a system principal', p_principal USING ERRCODE = 'insufficient_privilege';
  END IF;
  DELETE FROM oidc_identities WHERE principal_id = p_principal;
  DELETE FROM credentials WHERE principal_id = p_principal;
  UPDATE principals SET name = 'erased-' || id, erased_at = now(), disabled_at = coalesce(disabled_at, now())
   WHERE id = p_principal;
  -- The personal org is named after the login, and so are its repos' paths.
  SELECT id INTO v_personal FROM orgs WHERE personal_principal_id = p_principal;
  IF FOUND THEN
    v_prev := current_setting('gitdb.org_id', true);
    PERFORM set_config('gitdb.org_id', v_personal::text, true);  -- the fence on repos
    UPDATE repos SET path = 'erased-' || p_principal || substr(path, strpos(path, '/'))
     WHERE org_id = v_personal AND strpos(path, '/') > 0;
    PERFORM set_config('gitdb.org_id', coalesce(v_prev, ''), true);
    UPDATE orgs SET name = 'erased-' || p_principal WHERE id = v_personal;
  END IF;
  INSERT INTO audit_log (org_id, actor_id, action, target)
  VALUES (NULL, NULL, 'principal.erase', jsonb_build_object('principal', p_principal));
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.request_org_erasure(p_org bigint, p_by text) RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_prev text;
BEGIN
  PERFORM 1 FROM orgs WHERE id = p_org AND erased_at IS NULL AND personal_principal_id IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org % to erase (a personal org goes with its user)', p_org USING ERRCODE = 'no_data_found';
  END IF;
  -- Close everything at once: no repo is reachable, no service account can act.
  UPDATE orgs SET erased_at = now() WHERE id = p_org;
  v_prev := current_setting('gitdb.org_id', true);
  PERFORM set_config('gitdb.org_id', p_org::text, true);  -- the fence on repos
  UPDATE repos SET deleted_at = now(), path = path || '.deleted-' || id
   WHERE org_id = p_org AND deleted_at IS NULL;
  -- Who belonged to the tenant is the tenant's data too.
  DELETE FROM grants WHERE org_id = p_org OR repo_id IN (SELECT id FROM repos WHERE org_id = p_org)
     OR team_id IN (SELECT id FROM teams WHERE org_id = p_org);
  DELETE FROM team_members WHERE team_id IN (SELECT id FROM teams WHERE org_id = p_org);
  DELETE FROM teams WHERE org_id = p_org;
  DELETE FROM org_members WHERE org_id = p_org;
  PERFORM set_config('gitdb.org_id', coalesce(v_prev, ''), true);
  UPDATE credentials SET revoked_at = now()
   WHERE revoked_at IS NULL AND principal_id IN (SELECT id FROM principals WHERE owner_org_id = p_org);
  UPDATE principals SET disabled_at = now() WHERE owner_org_id = p_org AND disabled_at IS NULL;
  INSERT INTO org_erasures (org_id, requested_by, repos_closed_at) VALUES (p_org, p_by, now());
  INSERT INTO audit_log (org_id, actor_id, action, target)
  VALUES (p_org, NULL, 'org.erase_requested', jsonb_build_object('org', p_org));
END
$$;
-- +goose StatementEnd

-- The reconciler's last step: the org's name goes too.
-- +goose StatementBegin
CREATE FUNCTION gitdb.finish_org_erasure(p_org bigint) RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  UPDATE orgs SET name = 'erased-org-' || id, kek_ref = NULL WHERE id = p_org AND erased_at IS NOT NULL;
  UPDATE org_erasures SET completed_at = now() WHERE org_id = p_org AND completed_at IS NULL;
  INSERT INTO audit_log (org_id, actor_id, action, target)
  VALUES (p_org, NULL, 'org.erased', jsonb_build_object('org', p_org));
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.erase_principal(bigint), gitdb.request_org_erasure(bigint, text),
  gitdb.finish_org_erasure(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.erase_principal(bigint), gitdb.request_org_erasure(bigint, text) TO gitdb_migrator;
GRANT EXECUTE ON FUNCTION gitdb.finish_org_erasure(bigint) TO gitdb_reconciler;

UPDATE gitdb.schema_version SET version = 18, applied_at = now();

RESET ROLE;
