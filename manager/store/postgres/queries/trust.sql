-- The station PKI: the platform issuing CAs, the trust anchors of the tenants and the
-- register of the issued charge station certificates. Every query of the anchors and of
-- the issued certificates of a tenant names the org; the three that do not
-- (ListTrustAnchorsByIssuingCA, ListSigningIntermediatesExpiringBefore,
-- ListOrgsWithoutSigningIntermediate) are for the platform, which rotates and revokes the
-- intermediates of every org.

-- name: InsertPlatformIssuingCA :one
INSERT INTO platform_issuing_cas (
    id, certificate_pem, root_certificate_pem, fingerprint_sha256, subject, not_before, not_after, key_ref, created_at
)
VALUES (
    sqlc.arg('id'), sqlc.arg('certificate_pem'), sqlc.arg('root_certificate_pem'), sqlc.arg('fingerprint_sha256'),
    sqlc.arg('subject'), sqlc.arg('not_before'), sqlc.arg('not_after'), sqlc.arg('key_ref'),
    COALESCE(sqlc.narg('created_at')::timestamptz, NOW())
)
RETURNING *;

-- name: ListPlatformIssuingCAs :many
SELECT * FROM platform_issuing_cas ORDER BY created_at, id;

-- name: GetPlatformIssuingCA :one
SELECT * FROM platform_issuing_cas WHERE id = $1;

-- The issuing CA of a new intermediate is read with a lock that a revocation of the CA
-- waits for: either the revocation is seen here, or it sees the intermediate when it has
-- been stored.
-- name: GetPlatformIssuingCAForShare :one
SELECT * FROM platform_issuing_cas WHERE id = $1 FOR SHARE;

-- name: GetActivePlatformIssuingCA :one
SELECT * FROM platform_issuing_cas WHERE active;

-- Taken before the active issuing CA changes, so that two changes happen one after the
-- other. It does not stop the foreign key check of a new intermediate.
-- name: LockPlatformIssuingCAs :many
SELECT id FROM platform_issuing_cas ORDER BY id FOR NO KEY UPDATE;

-- name: ClearActivePlatformIssuingCA :exec
UPDATE platform_issuing_cas SET active = false WHERE active AND id <> $1;

-- name: SetActivePlatformIssuingCA :execrows
UPDATE platform_issuing_cas SET active = true WHERE id = $1 AND revoked_at IS NULL;

-- name: RevokePlatformIssuingCA :execrows
UPDATE platform_issuing_cas SET revoked_at = sqlc.arg('revoked_at'), active = false
WHERE id = sqlc.arg('id') AND revoked_at IS NULL;

-- name: InsertTrustAnchor :one
INSERT INTO tenant_trust_anchors (
    id, org_id, kind, label, certificate_pem, fingerprint_sha256, subject, not_before, not_after,
    key_ref, issuing_ca_id, chain_pem, generation, created_at
)
VALUES (
    sqlc.arg('id'), sqlc.arg('org_id'), sqlc.arg('kind'), sqlc.arg('label'), sqlc.arg('certificate_pem'),
    sqlc.arg('fingerprint_sha256'), sqlc.arg('subject'), sqlc.arg('not_before'), sqlc.arg('not_after'),
    sqlc.narg('key_ref'), sqlc.narg('issuing_ca_id'), sqlc.arg('chain_pem'), sqlc.arg('generation'),
    COALESCE(sqlc.narg('created_at')::timestamptz, NOW())
)
RETURNING *;

-- name: GetTrustAnchor :one
SELECT * FROM tenant_trust_anchors WHERE org_id = sqlc.arg('org_id') AND id = sqlc.arg('id');

-- The issuer of a certificate that is recorded is read with a lock that a revocation of
-- the anchor waits for: once the revocation is stored, no certificate is recorded under
-- the anchor any more.
-- name: GetTrustAnchorByFingerprintForShare :one
SELECT * FROM tenant_trust_anchors
WHERE org_id = sqlc.arg('org_id') AND fingerprint_sha256 = sqlc.arg('fingerprint_sha256')
FOR SHARE;

-- name: ListTrustAnchors :many
SELECT * FROM tenant_trust_anchors WHERE org_id = sqlc.arg('org_id') ORDER BY created_at, id;

-- Only a CA certificate that the org uploaded is deleted: an intermediate stays.
-- name: DeleteUploadedTrustAnchor :execrows
DELETE FROM tenant_trust_anchors
WHERE org_id = sqlc.arg('org_id') AND id = sqlc.arg('id') AND kind = 'uploaded';

-- Taken before the signing intermediate of an org changes, so that two changes of an org
-- happen one after the other.
-- name: LockPlatformIntermediates :many
SELECT id FROM tenant_trust_anchors
WHERE org_id = sqlc.arg('org_id') AND kind = 'platform_intermediate'
ORDER BY id
FOR NO KEY UPDATE;

-- name: ClearSigningIntermediate :exec
UPDATE tenant_trust_anchors SET signing = false
WHERE org_id = sqlc.arg('org_id') AND signing AND id <> sqlc.arg('id');

-- name: SetSigningIntermediate :execrows
UPDATE tenant_trust_anchors SET signing = true
WHERE org_id = sqlc.arg('org_id') AND id = sqlc.arg('id') AND kind = 'platform_intermediate' AND revoked_at IS NULL;

-- name: GetSigningIntermediate :one
SELECT * FROM tenant_trust_anchors WHERE org_id = sqlc.arg('org_id') AND signing;

-- name: RevokeTrustAnchor :execrows
UPDATE tenant_trust_anchors
SET revoked_at = sqlc.arg('revoked_at'), revocation_reason = sqlc.arg('revocation_reason'), signing = false
WHERE org_id = sqlc.arg('org_id') AND id = sqlc.arg('id') AND revoked_at IS NULL;

-- The intermediates of every org that an issuing CA signed, by id.
-- name: ListTrustAnchorsByIssuingCA :many
SELECT * FROM tenant_trust_anchors
WHERE issuing_ca_id = sqlc.arg('issuing_ca_id')::uuid AND id > sqlc.arg('after_id')::uuid
ORDER BY id
LIMIT sqlc.arg('row_limit');

-- The signing intermediates of every org whose validity ends before a time, the one that
-- ends first first.
-- name: ListSigningIntermediatesExpiringBefore :many
SELECT * FROM tenant_trust_anchors
WHERE signing AND not_after < sqlc.arg('before')::timestamptz
  AND (sqlc.arg('first_page')::boolean
       OR (not_after, id) > (sqlc.arg('after_not_after')::timestamptz, sqlc.arg('after_id')::uuid))
ORDER BY not_after, id
LIMIT sqlc.arg('row_limit');

-- The orgs that have platform intermediates and none that signs: the signing one was
-- revoked and has not been replaced. The first page is told apart because the nil UUID is
-- the id of an org.
-- name: ListOrgsWithoutSigningIntermediate :many
SELECT DISTINCT a.org_id FROM tenant_trust_anchors a
WHERE a.kind = 'platform_intermediate'
  AND (sqlc.arg('first_page')::boolean OR a.org_id > sqlc.arg('after_org_id')::uuid)
  AND NOT EXISTS (SELECT 1 FROM tenant_trust_anchors s WHERE s.org_id = a.org_id AND s.signing)
ORDER BY a.org_id
LIMIT sqlc.arg('row_limit');

-- name: InsertIssuedCertificate :one
INSERT INTO issued_station_certificates (
    org_id, serial_number, issuer_fingerprint_sha256, station_key, fingerprint_sha256, not_before, not_after, created_at
)
VALUES (
    sqlc.arg('org_id'), sqlc.arg('serial_number'), sqlc.arg('issuer_fingerprint_sha256'), sqlc.arg('station_key'),
    sqlc.arg('fingerprint_sha256'), sqlc.arg('not_before'), sqlc.arg('not_after'),
    COALESCE(sqlc.narg('created_at')::timestamptz, NOW())
)
RETURNING *;

-- name: GetIssuedCertificate :one
SELECT * FROM issued_station_certificates
WHERE org_id = sqlc.arg('org_id') AND serial_number = sqlc.arg('serial_number');

-- The certificates of an org, or of one of its charge stations, the newest first, then by
-- serial number, the last first.
-- name: ListIssuedCertificates :many
SELECT * FROM issued_station_certificates
WHERE org_id = sqlc.arg('org_id')
  AND (sqlc.narg('station_key')::text IS NULL OR station_key = sqlc.narg('station_key')::text)
  AND (sqlc.arg('first_page')::boolean
       OR (created_at, serial_number) < (sqlc.arg('after_created')::timestamptz, sqlc.arg('after_serial')::text))
ORDER BY created_at DESC, serial_number DESC
LIMIT sqlc.arg('row_limit');

-- name: RevokeIssuedCertificate :execrows
UPDATE issued_station_certificates
SET revoked_at = sqlc.arg('revoked_at'), revocation_reason = sqlc.arg('revocation_reason'), revoked_by = sqlc.arg('revoked_by')
WHERE org_id = sqlc.arg('org_id') AND serial_number = sqlc.arg('serial_number') AND revoked_at IS NULL;

-- The revoked certificates of an org that are still valid at a time: a certificate is
-- valid up to and including its not_after.
-- name: ListRevokedCertificates :many
SELECT * FROM issued_station_certificates
WHERE org_id = sqlc.arg('org_id') AND revoked_at IS NOT NULL AND not_after >= sqlc.arg('now')::timestamptz
ORDER BY serial_number;
