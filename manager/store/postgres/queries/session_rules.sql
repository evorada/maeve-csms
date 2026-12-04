-- The insert stores nothing, and returns no row, when the org has a rule of the kind for
-- the scope already, or when the id is taken: no statement fails, so a transaction of the
-- caller stays usable.
-- name: CreateSessionRule :one
INSERT INTO session_rules (id, org_id, scope, scope_ref, kind, name, params, enabled)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT DO NOTHING
RETURNING *;

-- An update that names a version that is not stored returns no row: the rule does not
-- exist, or it was changed since the caller read it. Neither does one that names another
-- org, kind or scope than the rule has: those cannot be changed.
-- name: UpdateSessionRule :one
UPDATE session_rules SET
    name = @name,
    params = @params,
    enabled = @enabled,
    version = version + 1,
    updated_at = NOW()
WHERE id = @id AND version = @version
  AND org_id = @org_id AND kind = @kind AND scope = @scope AND scope_ref = @scope_ref
RETURNING *;

-- name: GetSessionRule :one
SELECT * FROM session_rules WHERE id = $1;

-- name: ListSessionRules :many
SELECT * FROM session_rules
WHERE org_id = ANY(sqlc.arg('org_ids')::uuid[])
  AND (sqlc.narg('kind')::text IS NULL OR kind = sqlc.narg('kind')::text)
  AND (sqlc.narg('scope')::text IS NULL OR scope = sqlc.narg('scope')::text)
  AND (sqlc.narg('scope_ref')::text IS NULL OR scope_ref = sqlc.narg('scope_ref')::text)
  AND (sqlc.narg('enabled')::boolean IS NULL OR enabled = sqlc.narg('enabled')::boolean)
  AND id > sqlc.arg('after_id')::uuid
ORDER BY id
LIMIT sqlc.arg('row_limit');

-- The events of the rule stay.
-- name: DeleteSessionRule :exec
DELETE FROM session_rules WHERE id = $1;

-- The enabled rules of a kind that an org has for itself and for what a session is
-- matched by: its location, the token group and the token. A ref that is empty matches no
-- rule. The rule of the narrowest scope comes first.
-- name: ApplicableSessionRules :many
SELECT * FROM session_rules
WHERE org_id = sqlc.arg('org_id')::uuid AND kind = sqlc.arg('kind')::text AND enabled
  AND (scope = 'org'
       OR (scope = 'location'    AND sqlc.arg('location_id')::text <> ''    AND scope_ref = sqlc.arg('location_id')::text)
       OR (scope = 'token_group' AND sqlc.arg('token_group_id')::text <> '' AND scope_ref = sqlc.arg('token_group_id')::text)
       OR (scope = 'token'       AND sqlc.arg('token_uid')::text <> ''      AND scope_ref = sqlc.arg('token_uid')::text))
ORDER BY CASE scope WHEN 'token' THEN 0 WHEN 'token_group' THEN 1 WHEN 'location' THEN 2 ELSE 3 END, id;

-- The energy and the number of the ended transactions of a token in an org that started
-- in a period: from from_time, before to_time (start_timestamp has no time zone: the
-- times are given in UTC). The energy of a transaction is its energy_wh or, without it,
-- its meter stop less its meter start; a transaction whose energy is not known (no
-- reading, or a meter stop below the meter start) counts as a session without energy.
-- name: SumTokenEnergy :one
SELECT COALESCE(SUM(CASE
           WHEN energy_wh >= 0 THEN energy_wh
           WHEN meter_stop >= meter_start THEN meter_stop - meter_start
           ELSE 0 END), 0)::bigint AS energy_wh,
       COUNT(*)::bigint AS sessions
FROM transactions
WHERE org_id = sqlc.arg('org_id')::uuid AND token_uid = sqlc.arg('token_uid')::text
  AND start_timestamp >= sqlc.arg('from_time')::timestamp AND start_timestamp < sqlc.arg('to_time')::timestamp
  AND stop_timestamp IS NOT NULL;

-- The same sum over the transactions that were recorded under a token group when they
-- started, whatever group their tokens are in now.
-- name: SumTokenGroupEnergy :one
SELECT COALESCE(SUM(CASE
           WHEN energy_wh >= 0 THEN energy_wh
           WHEN meter_stop >= meter_start THEN meter_stop - meter_start
           ELSE 0 END), 0)::bigint AS energy_wh,
       COUNT(*)::bigint AS sessions
FROM transactions
WHERE org_id = sqlc.arg('org_id')::uuid AND token_group_id = sqlc.arg('token_group_id')::uuid
  AND start_timestamp >= sqlc.arg('from_time')::timestamp AND start_timestamp < sqlc.arg('to_time')::timestamp
  AND stop_timestamp IS NOT NULL;

-- The insert stores nothing, and returns no row, when the rule has an event with the
-- dedupe key already. Without a time the event gets the time of the database.
-- name: InsertSessionRuleEvent :one
INSERT INTO session_rule_events (
    id, org_id, rule_id, kind, stage, dry_run, dedupe_key, station_key,
    connector_id, transaction_id, token_uid, details, command_id, created_at
)
VALUES (
    sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('rule_id'), sqlc.arg('kind'), sqlc.arg('stage'), sqlc.arg('dry_run'),
    sqlc.arg('dedupe_key'), sqlc.arg('station_key'), sqlc.narg('connector_id'), sqlc.narg('transaction_id'),
    sqlc.narg('token_uid'), sqlc.arg('details'), sqlc.narg('command_id'),
    COALESCE(sqlc.narg('created_at')::timestamptz, NOW())
)
ON CONFLICT (rule_id, dedupe_key) DO NOTHING
RETURNING *;

-- A page of the events of the orgs, the newest first: the page after the event with
-- after_created and after_id, or the first page.
-- name: ListSessionRuleEvents :many
SELECT * FROM session_rule_events
WHERE org_id = ANY(sqlc.arg('org_ids')::uuid[])
  AND (sqlc.narg('rule_id')::uuid IS NULL OR rule_id = sqlc.narg('rule_id')::uuid)
  AND (sqlc.narg('station_key')::text IS NULL OR station_key = sqlc.narg('station_key')::text)
  AND (sqlc.narg('token_uid')::text IS NULL OR token_uid = sqlc.narg('token_uid')::text)
  AND (sqlc.narg('stage')::text IS NULL OR stage = sqlc.narg('stage')::text)
  AND (sqlc.narg('from_time')::timestamptz IS NULL OR created_at >= sqlc.narg('from_time')::timestamptz)
  AND (sqlc.narg('to_time')::timestamptz IS NULL OR created_at < sqlc.narg('to_time')::timestamptz)
  AND (sqlc.arg('first_page')::boolean
       OR (created_at, id) < (sqlc.arg('after_created')::timestamptz, sqlc.arg('after_id')::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('row_limit');

-- The oldest events of every org first. The subquery has an alias only for sqlc, which
-- would find the columns ambiguous without it.
-- name: DeleteSessionRuleEventsBefore :execrows
DELETE FROM session_rule_events WHERE id IN (
    SELECT e.id FROM session_rule_events e
    WHERE e.created_at < sqlc.arg('before')
    ORDER BY e.created_at, e.id
    LIMIT sqlc.arg('row_limit'));

-- The command that was sent for an event; no row is affected when there is no such event.
-- name: SetSessionRuleEventCommand :execrows
UPDATE session_rule_events SET command_id = sqlc.arg('command_id') WHERE id = sqlc.arg('id');
