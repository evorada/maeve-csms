-- The status of a connector is kept per EVSE: an OCPP 2.0.1 charge station numbers its
-- connectors within each EVSE, so EVSE 1 and EVSE 2 both have a connector 1. evse_id is 0
-- for OCPP 1.6, which has no EVSEs: every row stored before is one of those.
ALTER TABLE connector_status ADD COLUMN IF NOT EXISTS evse_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE connector_status DROP CONSTRAINT IF EXISTS connector_status_pkey;
ALTER TABLE connector_status ADD CONSTRAINT connector_status_pkey PRIMARY KEY (charge_station_id, evse_id, connector_id);

-- Before, the manager kept the statuses of OCPP 2.0.1 connectors as settings of their
-- charge station, under the keys ocpp201.connector_status.<evse id>.<connector id> with
-- the status as the value. They are copied here, and the keys that were copied are
-- removed from the settings, in one statement: either both happen or neither does.
--
-- A key that is not of that form, a value that is not a status of OCPP 2.0.1, and the
-- settings of a charge station that are not a JSON object are skipped, not failed: a
-- migration that fails on old data stops the manager from starting. A connector that has
-- a status here already keeps it, and its key is skipped too. What is skipped stays in
-- the settings.
WITH carried AS (
    SELECT s.charge_station_id,
           k AS setting_key,
           split_part(k, '.', 3)::int AS evse_id,
           split_part(k, '.', 4)::int AS connector_id,
           s.settings -> k ->> 'Value' AS status,
           s.updated_at
    FROM charge_station_settings s,
         jsonb_object_keys(CASE WHEN jsonb_typeof(s.settings) = 'object' THEN s.settings ELSE '{}'::jsonb END) AS k
    WHERE k ~ '^ocpp201\.connector_status\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$'
      AND s.settings -> k ->> 'Value' IN ('Available', 'Occupied', 'Reserved', 'Unavailable', 'Faulted')
), copied AS (
    INSERT INTO connector_status (charge_station_id, evse_id, connector_id, status, error_code, updated_at)
    SELECT charge_station_id, evse_id, connector_id, status, 'NoError', updated_at
    FROM carried
    ON CONFLICT DO NOTHING
    RETURNING charge_station_id, evse_id, connector_id
)
UPDATE charge_station_settings s
SET settings = s.settings - c.setting_keys, updated_at = NOW()
FROM (
    SELECT carried.charge_station_id, array_agg(carried.setting_key) AS setting_keys
    FROM carried
    JOIN copied USING (charge_station_id, evse_id, connector_id)
    GROUP BY carried.charge_station_id
) c
WHERE s.charge_station_id = c.charge_station_id;
