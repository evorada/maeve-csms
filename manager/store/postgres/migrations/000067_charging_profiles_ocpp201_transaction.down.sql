-- The transactions of the TxProfiles of OCPP 2.0.1 are lost; the profiles stay. Those
-- profiles are no longer removed when their transaction ends, and no longer answered as
-- the limit of their session.
ALTER TABLE charging_profiles DROP COLUMN IF EXISTS ocpp201_transaction_id;
