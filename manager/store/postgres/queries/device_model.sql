-- The rows come as one JSON array of objects (the columns below, without the org and the
-- charge station), so that a part of a report is stored in one statement. A field that is
-- null does not replace what is stored; the report of a row is only replaced by a report;
-- a WriteOnly attribute never keeps a value. Each key comes at most once in rows.
-- name: UpsertDeviceModelVariables :exec
INSERT INTO device_model_variables AS t (org_id, station_key, component_name, component_instance, evse_id, connector_id,
    variable_name, variable_instance, attribute_type, value, mutability, persistent, constant, data_type, unit,
    min_limit, max_limit, values_list, supports_monitoring, source, report_request_id, value_status, updated_at)
SELECT sqlc.arg('org_id')::uuid, sqlc.arg('station_key')::text, r.component_name, r.component_instance, r.evse_id,
       r.connector_id, r.variable_name, r.variable_instance, r.attribute_type,
       CASE WHEN r.mutability = 'WriteOnly' THEN NULL ELSE r.value END,
       r.mutability, r.persistent, r.constant, r.data_type, r.unit, r.min_limit, r.max_limit, r.values_list,
       r.supports_monitoring, r.source, r.report_request_id, r.value_status, r.updated_at
FROM jsonb_to_recordset(sqlc.arg('rows')::jsonb) AS r(component_name text, component_instance text, evse_id integer,
    connector_id integer, variable_name text, variable_instance text, attribute_type text, value text, mutability text,
    persistent boolean, constant boolean, data_type text, unit text, min_limit double precision,
    max_limit double precision, values_list text, supports_monitoring boolean, source text, report_request_id integer,
    value_status text, updated_at timestamptz)
ON CONFLICT ON CONSTRAINT device_model_variables_key DO UPDATE
SET org_id              = EXCLUDED.org_id,
    value               = CASE WHEN COALESCE(EXCLUDED.mutability, t.mutability) = 'WriteOnly' THEN NULL
                               ELSE COALESCE(EXCLUDED.value, t.value) END,
    mutability          = COALESCE(EXCLUDED.mutability, t.mutability),
    persistent          = COALESCE(EXCLUDED.persistent, t.persistent),
    constant            = COALESCE(EXCLUDED.constant, t.constant),
    data_type           = COALESCE(EXCLUDED.data_type, t.data_type),
    unit                = COALESCE(EXCLUDED.unit, t.unit),
    min_limit           = COALESCE(EXCLUDED.min_limit, t.min_limit),
    max_limit           = COALESCE(EXCLUDED.max_limit, t.max_limit),
    values_list         = COALESCE(EXCLUDED.values_list, t.values_list),
    supports_monitoring = COALESCE(EXCLUDED.supports_monitoring, t.supports_monitoring),
    source              = EXCLUDED.source,
    report_request_id   = CASE WHEN EXCLUDED.source = 'report' THEN EXCLUDED.report_request_id ELSE t.report_request_id END,
    value_status        = COALESCE(EXCLUDED.value_status, t.value_status),
    updated_at          = EXCLUDED.updated_at;

-- The variables of a charge station that the filter selects, ordered byte by byte (COLLATE
-- "C", as the other backends compare) by their key; what is missing comes first. A
-- max_rows of null is every row.
-- name: ListDeviceModelVariables :many
SELECT id, org_id, station_key, component_name, component_instance, evse_id, connector_id, variable_name,
       variable_instance, attribute_type, value, mutability, persistent, constant, data_type, unit, min_limit,
       max_limit, values_list, supports_monitoring, source, report_request_id, value_status, updated_at
FROM device_model_variables
WHERE station_key = sqlc.arg('station_key')
  AND (sqlc.narg('component_name')::text IS NULL OR component_name = sqlc.narg('component_name')::text)
  AND (sqlc.narg('variable_name')::text IS NULL OR variable_name = sqlc.narg('variable_name')::text)
  AND (sqlc.narg('evse_id')::integer IS NULL OR evse_id = sqlc.narg('evse_id')::integer)
ORDER BY component_name COLLATE "C", component_instance COLLATE "C" NULLS FIRST, evse_id NULLS FIRST,
         connector_id NULLS FIRST, variable_name COLLATE "C", variable_instance COLLATE "C" NULLS FIRST,
         attribute_type COLLATE "C"
LIMIT sqlc.narg('max_rows')::integer OFFSET sqlc.arg('skip_rows')::integer;

-- name: CountDeviceModelVariables :one
SELECT count(*)
FROM device_model_variables
WHERE station_key = sqlc.arg('station_key')
  AND (sqlc.narg('component_name')::text IS NULL OR component_name = sqlc.narg('component_name')::text)
  AND (sqlc.narg('variable_name')::text IS NULL OR variable_name = sqlc.narg('variable_name')::text)
  AND (sqlc.narg('evse_id')::integer IS NULL OR evse_id = sqlc.narg('evse_id')::integer);

-- name: GetDeviceModelVariable :one
SELECT id, org_id, station_key, component_name, component_instance, evse_id, connector_id, variable_name,
       variable_instance, attribute_type, value, mutability, persistent, constant, data_type, unit, min_limit,
       max_limit, values_list, supports_monitoring, source, report_request_id, value_status, updated_at
FROM device_model_variables
WHERE station_key = sqlc.arg('station_key')
  AND component_name = sqlc.arg('component_name')
  AND component_instance IS NOT DISTINCT FROM sqlc.narg('component_instance')::text
  AND evse_id IS NOT DISTINCT FROM sqlc.narg('evse_id')::integer
  AND connector_id IS NOT DISTINCT FROM sqlc.narg('connector_id')::integer
  AND variable_name = sqlc.arg('variable_name')
  AND variable_instance IS NOT DISTINCT FROM sqlc.narg('variable_instance')::text
  AND attribute_type = sqlc.arg('attribute_type');

-- name: DeleteDeviceModelVariablesNotInReport :execrows
DELETE FROM device_model_variables
WHERE station_key = sqlc.arg('station_key')
  AND report_request_id IS DISTINCT FROM sqlc.arg('request_id')::integer;

-- name: PutDeviceModelReportRequest :exec
INSERT INTO device_model_report_requests (org_id, station_key, request_id, kind, report_base, status, command_id,
    requested_at, generated_at, last_seq_no, frames, completed_at)
VALUES (sqlc.arg('org_id'), sqlc.arg('station_key'), sqlc.arg('request_id'), sqlc.arg('kind'), sqlc.narg('report_base'),
        sqlc.arg('status'), sqlc.narg('command_id'), sqlc.arg('requested_at'), sqlc.narg('generated_at'),
        sqlc.narg('last_seq_no'), sqlc.arg('frames'), sqlc.narg('completed_at'))
ON CONFLICT (station_key, request_id) DO UPDATE
SET org_id       = EXCLUDED.org_id,
    kind         = EXCLUDED.kind,
    report_base  = EXCLUDED.report_base,
    status       = EXCLUDED.status,
    command_id   = EXCLUDED.command_id,
    requested_at = EXCLUDED.requested_at,
    generated_at = EXCLUDED.generated_at,
    last_seq_no  = EXCLUDED.last_seq_no,
    frames       = EXCLUDED.frames,
    completed_at = EXCLUDED.completed_at;

-- name: GetDeviceModelReportRequest :one
SELECT org_id, station_key, request_id, kind, report_base, status, command_id, requested_at, generated_at, last_seq_no,
       frames, completed_at
FROM device_model_report_requests
WHERE station_key = sqlc.arg('station_key') AND request_id = sqlc.arg('request_id');

-- name: FindOpenDeviceModelReportRequest :one
SELECT org_id, station_key, request_id, kind, report_base, status, command_id, requested_at, generated_at, last_seq_no,
       frames, completed_at
FROM device_model_report_requests
WHERE station_key = sqlc.arg('station_key')
  AND status IN ('Requested', 'Accepted', 'Receiving')
  AND requested_at >= sqlc.arg('since')
ORDER BY requested_at DESC, request_id DESC
LIMIT 1;

-- name: FindCompleteFullInventoryReportRequest :one
SELECT org_id, station_key, request_id, kind, report_base, status, command_id, requested_at, generated_at, last_seq_no,
       frames, completed_at
FROM device_model_report_requests
WHERE station_key = sqlc.arg('station_key')
  AND kind = 'base'
  AND report_base = 'FullInventory'
  AND status = 'Complete'
ORDER BY completed_at DESC NULLS LAST, request_id DESC
LIMIT 1;

-- Both tables in one statement.
-- name: DeleteDeviceModelForOrg :one
WITH variables AS (
    DELETE FROM device_model_variables WHERE org_id = sqlc.arg('org_id')::uuid RETURNING 1
), requests AS (
    DELETE FROM device_model_report_requests WHERE org_id = sqlc.arg('org_id')::uuid RETURNING 1
)
SELECT ((SELECT count(*) FROM variables) + (SELECT count(*) FROM requests))::bigint AS removed;
