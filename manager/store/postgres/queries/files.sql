-- The insert stores nothing, and returns no row, when the id or the object key is taken:
-- no statement fails, so a transaction of the caller stays usable. Without a time the file
-- gets the time of the database.
-- name: InsertFile :one
INSERT INTO files (
    id, org_id, kind, status, object_key, file_name, content_type, size_bytes, sha256, metadata,
    station_key, command_id, upload_protocol, created_by, jti, created_at, uploaded_at, expires_at, deleted_at
)
VALUES (
    sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('kind'), sqlc.arg('status'), sqlc.arg('object_key'),
    sqlc.arg('file_name'), sqlc.narg('content_type'), sqlc.narg('size_bytes'), sqlc.narg('sha256'), sqlc.arg('metadata'),
    sqlc.narg('station_key'), sqlc.narg('command_id'), sqlc.narg('upload_protocol'), sqlc.narg('created_by'),
    sqlc.narg('jti'), COALESCE(sqlc.narg('created_at')::timestamptz, NOW()), sqlc.narg('uploaded_at'),
    sqlc.narg('expires_at'), sqlc.narg('deleted_at')
)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetFile :one
SELECT * FROM files WHERE id = $1;

-- What can change of a file is written in one statement that only finds the file when its
-- status is one of allowed_from: of two writers that move a pending file, the second one
-- waits for the first, sees the new status and updates nothing. It returns no row then,
-- and when there is no such file. The org, the kind, the object key, the charge station,
-- the command and the creator of a file are never written.
-- name: UpdateFile :one
UPDATE files SET
    status = sqlc.arg('status'),
    file_name = sqlc.arg('file_name'),
    content_type = sqlc.narg('content_type'),
    size_bytes = sqlc.narg('size_bytes'),
    sha256 = sqlc.narg('sha256'),
    metadata = sqlc.arg('metadata'),
    upload_protocol = sqlc.narg('upload_protocol'),
    uploaded_at = sqlc.narg('uploaded_at'),
    expires_at = sqlc.narg('expires_at'),
    deleted_at = sqlc.narg('deleted_at')
WHERE id = sqlc.arg('id') AND status = ANY(sqlc.arg('allowed_from')::text[])
RETURNING *;

-- A page of the files that are owned by one of org_ids, and of the files of one of
-- inherited_kinds that are owned by one of inherited_from (the orgs above the caller), the
-- newest first: the page after the file with after_created and after_id, or the first
-- page. Of the orgs in inherited_from nothing but the inherited kinds is ever returned.
-- name: ListFiles :many
SELECT * FROM files
WHERE (org_id = ANY(sqlc.arg('org_ids')::uuid[])
       OR (kind = ANY(sqlc.arg('inherited_kinds')::text[]) AND org_id = ANY(sqlc.arg('inherited_from')::uuid[])))
  AND (sqlc.narg('kind')::text IS NULL OR kind = sqlc.narg('kind')::text)
  AND (sqlc.narg('status')::text IS NULL OR status = sqlc.narg('status')::text)
  AND (sqlc.narg('station_key')::text IS NULL OR station_key = sqlc.narg('station_key')::text)
  AND (sqlc.arg('first_page')::boolean
       OR (created_at, id) < (sqlc.arg('after_created')::timestamptz, sqlc.arg('after_id')::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('row_limit');

-- The files of every org that are not deleted and have expired, the one that expired
-- first first.
-- name: ListExpiredFiles :many
SELECT * FROM files
WHERE status <> 'deleted' AND expires_at IS NOT NULL AND expires_at <= sqlc.arg('now')::timestamptz
ORDER BY expires_at, id
LIMIT sqlc.arg('row_limit');

-- The insert stores nothing, and returns no row, when there is no such file, or when the
-- id or the user name is taken: no statement fails, so a transaction of the caller stays
-- usable. Without a time the credential gets the time of the database.
-- name: InsertFileCredential :one
INSERT INTO file_credentials (
    id, file_id, org_id, station_key, command_id, purpose, protocol, username, secret_hash, expires_at, created_at
)
SELECT
    sqlc.arg('id')::uuid, f.id, sqlc.arg('org_id')::uuid, sqlc.narg('station_key')::varchar,
    sqlc.narg('command_id')::uuid, sqlc.arg('purpose')::text, sqlc.arg('protocol')::text, sqlc.arg('username')::text,
    sqlc.narg('secret_hash')::text, sqlc.arg('expires_at')::timestamptz,
    COALESCE(sqlc.narg('created_at')::timestamptz, NOW())
FROM files f WHERE f.id = sqlc.arg('file_id')::uuid
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetFileCredential :one
SELECT * FROM file_credentials WHERE id = $1;

-- name: GetFileCredentialByUsername :one
SELECT * FROM file_credentials WHERE username = $1;

-- A credential is taken out of use in one statement that only finds it when it still has
-- its hash, was not used and has not expired at used_at: of two callers the second one
-- waits for the first and updates nothing.
-- name: MarkFileCredentialUsed :execrows
UPDATE file_credentials SET used_at = sqlc.arg('used_at')::timestamptz, secret_hash = NULL
WHERE id = sqlc.arg('id') AND used_at IS NULL AND secret_hash IS NOT NULL
  AND expires_at > sqlc.arg('used_at')::timestamptz;

-- The unused credentials of a file for a purpose and exactly one command (or those without
-- a command) lose their hash.
-- name: RevokeFileCredentials :execrows
UPDATE file_credentials SET secret_hash = NULL
WHERE file_id = sqlc.arg('file_id') AND purpose = sqlc.arg('purpose')
  AND command_id IS NOT DISTINCT FROM sqlc.narg('command_id')::uuid
  AND used_at IS NULL AND secret_hash IS NOT NULL;

-- The credentials of every org that expired first go first. The subquery has an alias only
-- for sqlc, which would find the columns ambiguous without it.
-- name: DeleteExpiredFileCredentials :execrows
DELETE FROM file_credentials WHERE id IN (
    SELECT c.id FROM file_credentials c
    WHERE c.expires_at < sqlc.arg('before')
    ORDER BY c.expires_at, c.id
    LIMIT sqlc.arg('row_limit'));
