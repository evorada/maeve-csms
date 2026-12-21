-- The monitors of the variables of the OCPP 2.0.1 charge stations, with the id that the
-- charge station gave each of them (monitor_id): a charge station numbers its monitors
-- itself, so two charge stations can both have a monitor 1. id stays the key of a row.
-- monitor_id is NULL while the charge station has not accepted the monitor yet (status
-- Pending): the CSMS asked for it with the command command_id. status is Accepted, the
-- status of a refusal of the charge station (Rejected, UnknownComponent, ...), or Clearing
-- while the CSMS asks the charge station to remove it. source says whether the CSMS asked
-- for the monitor ('csms') or a report of the charge station named it ('report'). A
-- monitor stored before gets its id as its monitor id: that is the id that the manager
-- wrote it with.
--
-- org_id, here and in charge_station_event, is the org of the charge station: the one it
-- had when the row was written, which a transfer of the charge station changes. The rows
-- of an org are exported and purged by it. The rows that are there get the org that
-- their charge station has now.
ALTER TABLE variable_monitoring
    ADD COLUMN IF NOT EXISTS org_id       UUID,
    ADD COLUMN IF NOT EXISTS monitor_id   INTEGER,
    ADD COLUMN IF NOT EXISTS evse_id      INTEGER,
    ADD COLUMN IF NOT EXISTS connector_id INTEGER,
    ADD COLUMN IF NOT EXISTS status       VARCHAR(24) NOT NULL DEFAULT 'Accepted',
    ADD COLUMN IF NOT EXISTS source       VARCHAR(8)  NOT NULL DEFAULT 'csms',
    ADD COLUMN IF NOT EXISTS command_id   UUID,
    ADD COLUMN IF NOT EXISTS updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW();
ALTER TABLE variable_monitoring DROP CONSTRAINT IF EXISTS variable_monitoring_source_check;
ALTER TABLE variable_monitoring ADD CONSTRAINT variable_monitoring_source_check CHECK (source IN ('csms', 'report'));
UPDATE variable_monitoring v
SET monitor_id = COALESCE(v.monitor_id, v.id), org_id = cs.org_id, updated_at = v.created_at
FROM charge_stations cs
WHERE cs.charge_station_id = v.charge_station_id;
ALTER TABLE variable_monitoring ALTER COLUMN org_id SET NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_variable_monitoring_station_monitor
    ON variable_monitoring (charge_station_id, monitor_id) WHERE monitor_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_variable_monitoring_org ON variable_monitoring (org_id);

-- What an OCPP 2.0.1 NotifyEvent says of an event besides what the other events have: the
-- id of the event, its trigger (Alerting, Delta, Periodic), the kind of notification, the
-- value, the EVSE and connector of its component, the transaction and the monitor that
-- raised it, and the severity of that monitor when the manager knows it. All are NULL for
-- the events stored before and for the events of the other messages.
ALTER TABLE charge_station_event
    ADD COLUMN IF NOT EXISTS org_id                 UUID,
    ADD COLUMN IF NOT EXISTS event_id               INTEGER,
    ADD COLUMN IF NOT EXISTS trigger                VARCHAR(16),
    ADD COLUMN IF NOT EXISTS notification_type      VARCHAR(24),
    ADD COLUMN IF NOT EXISTS actual_value           VARCHAR(2500),
    ADD COLUMN IF NOT EXISTS severity               INTEGER,
    ADD COLUMN IF NOT EXISTS evse_id                INTEGER,
    ADD COLUMN IF NOT EXISTS connector_id           INTEGER,
    ADD COLUMN IF NOT EXISTS transaction_id         VARCHAR(36),
    ADD COLUMN IF NOT EXISTS variable_monitoring_id INTEGER;
UPDATE charge_station_event e
SET org_id = cs.org_id
FROM charge_stations cs
WHERE cs.charge_station_id = e.charge_station_id;
ALTER TABLE charge_station_event ALTER COLUMN org_id SET NOT NULL;
CREATE INDEX IF NOT EXISTS idx_cs_event_org ON charge_station_event (org_id);

-- Before, the manager kept each NotifyEvent and each part of a monitoring report
-- (NotifyMonitoringReport) as a setting of its charge station, under the keys
-- ocpp201.notify_event.<seqNo> and ocpp201.monitoring_report.<request id>.<seqNo>. Nothing
-- reads them: the events and the monitors now go to the tables above. They are removed,
-- and nothing else. Settings that are not a JSON object are left alone: a migration that
-- fails on old data stops the manager from starting.
UPDATE charge_station_settings s
SET settings = s.settings - k.setting_keys, updated_at = NOW()
FROM (
    SELECT c.charge_station_id, array_agg(setting_key) AS setting_keys
    FROM charge_station_settings c,
         jsonb_object_keys(CASE WHEN jsonb_typeof(c.settings) = 'object' THEN c.settings ELSE '{}'::jsonb END) AS setting_key
    WHERE starts_with(setting_key, 'ocpp201.notify_event.')
       OR starts_with(setting_key, 'ocpp201.monitoring_report.')
    GROUP BY c.charge_station_id
) k
WHERE s.charge_station_id = k.charge_station_id;
