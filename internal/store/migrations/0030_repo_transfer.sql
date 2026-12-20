-- 0030: moving a repo to another org (M5.M1).
--
-- A transfer takes two approvals:
--   1. An admin of the repo's org offers it to another org (admin_offer_repo_transfer). That
--      releases the repo from its org: from then on it is frozen, read-only, and nothing else
--      changes it (repos_transfer_freeze) until the transfer finishes or is cancelled.
--   2. An admin of the receiving org accepts (admin_accept_repo_transfer). The reconciler then
--      re-wraps every backup's DEK under the receiving org's KEK and, in one transaction, moves
--      the repo: its row, and with it (ON UPDATE CASCADE) every row fenced by (repo_id, org_id).
-- Until the acceptance, either org's admin may cancel (withdraw or decline); an offer not
-- accepted in time expires, and the reconciler unfreezes the repo.
--
-- What moves: refs, ref_log (the history and its event stream), txns, backups and backup and
-- restore jobs, secret-scan findings, baselines, queue and bypass approvals, and the repo's own
-- ref rules. What doesn't: grants on the repo (they named the old org's people and teams),
-- the old org's redirects to it (a path in one org never resolves to another's repo), and the
-- old org's audit log. The repo id, replicas and object pool stay as they are.
--
-- Backups: a bundle's stream stays bound to the org it was written under (its associated
-- data), recorded in backups.aad_org_id once the repo moves; the KEK that wraps its DEK is the
-- owning org's.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

-- The org fence's composite foreign keys follow the repo's org. NOT VALID: the rows already
-- satisfy the same constraint, and validating would scan the fenced tables without an org
-- context (as in 0018). Referential actions run as the table owner without row security.
-- +goose StatementBegin
DO $$
DECLARE
  c record;
BEGIN
  FOR c IN SELECT con.conname, con.conrelid::regclass AS rel
             FROM pg_constraint con
            WHERE con.contype = 'f' AND con.confrelid = 'repos'::regclass
              AND (SELECT array_agg(a.attname::text ORDER BY k.i)
                     FROM unnest(con.conkey) WITH ORDINALITY k(attnum, i)
                     JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum)
                  = ARRAY['repo_id', 'org_id']
  LOOP
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I, ADD CONSTRAINT %I FOREIGN KEY (repo_id, org_id) '
                   'REFERENCES repos (id, org_id) ON UPDATE CASCADE NOT VALID', c.rel, c.conname, c.conname);
  END LOOP;
END
$$;
-- +goose StatementEnd

-- The org whose transaction wrote the bundle's stream (BundleAAD), when the repo has moved
-- since; NULL means org_id.
ALTER TABLE backups ADD COLUMN aad_org_id bigint REFERENCES orgs(id);

-- Like grants, a transfer spans two orgs: no org fence, and no direct access for the router,
-- which goes through the functions below.
CREATE TABLE repo_transfers (
  repo_id       bigint PRIMARY KEY REFERENCES repos(id),
  from_org_id   bigint NOT NULL REFERENCES orgs(id),
  to_org_id     bigint NOT NULL REFERENCES orgs(id),
  to_path       text   NOT NULL,                     -- "org/name" in the receiving org
  was_read_only boolean NOT NULL,                    -- restored when the transfer ends
  offered_by    bigint NOT NULL REFERENCES principals(id),
  offered_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,                -- for the acceptance
  accepted_by   bigint REFERENCES principals(id),
  accepted_at   timestamptz,
  attempts      int    NOT NULL DEFAULT 0,           -- the reconciler's, once accepted
  retry_at      timestamptz NOT NULL DEFAULT '-infinity',
  last_error    text,
  CHECK (from_org_id <> to_org_id),
  CHECK ((accepted_by IS NULL) = (accepted_at IS NULL))
);
CREATE INDEX repo_transfers_to ON repo_transfers (to_org_id);
GRANT SELECT, UPDATE, DELETE ON repo_transfers TO gitdb_reconciler;
GRANT SELECT ON repo_transfers TO gitdb_backup;
GRANT SELECT ON repo_redirects TO gitdb_reconciler, gitdb_backup;

-- The reconciler finishes transfers: it drops the old org's redirects and the grants on the
-- repo. Everything else it changes it could already.
CREATE POLICY reconciler_all ON repo_redirects FOR ALL TO gitdb_reconciler USING (true) WITH CHECK (true);
GRANT DELETE ON repo_redirects TO gitdb_reconciler;
GRANT DELETE ON grants TO gitdb_reconciler;

-- While a transfer is pending, the repo is frozen: no ref changes (a push is refused as
-- read-only before it gets here; a restore is stopped here), no rename, no delete, no move.
-- The reconciler deletes the transfer row before it moves the repo.
-- +goose StatementBegin
CREATE FUNCTION gitdb.repo_transfer_freeze() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM repo_transfers WHERE repo_id = NEW.id) THEN
    RAISE EXCEPTION 'repo % is being transferred to another org: cancel the transfer first', NEW.id
      USING ERRCODE = 'object_in_use';
  END IF;
  RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER repos_transfer_freeze BEFORE UPDATE OF org_id, path, generation, head, deleted_at, tier ON repos
  FOR EACH ROW EXECUTE FUNCTION gitdb.repo_transfer_freeze();

-- +goose StatementBegin
CREATE FUNCTION gitdb.restore_transfer_freeze() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM repo_transfers WHERE repo_id = NEW.repo_id) THEN
    RAISE EXCEPTION 'repo % is being transferred to another org: cancel the transfer first', NEW.repo_id
      USING ERRCODE = 'object_in_use';
  END IF;
  RETURN NEW;
END
$$;
-- +goose StatementEnd

-- A move changes every cached role on the repo: tell routers (0008).
CREATE TRIGGER repos_move_notify_authz AFTER UPDATE OF org_id ON repos
  FOR EACH ROW EXECUTE FUNCTION gitdb.notify_authz();

CREATE TRIGGER restore_jobs_transfer_freeze BEFORE INSERT ON restore_jobs
  FOR EACH ROW EXECUTE FUNCTION gitdb.restore_transfer_freeze();

-- Erasing an org (break-glass, 0018) wins over its transfers, either way and accepted or not:
-- they are dropped and their repos unfrozen, before the erasure closes the org's repos.
-- +goose StatementBegin
CREATE FUNCTION gitdb.org_erased_transfers() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  t      record;
  v_prev text := current_setting('gitdb.org_id', true);
BEGIN
  FOR t IN DELETE FROM repo_transfers WHERE NEW.id IN (from_org_id, to_org_id)
           RETURNING repo_id, from_org_id, was_read_only LOOP
    PERFORM set_config('gitdb.org_id', t.from_org_id::text, true);
    UPDATE repos SET read_only = t.was_read_only WHERE id = t.repo_id;
  END LOOP;
  PERFORM set_config('gitdb.org_id', coalesce(v_prev, ''), true);
  RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER orgs_erased_transfers AFTER UPDATE OF erased_at ON orgs
  FOR EACH ROW WHEN (OLD.erased_at IS NULL AND NEW.erased_at IS NOT NULL)
  EXECUTE FUNCTION gitdb.org_erased_transfers();

-- Step 1: an admin of the repo's org offers it to the org p_to_path names, for p_ttl (7 days
-- when NULL). The caller runs it in SecureTx with the repo's org.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_offer_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint, p_to_path text, p_ttl interval)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  r    record;
  v_to bigint;
BEGIN
  SELECT id, org_id, path, read_only, tier, protection_level, pool_id INTO r
    FROM repos WHERE id = p_repo AND deleted_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no repo %', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.current_org() = r.org_id, 'org context does not match');
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, r.org_id), 'transferring a repo needs an admin of its org');
  IF EXISTS (SELECT 1 FROM repo_transfers WHERE repo_id = p_repo) THEN
    RAISE EXCEPTION 'repo % already has a transfer pending', p_repo USING ERRCODE = 'object_in_use';
  END IF;
  IF r.tier <> 'hot' THEN
    RAISE EXCEPTION 'repo % is %: it moves once it is hot again', p_repo, r.tier USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF EXISTS (SELECT 1 FROM restore_jobs WHERE repo_id = p_repo AND state IN ('pending', 'running')) THEN
    RAISE EXCEPTION 'repo % is being restored', p_repo USING ERRCODE = 'object_in_use';
  END IF;
  -- Pools span orgs, but a restricted or regulated repo is forked only within its org: it
  -- can't leave a pool it shares (the RLS context shows exactly the org's other members).
  IF r.protection_level <> 'standard' AND r.pool_id IS NOT NULL
     AND EXISTS (SELECT 1 FROM repos x WHERE x.pool_id = r.pool_id AND x.id <> r.id AND x.deleted_at IS NULL) THEN
    RAISE EXCEPTION 'a % repo that shares its object pool with forks can''t leave its org', r.protection_level
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  SELECT id INTO v_to FROM orgs WHERE name = split_part(p_to_path, '/', 1) AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no org %', split_part(p_to_path, '/', 1) USING ERRCODE = 'no_data_found';
  END IF;
  IF v_to = r.org_id THEN
    RAISE EXCEPTION 'repo % is already in that org: rename it instead', p_repo USING ERRCODE = 'check_violation';
  END IF;
  IF EXISTS (SELECT 1 FROM org_erasures WHERE org_id IN (r.org_id, v_to)) THEN
    RAISE EXCEPTION 'an org being erased takes part in no transfer' USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  UPDATE repos SET read_only = true WHERE id = p_repo;
  INSERT INTO repo_transfers (repo_id, from_org_id, to_org_id, to_path, was_read_only, offered_by, expires_at)
  VALUES (p_repo, r.org_id, v_to, p_to_path, r.read_only, p_actor, now() + coalesce(p_ttl, '7 days'::interval));
  PERFORM gitdb.audit(r.org_id, p_actor, p_cred, 'repo.transfer.offer',
                      jsonb_build_object('repo', p_repo, 'to_org', v_to, 'to_path', p_to_path));
END
$$;
-- +goose StatementEnd

-- Step 2: an admin of the receiving org accepts, in SecureTx with that org. Accepting twice
-- is a no-op.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_accept_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  t record;
BEGIN
  SELECT * INTO t FROM repo_transfers WHERE repo_id = p_repo FOR UPDATE;
  IF NOT FOUND OR t.to_org_id <> gitdb.current_org() THEN
    RAISE EXCEPTION 'no transfer of repo % to this org', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, t.to_org_id), 'accepting a transfer needs an admin of the receiving org');
  IF t.accepted_at IS NOT NULL THEN
    RETURN;
  END IF;
  IF t.expires_at <= now() THEN
    RAISE EXCEPTION 'the transfer offer of repo % expired', p_repo USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF EXISTS (SELECT 1 FROM org_erasures WHERE org_id IN (t.from_org_id, t.to_org_id)) THEN
    RAISE EXCEPTION 'an org being erased takes part in no transfer' USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF EXISTS (SELECT 1 FROM repos WHERE path = t.to_path) THEN
    RAISE EXCEPTION 'path % is taken', t.to_path USING ERRCODE = 'unique_violation';
  END IF;
  UPDATE repo_transfers SET accepted_by = p_actor, accepted_at = now() WHERE repo_id = p_repo;
  PERFORM gitdb.audit(t.to_org_id, p_actor, p_cred, 'repo.transfer.accept',
                      jsonb_build_object('repo', p_repo, 'from_org', t.from_org_id, 'to_path', t.to_path));
END
$$;
-- +goose StatementEnd

-- Withdraws (an admin of the repo's org) or declines (an admin of the receiving org) a
-- transfer not yet accepted, in SecureTx with the caller's org; the repo is unfrozen.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_cancel_repo_transfer(p_actor bigint, p_cred bigint, p_repo bigint)
RETURNS void
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  t     record;
  v_ctx bigint := gitdb.current_org();
  v_act jsonb;
BEGIN
  SELECT * INTO t FROM repo_transfers WHERE repo_id = p_repo FOR UPDATE;
  IF NOT FOUND OR v_ctx NOT IN (t.from_org_id, t.to_org_id) THEN
    RAISE EXCEPTION 'no transfer of repo % from or to this org', p_repo USING ERRCODE = 'no_data_found';
  END IF;
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_ctx), 'cancelling a transfer needs an org admin');
  IF t.accepted_at IS NOT NULL THEN
    RAISE EXCEPTION 'the transfer of repo % was accepted: it finishes on its own', p_repo
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  DELETE FROM repo_transfers WHERE repo_id = p_repo;
  v_act := jsonb_build_object('repo', p_repo, 'from_org', t.from_org_id, 'to_org', t.to_org_id);
  -- The repo, and the old org's audit log, under the old org's context.
  PERFORM set_config('gitdb.org_id', t.from_org_id::text, true);
  UPDATE repos SET read_only = t.was_read_only WHERE id = p_repo;
  PERFORM gitdb.audit(t.from_org_id, p_actor, p_cred, 'repo.transfer.cancel', v_act);
  PERFORM set_config('gitdb.org_id', v_ctx::text, true);
  IF v_ctx = t.to_org_id THEN
    PERFORM gitdb.audit(t.to_org_id, p_actor, p_cred, 'repo.transfer.cancel', v_act);
  END IF;
END
$$;
-- +goose StatementEnd

-- The transfers from or to the caller's org (SecureTx), for listing.
-- +goose StatementBegin
CREATE FUNCTION gitdb.org_repo_transfers(p_actor bigint, p_cred bigint)
RETURNS TABLE (repo_id bigint, from_org text, to_org text, from_path text, to_path text,
               offered_at timestamptz, expires_at timestamptz, accepted_at timestamptz, last_error text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_ctx bigint := gitdb.current_org();
BEGIN
  PERFORM gitdb.require(gitdb.is_org_admin(p_actor, p_cred, v_ctx), 'listing transfers needs an org admin');
  RETURN QUERY
    SELECT t.repo_id, fo.name, tor.name, gitdb.repo_path_any(t.repo_id), t.to_path,
           t.offered_at, t.expires_at, t.accepted_at, t.last_error
      FROM repo_transfers t
      JOIN orgs fo ON fo.id = t.from_org_id
      JOIN orgs tor ON tor.id = t.to_org_id
     WHERE v_ctx IN (t.from_org_id, t.to_org_id)
     ORDER BY t.offered_at, t.repo_id;
END
$$;
-- +goose StatementEnd

-- A repo's path whatever the context: for org_repo_transfers, where the receiving org names a
-- repo it doesn't hold yet.
-- +goose StatementBegin
CREATE FUNCTION gitdb.repo_path_any(p_repo bigint) RETURNS text
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_ctx  text := current_setting('gitdb.org_id', true);
  v_path text;
BEGIN
  PERFORM set_config('gitdb.org_id', (SELECT from_org_id FROM repo_transfers WHERE repo_id = p_repo)::text, true);
  SELECT path INTO v_path FROM repos WHERE id = p_repo;
  PERFORM set_config('gitdb.org_id', coalesce(v_ctx, ''), true);
  RETURN v_path;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.repo_path_any(bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.admin_offer_repo_transfer(bigint, bigint, bigint, text, interval) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.admin_accept_repo_transfer(bigint, bigint, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.admin_cancel_repo_transfer(bigint, bigint, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION gitdb.org_repo_transfers(bigint, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_offer_repo_transfer(bigint, bigint, bigint, text, interval) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.admin_accept_repo_transfer(bigint, bigint, bigint) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.admin_cancel_repo_transfer(bigint, bigint, bigint) TO gitdb_router;
GRANT EXECUTE ON FUNCTION gitdb.org_repo_transfers(bigint, bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 30, applied_at = now();

RESET ROLE;
