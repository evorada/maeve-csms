-- The path column is an ltree, which sqlc cannot type: it is always read as text and
-- written through a text cast. The hostnames of a tenant are read with the tenant, in
-- the same statement.

-- name: GetTenant :one
SELECT t.org_id, t.parent_id, t.path::text AS path, t.slug, t.org_key, t.parties,
       t.entitlements_version, t.entitlements, t.config_version, t.config, t.status,
       t.created_at, t.updated_at,
       ARRAY(SELECT h.hostname FROM tenant_hostnames h
             WHERE h.org_id = t.org_id ORDER BY h.hostname)::text[] AS hostnames
FROM tenants t
WHERE t.org_id = $1;

-- name: GetTenantByOrgKey :one
SELECT t.org_id, t.parent_id, t.path::text AS path, t.slug, t.org_key, t.parties,
       t.entitlements_version, t.entitlements, t.config_version, t.config, t.status,
       t.created_at, t.updated_at,
       ARRAY(SELECT h.hostname FROM tenant_hostnames h
             WHERE h.org_id = t.org_id ORDER BY h.hostname)::text[] AS hostnames
FROM tenants t
WHERE t.org_key = $1;

-- name: GetTenantByHost :one
SELECT t.org_id, t.parent_id, t.path::text AS path, t.slug, t.org_key, t.parties,
       t.entitlements_version, t.entitlements, t.config_version, t.config, t.status,
       t.created_at, t.updated_at,
       ARRAY(SELECT h.hostname FROM tenant_hostnames h
             WHERE h.org_id = t.org_id ORDER BY h.hostname)::text[] AS hostnames
FROM tenants t
JOIN tenant_hostnames th USING (org_id)
WHERE th.hostname = $1;

-- name: ListTenants :many
SELECT t.org_id, t.parent_id, t.path::text AS path, t.slug, t.org_key, t.parties,
       t.entitlements_version, t.entitlements, t.config_version, t.config, t.status,
       t.created_at, t.updated_at,
       ARRAY(SELECT h.hostname FROM tenant_hostnames h
             WHERE h.org_id = t.org_id ORDER BY h.hostname)::text[] AS hostnames
FROM tenants t
WHERE sqlc.narg(after_org_id)::uuid IS NULL OR t.org_id > sqlc.narg(after_org_id)::uuid
ORDER BY t.org_id
LIMIT sqlc.arg(page_size);

-- A tenant that is being purged or is purged is not one that a caller can reach.
-- name: ListSubtreeOrgIds :many
SELECT org_id FROM tenants
WHERE (org_id = sqlc.arg(org_id) OR path ~ (sqlc.arg(lquery)::text)::lquery)
  AND status NOT IN ('purging', 'purged')
ORDER BY org_id;

-- name: GetTenantIdentityForUpdate :one
SELECT slug, org_key, status FROM tenants WHERE org_id = $1 FOR UPDATE;

-- name: GetTenantStatus :one
SELECT status FROM tenants WHERE org_id = $1;

-- name: InsertTenant :exec
INSERT INTO tenants (
    org_id, parent_id, path, slug, org_key, parties,
    entitlements_version, entitlements, config_version, config
) VALUES (
    sqlc.arg(org_id), sqlc.narg(parent_id), sqlc.arg(path)::text::ltree, sqlc.arg(slug),
    sqlc.arg(org_key), sqlc.arg(parties),
    sqlc.arg(entitlements_version), sqlc.arg(entitlements), sqlc.arg(config_version), sqlc.arg(config)
);

-- name: UpdateTenant :exec
-- The entitlement and config documents are only replaced by a document of the same or
-- a newer version. The status, the slug and the org key are never changed here.
UPDATE tenants SET
    parent_id = sqlc.narg(parent_id),
    path = sqlc.arg(path)::text::ltree,
    parties = sqlc.arg(parties),
    entitlements = CASE WHEN sqlc.arg(entitlements_version)::bigint >= entitlements_version
                        THEN sqlc.arg(entitlements)::jsonb ELSE entitlements END,
    entitlements_version = GREATEST(entitlements_version, sqlc.arg(entitlements_version)::bigint),
    config = CASE WHEN sqlc.arg(config_version)::bigint >= config_version
                  THEN sqlc.arg(config)::jsonb ELSE config END,
    config_version = GREATEST(config_version, sqlc.arg(config_version)::bigint),
    updated_at = NOW()
WHERE org_id = sqlc.arg(org_id);

-- name: DeleteTenantHostnames :exec
DELETE FROM tenant_hostnames WHERE org_id = $1;

-- name: InsertTenantHostname :exec
INSERT INTO tenant_hostnames (hostname, org_id) VALUES ($1, $2);

-- name: SetTenantStatus :execrows
-- One statement decides and writes: a cancelled tenant that is asked to be suspended stays
-- cancelled, every other status is set as it is asked for. The row is matched either way,
-- so that the caller can tell a tenant that keeps its status from one that does not exist.
-- updated_at moves only when the status does.
UPDATE tenants SET
    updated_at = CASE
        WHEN status = sqlc.arg(status)::text THEN updated_at
        WHEN status = 'cancelled' AND sqlc.arg(status)::text = 'suspended' THEN updated_at
        ELSE NOW() END,
    status = CASE
        WHEN status = 'cancelled' AND sqlc.arg(status)::text = 'suspended' THEN status
        ELSE sqlc.arg(status)::text END
WHERE org_id = sqlc.arg(org_id) AND status NOT IN ('purging', 'purged');

-- The purge of a tenant changes its status with the three statements below. Each looks
-- at the status and writes it in one step.

-- name: BeginTenantPurge :execrows
UPDATE tenants SET status = 'purging', updated_at = NOW()
WHERE org_id = sqlc.arg(org_id) AND status = 'cancelled';

-- Back to cancelled, as long as no purge job of the org has recorded that it deleted
-- the CDRs: after that the purge does not go back.
-- name: RevertTenantPurge :execrows
UPDATE tenants SET status = 'cancelled', updated_at = NOW()
WHERE tenants.org_id = sqlc.arg(org_id) AND tenants.status = 'purging'
  AND NOT EXISTS (
      SELECT 1 FROM tenant_data_jobs j
      WHERE j.org_id = tenants.org_id AND j.kind = 'purge'
        AND (j.params #>> '{purge,cdrs_deleted}') = 'true');

-- What is left of a purged tenant: the org id, the place in the tree, the slug and the
-- org key.
-- name: FinishTenantPurge :execrows
UPDATE tenants SET status = 'purged', parties = '[]'::jsonb, entitlements = '{}'::jsonb,
    config = '{}'::jsonb, updated_at = NOW()
WHERE org_id = sqlc.arg(org_id) AND status = 'purging';

-- The hostnames of a purged tenant go, unless a charge station that has the org key of
-- the tenant in its station key is in another org now: it was transferred, and still
-- connects through a hostname of this tenant.
-- name: DeletePurgedTenantHostnames :execrows
DELETE FROM tenant_hostnames h
WHERE h.org_id = sqlc.arg(org_id)
  AND EXISTS (SELECT 1 FROM tenants p WHERE p.org_id = h.org_id AND p.status = 'purged')
  AND NOT EXISTS (
      SELECT 1 FROM charge_stations cs JOIN tenants t ON t.org_id = h.org_id
      WHERE cs.org_id <> t.org_id AND starts_with(cs.charge_station_id, t.org_key || '.'));
