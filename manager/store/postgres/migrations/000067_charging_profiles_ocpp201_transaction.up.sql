-- The transaction of a TxProfile of an OCPP 2.0.1 charge station, whose transaction ids
-- are strings: the session limits of OCPP 2.0.1 and the TxProfiles that end with their
-- transaction find their profiles by it. transaction_id stays the transaction of an
-- OCPP 1.6 TxProfile. NULL for every profile stored before, and for the profiles that
-- name no transaction.
ALTER TABLE charging_profiles ADD COLUMN IF NOT EXISTS ocpp201_transaction_id TEXT;
