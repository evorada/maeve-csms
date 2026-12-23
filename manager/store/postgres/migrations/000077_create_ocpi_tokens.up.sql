-- The tokens that eMSPs send to the CPO parties of the multi-party OCPI role (OCPI Token).
-- They are not in the tokens table: the eMSP is their source of truth, and each is valid
-- only at the locations of the party that received it. A row refers to its party and its
-- connection together with its org, as the other multi-party OCPI tables do.
--
-- OCPI ids are case-insensitive: the uid is kept as it came, and the same uid in another
-- case is the same token.

CREATE TABLE IF NOT EXISTS ocpi_tokens (
    org_id               UUID        NOT NULL,
    party_ref            VARCHAR(64) NOT NULL,
    connection_id        UUID        NOT NULL,
    country_code         VARCHAR(2)  NOT NULL,
    party_id             VARCHAR(3)  NOT NULL,
    uid                  VARCHAR(36) NOT NULL,
    type                 VARCHAR(16) NOT NULL,
    contract_id          VARCHAR(36) NOT NULL,
    visual_number        VARCHAR(64),
    issuer               VARCHAR(64) NOT NULL,
    group_id             VARCHAR(36),
    valid                BOOLEAN     NOT NULL,
    whitelist            VARCHAR(16) NOT NULL,
    language             VARCHAR(2),
    default_profile_type VARCHAR(16),
    energy_contract      JSONB,
    last_updated         TIMESTAMPTZ NOT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_tokens_type_check CHECK (type IN ('AD_HOC_USER', 'APP_USER', 'OTHER', 'RFID')),
    CONSTRAINT ocpi_tokens_whitelist_check CHECK (whitelist IN ('ALWAYS', 'ALLOWED', 'ALLOWED_OFFLINE', 'NEVER')),
    CONSTRAINT ocpi_tokens_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id),
    CONSTRAINT ocpi_tokens_connection_fk FOREIGN KEY (connection_id, org_id) REFERENCES ocpi_connections (id, org_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ocpi_tokens_key ON ocpi_tokens (party_ref, upper(uid), country_code, party_id, type);
CREATE INDEX IF NOT EXISTS idx_ocpi_tokens_connection ON ocpi_tokens (connection_id, country_code, party_id, upper(uid), type);
CREATE INDEX IF NOT EXISTS idx_ocpi_tokens_org ON ocpi_tokens (org_id);
