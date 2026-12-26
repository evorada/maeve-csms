-- name: InsertOcpiCommand :one
INSERT INTO ocpi_commands (id, org_id, party_ref, connection_id, emsp_country_code, emsp_party_id, command, response_url,
    station_key, ocpp_reservation_id, deadline_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING created_at, updated_at;

-- name: GetOcpiCommand :one
SELECT * FROM ocpi_commands WHERE id = $1;

-- name: SetOcpiCommandResult :execrows
UPDATE ocpi_commands SET result = $2, result_message = $3, updated_at = $4
WHERE id = $1 AND result IS NULL;

-- name: MarkOcpiCommandDelivered :execrows
UPDATE ocpi_commands SET delivered_at = $2, updated_at = $2 WHERE id = $1;

-- name: ListOverdueOcpiCommands :many
SELECT * FROM ocpi_commands
WHERE result IS NULL AND deadline_at < $1
ORDER BY deadline_at, id
LIMIT $2;

-- name: ListOcpiReserveCommands :many
SELECT * FROM ocpi_commands
WHERE org_id = $1 AND ocpp_reservation_id = sqlc.arg(ocpp_reservation_id)::int AND command = 'RESERVE_NOW'
ORDER BY created_at DESC, id DESC;

-- name: PurgeOcpiCommands :execrows
DELETE FROM ocpi_commands WHERE created_at < $1;

-- name: PurgeOcpiReservations :execrows
DELETE FROM ocpi_reservations WHERE expiry_date < $1;

-- name: NextOcppReservationId :one
SELECT n.id,
    (EXISTS (SELECT 1 FROM reservations r WHERE r.reservation_id = n.id)
        OR EXISTS (SELECT 1 FROM ocpi_reservations o WHERE o.ocpp_reservation_id = n.id))::boolean AS taken
FROM (SELECT nextval('ocpi_ocpp_id_seq')::int AS id) n;

-- name: GetOcpiReservation :one
SELECT * FROM ocpi_reservations
WHERE party_ref = $1 AND emsp_country_code = $2 AND emsp_party_id = $3
  AND upper(reservation_id) = upper(sqlc.arg(reservation_id)::text);

-- name: InsertOcpiReservation :one
INSERT INTO ocpi_reservations (ocpp_reservation_id, org_id, party_ref, connection_id, emsp_country_code, emsp_party_id,
    reservation_id, station_key, evse_uid, expiry_date)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (party_ref, emsp_country_code, emsp_party_id, upper(reservation_id)) DO NOTHING
RETURNING created_at, updated_at;

-- name: UpdateOcpiReservation :one
-- The new updated_at is always later than the one it replaces, as in UpdateOcpiConnection.
UPDATE ocpi_reservations SET
    ocpp_reservation_id = sqlc.arg(ocpp_reservation_id),
    org_id = sqlc.arg(org_id),
    connection_id = sqlc.arg(connection_id),
    reservation_id = sqlc.arg(reservation_id),
    station_key = sqlc.arg(station_key),
    evse_uid = sqlc.narg(evse_uid),
    expiry_date = sqlc.arg(expiry_date),
    updated_at = GREATEST(NOW(), updated_at + interval '1 microsecond')
WHERE party_ref = sqlc.arg(party_ref) AND emsp_country_code = sqlc.arg(emsp_country_code)
  AND emsp_party_id = sqlc.arg(emsp_party_id) AND upper(reservation_id) = upper(sqlc.arg(reservation_id)::text)
  AND updated_at = sqlc.arg(read_updated_at)
RETURNING created_at, updated_at;
