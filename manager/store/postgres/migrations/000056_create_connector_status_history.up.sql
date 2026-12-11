-- The history of the charge stations: every change of the status, the error code or the
-- vendor error code that a connector reported (kind 'connector'; connector 0 is the charge
-- station as a whole), and every connection of a charge station that opened or closed
-- (kind 'connectivity', status 'Connected' or 'Disconnected', evse_id and connector_id 0).
-- The current status of a connector stays in connector_status.
--
-- A row belongs to the org that owned the charge station when the row was recorded, and
-- stays with it when the station moves to another org. org_id is not a foreign key: the
-- rows of an org go with DeleteStatusHistoryForOrg when its tenant is purged.
--
-- evse_id is 0 for OCPP 1.6. effective_at is the time of the change, which orders the
-- history: the time that the charge station gave when it is plausible, else the time the
-- manager received it; station_timestamp is what the station gave, recorded_at when the
-- row was written. The table is not partitioned: a connector has a few rows a day, and a
-- daily job deletes the rows older than the retention (PruneStatusHistory).
CREATE TABLE IF NOT EXISTS connector_status_history (
    id                BIGSERIAL    PRIMARY KEY,
    org_id            UUID         NOT NULL,
    station_key       VARCHAR(80)  NOT NULL,
    evse_id           INTEGER      NOT NULL DEFAULT 0,
    connector_id      INTEGER      NOT NULL DEFAULT 0,
    kind              VARCHAR(16)  NOT NULL,
    status            VARCHAR(32)  NOT NULL,
    error_code        VARCHAR(64),
    info              TEXT,
    vendor_id         TEXT,
    vendor_error_code TEXT,
    station_timestamp TIMESTAMPTZ,
    effective_at      TIMESTAMPTZ  NOT NULL,
    recorded_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT connector_status_history_kind_check CHECK (kind IN ('connector', 'connectivity')),
    CONSTRAINT connector_status_history_subject_check CHECK (evse_id >= 0 AND connector_id >= 0)
);

-- one timeline (a connector, a station as a whole, the connection of a station), the
-- newest first: the last status before a time, and the changes of a period
CREATE INDEX IF NOT EXISTS idx_connector_status_history_subject
    ON connector_status_history (org_id, station_key, kind, evse_id, connector_id, effective_at DESC, id DESC);
-- everything about a station, the newest first (ListStatusHistory), and the rows of an
-- org (DeleteStatusHistoryForOrg)
CREATE INDEX IF NOT EXISTS idx_connector_status_history_station
    ON connector_status_history (org_id, station_key, effective_at DESC, id DESC);
-- the old rows of every org, for their removal
CREATE INDEX IF NOT EXISTS idx_connector_status_history_effective_at
    ON connector_status_history (effective_at);
