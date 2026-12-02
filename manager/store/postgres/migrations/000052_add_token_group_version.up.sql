-- The version of a token group counts its changes: 1 for a new group, one more with
-- every update. An update names the version that it changes, so that of two changes that
-- start from the same version only one is stored.
ALTER TABLE token_groups ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;

-- For the lists and the exports of the CDRs of a period by the time at which they were
-- stored (the other period is the start of the session: idx_cdrs_org_start).
CREATE INDEX IF NOT EXISTS idx_cdrs_org_created ON cdrs(org_id, created_at, id);
