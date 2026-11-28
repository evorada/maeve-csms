-- A CDR is inserted and never changed (a trigger refuses every update). An insert that
-- would repeat a unique key (the id, the OCPI id, the revision and financial type of the
-- transaction, the credit CDR of a CDR) inserts nothing and returns no row, instead of
-- raising a unique violation that would abort an enclosing database transaction.

-- name: CreateCdr :one
INSERT INTO cdrs (
    id, org_id, party_ref, country_code, party_id, ocpi_id, station_key, transaction_id,
    revision, financial_type, credit_reference_id, start_date_time, end_date_time,
    auth_method, authorization_reference, token, token_uid, contract_id,
    emsp_country_code, emsp_party_id, location, location_id, evse_uid, connector_uid,
    meter_id, meter_start_wh, meter_stop_wh, currency,
    tariff_id, tariff_version, tariff_source, tariff,
    charging_periods, price_breakdown, rating_input,
    total_energy_wh, total_time_s, total_charging_s, total_parking_s,
    total_cost_excl_vat, total_cost_incl_vat,
    total_fixed_cost_excl_vat, total_fixed_cost_incl_vat,
    total_energy_cost_excl_vat, total_energy_cost_incl_vat,
    total_time_cost_excl_vat, total_time_cost_incl_vat,
    total_parking_cost_excl_vat, total_parking_cost_incl_vat,
    unpriced, remark, correction
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
    $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33, $34, $35, $36, $37, $38, $39, $40,
    $41, $42, $43, $44, $45, $46, $47, $48, $49, $50, $51, $52
)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetCdr :one
SELECT * FROM cdrs WHERE id = $1;

-- name: GetCdrByOcpiId :one
SELECT * FROM cdrs WHERE ocpi_id = $1;

-- A page of the CDRs of the orgs, by the start of the session and the id: the page after
-- the CDR with after_start and after_id. The issuer is given in capital letters, as it is
-- stored; the contract id prefix is a LIKE pattern, in which the store escapes %, _ and \.
-- name: ListCdrs :many
SELECT * FROM cdrs
WHERE org_id = ANY(sqlc.arg('org_ids')::uuid[])
  AND (sqlc.narg('party_ref')::text IS NULL OR party_ref = sqlc.narg('party_ref')::text)
  AND (sqlc.narg('emsp_country_code')::text IS NULL OR emsp_country_code = sqlc.narg('emsp_country_code')::text)
  AND (sqlc.narg('emsp_party_id')::text IS NULL OR emsp_party_id = sqlc.narg('emsp_party_id')::text)
  AND (sqlc.narg('location_id')::uuid IS NULL OR location_id = sqlc.narg('location_id')::uuid)
  AND (sqlc.narg('station_key')::text IS NULL OR station_key = sqlc.narg('station_key')::text)
  AND (sqlc.narg('transaction_id')::text IS NULL OR transaction_id = sqlc.narg('transaction_id')::text)
  AND (sqlc.narg('from_time')::timestamptz IS NULL OR start_date_time >= sqlc.narg('from_time')::timestamptz)
  AND (sqlc.narg('to_time')::timestamptz IS NULL OR start_date_time < sqlc.narg('to_time')::timestamptz)
  AND (sqlc.narg('financial_type')::text IS NULL OR financial_type = sqlc.narg('financial_type')::text)
  AND (sqlc.arg('include_free')::boolean OR total_cost_excl_vat <> 0)
  AND (sqlc.narg('contract_id_prefix')::text IS NULL OR contract_id ILIKE sqlc.narg('contract_id_prefix')::text || '%')
  AND (start_date_time, id) > (sqlc.arg('after_start')::timestamptz, sqlc.arg('after_id')::uuid)
ORDER BY start_date_time, id
LIMIT sqlc.arg('row_limit');

-- The CDRs of a transaction: by revision, the debit CDR of a revision before its credit
-- CDR.
-- name: ListCdrsForTransaction :many
SELECT * FROM cdrs
WHERE station_key = $1 AND transaction_id = $2
ORDER BY revision, (financial_type = 'CREDIT'), id;
