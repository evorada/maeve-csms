-- The insert stores nothing, and returns no row, when the id is taken or when the org has
-- a queued or running job of the kind already: no statement fails, so a transaction of the
-- caller stays usable.
-- name: InsertTenantDataJob :one
INSERT INTO tenant_data_jobs (id, org_id, kind, status, params, requested_by, created_at)
VALUES (sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('kind'), 'queued', sqlc.arg('params'), sqlc.arg('requested_by'),
        sqlc.arg('created_at'))
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetActiveTenantDataJob :one
SELECT * FROM tenant_data_jobs
WHERE org_id = sqlc.arg('org_id') AND kind = sqlc.arg('kind') AND status IN ('queued', 'running');

-- name: GetTenantDataJob :one
SELECT * FROM tenant_data_jobs WHERE org_id = sqlc.arg('org_id') AND id = sqlc.arg('id');

-- name: LatestTenantDataJob :one
SELECT * FROM tenant_data_jobs
WHERE org_id = sqlc.arg('org_id') AND kind = sqlc.arg('kind')
  AND (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status')::text)
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- A runner takes the oldest job that is queued, or that is running with a heartbeat that
-- is too old and attempts left. SKIP LOCKED makes two runners that claim at the same time
-- take different jobs: the row that one of them has locked is passed over by the other.
-- name: ClaimTenantDataJob :one
UPDATE tenant_data_jobs SET
    status = 'running',
    started_at = COALESCE(started_at, sqlc.arg('now')::timestamptz),
    heartbeat_at = sqlc.arg('now')::timestamptz,
    attempts = attempts + 1
WHERE id = (
    SELECT j.id FROM tenant_data_jobs j
    WHERE j.kind = ANY(sqlc.arg('kinds')::text[])
      AND (j.status = 'queued'
           OR (j.status = 'running' AND j.heartbeat_at < sqlc.arg('stale_before')::timestamptz
               AND j.attempts < sqlc.arg('max_attempts')::int))
    ORDER BY j.created_at, j.id
    FOR UPDATE SKIP LOCKED
    LIMIT 1)
RETURNING *;

-- The heartbeat finds the job only while it is running in the attempt of the caller.
-- name: HeartbeatTenantDataJob :execrows
UPDATE tenant_data_jobs SET heartbeat_at = sqlc.arg('now')::timestamptz
WHERE id = sqlc.arg('id') AND status = 'running' AND attempts = sqlc.arg('attempt')::int;

-- The end of a job is written only while it is running in the attempt of the caller: a
-- runner whose job was claimed again writes nothing.
-- name: FinishTenantDataJob :execrows
UPDATE tenant_data_jobs SET
    status = sqlc.arg('status'),
    file_id = sqlc.narg('file_id'),
    object_key = sqlc.narg('object_key'),
    sha256 = sqlc.narg('sha256'),
    size_bytes = sqlc.narg('size_bytes'),
    counts = sqlc.arg('counts'),
    error = sqlc.narg('error'),
    completed_at = sqlc.arg('completed_at')::timestamptz
WHERE id = sqlc.arg('id') AND status = 'running' AND attempts = sqlc.arg('attempt')::int;

-- name: TenantDataJobExists :one
SELECT EXISTS (SELECT 1 FROM tenant_data_jobs WHERE id = sqlc.arg('id'));

-- The running jobs that no runner works on any more and that have no attempt left end
-- failed.
-- name: FailStaleTenantDataJobs :many
UPDATE tenant_data_jobs SET
    status = 'failed',
    error = sqlc.arg('reason'),
    completed_at = sqlc.arg('now')::timestamptz
WHERE id IN (
    SELECT j.id FROM tenant_data_jobs j
    WHERE j.kind = ANY(sqlc.arg('kinds')::text[])
      AND j.status = 'running' AND j.heartbeat_at < sqlc.arg('stale_before')::timestamptz
      AND j.attempts >= sqlc.arg('max_attempts')::int
    ORDER BY j.created_at, j.id
    FOR UPDATE SKIP LOCKED)
RETURNING *;
