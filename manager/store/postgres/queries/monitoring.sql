-- The org of a row is the org of its charge station when the row is written.

-- name: InsertVariableMonitoring :one
INSERT INTO variable_monitoring (
    org_id,
    charge_station_id,
    monitor_id,
    component_name,
    component_instance,
    evse_id,
    connector_id,
    variable_name,
    variable_instance,
    monitor_type,
    value,
    severity,
    transaction,
    status,
    source,
    command_id,
    created_at,
    updated_at
)
VALUES (
    COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = @charge_station_id::varchar),
        '00000000-0000-0000-0000-000000000000'::uuid),
    @charge_station_id::varchar, sqlc.narg('monitor_id'), @component_name, sqlc.narg('component_instance'),
    sqlc.narg('evse_id'), sqlc.narg('connector_id'), @variable_name, sqlc.narg('variable_instance'), @monitor_type,
    @value, @severity, @transaction, @status, @source, sqlc.narg('command_id'), NOW(), NOW())
RETURNING id, created_at, updated_at;

-- name: UpdateVariableMonitoring :one
UPDATE variable_monitoring SET
    org_id = COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = @charge_station_id::varchar),
        '00000000-0000-0000-0000-000000000000'::uuid),
    monitor_id = sqlc.narg('monitor_id'),
    component_name = @component_name,
    component_instance = sqlc.narg('component_instance'),
    evse_id = sqlc.narg('evse_id'),
    connector_id = sqlc.narg('connector_id'),
    variable_name = @variable_name,
    variable_instance = sqlc.narg('variable_instance'),
    monitor_type = @monitor_type,
    value = @value,
    severity = @severity,
    transaction = @transaction,
    status = @status,
    source = @source,
    command_id = sqlc.narg('command_id'),
    updated_at = NOW()
WHERE charge_station_id = @charge_station_id::varchar AND id = @id
RETURNING created_at, updated_at;

-- name: UpsertReportedVariableMonitoring :one
INSERT INTO variable_monitoring (
    org_id,
    charge_station_id,
    monitor_id,
    component_name,
    component_instance,
    evse_id,
    connector_id,
    variable_name,
    variable_instance,
    monitor_type,
    value,
    severity,
    transaction,
    status,
    source,
    command_id,
    created_at,
    updated_at
)
VALUES (
    COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = @charge_station_id::varchar),
        '00000000-0000-0000-0000-000000000000'::uuid),
    @charge_station_id::varchar, @monitor_id, @component_name, sqlc.narg('component_instance'),
    sqlc.narg('evse_id'), sqlc.narg('connector_id'), @variable_name, sqlc.narg('variable_instance'), @monitor_type,
    @value, @severity, @transaction, @status, @source, sqlc.narg('command_id'), NOW(), NOW())
ON CONFLICT (charge_station_id, monitor_id) WHERE monitor_id IS NOT NULL DO UPDATE SET
    org_id = EXCLUDED.org_id,
    component_name = EXCLUDED.component_name,
    component_instance = EXCLUDED.component_instance,
    evse_id = EXCLUDED.evse_id,
    connector_id = EXCLUDED.connector_id,
    variable_name = EXCLUDED.variable_name,
    variable_instance = EXCLUDED.variable_instance,
    monitor_type = EXCLUDED.monitor_type,
    value = EXCLUDED.value,
    severity = EXCLUDED.severity,
    transaction = EXCLUDED.transaction,
    status = EXCLUDED.status,
    source = EXCLUDED.source,
    command_id = COALESCE(EXCLUDED.command_id, variable_monitoring.command_id),
    updated_at = EXCLUDED.updated_at
RETURNING id, created_at, updated_at;

-- name: DeletePendingVariableMonitoring :exec
DELETE FROM variable_monitoring
WHERE charge_station_id = $1 AND id = $2 AND monitor_id IS NULL;

-- name: GetVariableMonitoring :one
SELECT * FROM variable_monitoring
WHERE charge_station_id = $1 AND id = $2;

-- name: GetVariableMonitoringByMonitorId :one
SELECT * FROM variable_monitoring
WHERE charge_station_id = $1 AND monitor_id = $2;

-- name: DeleteVariableMonitoring :exec
DELETE FROM variable_monitoring
WHERE charge_station_id = $1 AND id = $2;

-- name: ListVariableMonitoring :many
SELECT * FROM variable_monitoring
WHERE charge_station_id = $1
ORDER BY id
LIMIT $2 OFFSET $3;

-- name: ListVariableMonitoringByCommand :many
SELECT * FROM variable_monitoring
WHERE charge_station_id = $1 AND command_id = $2
ORDER BY id;

-- name: InsertChargeStationEvent :one
INSERT INTO charge_station_event (
    org_id,
    charge_station_id,
    timestamp,
    event_type,
    tech_code,
    tech_info,
    event_data,
    component_id,
    variable_id,
    cleared,
    category,
    event_id,
    trigger,
    notification_type,
    actual_value,
    severity,
    evse_id,
    connector_id,
    transaction_id,
    variable_monitoring_id,
    created_at
)
VALUES (
    COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = @charge_station_id::varchar),
        '00000000-0000-0000-0000-000000000000'::uuid),
    @charge_station_id::varchar, @timestamp, @event_type, sqlc.narg('tech_code'), sqlc.narg('tech_info'),
    sqlc.narg('event_data'), sqlc.narg('component_id'), sqlc.narg('variable_id'), @cleared, @category,
    sqlc.narg('event_id'), sqlc.narg('trigger'), sqlc.narg('notification_type'), sqlc.narg('actual_value'),
    sqlc.narg('severity'), sqlc.narg('evse_id'), sqlc.narg('connector_id'), sqlc.narg('transaction_id'),
    sqlc.narg('variable_monitoring_id'), NOW())
RETURNING id, created_at;

-- The events of a charge station that the filter takes: a filter that is NULL takes every
-- event. max_severity takes the events with a severity of at most that number (0 is the
-- most severe): an event without a severity is left out.

-- name: ListChargeStationEvents :many
SELECT * FROM charge_station_event
WHERE charge_station_id = @charge_station_id
  AND (sqlc.narg('event_type')::text IS NULL OR event_type = sqlc.narg('event_type')::text)
  AND (sqlc.narg('trigger')::text IS NULL OR trigger = sqlc.narg('trigger')::text)
  AND (sqlc.narg('from_time')::timestamptz IS NULL OR timestamp >= sqlc.narg('from_time')::timestamptz)
  AND (sqlc.narg('to_time')::timestamptz IS NULL OR timestamp < sqlc.narg('to_time')::timestamptz)
  AND (sqlc.narg('max_severity')::int IS NULL OR severity <= sqlc.narg('max_severity')::int)
ORDER BY timestamp DESC, id DESC
LIMIT @lim OFFSET @off;

-- name: CountChargeStationEvents :one
SELECT COUNT(*) FROM charge_station_event
WHERE charge_station_id = @charge_station_id
  AND (sqlc.narg('event_type')::text IS NULL OR event_type = sqlc.narg('event_type')::text)
  AND (sqlc.narg('trigger')::text IS NULL OR trigger = sqlc.narg('trigger')::text)
  AND (sqlc.narg('from_time')::timestamptz IS NULL OR timestamp >= sqlc.narg('from_time')::timestamptz)
  AND (sqlc.narg('to_time')::timestamptz IS NULL OR timestamp < sqlc.narg('to_time')::timestamptz)
  AND (sqlc.narg('max_severity')::int IS NULL OR severity <= sqlc.narg('max_severity')::int);

-- name: InsertDeviceReport :one
INSERT INTO device_report (
    charge_station_id,
    request_id,
    generated_at,
    report_type,
    report_data,
    created_at
)
VALUES ($1, $2, $3, $4, $5, NOW())
RETURNING id;

-- name: ListDeviceReports :many
SELECT id, charge_station_id, request_id, generated_at, report_type, report_data, created_at
FROM device_report
WHERE charge_station_id = $1
ORDER BY generated_at DESC
LIMIT $2 OFFSET $3;

-- name: CountDeviceReports :one
SELECT COUNT(*) FROM device_report
WHERE charge_station_id = $1;
