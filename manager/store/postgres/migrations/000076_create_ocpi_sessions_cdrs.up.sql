-- The sessions and CDRs of the multi-party OCPI CPO role: the authorizations of roaming
-- tokens by eMSPs, the OCPI sessions that the transactions of such tokens are projected
-- as, and the OCPI CDRs of their CDRs. Like the other multi-party OCPI tables, a row
-- refers to its party together with its org (party ids are the platform's text ids of up
-- to 64 characters).
--
-- The ids have the sizes of what they hold: OCPI ids of up to 36 characters (token uids,
-- authorization references, location, EVSE and connector ids), station keys of up to 80,
-- transaction ids of up to 36 (64 leaves room) and CDR ids of up to 39.
--
-- A row refers to its connection and its session with its org too, so a reference never
-- crosses orgs; the connections get the key for that.

ALTER TABLE ocpi_connections ADD CONSTRAINT ocpi_connections_org_unique UNIQUE (id, org_id);

CREATE TABLE IF NOT EXISTS ocpi_authorizations (
    id                      UUID        PRIMARY KEY,
    org_id                  UUID        NOT NULL,
    party_ref               VARCHAR(64) NOT NULL,
    connection_id           UUID        NOT NULL,
    auth_method             VARCHAR(16) NOT NULL,
    authorization_reference VARCHAR(36),
    token                   JSONB       NOT NULL,
    token_uid               VARCHAR(36) NOT NULL,
    emsp_country_code       VARCHAR(2)  NOT NULL,
    emsp_party_id           VARCHAR(3)  NOT NULL,
    station_key             VARCHAR(80) NOT NULL,
    location_id             VARCHAR(36) NOT NULL,
    evse_uid                VARCHAR(36),
    connector_id            VARCHAR(36),
    expires_at              TIMESTAMPTZ NOT NULL,
    consumed_by_session     UUID,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_authorizations_auth_method_check CHECK (auth_method IN ('AUTH_REQUEST', 'COMMAND', 'WHITELIST')),
    CONSTRAINT ocpi_authorizations_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id),
    CONSTRAINT ocpi_authorizations_connection_fk FOREIGN KEY (connection_id, org_id) REFERENCES ocpi_connections (id, org_id)
);
CREATE INDEX IF NOT EXISTS idx_ocpi_authorizations_lookup ON ocpi_authorizations (org_id, station_key, token_uid, created_at DESC)
    WHERE consumed_by_session IS NULL;
CREATE INDEX IF NOT EXISTS idx_ocpi_authorizations_created ON ocpi_authorizations (created_at);
CREATE INDEX IF NOT EXISTS idx_ocpi_authorizations_org ON ocpi_authorizations (org_id);

CREATE TABLE IF NOT EXISTS ocpi_sessions (
    id                UUID        PRIMARY KEY,
    org_id            UUID        NOT NULL,
    party_ref         VARCHAR(64) NOT NULL,
    connection_id     UUID        NOT NULL,
    emsp_country_code VARCHAR(2)  NOT NULL,
    emsp_party_id     VARCHAR(3)  NOT NULL,
    station_key       VARCHAR(80) NOT NULL,
    transaction_id    VARCHAR(64) NOT NULL,
    -- the purge of the authorizations leaves the session with its data
    authorization_id  UUID        REFERENCES ocpi_authorizations (id) ON DELETE SET NULL,
    status            VARCHAR(16) NOT NULL,
    data              JSONB       NOT NULL,
    last_updated      TIMESTAMPTZ NOT NULL,
    last_pushed_at    TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_sessions_status_check CHECK (status IN ('ACTIVE', 'COMPLETED', 'INVALID')),
    CONSTRAINT ocpi_sessions_transaction_unique UNIQUE (station_key, transaction_id),
    CONSTRAINT ocpi_sessions_org_unique UNIQUE (id, org_id),
    CONSTRAINT ocpi_sessions_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id),
    CONSTRAINT ocpi_sessions_connection_fk FOREIGN KEY (connection_id, org_id) REFERENCES ocpi_connections (id, org_id)
);
CREATE INDEX IF NOT EXISTS idx_ocpi_sessions_emsp ON ocpi_sessions (party_ref, emsp_country_code, emsp_party_id, last_updated, id);
CREATE INDEX IF NOT EXISTS idx_ocpi_sessions_connection ON ocpi_sessions (connection_id, last_updated, id);
CREATE INDEX IF NOT EXISTS idx_ocpi_sessions_authorization ON ocpi_sessions (authorization_id);
CREATE INDEX IF NOT EXISTS idx_ocpi_sessions_org ON ocpi_sessions (org_id);

CREATE TABLE IF NOT EXISTS ocpi_cdrs (
    id                VARCHAR(39) PRIMARY KEY,
    org_id            UUID        NOT NULL,
    party_ref         VARCHAR(64) NOT NULL,
    connection_id     UUID        NOT NULL,
    emsp_country_code VARCHAR(2)  NOT NULL,
    emsp_party_id     VARCHAR(3)  NOT NULL,
    session_id        UUID,
    credit            BOOLEAN     NOT NULL DEFAULT FALSE,
    data              JSONB       NOT NULL,
    last_updated      TIMESTAMPTZ NOT NULL,
    delivered_at      TIMESTAMPTZ,
    peer_location_url TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_cdrs_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id),
    CONSTRAINT ocpi_cdrs_connection_fk FOREIGN KEY (connection_id, org_id) REFERENCES ocpi_connections (id, org_id),
    CONSTRAINT ocpi_cdrs_session_fk FOREIGN KEY (session_id, org_id) REFERENCES ocpi_sessions (id, org_id)
);
CREATE INDEX IF NOT EXISTS idx_ocpi_cdrs_emsp ON ocpi_cdrs (party_ref, emsp_country_code, emsp_party_id, last_updated, id);
CREATE INDEX IF NOT EXISTS idx_ocpi_cdrs_connection ON ocpi_cdrs (connection_id, last_updated, id);
CREATE INDEX IF NOT EXISTS idx_ocpi_cdrs_undelivered ON ocpi_cdrs (party_ref, emsp_country_code, emsp_party_id) WHERE delivered_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_ocpi_cdrs_session ON ocpi_cdrs (session_id);
CREATE INDEX IF NOT EXISTS idx_ocpi_cdrs_org ON ocpi_cdrs (org_id);
