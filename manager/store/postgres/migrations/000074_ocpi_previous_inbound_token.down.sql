-- The old tokens of the rotations that are under way stop working.
DROP INDEX IF EXISTS ocpi_connections_previous_inbound_token;
ALTER TABLE ocpi_connections DROP COLUMN IF EXISTS previous_inbound_token_hash;
