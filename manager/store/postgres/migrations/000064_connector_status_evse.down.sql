-- The statuses of the OCPP 2.0.1 connectors (evse_id above 0) are deleted: the older
-- version keeps them as settings of their charge station, and writes each again there at
-- the next StatusNotification of the connector. The settings keys that the up migration
-- removed are not put back: that cleanup cannot be undone. The statuses of OCPP 1.6
-- connectors (evse_id 0) stay.
DELETE FROM connector_status WHERE evse_id <> 0;
ALTER TABLE connector_status DROP CONSTRAINT IF EXISTS connector_status_pkey;
ALTER TABLE connector_status DROP COLUMN IF EXISTS evse_id;
ALTER TABLE connector_status ADD CONSTRAINT connector_status_pkey PRIMARY KEY (charge_station_id, connector_id);
