-- ---------------------------------------------------------------------------------------------
-- 0013_maintenance: the reconciler's weekly maintenance schedule (M3.M1, design §8.1).
--
-- maintained_at is when a replica last finished its cruft repack and prune; a new replica
-- counts from its creation, so its first one comes a week later. maint_started_at
-- is a lease: while one replica of a repo holds it, no other replica of that repo starts a
-- heavy repack, so at most one of a repo's replicas is busy at a time. A failed run keeps its
-- lease until it expires, which is the retry backoff.
--
-- Forward-only (plan §3): there is no Down section.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE replicas
  ADD COLUMN maintained_at    timestamptz NOT NULL DEFAULT now(),
  ADD COLUMN maint_started_at timestamptz;

UPDATE gitdb.schema_version SET version = 13, applied_at = now();

RESET ROLE;
