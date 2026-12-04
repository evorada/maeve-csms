-- The ids of a batch, taken from the sequence of the table before the batch is copied, so
-- that the store can give each entry its id (COPY returns none).
-- name: NextMessageLogIds :many
SELECT nextval(pg_get_serial_sequence('ocpp_message_log', 'id'))::bigint AS id
FROM generate_series(1, sqlc.arg('count')::integer)
ORDER BY id;

-- name: InsertMessageLogEntries :copyfrom
INSERT INTO ocpp_message_log (id, ts, org_id, station_key, ocpp_version, direction, message_type, action,
                              message_id, payload, error_code, error_description, payload_bytes, truncated, trace_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15);

-- The frames of a station in a time range, the newest first, after the cursor when there
-- is one. An empty array of actions or message types selects all of them. The paired form
-- (only the Calls, each with its reply) is written by hand in message_log.go: sqlc types
-- the columns of a LEFT JOIN LATERAL as NOT NULL.
-- name: QueryMessageLog :many
SELECT id, ts, org_id, station_key, ocpp_version, direction, message_type, action, message_id,
       payload, error_code, error_description, payload_bytes, truncated, trace_id
FROM ocpp_message_log
WHERE org_id = @org_id AND station_key = @station_key
  AND ts >= @from_ts AND ts < @to_ts
  AND (cardinality(@actions::text[]) = 0 OR action = ANY(@actions::text[]))
  AND (cardinality(@message_types::smallint[]) = 0 OR message_type = ANY(@message_types::smallint[]))
  AND (sqlc.narg('message_id')::text IS NULL OR message_id = sqlc.narg('message_id')::text)
  AND (sqlc.narg('direction')::text IS NULL OR direction = sqlc.narg('direction')::text)
  AND (sqlc.narg('cursor_ts')::timestamptz IS NULL
       OR (ts, id) < (sqlc.narg('cursor_ts')::timestamptz, sqlc.narg('cursor_id')::bigint))
ORDER BY ts DESC, id DESC
LIMIT @row_limit;

-- The frames of a message id within a time range (both ends in), the oldest first.
-- name: GetMessageExchange :many
SELECT id, ts, org_id, station_key, ocpp_version, direction, message_type, action, message_id,
       payload, error_code, error_description, payload_bytes, truncated, trace_id
FROM ocpp_message_log
WHERE org_id = @org_id AND station_key = @station_key AND message_id = @message_id
  AND ts >= @from_ts AND ts <= @to_ts
ORDER BY ts, id;

-- name: DeleteMessageLogForOrg :execrows
DELETE FROM ocpp_message_log WHERE org_id = @org_id;
