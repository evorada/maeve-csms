-- name: UpsertOcpiToken :one
-- The share lock on the connection makes a close wait for this statement, and this one for
-- a close: no token is left on a closed connection.
WITH connection AS (
    SELECT c.id, c.org_id FROM ocpi_connections c
    WHERE c.id = sqlc.arg(connection_id) AND c.org_id = sqlc.arg(org_id) AND c.status <> 'closed'
    FOR SHARE
), stored AS (
    INSERT INTO ocpi_tokens (org_id, party_ref, connection_id, country_code, party_id, uid, type, contract_id,
        visual_number, issuer, group_id, valid, whitelist, language, default_profile_type, energy_contract, last_updated)
    SELECT connection.org_id, sqlc.arg(party_ref), connection.id, sqlc.arg(country_code), sqlc.arg(party_id),
        sqlc.arg(uid), sqlc.arg(type), sqlc.arg(contract_id), sqlc.narg(visual_number), sqlc.arg(issuer),
        sqlc.narg(group_id), sqlc.arg(valid), sqlc.arg(whitelist), sqlc.narg(language),
        sqlc.narg(default_profile_type), sqlc.narg(energy_contract), sqlc.arg(last_updated)
    FROM connection
    ON CONFLICT (party_ref, upper(uid), country_code, party_id, type) DO UPDATE SET
        org_id = EXCLUDED.org_id,
        connection_id = EXCLUDED.connection_id,
        uid = EXCLUDED.uid,
        contract_id = EXCLUDED.contract_id,
        visual_number = EXCLUDED.visual_number,
        issuer = EXCLUDED.issuer,
        group_id = EXCLUDED.group_id,
        valid = EXCLUDED.valid,
        whitelist = EXCLUDED.whitelist,
        language = EXCLUDED.language,
        default_profile_type = EXCLUDED.default_profile_type,
        energy_contract = EXCLUDED.energy_contract,
        last_updated = EXCLUDED.last_updated,
        updated_at = NOW()
    WHERE ocpi_tokens.last_updated <= EXCLUDED.last_updated
    RETURNING 1
)
SELECT EXISTS (SELECT 1 FROM connection) AS connected, EXISTS (SELECT 1 FROM stored) AS applied;

-- name: GetOcpiToken :one
SELECT * FROM ocpi_tokens
WHERE party_ref = sqlc.arg(party_ref) AND upper(uid) = upper(sqlc.arg(uid)::text)
  AND country_code = sqlc.arg(country_code) AND party_id = sqlc.arg(party_id) AND type = sqlc.arg(type);

-- name: LockOcpiToken :one
-- The connection is locked before the token, as UpsertOcpiToken and a close do: the other
-- order could end in a deadlock with a close.
WITH connection AS (
    SELECT c.id FROM ocpi_connections c WHERE c.id = sqlc.arg(connection_id) FOR SHARE
)
SELECT t.* FROM ocpi_tokens t
WHERE EXISTS (SELECT 1 FROM connection) AND t.party_ref = sqlc.arg(party_ref) AND upper(t.uid) = upper(sqlc.arg(uid)::text)
  AND t.country_code = sqlc.arg(country_code) AND t.party_id = sqlc.arg(party_id) AND t.type = sqlc.arg(type)
FOR UPDATE OF t;

-- name: FindOcpiTokensByUid :many
SELECT * FROM ocpi_tokens
WHERE party_ref = sqlc.arg(party_ref) AND upper(uid) = upper(sqlc.arg(uid)::text)
ORDER BY last_updated DESC, country_code, party_id, type;

-- name: ListOcpiTokens :many
SELECT * FROM ocpi_tokens WHERE connection_id = sqlc.arg(connection_id)
ORDER BY country_code, party_id, upper(uid), type
OFFSET sqlc.arg(skip_rows)::int
LIMIT sqlc.narg(max_rows)::int;

-- name: CountOcpiTokens :one
SELECT count(*) FROM ocpi_tokens WHERE connection_id = $1;

-- name: DeleteOcpiTokens :execrows
DELETE FROM ocpi_tokens WHERE connection_id = $1;
