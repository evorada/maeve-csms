-- name: InsertStatusHistory :one
INSERT INTO connector_status_history (org_id, station_key, evse_id, connector_id, kind, status, error_code, info,
                                      vendor_id, vendor_error_code, station_timestamp, effective_at, recorded_at)
VALUES (@org_id, @station_key, @evse_id, @connector_id, @kind, @status, @error_code, @info,
        @vendor_id, @vendor_error_code, @station_timestamp, @effective_at,
        COALESCE(sqlc.narg('recorded_at')::timestamptz, NOW()))
RETURNING id, recorded_at;

-- The changes of a station in a period, the newest first, after the cursor when there is
-- one.
-- name: ListStatusHistory :many
SELECT id, org_id, station_key, evse_id, connector_id, kind, status, error_code, info, vendor_id,
       vendor_error_code, station_timestamp, effective_at, recorded_at
FROM connector_status_history
WHERE org_id = @org_id AND station_key = @station_key
  AND effective_at >= @from_at AND effective_at < @to_at
  AND (sqlc.narg('kind')::text IS NULL OR kind = sqlc.narg('kind')::text)
  AND (sqlc.narg('evse_id')::integer IS NULL OR evse_id = sqlc.narg('evse_id')::integer)
  AND (sqlc.narg('connector_id')::integer IS NULL OR connector_id = sqlc.narg('connector_id')::integer)
  AND (sqlc.narg('cursor_at')::timestamptz IS NULL
       OR (effective_at, id) < (sqlc.narg('cursor_at')::timestamptz, sqlc.narg('cursor_id')::bigint))
ORDER BY effective_at DESC, id DESC
LIMIT @row_limit;

-- The last change of one timeline before a time.
-- name: LastStatusBefore :one
SELECT id, org_id, station_key, evse_id, connector_id, kind, status, error_code, info, vendor_id,
       vendor_error_code, station_timestamp, effective_at, recorded_at
FROM connector_status_history
WHERE org_id = @org_id AND station_key = @station_key AND kind = @kind
  AND evse_id = @evse_id AND connector_id = @connector_id
  AND effective_at < @before_at
ORDER BY effective_at DESC, id DESC
LIMIT 1;

-- The changes of one timeline in a period, the oldest first.
-- name: ListStatusHistoryRange :many
SELECT id, org_id, station_key, evse_id, connector_id, kind, status, error_code, info, vendor_id,
       vendor_error_code, station_timestamp, effective_at, recorded_at
FROM connector_status_history
WHERE org_id = @org_id AND station_key = @station_key AND kind = @kind
  AND evse_id = @evse_id AND connector_id = @connector_id
  AND effective_at >= @from_at AND effective_at < @to_at
ORDER BY effective_at, id;

-- name: PruneStatusHistory :execrows
DELETE FROM connector_status_history WHERE effective_at < @before_at;

-- name: DeleteStatusHistoryForOrg :execrows
DELETE FROM connector_status_history WHERE org_id = @org_id;
