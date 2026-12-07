-- The rules, the record of when they were triggered and the token group that was recorded
-- with each transaction are lost; the transactions, the tokens and the token groups stay.
-- After a new up migration no transaction counts for a token group until new ones start.
DROP INDEX IF EXISTS idx_transactions_org_token_group_start;
DROP INDEX IF EXISTS idx_transactions_org_token_start;
ALTER TABLE transactions DROP COLUMN IF EXISTS token_group_id;
DROP TABLE IF EXISTS session_rule_events;
DROP TABLE IF EXISTS session_rules;
