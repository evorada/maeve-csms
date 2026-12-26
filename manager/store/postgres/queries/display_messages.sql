-- The org of a row is the org of its charge station when the row is written, or the
-- legacy org when the charge station is not registered.

-- name: CreateOrUpdateDisplayMessage :exec
INSERT INTO display_messages (
    org_id, charge_station_id, message_id, priority, state, start_date_time, end_date_time,
    transaction_id, content, language, format, display, sync_status, sync_error, command_id, source,
    missing_on_station, reported_request_id, created_at, updated_at
) VALUES (
    COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = @charge_station_id::text),
        '00000000-0000-0000-0000-000000000000'::uuid),
    @charge_station_id::text, @message_id, @priority, sqlc.narg('state'), sqlc.narg('start_date_time'),
    sqlc.narg('end_date_time'), sqlc.narg('transaction_id'), @content, sqlc.narg('language'), @format,
    sqlc.narg('display'), @sync_status, sqlc.narg('sync_error'), sqlc.narg('command_id'), @source,
    @missing_on_station, sqlc.narg('reported_request_id'), NOW(), NOW()
)
ON CONFLICT (charge_station_id, message_id)
DO UPDATE SET
    org_id = EXCLUDED.org_id,
    priority = EXCLUDED.priority,
    state = EXCLUDED.state,
    start_date_time = EXCLUDED.start_date_time,
    end_date_time = EXCLUDED.end_date_time,
    transaction_id = EXCLUDED.transaction_id,
    content = EXCLUDED.content,
    language = EXCLUDED.language,
    format = EXCLUDED.format,
    display = EXCLUDED.display,
    sync_status = EXCLUDED.sync_status,
    sync_error = EXCLUDED.sync_error,
    command_id = EXCLUDED.command_id,
    source = EXCLUDED.source,
    missing_on_station = EXCLUDED.missing_on_station,
    reported_request_id = EXCLUDED.reported_request_id,
    updated_at = EXCLUDED.updated_at;

-- name: GetDisplayMessage :one
SELECT * FROM display_messages
WHERE charge_station_id = $1 AND message_id = $2;

-- name: ListDisplayMessages :many
SELECT * FROM display_messages
WHERE charge_station_id = $1
ORDER BY message_id ASC;

-- name: ListDisplayMessagesByState :many
SELECT * FROM display_messages
WHERE charge_station_id = $1 AND state = $2
ORDER BY message_id ASC;

-- name: ListDisplayMessagesByPriority :many
SELECT * FROM display_messages
WHERE charge_station_id = $1 AND priority = $2
ORDER BY message_id ASC;

-- name: ListDisplayMessagesByStateAndPriority :many
SELECT * FROM display_messages
WHERE charge_station_id = $1 AND state = $2 AND priority = $3
ORDER BY message_id ASC;

-- name: DeleteDisplayMessage :exec
DELETE FROM display_messages
WHERE charge_station_id = $1 AND message_id = $2;

-- name: DeleteAllDisplayMessages :exec
DELETE FROM display_messages
WHERE charge_station_id = $1;

-- name: NextDisplayMessageId :one
SELECT (COALESCE(MAX(message_id), 0) + 1)::int AS next_id FROM display_messages
WHERE charge_station_id = $1;

-- A message of the CSMS that a report of the charge station names keeps what the CSMS set.
-- name: MarkCsmsDisplayMessageReported :exec
UPDATE display_messages SET missing_on_station = FALSE, reported_request_id = @reported_request_id
WHERE charge_station_id = @charge_station_id AND message_id = @message_id AND source = 'csms';

-- Any other message that a report names is stored as the charge station has it; a
-- message of the CSMS is left alone.
-- name: UpsertStationDisplayMessage :exec
INSERT INTO display_messages (
    org_id, charge_station_id, message_id, priority, state, start_date_time, end_date_time,
    transaction_id, content, language, format, display, sync_status, source, reported_request_id,
    created_at, updated_at
) VALUES (
    COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = @charge_station_id::text),
        '00000000-0000-0000-0000-000000000000'::uuid),
    @charge_station_id::text, @message_id, @priority, sqlc.narg('state'), sqlc.narg('start_date_time'),
    sqlc.narg('end_date_time'), sqlc.narg('transaction_id'), @content, sqlc.narg('language'), @format,
    sqlc.narg('display'), 'reported', 'station', @reported_request_id, NOW(), NOW()
)
ON CONFLICT (charge_station_id, message_id)
DO UPDATE SET
    org_id = EXCLUDED.org_id,
    priority = EXCLUDED.priority,
    state = EXCLUDED.state,
    start_date_time = EXCLUDED.start_date_time,
    end_date_time = EXCLUDED.end_date_time,
    transaction_id = EXCLUDED.transaction_id,
    content = EXCLUDED.content,
    language = EXCLUDED.language,
    format = EXCLUDED.format,
    display = EXCLUDED.display,
    reported_request_id = EXCLUDED.reported_request_id,
    updated_at = EXCLUDED.updated_at
WHERE display_messages.source = 'station';

-- name: DeleteUnreportedStationDisplayMessages :exec
DELETE FROM display_messages
WHERE charge_station_id = @charge_station_id AND source = 'station'
  AND reported_request_id IS DISTINCT FROM @reported_request_id::int;

-- name: MarkUnreportedCsmsDisplayMessagesMissing :exec
UPDATE display_messages SET missing_on_station = TRUE
WHERE charge_station_id = @charge_station_id AND source = 'csms'
  AND reported_request_id IS DISTINCT FROM @reported_request_id::int;
