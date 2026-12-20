-- The remote start, the charging state and the last seqNo of the OCPP 2.0.1 transactions
-- are lost. Without the last seqNo, an event that a station sends again after the older
-- version runs is applied again: its meter values are stored twice.
ALTER TABLE transactions DROP CONSTRAINT IF EXISTS transactions_last_seq_no_check;
ALTER TABLE transactions DROP COLUMN IF EXISTS last_seq_no;
ALTER TABLE transactions DROP COLUMN IF EXISTS charging_state;
ALTER TABLE transactions DROP COLUMN IF EXISTS remote_start_id;
