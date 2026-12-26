-- The multi-party OCPI CPO role: the CPO parties that each org owns, the connections of
-- each party to OCPI peers with their sync state and hub party list, a durable push queue
-- and a location index for OCPI delta queries. The legacy single-party tables
-- (ocpi_registrations, ocpi_parties) are not touched: the two never share data.
--
-- The id of a party is the platform's party id (Tenant.Parties[].Id), which is text of up
-- to 64 characters, as party_ref of asset_locations and tariffs is. A connection and an
-- entry of the location index refer to their party together with its org, so they are
-- always in the org of their party; a party never moves to another org. A token is only
-- ever stored sealed (outbound) or as its SHA-256 (inbound).

-- the merge precedence of the operations of a push: PATCH < POST < PUT < DELETE
CREATE OR REPLACE FUNCTION ocpi_push_rank(operation TEXT) RETURNS INTEGER
    LANGUAGE SQL IMMUTABLE PARALLEL SAFE
AS $$ SELECT CASE operation WHEN 'DELETE' THEN 4 WHEN 'PUT' THEN 3 WHEN 'POST' THEN 2 ELSE 1 END $$;

CREATE TABLE IF NOT EXISTS ocpi_tenant_parties (
    id           VARCHAR(64) PRIMARY KEY,
    org_id       UUID        NOT NULL,
    role         VARCHAR(8)  NOT NULL DEFAULT 'CPO',
    country_code VARCHAR(2)  NOT NULL,
    party_id     VARCHAR(3)  NOT NULL,
    internal     BOOLEAN     NOT NULL,
    name         TEXT        NOT NULL,
    website      TEXT,
    logo_url     TEXT,
    status       VARCHAR(16) NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_tenant_parties_role_check CHECK (role = 'CPO'),
    CONSTRAINT ocpi_tenant_parties_country_code_check CHECK (country_code ~ '^[A-Z]{2}$'),
    CONSTRAINT ocpi_tenant_parties_party_id_check CHECK (party_id ~ '^[A-Z0-9]{3}$'),
    CONSTRAINT ocpi_tenant_parties_status_check CHECK (status IN ('active', 'draft', 'retired')),
    CONSTRAINT ocpi_tenant_parties_internal_xx CHECK (internal = (country_code = 'XX')),
    CONSTRAINT ocpi_tenant_parties_code_unique UNIQUE (country_code, party_id, role),
    -- what the connections and the location index refer to: a party with its org
    CONSTRAINT ocpi_tenant_parties_org_unique UNIQUE (id, org_id)
);
CREATE INDEX IF NOT EXISTS idx_ocpi_tenant_parties_org ON ocpi_tenant_parties (org_id);

CREATE TABLE IF NOT EXISTS ocpi_connections (
    id                        UUID        PRIMARY KEY,
    org_id                    UUID        NOT NULL,
    party_ref                 VARCHAR(64) NOT NULL,
    name                      TEXT        NOT NULL,
    kind                      VARCHAR(16) NOT NULL,
    purpose                   VARCHAR(16) NOT NULL DEFAULT 'roaming',
    status                    VARCHAR(16) NOT NULL,
    initiated_by              VARCHAR(8)  NOT NULL,
    version                   VARCHAR(8),
    peer_versions_url         TEXT,
    peer_version_url          TEXT,
    peer_roles                JSONB       NOT NULL DEFAULT '[]'::jsonb,
    peer_endpoints            JSONB       NOT NULL DEFAULT '[]'::jsonb,
    inbound_token_hash        BYTEA,
    outbound_token_key_id     VARCHAR(32),
    outbound_token_ciphertext BYTEA,
    disabled_modules          TEXT[]      NOT NULL DEFAULT '{}',
    last_error                TEXT,
    registered_at             TIMESTAMPTZ,
    created_at                TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at                TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_connections_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id),
    CONSTRAINT ocpi_connections_kind_check CHECK (kind IN ('direct', 'hub', 'internal')),
    CONSTRAINT ocpi_connections_purpose_check CHECK (purpose IN ('roaming', 'adhoc')),
    CONSTRAINT ocpi_connections_status_check
        CHECK (status IN ('pending', 'registering', 'connected', 'suspended', 'failed', 'closed')),
    CONSTRAINT ocpi_connections_initiated_by_check CHECK (initiated_by IN ('peer', 'us')),
    -- a SHA-256, never a token
    CONSTRAINT ocpi_connections_inbound_token_hash_check CHECK (octet_length(inbound_token_hash) = 32),
    CONSTRAINT ocpi_connections_outbound_token_check
        CHECK ((outbound_token_key_id IS NULL) = (outbound_token_ciphertext IS NULL))
);
CREATE UNIQUE INDEX IF NOT EXISTS ocpi_connections_inbound_token
    ON ocpi_connections (inbound_token_hash) WHERE inbound_token_hash IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ocpi_connections_party ON ocpi_connections (party_ref, status);
CREATE INDEX IF NOT EXISTS idx_ocpi_connections_org ON ocpi_connections (org_id);
CREATE INDEX IF NOT EXISTS idx_ocpi_connections_peer_roles ON ocpi_connections USING GIN (peer_roles jsonb_path_ops);

-- the last sync of each module of a connection, per direction
CREATE TABLE IF NOT EXISTS ocpi_connection_modules (
    connection_id        UUID        NOT NULL REFERENCES ocpi_connections (id) ON DELETE CASCADE,
    module               VARCHAR(32) NOT NULL,
    direction            VARCHAR(8)  NOT NULL,
    last_success_at      TIMESTAMPTZ,
    last_failure_at      TIMESTAMPTZ,
    last_error           TEXT,
    consecutive_failures INTEGER     NOT NULL DEFAULT 0,
    PRIMARY KEY (connection_id, module, direction),
    CONSTRAINT ocpi_connection_modules_direction_check CHECK (direction IN ('push', 'pull', 'serve'))
);

-- the parties that a hub connection lists (hubclientinfo)
CREATE TABLE IF NOT EXISTS ocpi_hub_parties (
    connection_id UUID        NOT NULL REFERENCES ocpi_connections (id) ON DELETE CASCADE,
    country_code  VARCHAR(2)  NOT NULL,
    party_id      VARCHAR(3)  NOT NULL,
    role          VARCHAR(8)  NOT NULL,
    status        VARCHAR(16) NOT NULL,
    last_updated  TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (connection_id, country_code, party_id, role),
    CONSTRAINT ocpi_hub_parties_status_check CHECK (status IN ('CONNECTED', 'OFFLINE', 'PLANNED', 'SUSPENDED'))
);
CREATE INDEX IF NOT EXISTS idx_ocpi_hub_parties_party ON ocpi_hub_parties (country_code, party_id);

-- The pushes to the peers. One pending item at most per object of a module of a
-- connection: a new push of the object merges into it. An item that is in flight is not
-- changed by a new push; that makes a second, pending item.
CREATE TABLE IF NOT EXISTS ocpi_push_queue (
    id              BIGSERIAL    PRIMARY KEY,
    connection_id   UUID         NOT NULL REFERENCES ocpi_connections (id) ON DELETE CASCADE,
    module          VARCHAR(32)  NOT NULL,
    object_key      VARCHAR(255) NOT NULL,
    operation       VARCHAR(8)   NOT NULL,
    payload         JSONB,
    to_country_code VARCHAR(2),
    to_party_id     VARCHAR(3),
    status          VARCHAR(16)  NOT NULL DEFAULT 'pending',
    attempts        INTEGER      NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    claimed_until   TIMESTAMPTZ,
    last_error      TEXT,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_push_queue_operation_check CHECK (operation IN ('PATCH', 'POST', 'PUT', 'DELETE')),
    CONSTRAINT ocpi_push_queue_status_check CHECK (status IN ('pending', 'in_flight', 'failed')),
    CONSTRAINT ocpi_push_queue_attempts_check CHECK (attempts >= 0)
);
CREATE UNIQUE INDEX IF NOT EXISTS ocpi_push_queue_pending_key
    ON ocpi_push_queue (connection_id, module, object_key) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_ocpi_push_queue_due
    ON ocpi_push_queue (next_attempt_at, id) WHERE status IN ('pending', 'in_flight');
CREATE INDEX IF NOT EXISTS idx_ocpi_push_queue_connection ON ocpi_push_queue (connection_id, status);

-- When each location of a party last changed as OCPI sees it, and whether it is published.
-- Derived from the asset model; the location is not a foreign key (the index is written
-- from events).
CREATE TABLE IF NOT EXISTS ocpi_location_index (
    location_id  VARCHAR(36) PRIMARY KEY,
    org_id       UUID        NOT NULL,
    party_ref    VARCHAR(64) NOT NULL,
    publish      BOOLEAN     NOT NULL,
    last_updated TIMESTAMPTZ NOT NULL,
    CONSTRAINT ocpi_location_index_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id)
);
CREATE INDEX IF NOT EXISTS idx_ocpi_location_index_party ON ocpi_location_index (party_ref, last_updated, location_id);
CREATE INDEX IF NOT EXISTS idx_ocpi_location_index_org ON ocpi_location_index (org_id);
