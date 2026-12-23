-- name: InsertOcpiAuthorization :one
INSERT INTO ocpi_authorizations (id, org_id, party_ref, connection_id, auth_method, authorization_reference, token,
    token_uid, emsp_country_code, emsp_party_id, station_key, location_id, evse_uid, connector_id, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
RETURNING *;

-- name: FindOcpiAuthorization :one
SELECT * FROM ocpi_authorizations
WHERE org_id = $1 AND station_key = $2 AND upper(token_uid) = upper(sqlc.arg(token_uid)::text)
  AND consumed_by_session IS NULL AND expires_at > sqlc.arg(expires_at)
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: GetOcpiAuthorization :one
SELECT * FROM ocpi_authorizations WHERE id = $1;

-- name: EndOcpiAuthorization :exec
UPDATE ocpi_authorizations SET expires_at = LEAST(expires_at, sqlc.arg(at)::timestamptz)
WHERE id = $1 AND consumed_by_session IS NULL;

-- name: PurgeOcpiAuthorizations :execrows
DELETE FROM ocpi_authorizations WHERE created_at < $1;

-- name: ConsumeOcpiAuthorization :one
UPDATE ocpi_authorizations SET consumed_by_session = COALESCE(consumed_by_session, sqlc.arg(session_id)::uuid)
WHERE id = $1 AND org_id = sqlc.arg(org_id)
RETURNING consumed_by_session;


-- name: UpsertOcpiSession :one
INSERT INTO ocpi_sessions (id, org_id, party_ref, connection_id, emsp_country_code, emsp_party_id, station_key,
    transaction_id, authorization_id, status, data, last_updated, last_pushed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (id) DO UPDATE SET
    org_id = EXCLUDED.org_id,
    party_ref = EXCLUDED.party_ref,
    connection_id = EXCLUDED.connection_id,
    emsp_country_code = EXCLUDED.emsp_country_code,
    emsp_party_id = EXCLUDED.emsp_party_id,
    station_key = EXCLUDED.station_key,
    transaction_id = EXCLUDED.transaction_id,
    authorization_id = EXCLUDED.authorization_id,
    status = EXCLUDED.status,
    data = EXCLUDED.data,
    last_updated = EXCLUDED.last_updated,
    last_pushed_at = GREATEST(ocpi_sessions.last_pushed_at, EXCLUDED.last_pushed_at)
WHERE ocpi_sessions.status = 'ACTIVE' OR EXCLUDED.status <> 'ACTIVE'
RETURNING *;

-- name: GetOcpiSession :one
SELECT * FROM ocpi_sessions WHERE id = $1;

-- name: LookupOcpiSessionByTransaction :one
SELECT * FROM ocpi_sessions WHERE station_key = $1 AND transaction_id = $2;

-- name: ListOcpiSessions :many
SELECT * FROM ocpi_sessions
WHERE party_ref = sqlc.arg(party_ref)
  AND (cardinality(sqlc.arg(emsp_codes)::text[]) = 0 OR (emsp_country_code || emsp_party_id) = ANY(sqlc.arg(emsp_codes)::text[]))
  AND (sqlc.narg(connection_id)::uuid IS NULL OR connection_id = sqlc.narg(connection_id)::uuid)
  AND (sqlc.narg(updated_from)::timestamptz IS NULL OR last_updated >= sqlc.narg(updated_from)::timestamptz)
  AND (sqlc.narg(updated_to)::timestamptz IS NULL OR last_updated < sqlc.narg(updated_to)::timestamptz)
ORDER BY last_updated, id
OFFSET sqlc.arg(skip_rows)::int
LIMIT sqlc.narg(max_rows)::int;

-- name: CountOcpiSessions :one
SELECT count(*) FROM ocpi_sessions
WHERE party_ref = sqlc.arg(party_ref)
  AND (cardinality(sqlc.arg(emsp_codes)::text[]) = 0 OR (emsp_country_code || emsp_party_id) = ANY(sqlc.arg(emsp_codes)::text[]))
  AND (sqlc.narg(connection_id)::uuid IS NULL OR connection_id = sqlc.narg(connection_id)::uuid)
  AND (sqlc.narg(updated_from)::timestamptz IS NULL OR last_updated >= sqlc.narg(updated_from)::timestamptz)
  AND (sqlc.narg(updated_to)::timestamptz IS NULL OR last_updated < sqlc.narg(updated_to)::timestamptz);

-- name: MarkOcpiSessionPushed :execrows
UPDATE ocpi_sessions SET last_pushed_at = $2 WHERE id = $1;


-- name: InsertOcpiCdr :exec
INSERT INTO ocpi_cdrs (id, org_id, party_ref, connection_id, emsp_country_code, emsp_party_id, session_id, credit, data,
    last_updated, delivered_at, peer_location_url)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (id) DO NOTHING;

-- name: GetOcpiCdr :one
SELECT * FROM ocpi_cdrs WHERE id = $1;

-- name: ListOcpiCdrs :many
SELECT * FROM ocpi_cdrs
WHERE party_ref = sqlc.arg(party_ref)
  AND (cardinality(sqlc.arg(emsp_codes)::text[]) = 0 OR (emsp_country_code || emsp_party_id) = ANY(sqlc.arg(emsp_codes)::text[]))
  AND (sqlc.narg(connection_id)::uuid IS NULL OR connection_id = sqlc.narg(connection_id)::uuid)
  AND (sqlc.narg(updated_from)::timestamptz IS NULL OR last_updated >= sqlc.narg(updated_from)::timestamptz)
  AND (sqlc.narg(updated_to)::timestamptz IS NULL OR last_updated < sqlc.narg(updated_to)::timestamptz)
ORDER BY last_updated, id
OFFSET sqlc.arg(skip_rows)::int
LIMIT sqlc.narg(max_rows)::int;

-- name: CountOcpiCdrs :one
SELECT count(*) FROM ocpi_cdrs
WHERE party_ref = sqlc.arg(party_ref)
  AND (cardinality(sqlc.arg(emsp_codes)::text[]) = 0 OR (emsp_country_code || emsp_party_id) = ANY(sqlc.arg(emsp_codes)::text[]))
  AND (sqlc.narg(connection_id)::uuid IS NULL OR connection_id = sqlc.narg(connection_id)::uuid)
  AND (sqlc.narg(updated_from)::timestamptz IS NULL OR last_updated >= sqlc.narg(updated_from)::timestamptz)
  AND (sqlc.narg(updated_to)::timestamptz IS NULL OR last_updated < sqlc.narg(updated_to)::timestamptz);

-- name: ListUndeliveredOcpiCdrs :many
SELECT * FROM ocpi_cdrs
WHERE party_ref = sqlc.arg(party_ref) AND delivered_at IS NULL
  AND (cardinality(sqlc.arg(emsp_codes)::text[]) = 0 OR (emsp_country_code || emsp_party_id) = ANY(sqlc.arg(emsp_codes)::text[]))
ORDER BY last_updated, id
LIMIT sqlc.narg(max_rows)::int;

-- name: MarkOcpiCdrDelivered :execrows
UPDATE ocpi_cdrs SET delivered_at = $2, connection_id = $3, peer_location_url = $4 WHERE id = $1;
