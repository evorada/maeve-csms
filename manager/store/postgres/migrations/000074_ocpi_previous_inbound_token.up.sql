-- While the platform rotates the token that a peer calls us with, the old token and the
-- new one both work: the hash of the old one is kept here until the peer confirms the new
-- credentials, the next rotation starts, the peer sends new credentials or the connection
-- is closed. A SHA-256, never a token; unique when set, like inbound_token_hash. That a
-- hash is in neither column of another connection is checked by the store.
ALTER TABLE ocpi_connections ADD COLUMN previous_inbound_token_hash BYTEA;
ALTER TABLE ocpi_connections ADD CONSTRAINT ocpi_connections_previous_inbound_token_hash_check
    CHECK (octet_length(previous_inbound_token_hash) = 32);
CREATE UNIQUE INDEX IF NOT EXISTS ocpi_connections_previous_inbound_token
    ON ocpi_connections (previous_inbound_token_hash) WHERE previous_inbound_token_hash IS NOT NULL;
