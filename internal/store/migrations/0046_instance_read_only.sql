-- ---------------------------------------------------------------------------------------------
-- 0046_instance_read_only: one switch that makes all of gitdb read-only, and its version.
--
-- A repo's read_only (0001) holds one repo still during a transfer. This holds every repo, for
-- a cell's maintenance window (Hagane's `hagane maintenance on`) and for gitdb's own upgrades:
-- reads keep being served; every ref write, every API write and the reconciler's loops that
-- change repos stop until it's off. It's needed in gitdb itself because gitdb-native tokens
-- and SVIDs push without Hagane being asked.
--
-- One row, granted to no role: it's read and set only through the functions below. The router
-- reads it in every ref CAS (Commit and SetHead), so a write that commits after the switch is
-- refused however long ago it began; it also caches it for a couple of seconds to refuse
-- writes before they send objects to the nodes.
--
-- source says who turned it on ('hagane', 'gitdb-admin', ...). Turning it on while it's on
-- keeps the first source and reason, and turning it off only clears it for the same source,
-- unless forced: Hagane's window ending doesn't end an upgrade gitdb-admin started.
--
-- gitdb.admin_set_read_only and gitdb.admin_instance are the AdminService's (SetReadOnly and
-- GetVersion), for site admins; gitdb.set_instance_read_only and gitdb.instance_mode are
-- gitdb-admin's, as the migrator. Each change is audited as instance.read_only or instance.writable.
--
-- Forward-only (plan §3): there is no Down section. The previous release never reads the row,
-- so during the rollout it keeps writing: turn the switch on after the rollout.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

CREATE TABLE instance_mode (
  id        boolean     PRIMARY KEY DEFAULT true CHECK (id),
  read_only boolean     NOT NULL DEFAULT false,
  reason    text        NOT NULL DEFAULT '',
  source    text        NOT NULL DEFAULT '',
  set_by    text        NOT NULL DEFAULT '',
  since     timestamptz
);
INSERT INTO instance_mode DEFAULT VALUES;

-- The reason while read-only, NULL while writable.
-- +goose StatementBegin
CREATE FUNCTION gitdb.instance_read_only() RETURNS text
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT CASE WHEN read_only THEN reason END FROM instance_mode
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.set_instance_read_only(p_on boolean, p_reason text, p_source text, p_by text,
  p_force boolean, p_actor bigint DEFAULT NULL, p_cred bigint DEFAULT NULL,
  OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  m instance_mode;
BEGIN
  SELECT * INTO m FROM instance_mode FOR UPDATE;
  IF p_on THEN
    IF coalesce(btrim(p_reason), '') = '' THEN
      RAISE EXCEPTION 'read-only needs a reason' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF NOT m.read_only THEN
      UPDATE instance_mode SET read_only = true, reason = p_reason, source = coalesce(p_source, ''),
        set_by = coalesce(p_by, ''), since = clock_timestamp()
        RETURNING * INTO m;
      PERFORM gitdb.audit(NULL, p_actor, p_cred, 'instance.read_only',
        jsonb_build_object('reason', p_reason, 'source', m.source, 'by', m.set_by));
    END IF;
  ELSIF m.read_only AND (p_force OR m.source = coalesce(p_source, '')) THEN
    UPDATE instance_mode SET read_only = false, reason = '', source = '', set_by = '', since = clock_timestamp()
      RETURNING * INTO m;
    PERFORM gitdb.audit(NULL, p_actor, p_cred, 'instance.writable',
      jsonb_build_object('source', coalesce(p_source, ''), 'by', coalesce(p_by, ''), 'forced', p_force));
  END IF;
  read_only := m.read_only; reason := m.reason; source := m.source; set_by := m.set_by; since := m.since;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_set_read_only(p_actor bigint, p_cred bigint, p_on boolean, p_reason text,
  p_source text, p_force boolean,
  OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'read-only needs a site admin');
  SELECT s.read_only, s.reason, s.source, s.set_by, s.since INTO read_only, reason, source, set_by, since
    FROM gitdb.set_instance_read_only(p_on, p_reason, p_source,
      (SELECT name FROM principals WHERE id = p_actor), p_force, p_actor, p_cred) s;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gitdb.admin_instance(p_actor bigint, p_cred bigint,
  OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz,
  OUT schema_version int, OUT min_binary int)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
  PERFORM gitdb.require(gitdb.is_site_admin(p_actor, p_cred), 'gitdb''s version needs a site admin');
  SELECT m.read_only, m.reason, m.source, m.set_by, m.since INTO read_only, reason, source, set_by, since
    FROM instance_mode m;
  SELECT v.version, v.min_binary INTO schema_version, min_binary FROM gitdb.schema_version v;
END
$$;
-- +goose StatementEnd

-- The switch as it stands, for gitdb-admin readonly status.
-- +goose StatementBegin
CREATE FUNCTION gitdb.instance_mode(
  OUT read_only boolean, OUT reason text, OUT source text, OUT set_by text, OUT since timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
  SELECT read_only, reason, source, set_by, since FROM instance_mode
$$;
-- +goose StatementEnd

REVOKE ALL ON FUNCTION gitdb.instance_read_only(), gitdb.instance_mode(),
  gitdb.set_instance_read_only(boolean, text, text, text, boolean, bigint, bigint),
  gitdb.admin_set_read_only(bigint, bigint, boolean, text, text, boolean),
  gitdb.admin_instance(bigint, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION gitdb.instance_read_only() TO gitdb_router, gitdb_reconciler;
GRANT EXECUTE ON FUNCTION gitdb.set_instance_read_only(boolean, text, text, text, boolean, bigint, bigint),
  gitdb.instance_read_only(), gitdb.instance_mode() TO gitdb_migrator;
GRANT EXECUTE ON FUNCTION gitdb.admin_set_read_only(bigint, bigint, boolean, text, text, boolean),
  gitdb.admin_instance(bigint, bigint) TO gitdb_router;

UPDATE gitdb.schema_version SET version = 46, applied_at = now();

RESET ROLE;
