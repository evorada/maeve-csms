// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The trust store: the tables platform_issuing_cas, tenant_trust_anchors and
// issued_station_certificates (migration 000058).
//
// Every statement runs on the primary, the reads too: a revocation and a new intermediate
// must be seen by the next read, also by the one that a caller makes again once it holds
// the tenant CA lock.
//
// What a call is given is checked before anything is sent. A method that can still break
// a rule of the tables (a certificate, a generation or a serial number that exists) runs
// in a transaction of its own, which is a savepoint inside a transaction of the caller:
// a call that is refused leaves that transaction usable.

const (
	// tenantCALockPrefix starts the text whose hash is the key of the advisory lock of
	// the CA of an org: "tenant-ca:" and the org id.
	tenantCALockPrefix = "tenant-ca:"
	// tenantCALockSlotCount is how many callers of one instance wait for or hold a tenant
	// CA lock at a time: each of them keeps a connection of the pool for as long, and the
	// work under the lock needs connections too. A caller beyond that waits for a slot.
	tenantCALockSlotCount = 4
)

// trustUniqueConstraints says, for each unique rule of the trust tables, what a record
// that breaks it has in common with one that exists.
var trustUniqueConstraints = map[string]string{
	"platform_issuing_cas_pkey":                         "the id is taken",
	"platform_issuing_cas_fingerprint_unique":           "the certificate is the one of an issuing CA already",
	"tenant_trust_anchors_pkey":                         "the id is taken",
	"tenant_trust_anchors_org_fingerprint_unique":       "the org has the certificate as an anchor already",
	"idx_tenant_trust_anchors_generation":               "the org has an intermediate of the generation",
	"idx_tenant_trust_anchors_intermediate_fingerprint": "the certificate is the one of an intermediate already",
	"idx_tenant_trust_anchors_intermediate_key_ref":     "the key reference is the one of an intermediate already",
	"idx_tenant_trust_anchors_signing":                  "the org has another signing intermediate",
	"issued_station_certificates_pkey":                  "the org has a certificate of the serial number",
}

// trustUniqueViolation reports whether err says that a record breaks a unique rule of the
// trust tables, and which.
func trustUniqueViolation(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode {
		reason, ok := trustUniqueConstraints[pgErr.ConstraintName]
		return reason, ok
	}
	return "", false
}

func issuingCAFromRow(row PlatformIssuingCa) *store.PlatformIssuingCA {
	return &store.PlatformIssuingCA{
		Id:                 uuidString(row.ID),
		CertificatePem:     row.CertificatePem,
		RootCertificatePem: row.RootCertificatePem,
		FingerprintSHA256:  row.FingerprintSha256,
		Subject:            row.Subject,
		NotBefore:          fromPgTimestamptz(row.NotBefore),
		NotAfter:           fromPgTimestamptz(row.NotAfter),
		KeyRef:             row.KeyRef,
		Active:             row.Active,
		RevokedAt:          fromNullTimestamptz(row.RevokedAt),
		CreatedAt:          fromPgTimestamptz(row.CreatedAt),
	}
}

func trustAnchorFromRow(row TenantTrustAnchor) *store.TrustAnchor {
	return &store.TrustAnchor{
		Id:                uuidString(row.ID),
		OrgId:             uuidString(row.OrgID),
		Kind:              store.TrustAnchorKind(row.Kind),
		Label:             row.Label,
		CertificatePem:    row.CertificatePem,
		FingerprintSHA256: row.FingerprintSha256,
		Subject:           row.Subject,
		NotBefore:         fromPgTimestamptz(row.NotBefore),
		NotAfter:          fromPgTimestamptz(row.NotAfter),
		KeyRef:            fromPgText(row.KeyRef),
		IssuingCAId:       optionalUUIDString(row.IssuingCaID),
		ChainPem:          row.ChainPem,
		Generation:        int(row.Generation),
		Signing:           row.Signing,
		RevokedAt:         fromNullTimestamptz(row.RevokedAt),
		RevocationReason:  fromPgText(row.RevocationReason),
		CreatedAt:         fromPgTimestamptz(row.CreatedAt),
	}
}

func trustAnchorsFromRows(rows []TenantTrustAnchor) []*store.TrustAnchor {
	anchors := make([]*store.TrustAnchor, len(rows))
	for i, row := range rows {
		anchors[i] = trustAnchorFromRow(row)
	}
	return anchors
}

func issuedCertificateFromRow(row IssuedStationCertificate) *store.IssuedCertificate {
	return &store.IssuedCertificate{
		OrgId:                   uuidString(row.OrgID),
		SerialNumber:            row.SerialNumber,
		IssuerFingerprintSHA256: row.IssuerFingerprintSha256,
		StationKey:              row.StationKey,
		FingerprintSHA256:       row.FingerprintSha256,
		NotBefore:               fromPgTimestamptz(row.NotBefore),
		NotAfter:                fromPgTimestamptz(row.NotAfter),
		RevokedAt:               fromNullTimestamptz(row.RevokedAt),
		RevocationReason:        fromPgText(row.RevocationReason),
		RevokedBy:               fromPgText(row.RevokedBy),
		CreatedAt:               fromPgTimestamptz(row.CreatedAt),
	}
}

func issuedCertificatesFromRows(rows []IssuedStationCertificate) []*store.IssuedCertificate {
	certs := make([]*store.IssuedCertificate, len(rows))
	for i, row := range rows {
		certs[i] = issuedCertificateFromRow(row)
	}
	return certs
}

// trustTimestamptz is a time that a revocation or a list is given as it is stored and
// compared.
func trustTimestamptz(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: store.TrustTimestamp(t), Valid: true}
}

func (s *Store) AddPlatformIssuingCA(ctx context.Context, ca *store.PlatformIssuingCA) error {
	const what = "add platform issuing CA"
	stored, err := store.StorablePlatformIssuingCA(ca)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	id, err := newAssetId(stored.Id)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)

	row, err := New(tx).InsertPlatformIssuingCA(ctx, InsertPlatformIssuingCAParams{
		ID:                 id,
		CertificatePem:     stored.CertificatePem,
		RootCertificatePem: stored.RootCertificatePem,
		FingerprintSha256:  stored.FingerprintSHA256,
		Subject:            stored.Subject,
		NotBefore:          toPgTimestamptz(stored.NotBefore),
		NotAfter:           toPgTimestamptz(stored.NotAfter),
		KeyRef:             stored.KeyRef,
		CreatedAt:          toPgTimestamptz(stored.CreatedAt),
	})
	if reason, ok := trustUniqueViolation(err); ok {
		return fmt.Errorf("%s: %s: %w", what, reason, store.ErrAlreadyExists)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}
	*ca = *issuingCAFromRow(row)
	return nil
}

func (s *Store) ListPlatformIssuingCAs(ctx context.Context) ([]*store.PlatformIssuingCA, error) {
	rows, err := s.writeQueries(ctx).ListPlatformIssuingCAs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list platform issuing CAs: %w", err)
	}
	cas := make([]*store.PlatformIssuingCA, len(rows))
	for i, row := range rows {
		cas[i] = issuingCAFromRow(row)
	}
	return cas, nil
}

func (s *Store) GetPlatformIssuingCA(ctx context.Context, id string) (*store.PlatformIssuingCA, error) {
	pgId, ok := assetId(id)
	if !ok {
		return nil, nil
	}
	row, err := s.writeQueries(ctx).GetPlatformIssuingCA(ctx, pgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get platform issuing CA %s: %w", id, err)
	}
	return issuingCAFromRow(row), nil
}

func (s *Store) GetActivePlatformIssuingCA(ctx context.Context) (*store.PlatformIssuingCA, error) {
	row, err := s.writeQueries(ctx).GetActivePlatformIssuingCA(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get active platform issuing CA: %w", err)
	}
	return issuingCAFromRow(row), nil
}

// SetActivePlatformIssuingCA locks the issuing CAs first, so that two changes of the
// active one run one after the other; the unique index on the active one would refuse
// the second of them otherwise.
func (s *Store) SetActivePlatformIssuingCA(ctx context.Context, id string) error {
	what := "set active platform issuing CA " + id
	pgId, ok := assetId(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)

	if _, err := q.LockPlatformIssuingCAs(ctx); err != nil {
		return fmt.Errorf("%s: lock: %w", what, err)
	}
	row, err := q.GetPlatformIssuingCA(ctx, pgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if row.RevokedAt.Valid {
		return fmt.Errorf("%s: the issuing CA is revoked: %w", what, store.ErrInvalidState)
	}
	// the one that was active first: the index allows one active issuing CA at any time
	if err := q.ClearActivePlatformIssuingCA(ctx, pgId); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	changed, err := q.SetActivePlatformIssuingCA(ctx, pgId)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if changed == 0 {
		return fmt.Errorf("%s: the issuing CA is revoked: %w", what, store.ErrInvalidState)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}
	return nil
}

func (s *Store) RevokePlatformIssuingCA(ctx context.Context, id string, at time.Time) (bool, error) {
	what := "revoke platform issuing CA " + id
	if err := store.CheckRevocation("", "", at); err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	pgId, ok := assetId(id)
	if !ok {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	q := s.writeQueries(ctx)
	changed, err := q.RevokePlatformIssuingCA(ctx, RevokePlatformIssuingCAParams{RevokedAt: trustTimestamptz(at), ID: pgId})
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	if changed > 0 {
		return true, nil
	}
	// no such issuing CA, or one that was revoked already
	_, err = q.GetPlatformIssuingCA(ctx, pgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	return false, nil
}

// trustAnchorInsertParams returns a trust anchor that is to be added as the insert takes
// it.
func trustAnchorInsertParams(what string, stored *store.TrustAnchor) (InsertTrustAnchorParams, error) {
	id, err := newAssetId(stored.Id)
	if err != nil {
		return InsertTrustAnchorParams{}, fmt.Errorf("%s: %w", what, err)
	}
	orgId, err := pgUUID(stored.OrgId)
	if err != nil {
		return InsertTrustAnchorParams{}, fmt.Errorf("%s: invalid org id %q: %w", what, stored.OrgId, err)
	}
	issuingCAId, err := optionalUUID(stored.IssuingCAId)
	if err != nil {
		return InsertTrustAnchorParams{}, fmt.Errorf("%s: invalid issuing CA id: %w", what, err)
	}
	generation, err := safeIntToInt32(stored.Generation)
	if err != nil {
		return InsertTrustAnchorParams{}, fmt.Errorf("%s: generation: %w", what, err)
	}
	return InsertTrustAnchorParams{
		ID:                id,
		OrgID:             orgId,
		Kind:              string(stored.Kind),
		Label:             stored.Label,
		CertificatePem:    stored.CertificatePem,
		FingerprintSha256: stored.FingerprintSHA256,
		Subject:           stored.Subject,
		NotBefore:         toPgTimestamptz(stored.NotBefore),
		NotAfter:          toPgTimestamptz(stored.NotAfter),
		KeyRef:            toPgText(stored.KeyRef),
		IssuingCaID:       issuingCAId,
		ChainPem:          stored.ChainPem,
		Generation:        generation,
		CreatedAt:         toPgTimestamptz(stored.CreatedAt),
	}, nil
}

// insertTrustAnchor adds a trust anchor in the transaction of q. It reads the issuing CA
// of an intermediate with a lock that a revocation of the CA waits for: the revocation is
// seen here, or it is stored after the intermediate, and whoever revoked the CA then
// finds the intermediate under it.
func insertTrustAnchor(ctx context.Context, q *Queries, what string, stored *store.TrustAnchor, params InsertTrustAnchorParams) (TenantTrustAnchor, error) {
	if stored.Kind == store.TrustAnchorPlatformIntermediate {
		issuing, err := q.GetPlatformIssuingCAForShare(ctx, params.IssuingCaID)
		if errors.Is(err, pgx.ErrNoRows) {
			return TenantTrustAnchor{}, fmt.Errorf("%s: issuing CA %s: %w", what, *stored.IssuingCAId, store.ErrNotFound)
		}
		if err != nil {
			return TenantTrustAnchor{}, fmt.Errorf("%s: issuing CA %s: %w", what, *stored.IssuingCAId, err)
		}
		if err := store.CheckTrustAnchorIssuer(stored, issuingCAFromRow(issuing)); err != nil {
			return TenantTrustAnchor{}, fmt.Errorf("%s: %w", what, err)
		}
	}

	row, err := q.InsertTrustAnchor(ctx, params)
	if reason, ok := trustUniqueViolation(err); ok {
		return TenantTrustAnchor{}, fmt.Errorf("%s: %s: %w", what, reason, store.ErrAlreadyExists)
	}
	if err != nil {
		return TenantTrustAnchor{}, fmt.Errorf("%s: %w", what, err)
	}
	return row, nil
}

func (s *Store) AddTrustAnchor(ctx context.Context, anchor *store.TrustAnchor) error {
	const what = "add trust anchor"
	stored, err := store.StorableTrustAnchor(anchor)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	params, err := trustAnchorInsertParams(what, stored)
	if err != nil {
		return err
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)

	row, err := insertTrustAnchor(ctx, New(tx), what, stored, params)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}
	*anchor = *trustAnchorFromRow(row)
	return nil
}

// AddSigningIntermediate adds the intermediate and moves the signing mark to it in one
// transaction. Like SetSigningIntermediate it locks the intermediates of the org first,
// so that two changes of the signing one run one after the other.
func (s *Store) AddSigningIntermediate(ctx context.Context, anchor *store.TrustAnchor) error {
	const what = "add signing intermediate"
	stored, err := store.StorableSigningIntermediate(anchor)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	params, err := trustAnchorInsertParams(what, stored)
	if err != nil {
		return err
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)

	if _, err := q.LockPlatformIntermediates(ctx, params.OrgID); err != nil {
		return fmt.Errorf("%s: lock: %w", what, err)
	}
	row, err := insertTrustAnchor(ctx, q, what, stored, params)
	if err != nil {
		return err
	}
	// the one that was signing first: the index allows one signing intermediate of an
	// org at any time
	if err := q.ClearSigningIntermediate(ctx, ClearSigningIntermediateParams{OrgID: row.OrgID, ID: row.ID}); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	changed, err := q.SetSigningIntermediate(ctx, SetSigningIntermediateParams{OrgID: row.OrgID, ID: row.ID})
	if reason, ok := trustUniqueViolation(err); ok {
		// an intermediate that was added and made the signing one at the same time: it
		// was not there to be locked
		return fmt.Errorf("%s: %s: %w", what, reason, store.ErrAlreadyExists)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if changed != 1 {
		return fmt.Errorf("%s: the intermediate that was added cannot sign", what)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}
	row.Signing = true
	*anchor = *trustAnchorFromRow(row)
	return nil
}

func (s *Store) GetTrustAnchor(ctx context.Context, orgId, id string) (*store.TrustAnchor, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("get trust anchor: invalid org id %q: %w", orgId, err)
	}
	pgId, ok := assetId(id)
	if !ok {
		return nil, nil
	}
	row, err := s.writeQueries(ctx).GetTrustAnchor(ctx, GetTrustAnchorParams{OrgID: pgOrgId, ID: pgId})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get trust anchor %s: %w", id, err)
	}
	return trustAnchorFromRow(row), nil
}

func (s *Store) ListTrustAnchors(ctx context.Context, orgId string) ([]*store.TrustAnchor, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("list trust anchors: invalid org id %q: %w", orgId, err)
	}
	rows, err := s.writeQueries(ctx).ListTrustAnchors(ctx, pgOrgId)
	if err != nil {
		return nil, fmt.Errorf("list trust anchors: %w", err)
	}
	return trustAnchorsFromRows(rows), nil
}

func (s *Store) DeleteTrustAnchor(ctx context.Context, orgId, id string) error {
	what := "delete trust anchor " + id
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("%s: invalid org id %q: %w", what, orgId, err)
	}
	pgId, ok := assetId(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	q := s.writeQueries(ctx)
	// The delete names the kind, so an intermediate is never deleted. No certificate
	// names an uploaded anchor as its issuer (RecordIssuedCertificate refuses that), so
	// the foreign key of the issued certificates does not refuse the delete.
	deleted, err := q.DeleteUploadedTrustAnchor(ctx, DeleteUploadedTrustAnchorParams{OrgID: pgOrgId, ID: pgId})
	if isForeignKeyViolation(err) {
		return fmt.Errorf("%s: certificates name the anchor as their issuer: %w", what, store.ErrInUse)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if deleted > 0 {
		return nil
	}
	// no such anchor of the org, or an intermediate
	_, err = q.GetTrustAnchor(ctx, GetTrustAnchorParams{OrgID: pgOrgId, ID: pgId})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: a platform intermediate is revoked, not deleted: %w", what, store.ErrInvalidState)
}

// SetSigningIntermediate locks the intermediates of the org first, so that two changes of
// the signing one run one after the other; the unique index on the signing one would
// refuse the second of them otherwise.
func (s *Store) SetSigningIntermediate(ctx context.Context, orgId, id string) error {
	what := "set signing intermediate " + id
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("%s: invalid org id %q: %w", what, orgId, err)
	}
	pgId, ok := assetId(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)

	if _, err := q.LockPlatformIntermediates(ctx, pgOrgId); err != nil {
		return fmt.Errorf("%s: lock: %w", what, err)
	}
	row, err := q.GetTrustAnchor(ctx, GetTrustAnchorParams{OrgID: pgOrgId, ID: pgId})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	case err != nil:
		return fmt.Errorf("%s: %w", what, err)
	case row.Kind != string(store.TrustAnchorPlatformIntermediate):
		return fmt.Errorf("%s: the anchor is no platform intermediate: %w", what, store.ErrInvalidState)
	case row.RevokedAt.Valid:
		return fmt.Errorf("%s: the intermediate is revoked: %w", what, store.ErrInvalidState)
	}
	// the one that was signing first: the index allows one signing intermediate of an
	// org at any time
	if err := q.ClearSigningIntermediate(ctx, ClearSigningIntermediateParams{OrgID: pgOrgId, ID: pgId}); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	changed, err := q.SetSigningIntermediate(ctx, SetSigningIntermediateParams{OrgID: pgOrgId, ID: pgId})
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if changed == 0 {
		return fmt.Errorf("%s: the intermediate is revoked: %w", what, store.ErrInvalidState)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}
	return nil
}

func (s *Store) GetSigningIntermediate(ctx context.Context, orgId string) (*store.TrustAnchor, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("get signing intermediate: invalid org id %q: %w", orgId, err)
	}
	row, err := s.writeQueries(ctx).GetSigningIntermediate(ctx, pgOrgId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get signing intermediate: %w", err)
	}
	return trustAnchorFromRow(row), nil
}

func (s *Store) RevokeTrustAnchor(ctx context.Context, orgId, id, reason string, at time.Time) (bool, error) {
	what := "revoke trust anchor " + id
	if err := store.CheckRevocation(reason, "", at); err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return false, fmt.Errorf("%s: invalid org id %q: %w", what, orgId, err)
	}
	pgId, ok := assetId(id)
	if !ok {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	q := s.writeQueries(ctx)
	changed, err := q.RevokeTrustAnchor(ctx, RevokeTrustAnchorParams{
		RevokedAt:        trustTimestamptz(at),
		RevocationReason: toNullableText(reason),
		OrgID:            pgOrgId,
		ID:               pgId,
	})
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	if changed > 0 {
		return true, nil
	}
	// no such anchor of the org, or one that was revoked already
	_, err = q.GetTrustAnchor(ctx, GetTrustAnchorParams{OrgID: pgOrgId, ID: pgId})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	return false, nil
}

func (s *Store) ListTrustAnchorsByIssuingCA(ctx context.Context, issuingCAId string, page store.PageRequest) ([]*store.TrustAnchor, string, error) {
	const what = "list trust anchors by issuing CA"
	afterId, err := store.DecodeCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	pgAfterId, err := pgUUID(afterId)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	pgIssuingCAId, ok := assetId(issuingCAId)
	if !ok {
		return []*store.TrustAnchor{}, "", nil
	}
	limit := page.EffectiveLimit()
	// one more row than the page tells whether there is a next page
	rowLimit, err := safeIntToInt32(limit + 1)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}

	rows, err := s.writeQueries(ctx).ListTrustAnchorsByIssuingCA(ctx, ListTrustAnchorsByIssuingCAParams{
		IssuingCaID: pgIssuingCAId,
		AfterID:     pgAfterId,
		RowLimit:    rowLimit,
	})
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		nextCursor = store.EncodeCursor(uuidString(rows[limit-1].ID))
	}
	return trustAnchorsFromRows(rows), nextCursor, nil
}

func (s *Store) ListSigningIntermediatesExpiringBefore(ctx context.Context, before time.Time, page store.PageRequest) ([]*store.TrustAnchor, string, error) {
	const what = "list signing intermediates expiring before"
	if before.IsZero() {
		return nil, "", errors.New(what + ": no time")
	}
	afterNotAfter, afterId, first, err := store.DecodeTrustAnchorExpiryCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	var pgAfterId pgtype.UUID
	if !first {
		if pgAfterId, err = pgUUID(afterId); err != nil {
			return nil, "", fmt.Errorf("%s: %w", what, err)
		}
	}
	limit := page.EffectiveLimit()
	rowLimit, err := safeIntToInt32(limit + 1)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}

	rows, err := s.writeQueries(ctx).ListSigningIntermediatesExpiringBefore(ctx, ListSigningIntermediatesExpiringBeforeParams{
		Before:        trustTimestamptz(before),
		FirstPage:     first,
		AfterNotAfter: toPgTimestamptz(store.TrustTimestamp(afterNotAfter)),
		AfterID:       pgAfterId,
		RowLimit:      rowLimit,
	})
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		nextCursor = store.EncodeTrustAnchorExpiryCursor(fromPgTimestamptz(last.NotAfter), uuidString(last.ID))
	}
	return trustAnchorsFromRows(rows), nextCursor, nil
}

func (s *Store) ListOrgsWithoutSigningIntermediate(ctx context.Context, page store.PageRequest) ([]string, string, error) {
	const what = "list orgs without signing intermediate"
	afterOrgId, first, err := store.DecodeOrgCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	var pgAfterOrgId pgtype.UUID
	if !first {
		if pgAfterOrgId, err = pgUUID(afterOrgId); err != nil {
			return nil, "", fmt.Errorf("%s: %w", what, err)
		}
	}
	limit := page.EffectiveLimit()
	rowLimit, err := safeIntToInt32(limit + 1)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}

	rows, err := s.writeQueries(ctx).ListOrgsWithoutSigningIntermediate(ctx, ListOrgsWithoutSigningIntermediateParams{
		FirstPage:  first,
		AfterOrgID: pgAfterOrgId,
		RowLimit:   rowLimit,
	})
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		nextCursor = store.EncodeOrgCursor(uuidString(rows[limit-1]))
	}
	orgIds := make([]string, len(rows))
	for i, row := range rows {
		orgIds[i] = uuidString(row)
	}
	return orgIds, nextCursor, nil
}

// tenantCALockKey is the key of the context value that names the org whose CA lock the
// caller holds (see WithTenantCALock).
type tenantCALockKey struct{}

// heldTenantCALock says which lock a context holds: in which database, for which org.
type heldTenantCALock struct {
	pool  *pgxpool.Pool
	orgId string
}

// WithTenantCALock runs fn while a connection of the primary holds the advisory lock of
// the CA of the org, so of the callers of an org on every instance one runs at a time.
// The lock is of the session, not of a transaction: it is held by a connection that does
// nothing else while fn runs, and the store calls of fn use the pool as always.
//
// The lock is given back when fn returns or panics. A connection that may still hold it
// (the wait for the lock was cut short by ctx, or the unlock failed) is closed instead of
// going back to the pool: PostgreSQL gives the locks of a session back when it ends.
//
// At most tenantCALockSlotCount callers of an instance wait for or hold such a lock at a
// time, so that the work under the locks always finds connections in the pool; one more
// caller waits for a slot, also when the lock of its org is free.
//
// It is refused with store.ErrInvalidState inside a transaction (RunInTx): the lock would
// be given back before the transaction is committed, and the next caller would not see
// what was written. Take the lock first and run the transaction in fn. Session locks need
// connections that reach PostgreSQL directly or through a pooler in session mode.
func (s *Store) WithTenantCALock(ctx context.Context, orgId string, fn func(ctx context.Context) error) error {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("tenant CA lock: invalid org id %q: %w", orgId, err)
	}
	if fn == nil {
		return errors.New("tenant CA lock: no function")
	}
	orgId = uuidString(pgOrgId)
	what := "tenant CA lock of org " + orgId

	if held, ok := ctx.Value(tenantCALockKey{}).(heldTenantCALock); ok && held.pool == s.pool {
		if held.orgId == orgId {
			return fn(ctx)
		}
		return fmt.Errorf("%s: the caller holds the lock of org %s: %w", what, held.orgId, store.ErrInvalidState)
	}
	if txFrom(ctx) != nil {
		return fmt.Errorf("%s: it cannot be taken inside a transaction: %w", what, store.ErrInvalidState)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	if s.tenantCALockSlots != nil {
		select {
		case s.tenantCALockSlots <- struct{}{}:
			defer func() { <-s.tenantCALockSlots }()
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", what, ctx.Err())
		}
	}

	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", what, tenantCALockError(ctx, err))
	}
	key := tenantCALockPrefix + orgId
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		// The wait ended without an answer: the session may get the lock all the same.
		// Closing the connection ends the session, and with it whatever it holds.
		closeAndRelease(ctx, conn)
		return fmt.Errorf("%s: %w", what, tenantCALockError(ctx, err))
	}
	// a deferred call, so that it also runs when fn panics
	defer releaseTenantCALock(ctx, conn, key, orgId)

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fn(context.WithValue(ctx, tenantCALockKey{}, heldTenantCALock{pool: s.pool, orgId: orgId}))
}

// tenantCALockError is the error of a wait for the tenant CA lock: the error of ctx when
// ctx ended the wait, whatever the driver made of it.
func tenantCALockError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// closeAndRelease closes a connection that must not be used again and gives it to the
// pool, which drops a closed connection.
func closeAndRelease(ctx context.Context, conn *pgxpool.Conn) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	_ = conn.Conn().Close(closeCtx)
	conn.Release()
}

// releaseTenantCALock gives the advisory lock of the CA of an org back and the connection
// to the pool. The context of the caller may have ended by now, so the unlock runs with
// one that has not and has its own deadline. When the unlock fails, or says that the lock
// was not held (the session lost it: the connection broke while the work ran), the
// connection is closed, which gives back what it holds, and the pool drops it.
func releaseTenantCALock(ctx context.Context, conn *pgxpool.Conn, key, orgId string) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	var unlocked bool
	err := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key).Scan(&unlocked)
	if err != nil || !unlocked {
		slog.Warn("the tenant CA lock was not held any more when its work ended", "org_id", orgId, "error", err)
		_ = conn.Conn().Close(unlockCtx)
	}
	conn.Release()
}

// RecordIssuedCertificate reads the issuer with a lock that a revocation of the anchor
// waits for: once an intermediate is revoked, no certificate is recorded under it.
func (s *Store) RecordIssuedCertificate(ctx context.Context, cert *store.IssuedCertificate) error {
	stored, err := store.StorableIssuedCertificate(cert)
	if err != nil {
		return fmt.Errorf("record issued certificate: %w", err)
	}
	what := "record issued certificate " + stored.SerialNumber
	orgId, err := pgUUID(stored.OrgId)
	if err != nil {
		return fmt.Errorf("%s: invalid org id %q: %w", what, stored.OrgId, err)
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)

	var issuer *store.TrustAnchor
	issuerRow, err := q.GetTrustAnchorByFingerprintForShare(ctx, GetTrustAnchorByFingerprintForShareParams{
		OrgID:             orgId,
		FingerprintSha256: stored.IssuerFingerprintSHA256,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("%s: issuer: %w", what, err)
	default:
		issuer = trustAnchorFromRow(issuerRow)
	}
	if err := store.CheckCertificateIssuer(issuer); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	row, err := q.InsertIssuedCertificate(ctx, InsertIssuedCertificateParams{
		OrgID:                   orgId,
		SerialNumber:            stored.SerialNumber,
		IssuerFingerprintSha256: stored.IssuerFingerprintSHA256,
		StationKey:              stored.StationKey,
		FingerprintSha256:       stored.FingerprintSHA256,
		NotBefore:               toPgTimestamptz(stored.NotBefore),
		NotAfter:                toPgTimestamptz(stored.NotAfter),
		CreatedAt:               toPgTimestamptz(stored.CreatedAt),
	})
	if reason, ok := trustUniqueViolation(err); ok {
		return fmt.Errorf("%s: %s: %w", what, reason, store.ErrAlreadyExists)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}
	*cert = *issuedCertificateFromRow(row)
	return nil
}

func (s *Store) GetIssuedCertificate(ctx context.Context, orgId, serialNumber string) (*store.IssuedCertificate, error) {
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("get issued certificate: invalid org id %q: %w", orgId, err)
	}
	// a serial number that has not the form of one names no certificate
	if !store.IsCertificateSerialNumber(serialNumber) {
		return nil, nil
	}
	row, err := s.writeQueries(ctx).GetIssuedCertificate(ctx, GetIssuedCertificateParams{OrgID: pgOrgId, SerialNumber: serialNumber})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get issued certificate %s: %w", serialNumber, err)
	}
	return issuedCertificateFromRow(row), nil
}

func (s *Store) ListIssuedCertificates(ctx context.Context, orgId, stationKey string, page store.PageRequest) ([]*store.IssuedCertificate, string, error) {
	const what = "list issued certificates"
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, "", fmt.Errorf("%s: invalid org id %q: %w", what, orgId, err)
	}
	afterCreated, afterSerial, first, err := store.DecodeIssuedCertificateCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	// a station key that no certificate can have names no certificate
	if stationKey != "" && !store.IsCertificateStationKey(stationKey) {
		return []*store.IssuedCertificate{}, "", nil
	}
	limit := page.EffectiveLimit()
	// one more row than the page tells whether there is a next page
	rowLimit, err := safeIntToInt32(limit + 1)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}

	rows, err := s.writeQueries(ctx).ListIssuedCertificates(ctx, ListIssuedCertificatesParams{
		OrgID:        pgOrgId,
		StationKey:   toNullableText(stationKey),
		FirstPage:    first,
		AfterCreated: toPgTimestamptz(store.TrustTimestamp(afterCreated)),
		AfterSerial:  afterSerial,
		RowLimit:     rowLimit,
	})
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		nextCursor = store.EncodeIssuedCertificateCursor(fromPgTimestamptz(last.CreatedAt), last.SerialNumber)
	}
	return issuedCertificatesFromRows(rows), nextCursor, nil
}

func (s *Store) RevokeIssuedCertificate(ctx context.Context, orgId, serialNumber, reason, revokedBy string, at time.Time) (bool, error) {
	what := "revoke issued certificate " + serialNumber
	if err := store.CheckRevocation(reason, revokedBy, at); err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return false, fmt.Errorf("%s: invalid org id %q: %w", what, orgId, err)
	}
	if !store.IsCertificateSerialNumber(serialNumber) {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	q := s.writeQueries(ctx)
	changed, err := q.RevokeIssuedCertificate(ctx, RevokeIssuedCertificateParams{
		RevokedAt:        trustTimestamptz(at),
		RevocationReason: toNullableText(reason),
		RevokedBy:        toNullableText(revokedBy),
		OrgID:            pgOrgId,
		SerialNumber:     serialNumber,
	})
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	if changed > 0 {
		return true, nil
	}
	// no such certificate of the org, or one that was revoked already
	_, err = q.GetIssuedCertificate(ctx, GetIssuedCertificateParams{OrgID: pgOrgId, SerialNumber: serialNumber})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	return false, nil
}

func (s *Store) ListRevokedCertificates(ctx context.Context, orgId string, now time.Time) ([]*store.IssuedCertificate, error) {
	const what = "list revoked certificates"
	pgOrgId, err := pgUUID(orgId)
	if err != nil {
		return nil, fmt.Errorf("%s: invalid org id %q: %w", what, orgId, err)
	}
	if now.IsZero() {
		return nil, errors.New(what + ": no time")
	}
	rows, err := s.writeQueries(ctx).ListRevokedCertificates(ctx, ListRevokedCertificatesParams{OrgID: pgOrgId, Now: trustTimestamptz(now)})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return issuedCertificatesFromRows(rows), nil
}
