-- ---------------------------------------------------------------------------------------------
-- 0037_pr_merge_context: ref_log records the forge pull request an API write merged (M6.H1).
--
-- A public API write may say it merges a forge pull request (WriteHeader.pull_request): its
-- number, the head the forge approved, the base it checked against and the fork the head
-- came from. PolicyHook gets it, and the CAS writes it here with the commit, in the same
-- transaction, as {"number", "head_oid", "base_oid", "head_repository_id"}. NULL for pushes and
-- for writes that don't say. The ref event stream doesn't carry it: the forge made the call.
--
-- Forward-only (plan §3): there is no Down section. The previous release's routers leave it NULL.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE ref_log ADD COLUMN pull_request jsonb
  CHECK (pull_request IS NULL OR (jsonb_typeof(pull_request) = 'object' AND (pull_request->>'number')::bigint > 0));

UPDATE gitdb.schema_version SET version = 37, applied_at = now();

RESET ROLE;
