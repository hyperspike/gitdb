-- ---------------------------------------------------------------------------------------------
-- 0045_restore_points: AdminService.CreateRestorePoint and GetWALArchive.
--
-- A forge with databases of its own restores them and gitdb to one moment by naming it in
-- each: pg_create_restore_point, whose name recovery_target_name then finds (pg-pitr.md).
-- Hagane makes one every hour as its forge service account, a site admin. The function also
-- returns where WAL archiving has got, so the caller knows when the point can be restored.
--
-- pg_create_restore_point is a superuser's unless EXECUTE is granted. The migrator grants it
-- to gitdb_owner, whose definer function calls it; a migrator that can't (not a superuser)
-- leaves a notice, and the RPC is PERMISSION_DENIED until an operator runs the GRANT below.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  GRANT EXECUTE ON FUNCTION pg_catalog.pg_create_restore_point(text) TO gitdb_owner;
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'run as a superuser: GRANT EXECUTE ON FUNCTION pg_catalog.pg_create_restore_point(text) TO gitdb_owner';
END
$$;
-- +goose StatementEnd

SET LOCAL ROLE gitdb_owner;

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_create_restore_point(p_actor bigint, p_cred bigint, p_name text,
  OUT lsn text, OUT timeline int, OUT wal_file text, OUT created_at timestamptz,
  OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz,
  OUT archive_failed bigint)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  v_lsn pg_lsn;
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'a restore point needs a site admin');
  IF p_name IS NULL OR p_name !~ '^[A-Za-z0-9._:-]{1,63}$' THEN
    RAISE EXCEPTION 'a restore point''s name is 1 to 63 of [A-Za-z0-9._:-]' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  v_lsn := pg_create_restore_point(p_name);
  lsn := v_lsn::text;
  wal_file := pg_walfile_name(v_lsn);
  timeline := ('x' || substr(wal_file, 1, 8))::bit(32)::int;
  created_at := clock_timestamp();
  archiving := current_setting('archive_mode') <> 'off';
  SELECT a.last_archived_wal, a.last_archived_time, a.failed_count
    INTO last_archived_wal, last_archived_at, archive_failed
    FROM pg_stat_archiver a;
  PERFORM gitdb.audit(NULL, p_actor, p_cred, 'restore_point.create',
    jsonb_build_object('name', p_name, 'lsn', lsn, 'timeline', timeline));
END
$$;
-- +goose StatementEnd

-- pg_walfile_name of a location on a segment's boundary names the segment before it, so
-- current_wal_file = last_archived_wal also when nothing was written since the last switch.
-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_wal_archive(p_actor bigint, p_cred bigint,
  OUT archiving boolean, OUT last_archived_wal text, OUT last_archived_at timestamptz,
  OUT archive_failed bigint, OUT current_wal_file text, OUT now_ timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'WAL archiving''s state needs a site admin');
  archiving := current_setting('archive_mode') <> 'off';
  SELECT a.last_archived_wal, a.last_archived_time, a.failed_count
    INTO last_archived_wal, last_archived_at, archive_failed
    FROM pg_stat_archiver a;
  current_wal_file := CASE WHEN pg_is_in_recovery() THEN NULL ELSE pg_walfile_name(pg_current_wal_lsn()) END;
  now_ := clock_timestamp();
END
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.admin_create_restore_point(bigint, bigint, text), gitdb.admin_wal_archive(bigint, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.admin_create_restore_point(bigint, bigint, text), gitdb.admin_wal_archive(bigint, bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 45, applied_at = now();

RESET ROLE;
