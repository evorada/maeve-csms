-- The OCPP frames of the charge stations, both directions, per org and station. The table
-- is partitioned by the UTC day of ts. The manager attaches the partition of each day
-- ahead of time (EnsureMessageLogPartitions, at startup and every hour) and detaches and
-- drops those older than the retention (PruneMessageLog). The migration creates no
-- partition, and there is no DEFAULT partition: attaching a day later would have to scan
-- it. The primary key contains the partition key, as PostgreSQL requires; the indexes of
-- the table are created on every partition.
CREATE TABLE IF NOT EXISTS ocpp_message_log (
    id                BIGSERIAL,
    ts                TIMESTAMPTZ  NOT NULL,
    org_id            UUID         NOT NULL,
    station_key       VARCHAR(80)  NOT NULL,
    ocpp_version      VARCHAR(8)   NOT NULL,
    direction         VARCHAR(3)   NOT NULL,
    message_type      SMALLINT     NOT NULL,
    action            VARCHAR(64)  NOT NULL,
    message_id        VARCHAR(64)  NOT NULL,
    payload           JSONB,
    error_code        VARCHAR(64),
    error_description TEXT,
    payload_bytes     INTEGER      NOT NULL DEFAULT 0,
    truncated         BOOLEAN      NOT NULL DEFAULT false,
    trace_id          VARCHAR(32),
    PRIMARY KEY (ts, id),
    CONSTRAINT ocpp_message_log_direction_check CHECK (direction IN ('in', 'out')),
    CONSTRAINT ocpp_message_log_message_type_check CHECK (message_type IN (2, 3, 4)),
    CONSTRAINT ocpp_message_log_payload_bytes_check CHECK (payload_bytes >= 0)
) PARTITION BY RANGE (ts);

-- the frames of a station, the newest first (QueryMessageLog), and the frames of an org
-- (DeleteMessageLogForOrg)
CREATE INDEX IF NOT EXISTS idx_ocpp_message_log_station_ts
    ON ocpp_message_log (org_id, station_key, ts DESC, id DESC);
-- the frames of a message id: the reply to a call, and an exchange
CREATE INDEX IF NOT EXISTS idx_ocpp_message_log_station_msgid
    ON ocpp_message_log (station_key, message_id);
