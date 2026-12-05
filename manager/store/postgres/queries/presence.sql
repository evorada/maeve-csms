-- One row for each connector of the arrays, for the UTC day of seen_at. A row that exists
-- is widened: the earliest and the latest time that it was touched with, and the subject
-- key of the latest. Touching again with the same values changes nothing, so several
-- instances can write the same row in any order.
-- name: TouchConnectorPresence :exec
INSERT INTO connector_presence_days (org_id, station_key, evse_id, connector_id, subject_key, day, first_seen, last_seen)
SELECT sqlc.arg('org_id')::uuid, sqlc.arg('station_key')::text, c.evse_id, c.connector_id, c.subject_key,
       (sqlc.arg('seen_at')::timestamptz AT TIME ZONE 'UTC')::date,
       sqlc.arg('seen_at')::timestamptz, sqlc.arg('seen_at')::timestamptz
FROM ROWS FROM (unnest(sqlc.arg('evse_ids')::int[]), unnest(sqlc.arg('connector_ids')::int[]), unnest(sqlc.arg('subject_keys')::text[]))
     AS c(evse_id, connector_id, subject_key)
ORDER BY c.evse_id, c.connector_id
ON CONFLICT (org_id, station_key, evse_id, connector_id, day) DO UPDATE
SET first_seen  = LEAST(connector_presence_days.first_seen, EXCLUDED.first_seen),
    last_seen   = GREATEST(connector_presence_days.last_seen, EXCLUDED.last_seen),
    subject_key = CASE WHEN EXCLUDED.last_seen >= connector_presence_days.last_seen
                       THEN EXCLUDED.subject_key
                       ELSE connector_presence_days.subject_key END;

-- The rows of an org for a day, ordered byte by byte (COLLATE "C", as the other backends
-- compare) so that the same rows always come in the same order.
-- name: ListConnectorPresence :many
SELECT org_id, station_key, evse_id, connector_id, subject_key, day, first_seen, last_seen
FROM connector_presence_days
WHERE org_id = sqlc.arg('org_id')::uuid AND day = sqlc.arg('day')::date
ORDER BY subject_key COLLATE "C", station_key COLLATE "C", evse_id, connector_id;

-- name: PruneConnectorPresence :execrows
DELETE FROM connector_presence_days WHERE day < sqlc.arg('before')::date;

-- name: DeleteConnectorPresenceForOrg :execrows
DELETE FROM connector_presence_days WHERE org_id = sqlc.arg('org_id')::uuid;
