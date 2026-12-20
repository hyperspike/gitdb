-- 0028: acting for a user (M5.A3).
--
-- A service principal with act_as may make public API calls on a user's behalf: the forge's
-- service identity acting for the user who clicked merge. Only a site admin turns act_as on,
-- and only for service principals. The call is authorized as both (the lesser of the two
-- roles, or the AuthzProvider's answer for the pair), and the user is recorded next to the
-- service in ref_log and audit_log.
--
-- gitdb.acting_for resolves the user for the router, which can't read principals itself.
-- gitdb.ref_events returns the new column, so it is recreated (its row type changes).
--
-- Erasure (0018) keeps principal rows under a surrogate name, so the new references stay valid.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE principals
  ADD COLUMN act_as boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT principals_act_as_service CHECK (NOT act_as OR kind = 'service');

ALTER TABLE ref_log ADD COLUMN acting_for_principal_id bigint REFERENCES principals(id);
ALTER TABLE audit_log ADD COLUMN acting_for_id bigint REFERENCES principals(id);

-- +goose StatementBegin
CREATE FUNCTION gitdb.acting_for(p_actor bigint, p_name text) RETURNS bigint
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(EXISTS (SELECT 1 FROM principals
                                 WHERE id = p_actor AND act_as AND disabled_at IS NULL AND erased_at IS NULL),
                        'acting for a user needs act_as');
  SELECT id INTO v_id FROM principals
   WHERE name = p_name AND kind = 'user' AND disabled_at IS NULL AND erased_at IS NULL;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no user %', p_name USING ERRCODE = 'no_data_found';
  END IF;
  RETURN v_id;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.acting_for(bigint, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.acting_for(bigint, text) TO gitdb_router;

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_act_as(p_actor bigint, p_cred bigint, p_name text, p_enabled boolean)
RETURNS bigint
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_id bigint;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'act_as needs a site admin');
  SELECT id INTO v_id FROM principals WHERE name = p_name AND kind = 'service' AND erased_at IS NULL FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no service account %', p_name USING ERRCODE = 'no_data_found';
  END IF;
  UPDATE principals SET act_as = p_enabled WHERE id = v_id;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'principal.act_as',
                      jsonb_build_object('principal', v_id, 'enabled', p_enabled));
  RETURN v_id;
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_set_act_as(bigint, bigint, text, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_set_act_as(bigint, bigint, text, boolean) TO gitdb_router;

DROP FUNCTION gitdb.ref_events(bigint, bigint, xid8, xid8, bigint, int);

-- +goose StatementBegin
CREATE FUNCTION gitdb.ref_events(p_actor bigint, p_cred bigint, p_lo xid8, p_hi xid8, p_after bigint, p_limit int)
RETURNS TABLE (seq bigint, repo_id bigint, org_id bigint, generation bigint, txid uuid, updates jsonb,
               principal_id bigint, auth_method text, committed_at timestamptz, via text, idempotency_key text,
               acting_for_principal_id bigint)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'every org''s ref events need a site admin');
  PERFORM set_config('gitdb.ref_events', 'on', true);
  RETURN QUERY
    SELECT l.seq, l.repo_id, l.org_id, l.generation, l.txid, l.updates, l.principal_id, l.auth_method, l.committed_at,
           l.via, l.idempotency_key, l.acting_for_principal_id
      FROM ref_log l
     WHERE l.xid >= p_lo AND l.xid < p_hi AND l.seq > p_after
     ORDER BY l.seq
     LIMIT p_limit;
  PERFORM set_config('gitdb.ref_events', '', true);
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.ref_events(bigint, bigint, xid8, xid8, bigint, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.ref_events(bigint, bigint, xid8, xid8, bigint, int) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 28, applied_at = now();

RESET ROLE;
