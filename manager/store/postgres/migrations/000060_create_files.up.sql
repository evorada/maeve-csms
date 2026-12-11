-- The files whose content the manager keeps in an object store (an S3 bucket): firmware
-- images that an operator uploads, and the diagnostics and log files that a charge station
-- uploads. These tables hold what is known about a file; the content is not in the
-- database.
--
-- A file belongs to one org (org_id is not a foreign key, as in the other tables of an
-- org) and never moves to another. object_key is where the content is in the object store:
-- it starts with the id of the org, and no two files have the same key. A record is not
-- deleted when the content is: it gets the status 'deleted' and stays.
--
-- The kinds are checked by a named constraint (files_kind_check), so that a later
-- migration can add a kind by replacing it.
CREATE TABLE IF NOT EXISTS files (
    id              UUID PRIMARY KEY,
    org_id          UUID NOT NULL,
    kind            TEXT NOT NULL,
    status          TEXT NOT NULL,
    object_key      TEXT NOT NULL,
    file_name       TEXT NOT NULL,
    content_type    TEXT,
    size_bytes      BIGINT,
    -- the SHA-256 of the content in lowercase hex
    sha256          TEXT,
    metadata        JSONB NOT NULL DEFAULT '{}',
    -- the charge station that uploads the file, and the command that asked it to
    station_key     VARCHAR(80),
    command_id      UUID,
    upload_protocol TEXT,
    created_by      TEXT,
    jti             TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    uploaded_at     TIMESTAMPTZ,
    -- when the retention deletes the file; NULL keeps it until it is deleted by hand
    expires_at      TIMESTAMPTZ,
    deleted_at      TIMESTAMPTZ,
    CONSTRAINT files_object_key_unique UNIQUE (object_key),
    CONSTRAINT files_kind_check CHECK (kind IN ('firmware', 'diagnostics', 'log')),
    CONSTRAINT files_status_check CHECK (status IN ('pending', 'available', 'failed', 'deleted')),
    CONSTRAINT files_upload_protocol_check CHECK (upload_protocol IN ('https', 'ftp', 'ftps')),
    CONSTRAINT files_object_key_check CHECK (object_key <> ''),
    CONSTRAINT files_file_name_check CHECK (file_name <> ''),
    CONSTRAINT files_size_check CHECK (size_bytes >= 0),
    CONSTRAINT files_sha256_check CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT files_metadata_check CHECK (jsonb_typeof(metadata) = 'object')
);
-- the files of an org, and those of one kind, the newest first (ListFiles)
CREATE INDEX IF NOT EXISTS idx_files_org_kind_created ON files (org_id, kind, created_at DESC, id DESC);
-- the uploads of a charge station, the newest first
CREATE INDEX IF NOT EXISTS idx_files_station_created ON files (station_key, created_at DESC, id DESC)
    WHERE station_key IS NOT NULL;
-- the upload that a command asked for
CREATE INDEX IF NOT EXISTS idx_files_command ON files (command_id) WHERE command_id IS NOT NULL;
-- the files that the retention has to delete, the one that expired first first
-- (ListExpiredFiles)
CREATE INDEX IF NOT EXISTS idx_files_expiry ON files (expires_at, id)
    WHERE status <> 'deleted' AND expires_at IS NOT NULL;

-- The logins with which a charge station transfers one file over FTP or FTPS: one for each
-- file and command, used once, before it expires. The password is never stored: only its
-- SHA-256 in lowercase hex, and not even that once the credential was used or revoked
-- (secret_hash is NULL then, and the credential allows nothing).
--
-- org_id is the org that the credential acts for (the org of the charge station), which
-- is not always the owner of the file: an org may download the firmware of an org above
-- it. A credential goes when its file record is deleted.
CREATE TABLE IF NOT EXISTS file_credentials (
    id          UUID PRIMARY KEY,
    file_id     UUID NOT NULL,
    org_id      UUID NOT NULL,
    station_key VARCHAR(80),
    command_id  UUID,
    purpose     TEXT NOT NULL,
    protocol    TEXT NOT NULL,
    username    TEXT NOT NULL,
    secret_hash TEXT,
    expires_at  TIMESTAMPTZ NOT NULL,
    used_at     TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT file_credentials_file_fkey FOREIGN KEY (file_id) REFERENCES files (id) ON DELETE CASCADE,
    CONSTRAINT file_credentials_username_unique UNIQUE (username),
    CONSTRAINT file_credentials_purpose_check CHECK (purpose IN ('upload', 'download')),
    CONSTRAINT file_credentials_protocol_check CHECK (protocol IN ('ftp', 'ftps')),
    CONSTRAINT file_credentials_username_check CHECK (username <> ''),
    CONSTRAINT file_credentials_secret_hash_check CHECK (secret_hash ~ '^[0-9a-f]{64}$'),
    -- a credential that was used has no hash any more
    CONSTRAINT file_credentials_used_check CHECK (used_at IS NULL OR secret_hash IS NULL)
);
-- the credentials of a file for a purpose and a command (RevokeFileCredentials); the
-- foreign key looks them up too
CREATE INDEX IF NOT EXISTS idx_file_credentials_file ON file_credentials (file_id, purpose, command_id);
-- the credentials that expired, the one that expired first first
-- (DeleteExpiredFileCredentials)
CREATE INDEX IF NOT EXISTS idx_file_credentials_expiry ON file_credentials (expires_at, id);
