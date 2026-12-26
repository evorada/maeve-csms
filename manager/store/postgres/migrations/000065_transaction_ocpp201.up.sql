-- What an OCPP 2.0.1 charge station reports about a transaction besides what OCPP 1.6
-- reports too. All three are NULL for the transactions stored before, and for those of
-- OCPP 1.6.
--
-- remote_start_id is the id of the remote start that the station says started the
-- transaction (TransactionType.remoteStartId). charging_state is the charging state that
-- the station reported last (ChargingStateEnumType); the schema of the message checks its
-- values, so the column does not. last_seq_no is the highest seqNo of the
-- TransactionEvents of the transaction that the manager applied: an event that the
-- station sends again, with that seqNo or a lower one, changes nothing (except the end of
-- a transaction that has not ended).
ALTER TABLE transactions ADD COLUMN IF NOT EXISTS remote_start_id INTEGER;
ALTER TABLE transactions ADD COLUMN IF NOT EXISTS charging_state TEXT;
ALTER TABLE transactions ADD COLUMN IF NOT EXISTS last_seq_no INTEGER;
ALTER TABLE transactions DROP CONSTRAINT IF EXISTS transactions_last_seq_no_check;
ALTER TABLE transactions ADD CONSTRAINT transactions_last_seq_no_check CHECK (last_seq_no >= 0);
