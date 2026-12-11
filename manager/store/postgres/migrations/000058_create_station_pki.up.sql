-- The station PKI that the manager runs has three levels: an offline root, the platform
-- issuing CAs that the root signs, and for each tenant the intermediates that an issuing
-- CA signs; a charge station certificate is signed by the intermediate of its tenant.
-- These tables hold the public part of it. No private key is ever stored: key_ref names a
-- key that a key manager outside the database holds (for example
-- vault-transit://transit/station-issuing-g1?version=1).
--
-- Fingerprints are the SHA-256 of the DER encoding of a certificate in lowercase hex, and
-- serial numbers lowercase hex without leading zeros: the CHECKs keep both in that form,
-- so that a text comparison is a comparison of the values.

-- The platform issuing CAs: level 2, signed by the offline root (root_certificate_pem, its
-- public certificate). At most one is active: it signs the new tenant intermediates. A
-- revoked one is never active again, and a row is never deleted.
CREATE TABLE IF NOT EXISTS platform_issuing_cas (
    id                   UUID PRIMARY KEY,
    certificate_pem      TEXT NOT NULL,
    root_certificate_pem TEXT NOT NULL,
    fingerprint_sha256   TEXT NOT NULL,
    subject              TEXT NOT NULL,
    not_before           TIMESTAMPTZ NOT NULL,
    not_after            TIMESTAMPTZ NOT NULL,
    key_ref              TEXT NOT NULL,
    active               BOOLEAN NOT NULL DEFAULT false,
    revoked_at           TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT platform_issuing_cas_fingerprint_unique UNIQUE (fingerprint_sha256),
    CONSTRAINT platform_issuing_cas_fingerprint_check CHECK (fingerprint_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT platform_issuing_cas_validity_check CHECK (not_before <= not_after),
    CONSTRAINT platform_issuing_cas_key_ref_check CHECK (key_ref <> ''),
    CONSTRAINT platform_issuing_cas_active_check CHECK (NOT active OR revoked_at IS NULL)
);
-- one active issuing CA
CREATE UNIQUE INDEX IF NOT EXISTS idx_platform_issuing_cas_active ON platform_issuing_cas ((true)) WHERE active;

-- The trust anchors of the tenants: the CA certificates that the charge station
-- certificates of an org may chain to. An anchor is an intermediate that a platform
-- issuing CA signed for the org (kind 'platform_intermediate': it has the reference of its
-- key, the issuing CA, a generation that counts the rotations of the org from 1, and at
-- most one of them per org is the one that signs), or a CA certificate that the org
-- uploaded (kind 'uploaded': the public part only). The issuing CAs and the root are
-- shared by all tenants and are never anchors.
--
-- org_id is not a foreign key, as in the other tables of an org. An intermediate is never
-- deleted: it is revoked, and the certificates that it issued keep naming it.
CREATE TABLE IF NOT EXISTS tenant_trust_anchors (
    id                 UUID PRIMARY KEY,
    org_id             UUID NOT NULL,
    kind               TEXT NOT NULL,
    label              TEXT NOT NULL DEFAULT '',
    certificate_pem    TEXT NOT NULL,
    fingerprint_sha256 TEXT NOT NULL,
    subject            TEXT NOT NULL,
    not_before         TIMESTAMPTZ NOT NULL,
    not_after          TIMESTAMPTZ NOT NULL,
    key_ref            TEXT,
    issuing_ca_id      UUID,
    chain_pem          TEXT NOT NULL DEFAULT '',
    generation         INTEGER NOT NULL DEFAULT 0,
    signing            BOOLEAN NOT NULL DEFAULT false,
    revoked_at         TIMESTAMPTZ,
    revocation_reason  TEXT,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT tenant_trust_anchors_issuing_ca_fkey FOREIGN KEY (issuing_ca_id) REFERENCES platform_issuing_cas (id),
    -- an org has a certificate once; the issued certificates refer to this key
    CONSTRAINT tenant_trust_anchors_org_fingerprint_unique UNIQUE (org_id, fingerprint_sha256),
    CONSTRAINT tenant_trust_anchors_kind_check CHECK (kind IN ('platform_intermediate', 'uploaded')),
    CONSTRAINT tenant_trust_anchors_fingerprint_check CHECK (fingerprint_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT tenant_trust_anchors_validity_check CHECK (not_before <= not_after),
    -- what only an intermediate has, an intermediate has, and an uploaded CA has not
    CONSTRAINT tenant_trust_anchors_intermediate_check CHECK (
        (kind = 'platform_intermediate' AND key_ref IS NOT NULL AND key_ref <> ''
            AND issuing_ca_id IS NOT NULL AND generation > 0)
        OR (kind = 'uploaded' AND key_ref IS NULL AND issuing_ca_id IS NULL AND generation = 0 AND chain_pem = '')),
    CONSTRAINT tenant_trust_anchors_signing_check CHECK (NOT signing OR (kind = 'platform_intermediate' AND revoked_at IS NULL)),
    CONSTRAINT tenant_trust_anchors_revocation_check CHECK (revoked_at IS NOT NULL OR revocation_reason IS NULL)
);
-- the anchors of an org in the order in which they were added (ListTrustAnchors)
CREATE INDEX IF NOT EXISTS idx_tenant_trust_anchors_org ON tenant_trust_anchors (org_id, created_at, id);
-- the intermediates that an issuing CA signed, of every org (ListTrustAnchorsByIssuingCA)
CREATE INDEX IF NOT EXISTS idx_tenant_trust_anchors_issuing_ca ON tenant_trust_anchors (issuing_ca_id, id)
    WHERE issuing_ca_id IS NOT NULL;
-- one signing intermediate per org
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenant_trust_anchors_signing ON tenant_trust_anchors (org_id) WHERE signing;
-- one intermediate per generation of an org
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenant_trust_anchors_generation ON tenant_trust_anchors (org_id, generation)
    WHERE kind = 'platform_intermediate';
-- an intermediate is the CA of one org, and a key signs for one intermediate
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenant_trust_anchors_intermediate_fingerprint ON tenant_trust_anchors (fingerprint_sha256)
    WHERE kind = 'platform_intermediate';
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenant_trust_anchors_intermediate_key_ref ON tenant_trust_anchors (key_ref)
    WHERE kind = 'platform_intermediate';
-- the signing intermediates of every org by the end of their validity, for their rotation
-- (ListSigningIntermediatesExpiringBefore)
CREATE INDEX IF NOT EXISTS idx_tenant_trust_anchors_signing_expiry ON tenant_trust_anchors (not_after, id) WHERE signing;

-- The register of the charge station certificates that the manager issued, with their
-- revocation. A certificate is known by its serial number within its org, and names the
-- intermediate of the org that issued it by its fingerprint. serial_number is compared
-- byte by byte (COLLATE "C"), as the other backends compare, so that the lists have one
-- order everywhere. The certificate itself is not kept.
CREATE TABLE IF NOT EXISTS issued_station_certificates (
    org_id                    UUID NOT NULL,
    serial_number             TEXT COLLATE "C" NOT NULL,
    issuer_fingerprint_sha256 TEXT NOT NULL,
    station_key               VARCHAR(80) NOT NULL,
    fingerprint_sha256        TEXT NOT NULL,
    not_before                TIMESTAMPTZ NOT NULL,
    not_after                 TIMESTAMPTZ NOT NULL,
    revoked_at                TIMESTAMPTZ,
    revocation_reason         TEXT,
    revoked_by                TEXT,
    created_at                TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (org_id, serial_number),
    CONSTRAINT issued_station_certificates_issuer_fkey FOREIGN KEY (org_id, issuer_fingerprint_sha256)
        REFERENCES tenant_trust_anchors (org_id, fingerprint_sha256),
    CONSTRAINT issued_station_certificates_serial_check CHECK (serial_number ~ '^[1-9a-f][0-9a-f]{0,39}$'),
    CONSTRAINT issued_station_certificates_fingerprint_check CHECK (
        fingerprint_sha256 ~ '^[0-9a-f]{64}$' AND issuer_fingerprint_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT issued_station_certificates_station_check CHECK (station_key <> ''),
    CONSTRAINT issued_station_certificates_validity_check CHECK (not_before <= not_after),
    CONSTRAINT issued_station_certificates_revocation_check CHECK (
        revoked_at IS NOT NULL OR (revocation_reason IS NULL AND revoked_by IS NULL))
);
-- the certificates of an org, and those of one of its charge stations, the newest first
-- (ListIssuedCertificates)
CREATE INDEX IF NOT EXISTS idx_issued_station_certificates_org_created
    ON issued_station_certificates (org_id, created_at DESC, serial_number DESC);
CREATE INDEX IF NOT EXISTS idx_issued_station_certificates_station
    ON issued_station_certificates (org_id, station_key, created_at DESC, serial_number DESC);
-- the revoked certificates of an org that have not expired (ListRevokedCertificates)
CREATE INDEX IF NOT EXISTS idx_issued_station_certificates_revoked
    ON issued_station_certificates (org_id, not_after) WHERE revoked_at IS NOT NULL;
-- the certificates that an intermediate issued (the foreign key looks them up)
CREATE INDEX IF NOT EXISTS idx_issued_station_certificates_issuer
    ON issued_station_certificates (org_id, issuer_fingerprint_sha256);
