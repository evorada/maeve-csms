-- The monitor ids that the charge stations gave their monitors, the status, source and
-- command of the monitors, the org of the rows and what NotifyEvent added to the events
-- are lost; the rows stay, with their id. The events and the parts of monitoring reports
-- that the up migration removed from the settings of the charge stations
-- (ocpp201.notify_event.*, ocpp201.monitoring_report.*) cannot be brought back.
DROP INDEX IF EXISTS idx_cs_event_org;
ALTER TABLE charge_station_event
    DROP COLUMN IF EXISTS org_id,
    DROP COLUMN IF EXISTS event_id,
    DROP COLUMN IF EXISTS trigger,
    DROP COLUMN IF EXISTS notification_type,
    DROP COLUMN IF EXISTS actual_value,
    DROP COLUMN IF EXISTS severity,
    DROP COLUMN IF EXISTS evse_id,
    DROP COLUMN IF EXISTS connector_id,
    DROP COLUMN IF EXISTS transaction_id,
    DROP COLUMN IF EXISTS variable_monitoring_id;

DROP INDEX IF EXISTS idx_variable_monitoring_org;
DROP INDEX IF EXISTS idx_variable_monitoring_station_monitor;
ALTER TABLE variable_monitoring DROP CONSTRAINT IF EXISTS variable_monitoring_source_check;
ALTER TABLE variable_monitoring
    DROP COLUMN IF EXISTS org_id,
    DROP COLUMN IF EXISTS monitor_id,
    DROP COLUMN IF EXISTS evse_id,
    DROP COLUMN IF EXISTS connector_id,
    DROP COLUMN IF EXISTS status,
    DROP COLUMN IF EXISTS source,
    DROP COLUMN IF EXISTS command_id,
    DROP COLUMN IF EXISTS updated_at;
