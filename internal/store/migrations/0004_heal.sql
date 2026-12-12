-- ---------------------------------------------------------------------------------------------
-- 0004_heal: what a node reads to heal and to sweep (M2.C2, M2.C4, design §7, §11.7).
--
-- Healing applies PostgreSQL's refs exactly (design §7 step 3). ref_log can't stand in for
-- them, because it is pruned once every replica has applied past a generation, so a new
-- replica would have nothing to replay. A node may therefore read refs, but only of repos it
-- holds a replica of. It already has those refs on disk, so this reveals nothing new.
--
-- The incoming sweep (M2.C4) needs the ids of live transactions. A node sees only id and state,
-- and only rows still in 'preparing' or 'promoted'.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

GRANT SELECT ON refs TO gitdb_node;
CREATE POLICY node_hosted ON refs FOR SELECT TO gitdb_node
  USING (EXISTS (SELECT 1 FROM replicas x
                  WHERE x.repo_id = refs.repo_id
                    AND x.node_id = (SELECT gitdb.session_node())
                    AND x.state <> 'removing'));

GRANT SELECT (id, state) ON txns TO gitdb_node;
CREATE POLICY node_live ON txns FOR SELECT TO gitdb_node
  USING (state IN ('preparing', 'promoted'));

UPDATE gitdb.schema_version SET version = 4, applied_at = now();

RESET ROLE;
