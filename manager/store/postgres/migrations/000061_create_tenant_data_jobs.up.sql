-- The jobs on the data of a tenant. A job is asked for through the control plane and run
-- later by a job of the manager: an export today; the kinds archive and purge are known
-- to the table already, so that the work that adds them needs no migration for it.
--
-- A job belongs to one org (org_id is not a foreign key, as in the other tables of an
-- org). An org has one queued or running job of a kind at most: the partial unique index
-- says so, and a second request gets the job that is there.
--
-- A runner claims a job by setting it running with a heartbeat, and repeats the heartbeat
-- while it works. A running job whose heartbeat is old belongs to a runner that is gone:
-- it is claimed again and starts from the beginning. attempts counts the claims.
--
-- file_id is the record of the file that an export made (table files; no foreign key,
-- the two are deleted independently), object_key where its content is. A URL to the file
-- is never stored here. error never holds a secret or data of the tenant.
CREATE TABLE IF NOT EXISTS tenant_data_jobs (
    id           UUID PRIMARY KEY,
    org_id       UUID NOT NULL,
    kind         TEXT NOT NULL,
    status       TEXT NOT NULL,
    -- what was asked for, e.g. {"unmasked": false}
    params       JSONB NOT NULL DEFAULT '{}',
    -- the subject of the principal that asked for the job
    requested_by TEXT NOT NULL,
    file_id      UUID,
    object_key   TEXT,
    -- the SHA-256 of what was written in lowercase hex
    sha256       TEXT,
    size_bytes   BIGINT,
    -- the number of rows per dataset
    counts       JSONB NOT NULL DEFAULT '{}',
    error        TEXT,
    attempts     INTEGER NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL,
    started_at   TIMESTAMPTZ,
    heartbeat_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    CONSTRAINT tenant_data_jobs_kind_check CHECK (kind IN ('export', 'archive', 'purge')),
    CONSTRAINT tenant_data_jobs_status_check CHECK (status IN ('queued', 'running', 'succeeded', 'failed')),
    CONSTRAINT tenant_data_jobs_params_check CHECK (jsonb_typeof(params) = 'object'),
    CONSTRAINT tenant_data_jobs_counts_check CHECK (jsonb_typeof(counts) = 'object'),
    CONSTRAINT tenant_data_jobs_requested_by_check CHECK (requested_by <> ''),
    CONSTRAINT tenant_data_jobs_sha256_check CHECK (sha256 IS NULL OR sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT tenant_data_jobs_size_check CHECK (size_bytes IS NULL OR size_bytes >= 0),
    CONSTRAINT tenant_data_jobs_attempts_check CHECK (attempts >= 0),
    CONSTRAINT tenant_data_jobs_running_check CHECK (status <> 'running' OR heartbeat_at IS NOT NULL),
    CONSTRAINT tenant_data_jobs_completed_check CHECK ((status IN ('succeeded', 'failed')) = (completed_at IS NOT NULL)),
    CONSTRAINT tenant_data_jobs_failed_check CHECK (status <> 'failed' OR error IS NOT NULL)
);

-- one active job of a kind per org
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenant_data_jobs_one_active
    ON tenant_data_jobs (org_id, kind) WHERE status IN ('queued', 'running');

-- the latest job of an org and a kind
CREATE INDEX IF NOT EXISTS idx_tenant_data_jobs_org_kind
    ON tenant_data_jobs (org_id, kind, created_at DESC, id DESC);

-- the queue: what a runner claims, oldest first
CREATE INDEX IF NOT EXISTS idx_tenant_data_jobs_queue
    ON tenant_data_jobs (created_at, id) WHERE status IN ('queued', 'running');
