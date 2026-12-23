-- ---------------------------------------------------------------------------------------------
-- 0043_reusable_ssh_keys: a revoked SSH key may be registered again.
--
-- credentials.lookup was unique over every row, revoked ones included, so a key once removed
-- could never be added back, for its owner or anyone else. Only live credentials need a unique
-- lookup: gitdb.lookup_credential already skips revoked ones. A token's lookup is the SHA-256
-- of 32 random bytes, so this changes nothing for tokens.
--
-- Forward-only (plan §3): there is no Down section. The previous release never inserts a
-- lookup that is live twice, which is all the index keeps out.
-- ---------------------------------------------------------------------------------------------

-- +goose Up
SET LOCAL ROLE gitdb_owner;

ALTER TABLE credentials DROP CONSTRAINT credentials_lookup_key;
CREATE UNIQUE INDEX credentials_live_lookup ON credentials (lookup) WHERE revoked_at IS NULL;

UPDATE gitdb.schema_version SET version = 43, applied_at = now();

RESET ROLE;
