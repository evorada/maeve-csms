-- Transactions are identified by (charge_station_id, id): ids are only unique per station.

-- name: GetTransaction :one
SELECT * FROM transactions WHERE charge_station_id = $1 AND id = $2;

-- name: ListTransactions :many
SELECT * FROM transactions
ORDER BY start_timestamp DESC;

-- name: FindActiveTransaction :one
SELECT * FROM transactions 
WHERE charge_station_id = $1 AND stop_timestamp IS NULL
ORDER BY start_timestamp DESC
LIMIT 1;

-- name: FindActiveTransactionForEvse :one
-- The transaction that runs on an EVSE of a charge station: the one that started last of
-- those with the EVSE that have not stopped (one without a start time last, then by id).
SELECT * FROM transactions
WHERE charge_station_id = $1 AND evse_id = $2 AND stop_timestamp IS NULL
ORDER BY start_timestamp DESC NULLS LAST, id COLLATE "C" DESC
LIMIT 1;

-- CreateTransaction returns no row when the transaction already exists, instead of
-- raising a unique violation that would abort an enclosing database transaction.
-- The transaction belongs to the org of its charge station, or to the legacy org when
-- the charge station is not registered.

-- name: CreateTransaction :one
INSERT INTO transactions (
    id, charge_station_id, token_uid, token_type,
    meter_start, start_timestamp, offline, org_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7,
    COALESCE((SELECT cs.org_id FROM charge_stations cs WHERE cs.charge_station_id = $2::varchar), '00000000-0000-0000-0000-000000000000'::uuid)
)
ON CONFLICT (charge_station_id, id) DO NOTHING
RETURNING *;

-- name: UpdateTransaction :one
UPDATE transactions
SET meter_stop = $3,
    stop_timestamp = $4,
    stopped_reason = $5,
    updated_seq_no = $6,
    updated_at = NOW()
WHERE charge_station_id = $1 AND id = $2
RETURNING *;

-- name: AddMeterValues :exec
INSERT INTO transaction_meter_values (charge_station_id, transaction_id, timestamp, sampled_values)
VALUES ($1, $2, $3, $4);

-- name: GetMeterValues :many
SELECT * FROM transaction_meter_values
WHERE charge_station_id = $1 AND transaction_id = $2
ORDER BY timestamp ASC;

-- name: UpdateTransactionDetails :execrows
UPDATE transactions SET
    evse_id         = COALESCE(sqlc.narg('evse_id'), evse_id),
    connector_id    = COALESCE(sqlc.narg('connector_id'), connector_id),
    start_timestamp = COALESCE(sqlc.narg('started_at'), start_timestamp),
    stop_timestamp  = COALESCE(sqlc.narg('stopped_at'), stop_timestamp),
    meter_start     = COALESCE(sqlc.narg('meter_start_wh'), meter_start),
    meter_stop      = COALESCE(sqlc.narg('meter_stop_wh'), meter_stop),
    energy_wh       = COALESCE(sqlc.narg('energy_wh'), energy_wh),
    stopped_reason  = COALESCE(sqlc.narg('stop_reason'), stopped_reason),
    id_token_group  = COALESCE(sqlc.narg('id_token_group'), id_token_group),
    reservation_id  = COALESCE(sqlc.narg('reservation_id'), reservation_id),
    token_group_id  = COALESCE(sqlc.narg('token_group_id'), token_group_id),
    token_uid       = COALESCE(sqlc.narg('token_uid'), token_uid),
    token_type      = COALESCE(sqlc.narg('token_type'), token_type),
    remote_start_id = COALESCE(sqlc.narg('remote_start_id'), remote_start_id),
    charging_state  = COALESCE(sqlc.narg('charging_state'), charging_state),
    updated_at      = NOW()
WHERE charge_station_id = sqlc.arg('charge_station_id') AND id = sqlc.arg('id');

-- The last seqNo of a transaction only goes up: no row is changed when the transaction
-- has the seqNo or a higher one already. The row that is changed stays locked until the
-- database transaction ends.
-- name: AdvanceTransactionSeqNo :execrows
UPDATE transactions SET
    last_seq_no = sqlc.arg('seq_no')::int,
    updated_at  = NOW()
WHERE charge_station_id = sqlc.arg('charge_station_id') AND id = sqlc.arg('id')
  AND (last_seq_no IS NULL OR last_seq_no < sqlc.arg('seq_no')::int);

-- name: TransactionExists :one
SELECT EXISTS (SELECT 1 FROM transactions WHERE charge_station_id = $1 AND id = $2);

-- The tariff of a transaction is set once: no row is changed when the transaction has a
-- tariff source already.
-- name: SetTransactionTariff :execrows
UPDATE transactions SET
    tariff_id      = sqlc.narg('tariff_id')::uuid,
    tariff_version = sqlc.narg('tariff_version')::int,
    tariff_source  = sqlc.arg('tariff_source')::text,
    updated_at     = NOW()
WHERE charge_station_id = sqlc.arg('charge_station_id') AND id = sqlc.arg('id') AND tariff_source IS NULL;

-- The analysis of an ended transaction. An earlier analysis is replaced. The average
-- power is rounded to the one decimal that the column keeps.
-- name: SetTransactionAnalysis :execrows
UPDATE transactions SET
    idle_started_at = sqlc.narg('idle_started_at')::timestamptz,
    idle_s          = sqlc.arg('idle_s')::bigint,
    charging_s      = sqlc.arg('charging_s')::bigint,
    average_power_w = sqlc.narg('average_power_w')::float8,
    analysed_at     = sqlc.arg('analysed_at')::timestamptz,
    updated_at      = NOW()
WHERE charge_station_id = sqlc.arg('charge_station_id') AND id = sqlc.arg('id');

-- The cost of a transaction, with its amount with VAT in last_cost as well. An earlier
-- cost is replaced, but a final cost only by another final cost: no row is changed when
-- the transaction has its final cost and the new cost is not final.
-- name: SetTransactionCost :execrows
UPDATE transactions SET
    cost_currency = sqlc.arg('currency')::text,
    cost_excl_vat = sqlc.arg('excl_vat')::numeric,
    cost_incl_vat = sqlc.arg('incl_vat')::numeric,
    cost_final    = sqlc.arg('final')::boolean,
    cost_rated_at = sqlc.arg('rated_at')::timestamptz,
    last_cost     = sqlc.arg('incl_vat')::numeric,
    updated_at    = NOW()
WHERE charge_station_id = sqlc.arg('charge_station_id') AND id = sqlc.arg('id')
    AND (sqlc.arg('final')::boolean OR cost_final IS NOT TRUE);

-- name: NextOcpp16TransactionId :one
SELECT nextval('ocpp16_transaction_id_seq')::integer AS id;

-- The transactions of a charge station, of the given orgs: no org is every org.

-- name: ListTransactionsFiltered :many
SELECT * FROM transactions
WHERE charge_station_id = $1
    AND (cardinality(sqlc.arg('org_ids')::uuid[]) = 0 OR org_id = ANY(sqlc.arg('org_ids')::uuid[]))
    AND (sqlc.narg('status')::text IS NULL 
        OR (sqlc.narg('status')::text = 'active' AND stop_timestamp IS NULL)
        OR (sqlc.narg('status')::text = 'completed' AND stop_timestamp IS NOT NULL)
        OR sqlc.narg('status')::text = 'all')
    AND (sqlc.narg('start_date')::timestamp IS NULL OR start_timestamp >= sqlc.narg('start_date')::timestamp)
    AND (sqlc.narg('end_date')::timestamp IS NULL OR start_timestamp <= sqlc.narg('end_date')::timestamp)
ORDER BY start_timestamp DESC
LIMIT $2 OFFSET $3;

-- name: CountTransactionsFiltered :one
SELECT COUNT(*) FROM transactions
WHERE charge_station_id = $1
    AND (cardinality(sqlc.arg('org_ids')::uuid[]) = 0 OR org_id = ANY(sqlc.arg('org_ids')::uuid[]))
    AND (sqlc.narg('status')::text IS NULL 
        OR (sqlc.narg('status')::text = 'active' AND stop_timestamp IS NULL)
        OR (sqlc.narg('status')::text = 'completed' AND stop_timestamp IS NOT NULL)
        OR sqlc.narg('status')::text = 'all')
    AND (sqlc.narg('start_date')::timestamp IS NULL OR start_timestamp >= sqlc.narg('start_date')::timestamp)
    AND (sqlc.narg('end_date')::timestamp IS NULL OR start_timestamp <= sqlc.narg('end_date')::timestamp);

-- The ended transactions that have no CDR and get one, the one that ended first first: a
-- transaction that is marked no_cdr (it had ended before CDRs were made) is left out. The
-- ids are ordered by their bytes, which is the same on every server.
-- name: ListEndedTransactionsWithoutCdr :many
SELECT t.* FROM transactions t
WHERE t.stop_timestamp IS NOT NULL
    AND t.stop_timestamp < sqlc.arg('ended_before')
    AND NOT t.no_cdr
    AND NOT EXISTS (SELECT 1 FROM cdrs c WHERE c.station_key = t.charge_station_id AND c.transaction_id = t.id)
ORDER BY t.stop_timestamp, t.charge_station_id COLLATE "C", t.id COLLATE "C"
LIMIT sqlc.arg('row_limit') OFFSET sqlc.arg('row_offset');

-- A page of the transactions that have not ended, of every org and charge station, by
-- charge station and id (by their bytes, which is the same on every server): the page
-- after the transaction with after_station and after_id. A station key is never empty, so
-- two empty strings give the first page. idx_transactions_open holds these rows in this order.
-- name: ListOpenTransactions :many
SELECT * FROM transactions
WHERE stop_timestamp IS NULL
  AND (charge_station_id COLLATE "C", id COLLATE "C")
      > (sqlc.arg('after_station')::text COLLATE "C", sqlc.arg('after_id')::text COLLATE "C")
ORDER BY charge_station_id COLLATE "C", id COLLATE "C"
LIMIT sqlc.arg('row_limit');

-- A page of the transactions of the orgs, of every charge station: the transaction that
-- started last first, then by charge station and id (by their bytes, the last first). The
-- page after the transaction with after_start, after_station and after_id, or the first
-- page.
--
-- location_id is the location of the EVSE of the transaction in the asset model, when
-- that EVSE belongs to the org of the transaction (the EVSE id of an OCPP 1.6 transaction
-- is its connector id). cdr_id is the debit CDR of the transaction that stands: its
-- newest debit CDR, unless a credit CDR takes that one back.
-- name: QueryTransactions :many
SELECT sqlc.embed(t),
       e.location_id,
       (SELECT c.id FROM cdrs c
        WHERE c.station_key = t.charge_station_id AND c.transaction_id = t.id AND c.financial_type = 'DEBIT'
          AND c.revision = (SELECT max(d.revision) FROM cdrs d
                            WHERE d.station_key = t.charge_station_id AND d.transaction_id = t.id AND d.financial_type = 'DEBIT')
          AND NOT EXISTS (SELECT 1 FROM cdrs k WHERE k.credit_reference_id = c.id))::uuid AS cdr_id
FROM transactions t
LEFT JOIN asset_evses e ON e.station_key = t.charge_station_id
    AND e.ocpp_evse_id = COALESCE(t.evse_id, t.connector_id)
    AND e.org_id = t.org_id
WHERE t.org_id = ANY(sqlc.arg('org_ids')::uuid[])
  AND (sqlc.narg('station_key')::text IS NULL OR t.charge_station_id = sqlc.narg('station_key')::text)
  AND (sqlc.narg('location_id')::uuid IS NULL OR e.location_id = sqlc.narg('location_id')::uuid)
  AND (sqlc.narg('status')::text IS NULL
       OR (sqlc.narg('status')::text = 'active' AND t.stop_timestamp IS NULL)
       OR (sqlc.narg('status')::text = 'completed' AND t.stop_timestamp IS NOT NULL))
  AND (sqlc.narg('token_uid')::text IS NULL OR t.token_uid = sqlc.narg('token_uid')::text)
  AND (sqlc.narg('from_time')::timestamp IS NULL OR t.start_timestamp >= sqlc.narg('from_time')::timestamp)
  AND (sqlc.narg('to_time')::timestamp IS NULL OR t.start_timestamp < sqlc.narg('to_time')::timestamp)
  AND (sqlc.arg('first_page')::boolean
       OR (t.start_timestamp, t.charge_station_id COLLATE "C", t.id COLLATE "C")
          < (sqlc.arg('after_start')::timestamp, sqlc.arg('after_station')::text COLLATE "C", sqlc.arg('after_id')::text COLLATE "C"))
ORDER BY t.start_timestamp DESC, t.charge_station_id COLLATE "C" DESC, t.id COLLATE "C" DESC
LIMIT sqlc.arg('row_limit');
