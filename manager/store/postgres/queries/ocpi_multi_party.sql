-- Parties

-- name: UpsertOcpiTenantParty :one
-- A party of another org with the id is not changed: no row comes back.
INSERT INTO ocpi_tenant_parties (id, org_id, country_code, party_id, internal, name, website, logo_url, status)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (id) DO UPDATE SET
    country_code = EXCLUDED.country_code,
    party_id = EXCLUDED.party_id,
    internal = EXCLUDED.internal,
    name = EXCLUDED.name,
    website = EXCLUDED.website,
    logo_url = EXCLUDED.logo_url,
    status = EXCLUDED.status,
    updated_at = NOW()
WHERE ocpi_tenant_parties.org_id = EXCLUDED.org_id
RETURNING *;

-- name: RetireOcpiTenantPartiesNotIn :exec
UPDATE ocpi_tenant_parties SET status = 'retired', updated_at = NOW()
WHERE org_id = $1 AND status <> 'retired' AND NOT (id = ANY (sqlc.arg(ids)::text[]));

-- name: GetOcpiTenantParty :one
SELECT * FROM ocpi_tenant_parties WHERE id = $1;

-- name: LookupOcpiTenantParty :one
-- The org may have retired parties with the code besides the one that has it now.
SELECT * FROM ocpi_tenant_parties WHERE org_id = $1 AND country_code = $2 AND party_id = $3 AND role = 'CPO'
ORDER BY (status = 'retired'), updated_at DESC, id
LIMIT 1;

-- Serialises the syncs that write a party code until the transaction ends, so that the
-- check of OcpiTenantPartyCodeOfOtherOrg holds until the commit. lock_class is a constant
-- of the store that names this lock (see LockStationCommands).
-- name: LockOcpiTenantPartyCode :exec
SELECT pg_advisory_xact_lock(sqlc.arg('lock_class')::int, hashtext(sqlc.arg('code')::text));

-- name: LockOcpiTenantParty :exec
SELECT id FROM ocpi_tenant_parties WHERE id = $1 FOR NO KEY UPDATE;

-- name: OcpiTenantPartyCodeOfOtherOrg :one
-- Whether a party of another org has or had the code: retired parties count.
SELECT EXISTS (
    SELECT 1 FROM ocpi_tenant_parties
    WHERE country_code = $1 AND party_id = $2 AND role = 'CPO' AND org_id <> $3
);

-- name: ListOcpiTenantParties :many
SELECT * FROM ocpi_tenant_parties WHERE org_id = $1 ORDER BY country_code, party_id, id;

-- Connections

-- name: InsertOcpiConnection :one
INSERT INTO ocpi_connections (id, org_id, party_ref, name, kind, purpose, status, initiated_by, version,
    peer_versions_url, peer_version_url, peer_roles, peer_endpoints, inbound_token_hash, outbound_token_key_id,
    outbound_token_ciphertext, disabled_modules, last_error, registered_at, created_at, updated_at,
    previous_inbound_token_hash)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
RETURNING created_at, updated_at;

-- name: GetOcpiConnection :one
SELECT * FROM ocpi_connections WHERE id = $1;

-- name: GetOcpiConnectionByInboundToken :one
-- The current or, during a rotation, the previous token of a connection.
SELECT * FROM ocpi_connections WHERE inbound_token_hash = $1 OR previous_inbound_token_hash = $1
ORDER BY (inbound_token_hash = $1) DESC
LIMIT 1;

-- name: OcpiInboundTokenHashTaken :one
-- Whether another connection has one of the hashes as its current or previous token.
SELECT EXISTS (
    SELECT 1 FROM ocpi_connections
    WHERE id <> $1
      AND (inbound_token_hash = ANY (sqlc.arg(hashes)::bytea[]) OR previous_inbound_token_hash = ANY (sqlc.arg(hashes)::bytea[]))
);

-- name: ListOcpiConnections :many
SELECT * FROM ocpi_connections
WHERE org_id = $1
  AND (sqlc.narg(party_ref)::text IS NULL OR party_ref = sqlc.narg(party_ref)::text)
  AND (cardinality(sqlc.arg(statuses)::text[]) = 0 OR status = ANY (sqlc.arg(statuses)::text[]))
ORDER BY created_at, id;

-- name: UpdateOcpiConnection :one
-- The new updated_at is always later than the one it replaces, so that two updates never
-- leave the same value.
UPDATE ocpi_connections SET
    name = $3,
    kind = $4,
    purpose = $5,
    status = $6,
    initiated_by = $7,
    version = $8,
    peer_versions_url = $9,
    peer_version_url = $10,
    peer_roles = $11,
    peer_endpoints = $12,
    inbound_token_hash = $13,
    outbound_token_key_id = $14,
    outbound_token_ciphertext = $15,
    disabled_modules = $16,
    last_error = $17,
    registered_at = $18,
    previous_inbound_token_hash = $19,
    updated_at = GREATEST(NOW(), updated_at + interval '1 microsecond')
WHERE id = $1 AND updated_at = $2
RETURNING updated_at;

-- name: OcpiConnectionExists :one
SELECT EXISTS (SELECT 1 FROM ocpi_connections WHERE id = $1);

-- name: FindOcpiConnectionsByPeerRole :many
SELECT * FROM ocpi_connections
WHERE party_ref = $1 AND status NOT IN ('closed', 'failed')
  AND peer_roles @> jsonb_build_array(jsonb_build_object('country_code', sqlc.arg(country_code)::text,
                                                         'party_id', sqlc.arg(party_id)::text))
ORDER BY created_at, id;

-- name: FindOcpiHubConnectionsForParty :many
SELECT * FROM ocpi_connections c
WHERE c.party_ref = $1 AND c.kind = 'hub' AND c.status NOT IN ('closed', 'failed')
  AND EXISTS (SELECT 1 FROM ocpi_hub_parties h
              WHERE h.connection_id = c.id AND h.country_code = sqlc.arg(country_code) AND h.party_id = sqlc.arg(party_id))
ORDER BY c.created_at, c.id;

-- Module syncs

-- name: RecordOcpiModuleSyncSuccess :one
INSERT INTO ocpi_connection_modules (connection_id, module, direction, last_success_at, consecutive_failures)
VALUES ($1, $2, $3, $4, 0)
ON CONFLICT (connection_id, module, direction) DO UPDATE SET
    last_success_at = EXCLUDED.last_success_at,
    consecutive_failures = 0
RETURNING *;

-- name: RecordOcpiModuleSyncFailure :one
INSERT INTO ocpi_connection_modules (connection_id, module, direction, last_failure_at, last_error, consecutive_failures)
VALUES ($1, $2, $3, $4, $5, 1)
ON CONFLICT (connection_id, module, direction) DO UPDATE SET
    last_failure_at = EXCLUDED.last_failure_at,
    last_error = EXCLUDED.last_error,
    consecutive_failures = ocpi_connection_modules.consecutive_failures + 1
RETURNING *;

-- name: ListOcpiModuleSyncs :many
SELECT * FROM ocpi_connection_modules WHERE connection_id = $1 ORDER BY module, direction;

-- Hub parties

-- name: UpsertOcpiHubParty :execrows
INSERT INTO ocpi_hub_parties (connection_id, country_code, party_id, role, status, last_updated)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (connection_id, country_code, party_id, role) DO UPDATE SET
    status = EXCLUDED.status,
    last_updated = EXCLUDED.last_updated
WHERE ocpi_hub_parties.last_updated <= EXCLUDED.last_updated;

-- name: GetOcpiHubParty :one
SELECT * FROM ocpi_hub_parties
WHERE connection_id = sqlc.arg(connection_id) AND country_code = sqlc.arg(country_code) AND party_id = sqlc.arg(party_id)
  AND (role = sqlc.arg(role) OR sqlc.arg(role) = '')
ORDER BY (role = 'EMSP') DESC, role
LIMIT 1;

-- name: ListOcpiHubParties :many
SELECT * FROM ocpi_hub_parties WHERE connection_id = sqlc.arg(connection_id)
ORDER BY country_code, party_id, role
OFFSET sqlc.arg(skip_rows)::int
LIMIT sqlc.narg(max_rows)::int;

-- name: CountOcpiHubParties :one
SELECT count(*) FROM ocpi_hub_parties WHERE connection_id = $1;

-- name: LookupOcpiHubSender :one
SELECT (CASE
    WHEN EXISTS (SELECT 1 FROM ocpi_hub_parties p WHERE p.connection_id = $1 AND p.country_code = $2 AND p.party_id = $3
                 AND p.status <> 'SUSPENDED') THEN 'listed'
    WHEN EXISTS (SELECT 1 FROM ocpi_hub_parties p WHERE p.connection_id = $1 AND p.country_code = $2 AND p.party_id = $3) THEN 'suspended'
    WHEN EXISTS (SELECT 1 FROM ocpi_hub_parties p WHERE p.connection_id = $1) THEN 'unknown'
    ELSE 'no_list'
END)::text AS sender;

-- Push queue

-- name: EnqueueOcpiPush :exec
INSERT INTO ocpi_push_queue (connection_id, module, object_key, operation, payload, to_country_code, to_party_id, next_attempt_at, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, GREATEST(NOW(), $8))
ON CONFLICT (connection_id, module, object_key) WHERE status = 'pending' DO UPDATE SET
    operation = CASE WHEN ocpi_push_rank(EXCLUDED.operation) >= ocpi_push_rank(ocpi_push_queue.operation)
                     THEN EXCLUDED.operation ELSE ocpi_push_queue.operation END,
    payload = CASE WHEN ocpi_push_rank(EXCLUDED.operation) >= ocpi_push_rank(ocpi_push_queue.operation)
                   THEN EXCLUDED.payload ELSE ocpi_push_queue.payload END,
    to_country_code = COALESCE(EXCLUDED.to_country_code, ocpi_push_queue.to_country_code),
    to_party_id = COALESCE(EXCLUDED.to_party_id, ocpi_push_queue.to_party_id),
    next_attempt_at = CASE WHEN ocpi_push_queue.attempts = 0
                           THEN LEAST(ocpi_push_queue.next_attempt_at, EXCLUDED.next_attempt_at)
                           ELSE ocpi_push_queue.next_attempt_at END,
    created_at = LEAST(ocpi_push_queue.created_at, EXCLUDED.created_at),
    updated_at = NOW();

-- name: ClaimOcpiPushes :many
-- ranked has the first due pushes of each connection, as many as it may still have in
-- flight: the rest of a long queue is not read (idx_ocpi_push_queue_next).
WITH ranked AS (
    SELECT first.id FROM ocpi_connections c
    CROSS JOIN LATERAL (
        SELECT q.id FROM ocpi_push_queue q
        WHERE q.connection_id = c.id AND q.status IN ('pending', 'in_flight')
          AND q.next_attempt_at <= sqlc.arg(now)::timestamptz
          AND (q.status = 'pending' OR q.claimed_until < sqlc.arg(now)::timestamptz)
          AND (COALESCE(cardinality(sqlc.arg(modules)::text[]), 0) = 0 OR q.module = ANY(sqlc.arg(modules)::text[]))
          AND NOT EXISTS (
              SELECT 1 FROM ocpi_push_queue o
              WHERE o.connection_id = q.connection_id AND o.module = q.module AND o.object_key = q.object_key
                AND o.id <> q.id AND o.status = 'in_flight' AND o.claimed_until >= sqlc.arg(now)::timestamptz)
        ORDER BY q.next_attempt_at, q.id
        -- NULL is no limit
        LIMIT CASE WHEN sqlc.arg(max_per_connection)::int > 0 THEN GREATEST(0, sqlc.arg(max_per_connection)::int - (
            SELECT COUNT(*) FROM ocpi_push_queue f
            WHERE f.connection_id = c.id AND f.status = 'in_flight' AND f.claimed_until >= sqlc.arg(now)::timestamptz)) END
    ) first),
due AS (
    SELECT q.id FROM ocpi_push_queue q
    -- an array, so that the plan starts from ranked and never walks the queue
    WHERE q.id = ANY(ARRAY(SELECT id FROM ranked))
      -- the status again: another claim may have taken the push since ranked read it
      AND ((q.status = 'pending' AND q.next_attempt_at <= sqlc.arg(now)::timestamptz)
        OR (q.status = 'in_flight' AND q.claimed_until < sqlc.arg(now)::timestamptz))
    ORDER BY q.next_attempt_at, q.id
    LIMIT sqlc.arg(max_items)
    FOR UPDATE SKIP LOCKED)
UPDATE ocpi_push_queue q
SET status = 'in_flight', claimed_until = sqlc.arg(claimed_until)::timestamptz, updated_at = NOW()
FROM due WHERE q.id = due.id
RETURNING q.*;

-- name: GetOcpiPushForUpdate :one
SELECT * FROM ocpi_push_queue WHERE id = $1 FOR UPDATE;

-- name: GetOtherPendingOcpiPushForUpdate :one
SELECT * FROM ocpi_push_queue
WHERE connection_id = $1 AND module = $2 AND object_key = $3 AND status = 'pending' AND id <> sqlc.arg(id)
FOR UPDATE;

-- name: RetryOcpiPush :exec
UPDATE ocpi_push_queue SET
    status = 'pending', attempts = attempts + 1, operation = $2, next_attempt_at = $3, last_error = $4,
    claimed_until = NULL, updated_at = NOW()
WHERE id = $1;

-- name: MergeRetriedOcpiPush :exec
UPDATE ocpi_push_queue SET
    operation = $2, payload = $3, to_country_code = $4, to_party_id = $5, attempts = $6, next_attempt_at = $7,
    last_error = $8, created_at = LEAST(created_at, sqlc.arg(created_at)::timestamptz), updated_at = NOW()
WHERE id = $1;

-- name: DeleteOcpiPush :execrows
DELETE FROM ocpi_push_queue WHERE id = $1;

-- name: FailOcpiPush :execrows
UPDATE ocpi_push_queue SET
    status = 'failed', attempts = attempts + 1, last_error = $2, claimed_until = NULL, updated_at = NOW()
WHERE id = $1;

-- name: ListOcpiPushes :many
SELECT * FROM ocpi_push_queue
WHERE connection_id = $1 AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
ORDER BY id
LIMIT sqlc.narg(max_items)::int;

-- name: DeleteOcpiPushesForConnection :execrows
DELETE FROM ocpi_push_queue
WHERE connection_id = $1 AND status IN ('pending', 'in_flight')
  AND (cardinality(sqlc.arg(modules)::text[]) = 0 OR module = ANY (sqlc.arg(modules)::text[]));

-- name: FailOcpiPushesForConnection :execrows
UPDATE ocpi_push_queue SET status = 'failed', last_error = sqlc.arg(last_error), claimed_until = NULL, updated_at = NOW()
WHERE connection_id = $1 AND status = 'pending'
  AND (cardinality(sqlc.arg(modules)::text[]) = 0 OR module = ANY (sqlc.arg(modules)::text[]));

-- name: PurgeFailedOcpiPushes :execrows
DELETE FROM ocpi_push_queue WHERE status = 'failed' AND updated_at < $1;

-- name: CountDueOcpiPushes :one
SELECT count(*) FROM ocpi_push_queue WHERE status = 'pending' AND next_attempt_at <= $1;

-- Location index

-- name: TouchOcpiLocation :exec
INSERT INTO ocpi_location_index (location_id, org_id, party_ref, publish, last_updated)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (location_id) DO UPDATE SET
    org_id = EXCLUDED.org_id,
    party_ref = EXCLUDED.party_ref,
    publish = EXCLUDED.publish,
    last_updated = GREATEST(ocpi_location_index.last_updated, EXCLUDED.last_updated);

-- name: GetOcpiLocationIndex :one
SELECT * FROM ocpi_location_index WHERE location_id = $1;

-- name: ListOcpiLocationIndex :many
SELECT * FROM ocpi_location_index
WHERE party_ref = $1
  AND (sqlc.arg(include_unpublished)::boolean OR publish)
  AND (sqlc.narg(updated_from)::timestamptz IS NULL OR last_updated >= sqlc.narg(updated_from)::timestamptz)
  AND (sqlc.narg(updated_to)::timestamptz IS NULL OR last_updated < sqlc.narg(updated_to)::timestamptz)
ORDER BY last_updated, location_id
OFFSET sqlc.arg(skip_rows)::int
LIMIT sqlc.narg(max_rows)::int;

-- name: CountOcpiLocationIndex :one
SELECT count(*) FROM ocpi_location_index
WHERE party_ref = $1
  AND (sqlc.arg(include_unpublished)::boolean OR publish)
  AND (sqlc.narg(updated_from)::timestamptz IS NULL OR last_updated >= sqlc.narg(updated_from)::timestamptz)
  AND (sqlc.narg(updated_to)::timestamptz IS NULL OR last_updated < sqlc.narg(updated_to)::timestamptz);
