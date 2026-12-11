-- The presence ledger: one row for each org, charge station, connector and UTC day on
-- which the connector was registered to the org and its charge station was connected to
-- the manager or talked to it. It is the one thing that the usage of an org is counted
-- from, and it decides nothing else: a row is written for every active charge station,
-- whatever the state of its tenant.
--
-- A row belongs to the org that owned the charge station when the station was seen, and
-- stays with it when the station moves to another org: a station that moves during a day
-- has a row of that day with each of the two orgs. org_id is not a foreign key: the rows
-- of an org go with DeleteConnectorPresenceForOrg when its tenant is purged.
--
-- evse_id and connector_id are the OCPP ids of the asset model (for OCPP 1.6 the EVSE id
-- is the 1.6 connector id and the connector id is 1). subject_key is the id of the
-- connector in the inventory and in the usage facts when the station was last seen that
-- day. first_seen and last_seen are times of the clock of the manager, never times that
-- a charge station reported, and both lie on the day of the row.
CREATE TABLE IF NOT EXISTS connector_presence_days (
    org_id       UUID         NOT NULL,
    station_key  VARCHAR(80)  NOT NULL,
    evse_id      INTEGER      NOT NULL,
    connector_id INTEGER      NOT NULL,
    subject_key  VARCHAR(120) NOT NULL,
    day          DATE         NOT NULL,
    first_seen   TIMESTAMPTZ  NOT NULL,
    last_seen    TIMESTAMPTZ  NOT NULL,
    PRIMARY KEY (org_id, station_key, evse_id, connector_id, day),
    CONSTRAINT connector_presence_days_connector_check CHECK (evse_id >= 0 AND connector_id >= 0),
    CONSTRAINT connector_presence_days_seen_check CHECK (first_seen <= last_seen),
    CONSTRAINT connector_presence_days_day_check CHECK (
        (first_seen AT TIME ZONE 'UTC')::date = day AND (last_seen AT TIME ZONE 'UTC')::date = day)
);

-- the rows of an org for a day (ListConnectorPresence), and the old days of every org,
-- for their removal. The rows of an org, for its purge, are found through the primary key.
CREATE INDEX IF NOT EXISTS idx_connector_presence_days_day_org
    ON connector_presence_days (day, org_id);
