-- The commands that eMSPs send to the CPO parties of the multi-party OCPI role, and the
-- reservations that they made. A row refers to its party and its connection together with
-- its org, as the other multi-party OCPI tables do.
--
-- The id of a command is the id of its command in the queue (commands.id) too. There is no
-- foreign key: the commands of the queue have a retention of their own. The request is not
-- kept, as it holds the token of a driver.

CREATE TABLE IF NOT EXISTS ocpi_commands (
    id                  UUID         PRIMARY KEY,
    org_id              UUID         NOT NULL,
    party_ref           VARCHAR(64)  NOT NULL,
    connection_id       UUID         NOT NULL,
    emsp_country_code   VARCHAR(2)   NOT NULL,
    emsp_party_id       VARCHAR(3)   NOT NULL,
    command             VARCHAR(24)  NOT NULL,
    response_url        VARCHAR(255) NOT NULL,
    station_key         VARCHAR(80)  NOT NULL,
    ocpp_reservation_id INTEGER,
    deadline_at         TIMESTAMPTZ  NOT NULL,
    result              VARCHAR(24),
    result_message      TEXT,
    delivered_at        TIMESTAMPTZ,
    created_at          TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_commands_command_check CHECK (command IN ('START_SESSION', 'STOP_SESSION', 'UNLOCK_CONNECTOR', 'RESERVE_NOW', 'CANCEL_RESERVATION')),
    CONSTRAINT ocpi_commands_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id),
    CONSTRAINT ocpi_commands_connection_fk FOREIGN KEY (connection_id, org_id) REFERENCES ocpi_connections (id, org_id)
);
CREATE INDEX IF NOT EXISTS idx_ocpi_commands_overdue ON ocpi_commands (deadline_at) WHERE result IS NULL;
CREATE INDEX IF NOT EXISTS idx_ocpi_commands_reservation ON ocpi_commands (ocpp_reservation_id) WHERE ocpp_reservation_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ocpi_commands_created ON ocpi_commands (created_at);
CREATE INDEX IF NOT EXISTS idx_ocpi_commands_org ON ocpi_commands (org_id);

-- The OCPP ids of the reservations of eMSPs, above those that a caller of the API is
-- likely to choose.
CREATE SEQUENCE IF NOT EXISTS ocpi_ocpp_id_seq AS INTEGER START 1000000000 MINVALUE 1000000000 MAXVALUE 2147483647 CYCLE;

-- Which OCPP reservation the reservation of an eMSP is. Its state is the one of the row of
-- reservations with that id, which exists once the station accepted it (no foreign key: it
-- does not exist before). OCPI ids are case-insensitive.
CREATE TABLE IF NOT EXISTS ocpi_reservations (
    ocpp_reservation_id INTEGER     PRIMARY KEY,
    org_id              UUID        NOT NULL,
    party_ref           VARCHAR(64) NOT NULL,
    connection_id       UUID        NOT NULL,
    emsp_country_code   VARCHAR(2)  NOT NULL,
    emsp_party_id       VARCHAR(3)  NOT NULL,
    reservation_id      VARCHAR(36) NOT NULL,
    station_key         VARCHAR(80) NOT NULL,
    evse_uid            VARCHAR(36),
    expiry_date         TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ocpi_reservations_party_fk FOREIGN KEY (party_ref, org_id) REFERENCES ocpi_tenant_parties (id, org_id),
    CONSTRAINT ocpi_reservations_connection_fk FOREIGN KEY (connection_id, org_id) REFERENCES ocpi_connections (id, org_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ocpi_reservations_key ON ocpi_reservations (party_ref, emsp_country_code, emsp_party_id, upper(reservation_id));
CREATE INDEX IF NOT EXISTS idx_ocpi_reservations_expiry ON ocpi_reservations (expiry_date);
CREATE INDEX IF NOT EXISTS idx_ocpi_reservations_org ON ocpi_reservations (org_id);
