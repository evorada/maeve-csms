-- The token groups, their tokens and the CDRs stay; a new up migration gives every token
-- group the version 1 again.
DROP INDEX IF EXISTS idx_cdrs_org_created;
ALTER TABLE token_groups DROP COLUMN IF EXISTS version;
