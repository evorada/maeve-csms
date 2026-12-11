// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The trust store keeps the rules of the PostgreSQL tables: one active issuing CA, one
// signing intermediate and one intermediate of a generation per org, a certificate once
// per org, an intermediate certificate and its key reference for one org, and a serial
// number once per org. Like most of the in-memory store, what it writes is not part of a
// transaction (RunInTx): it stays when the transaction fails.

// issuedCertificateKey is the key of an entry of the register of issued certificates.
type issuedCertificateKey struct {
	orgId        string // canonical
	serialNumber string
}

// tenantCALockKey is the key of the context value that names the org whose CA lock the
// caller holds (see WithTenantCALock).
type tenantCALockKey struct{}

// heldTenantCALock says which lock a context holds: of which store, for which org.
type heldTenantCALock struct {
	store *Store
	orgId string
}

func copyIssuingCA(ca *store.PlatformIssuingCA) *store.PlatformIssuingCA {
	c := *ca
	c.RevokedAt = copyOrNil(ca.RevokedAt)
	return &c
}

func copyTrustAnchor(anchor *store.TrustAnchor) *store.TrustAnchor {
	c := *anchor
	c.KeyRef = copyOrNil(anchor.KeyRef)
	c.IssuingCAId = copyOrNil(anchor.IssuingCAId)
	c.RevokedAt = copyOrNil(anchor.RevokedAt)
	c.RevocationReason = copyOrNil(anchor.RevocationReason)
	return &c
}

func copyIssuedCertificate(cert *store.IssuedCertificate) *store.IssuedCertificate {
	c := *cert
	c.RevokedAt = copyOrNil(cert.RevokedAt)
	c.RevocationReason = copyOrNil(cert.RevocationReason)
	c.RevokedBy = copyOrNil(cert.RevokedBy)
	return &c
}

// optionalText is the text of a revocation as it is kept: nothing for an empty one.
func optionalText(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// trustNow is the time of the store as the trust store keeps a time.
func (s *Store) trustNow() time.Time {
	return store.TrustTimestamp(s.clock.Now())
}

func (s *Store) AddPlatformIssuingCA(_ context.Context, ca *store.PlatformIssuingCA) error {
	stored, err := store.StorablePlatformIssuingCA(ca)
	if err != nil {
		return fmt.Errorf("add platform issuing CA: %w", err)
	}
	if stored.Id, err = newAssetKey(stored.Id); err != nil {
		return fmt.Errorf("add platform issuing CA: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	if _, found := s.issuingCAs[stored.Id]; found {
		return fmt.Errorf("add platform issuing CA %s: %w", stored.Id, store.ErrAlreadyExists)
	}
	for _, other := range s.issuingCAs {
		if other.FingerprintSHA256 == stored.FingerprintSHA256 {
			return fmt.Errorf("add platform issuing CA: the certificate is the one of issuing CA %s: %w", other.Id, store.ErrAlreadyExists)
		}
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = s.trustNow()
	}
	s.issuingCAs[stored.Id] = stored
	*ca = *copyIssuingCA(stored)
	return nil
}

func (s *Store) ListPlatformIssuingCAs(_ context.Context) ([]*store.PlatformIssuingCA, error) {
	s.Lock()
	defer s.Unlock()
	cas := make([]*store.PlatformIssuingCA, 0, len(s.issuingCAs))
	for _, ca := range s.issuingCAs {
		cas = append(cas, copyIssuingCA(ca))
	}
	slices.SortFunc(cas, func(a, b *store.PlatformIssuingCA) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.Id, b.Id))
	})
	return cas, nil
}

func (s *Store) GetPlatformIssuingCA(_ context.Context, id string) (*store.PlatformIssuingCA, error) {
	id, ok := assetKey(id)
	if !ok {
		return nil, nil
	}
	s.Lock()
	defer s.Unlock()
	if ca := s.issuingCAs[id]; ca != nil {
		return copyIssuingCA(ca), nil
	}
	return nil, nil
}

func (s *Store) GetActivePlatformIssuingCA(_ context.Context) (*store.PlatformIssuingCA, error) {
	s.Lock()
	defer s.Unlock()
	for _, ca := range s.issuingCAs {
		if ca.Active {
			return copyIssuingCA(ca), nil
		}
	}
	return nil, nil
}

func (s *Store) SetActivePlatformIssuingCA(_ context.Context, id string) error {
	what := "set active platform issuing CA " + id
	id, ok := assetKey(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	s.Lock()
	defer s.Unlock()
	ca := s.issuingCAs[id]
	if ca == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if ca.RevokedAt != nil {
		return fmt.Errorf("%s: the issuing CA is revoked: %w", what, store.ErrInvalidState)
	}
	for _, other := range s.issuingCAs {
		other.Active = false
	}
	ca.Active = true
	return nil
}

func (s *Store) RevokePlatformIssuingCA(_ context.Context, id string, at time.Time) (bool, error) {
	what := "revoke platform issuing CA " + id
	if err := store.CheckRevocation("", "", at); err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	id, ok := assetKey(id)
	if !ok {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	s.Lock()
	defer s.Unlock()
	ca := s.issuingCAs[id]
	if ca == nil {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if ca.RevokedAt != nil {
		return false, nil
	}
	at = store.TrustTimestamp(at)
	ca.RevokedAt = &at
	ca.Active = false
	return true, nil
}

func (s *Store) AddTrustAnchor(_ context.Context, anchor *store.TrustAnchor) error {
	const what = "add trust anchor"
	stored, err := store.StorableTrustAnchor(anchor)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	s.Lock()
	defer s.Unlock()
	if err := s.addTrustAnchor(what, stored); err != nil {
		return err
	}
	*anchor = *copyTrustAnchor(stored)
	return nil
}

// addTrustAnchor adds an anchor that StorableTrustAnchor returned, and gives it its id
// and the time at which it was added. It must be called with the store locked.
func (s *Store) addTrustAnchor(what string, stored *store.TrustAnchor) error {
	id, err := newAssetKey(stored.Id)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	intermediate := stored.Kind == store.TrustAnchorPlatformIntermediate
	if intermediate {
		issuing := s.issuingCAs[*stored.IssuingCAId]
		if issuing == nil {
			return fmt.Errorf("%s: issuing CA %s: %w", what, *stored.IssuingCAId, store.ErrNotFound)
		}
		if err := store.CheckTrustAnchorIssuer(stored, issuing); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	if _, found := s.trustAnchors[id]; found {
		return fmt.Errorf("%s %s: %w", what, id, store.ErrAlreadyExists)
	}
	for _, other := range s.trustAnchors {
		sameOrg := other.OrgId == stored.OrgId
		bothIntermediates := intermediate && other.Kind == store.TrustAnchorPlatformIntermediate
		switch {
		case sameOrg && other.FingerprintSHA256 == stored.FingerprintSHA256:
			return fmt.Errorf("%s: the org has the certificate as anchor %s: %w", what, other.Id, store.ErrAlreadyExists)
		case bothIntermediates && sameOrg && other.Generation == stored.Generation:
			return fmt.Errorf("%s: the org has an intermediate of generation %d: %w", what, stored.Generation, store.ErrAlreadyExists)
		case bothIntermediates && other.FingerprintSHA256 == stored.FingerprintSHA256:
			return fmt.Errorf("%s: the certificate is the one of an intermediate already: %w", what, store.ErrAlreadyExists)
		case bothIntermediates && *other.KeyRef == *stored.KeyRef:
			return fmt.Errorf("%s: the key reference is the one of an intermediate already: %w", what, store.ErrAlreadyExists)
		}
	}
	stored.Id = id
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = s.trustNow()
	}
	s.trustAnchors[id] = stored
	return nil
}

// AddSigningIntermediate adds the intermediate and moves the signing mark to it while it
// holds the store: nobody sees the one without the other.
func (s *Store) AddSigningIntermediate(_ context.Context, anchor *store.TrustAnchor) error {
	const what = "add signing intermediate"
	stored, err := store.StorableSigningIntermediate(anchor)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	s.Lock()
	defer s.Unlock()
	if err := s.addTrustAnchor(what, stored); err != nil {
		return err
	}
	for _, other := range s.trustAnchors {
		if other.OrgId == stored.OrgId {
			other.Signing = false
		}
	}
	stored.Signing = true
	*anchor = *copyTrustAnchor(stored)
	return nil
}

// trustAnchor returns the anchor of the org with the id as the store holds it, or nil. It
// must be called with the store locked.
func (s *Store) trustAnchor(orgId, id string) *store.TrustAnchor {
	if anchor := s.trustAnchors[id]; anchor != nil && anchor.OrgId == orgId {
		return anchor
	}
	return nil
}

func (s *Store) GetTrustAnchor(_ context.Context, orgId, id string) (*store.TrustAnchor, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("get trust anchor: %w", err)
	}
	id, ok := assetKey(id)
	if !ok {
		return nil, nil
	}
	s.Lock()
	defer s.Unlock()
	if anchor := s.trustAnchor(orgId, id); anchor != nil {
		return copyTrustAnchor(anchor), nil
	}
	return nil, nil
}

func (s *Store) ListTrustAnchors(_ context.Context, orgId string) ([]*store.TrustAnchor, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("list trust anchors: %w", err)
	}
	s.Lock()
	defer s.Unlock()
	anchors := []*store.TrustAnchor{}
	for _, anchor := range s.trustAnchors {
		if anchor.OrgId == orgId {
			anchors = append(anchors, copyTrustAnchor(anchor))
		}
	}
	slices.SortFunc(anchors, func(a, b *store.TrustAnchor) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.Id, b.Id))
	})
	return anchors, nil
}

func (s *Store) DeleteTrustAnchor(_ context.Context, orgId, id string) error {
	what := "delete trust anchor " + id
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	id, ok := assetKey(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	s.Lock()
	defer s.Unlock()
	anchor := s.trustAnchor(orgId, id)
	if anchor == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if anchor.Kind != store.TrustAnchorUploaded {
		return fmt.Errorf("%s: a platform intermediate is revoked, not deleted: %w", what, store.ErrInvalidState)
	}
	delete(s.trustAnchors, id)
	return nil
}

func (s *Store) SetSigningIntermediate(_ context.Context, orgId, id string) error {
	what := "set signing intermediate " + id
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	id, ok := assetKey(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	s.Lock()
	defer s.Unlock()
	anchor := s.trustAnchor(orgId, id)
	switch {
	case anchor == nil:
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	case anchor.Kind != store.TrustAnchorPlatformIntermediate:
		return fmt.Errorf("%s: the anchor is no platform intermediate: %w", what, store.ErrInvalidState)
	case anchor.RevokedAt != nil:
		return fmt.Errorf("%s: the intermediate is revoked: %w", what, store.ErrInvalidState)
	}
	for _, other := range s.trustAnchors {
		if other.OrgId == orgId {
			other.Signing = false
		}
	}
	anchor.Signing = true
	return nil
}

func (s *Store) GetSigningIntermediate(_ context.Context, orgId string) (*store.TrustAnchor, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("get signing intermediate: %w", err)
	}
	s.Lock()
	defer s.Unlock()
	for _, anchor := range s.trustAnchors {
		if anchor.OrgId == orgId && anchor.Signing {
			return copyTrustAnchor(anchor), nil
		}
	}
	return nil, nil
}

func (s *Store) RevokeTrustAnchor(_ context.Context, orgId, id, reason string, at time.Time) (bool, error) {
	what := "revoke trust anchor " + id
	if err := store.CheckRevocation(reason, "", at); err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	id, ok := assetKey(id)
	if !ok {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}

	s.Lock()
	defer s.Unlock()
	anchor := s.trustAnchor(orgId, id)
	if anchor == nil {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if anchor.RevokedAt != nil {
		return false, nil
	}
	at = store.TrustTimestamp(at)
	anchor.RevokedAt = &at
	anchor.RevocationReason = optionalText(reason)
	anchor.Signing = false
	return true, nil
}

func (s *Store) ListTrustAnchorsByIssuingCA(_ context.Context, issuingCAId string, page store.PageRequest) ([]*store.TrustAnchor, string, error) {
	afterId, err := store.DecodeCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list trust anchors by issuing CA: %w", err)
	}
	issuingCAId, ok := assetKey(issuingCAId)
	if !ok {
		return []*store.TrustAnchor{}, "", nil
	}

	s.Lock()
	defer s.Unlock()
	var matching []*store.TrustAnchor
	for _, anchor := range s.trustAnchors {
		// the canonical text of a UUID sorts like its bytes
		if anchor.IssuingCAId != nil && *anchor.IssuingCAId == issuingCAId && anchor.Id > afterId {
			matching = append(matching, anchor)
		}
	}
	slices.SortFunc(matching, func(a, b *store.TrustAnchor) int { return strings.Compare(a.Id, b.Id) })

	limit := page.EffectiveLimit()
	nextCursor := ""
	if len(matching) > limit {
		matching = matching[:limit]
		nextCursor = store.EncodeCursor(matching[limit-1].Id)
	}
	anchors := make([]*store.TrustAnchor, len(matching))
	for i, anchor := range matching {
		anchors[i] = copyTrustAnchor(anchor)
	}
	return anchors, nextCursor, nil
}

func (s *Store) ListSigningIntermediatesExpiringBefore(_ context.Context, before time.Time, page store.PageRequest) ([]*store.TrustAnchor, string, error) {
	const what = "list signing intermediates expiring before"
	if before.IsZero() {
		return nil, "", errors.New(what + ": no time")
	}
	afterNotAfter, afterId, first, err := store.DecodeTrustAnchorExpiryCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	before = store.TrustTimestamp(before)
	afterNotAfter = store.TrustTimestamp(afterNotAfter)

	byExpiry := func(aNotAfter time.Time, aId string, bNotAfter time.Time, bId string) int {
		return cmp.Or(aNotAfter.Compare(bNotAfter), strings.Compare(aId, bId))
	}

	s.Lock()
	defer s.Unlock()
	var matching []*store.TrustAnchor
	for _, anchor := range s.trustAnchors {
		if !anchor.Signing || !anchor.NotAfter.Before(before) {
			continue
		}
		if !first && byExpiry(anchor.NotAfter, anchor.Id, afterNotAfter, afterId) <= 0 {
			continue
		}
		matching = append(matching, anchor)
	}
	slices.SortFunc(matching, func(a, b *store.TrustAnchor) int {
		return byExpiry(a.NotAfter, a.Id, b.NotAfter, b.Id)
	})

	limit := page.EffectiveLimit()
	nextCursor := ""
	if len(matching) > limit {
		matching = matching[:limit]
		last := matching[limit-1]
		nextCursor = store.EncodeTrustAnchorExpiryCursor(last.NotAfter, last.Id)
	}
	anchors := make([]*store.TrustAnchor, len(matching))
	for i, anchor := range matching {
		anchors[i] = copyTrustAnchor(anchor)
	}
	return anchors, nextCursor, nil
}

func (s *Store) ListOrgsWithoutSigningIntermediate(_ context.Context, page store.PageRequest) ([]string, string, error) {
	afterOrgId, first, err := store.DecodeOrgCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list orgs without signing intermediate: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	// whether the org has an intermediate that signs, for every org that has intermediates
	signing := map[string]bool{}
	for _, anchor := range s.trustAnchors {
		if anchor.Kind == store.TrustAnchorPlatformIntermediate {
			signing[anchor.OrgId] = signing[anchor.OrgId] || anchor.Signing
		}
	}
	orgIds := []string{}
	for orgId, signs := range signing {
		// the canonical text of a UUID sorts like its bytes
		if !signs && (first || orgId > afterOrgId) {
			orgIds = append(orgIds, orgId)
		}
	}
	slices.Sort(orgIds)

	limit := page.EffectiveLimit()
	nextCursor := ""
	if len(orgIds) > limit {
		orgIds = orgIds[:limit]
		nextCursor = store.EncodeOrgCursor(orgIds[limit-1])
	}
	return orgIds, nextCursor, nil
}

// WithTenantCALock runs fn while it holds the lock of the CA of the org in this store:
// there is one instance of it, so the lock is a channel per org. The store mutex is not
// held while fn runs. Like the PostgreSQL store, it refuses a call inside a transaction.
func (s *Store) WithTenantCALock(ctx context.Context, orgId string, fn func(ctx context.Context) error) error {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return fmt.Errorf("tenant CA lock: %w", err)
	}
	if fn == nil {
		return errors.New("tenant CA lock: no function")
	}
	if held, ok := ctx.Value(tenantCALockKey{}).(heldTenantCALock); ok && held.store == s {
		if held.orgId == orgId {
			return fn(ctx)
		}
		return fmt.Errorf("tenant CA lock of org %s: the caller holds the lock of org %s: %w", orgId, held.orgId, store.ErrInvalidState)
	}
	if memTxFrom(ctx) != nil {
		return fmt.Errorf("tenant CA lock of org %s: it cannot be taken inside a transaction: %w", orgId, store.ErrInvalidState)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("tenant CA lock of org %s: %w", orgId, err)
	}

	s.Lock()
	lock := s.tenantCALocks[orgId]
	if lock == nil {
		lock = make(chan struct{}, 1)
		s.tenantCALocks[orgId] = lock
	}
	s.Unlock()

	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("tenant CA lock of org %s: %w", orgId, ctx.Err())
	}
	// also when fn panics
	defer func() { <-lock }()
	return fn(context.WithValue(ctx, tenantCALockKey{}, heldTenantCALock{store: s, orgId: orgId}))
}

func (s *Store) RecordIssuedCertificate(_ context.Context, cert *store.IssuedCertificate) error {
	stored, err := store.StorableIssuedCertificate(cert)
	if err != nil {
		return fmt.Errorf("record issued certificate: %w", err)
	}
	what := "record issued certificate " + stored.SerialNumber

	s.Lock()
	defer s.Unlock()
	var issuer *store.TrustAnchor
	for _, anchor := range s.trustAnchors {
		if anchor.OrgId == stored.OrgId && anchor.FingerprintSHA256 == stored.IssuerFingerprintSHA256 {
			issuer = anchor
			break
		}
	}
	if err := store.CheckCertificateIssuer(issuer); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	key := issuedCertificateKey{orgId: stored.OrgId, serialNumber: stored.SerialNumber}
	if _, found := s.issuedCertificates[key]; found {
		return fmt.Errorf("%s: the org has a certificate of the serial number: %w", what, store.ErrAlreadyExists)
	}
	if stored.CreatedAt.IsZero() {
		stored.CreatedAt = s.trustNow()
	}
	s.issuedCertificates[key] = stored
	*cert = *copyIssuedCertificate(stored)
	return nil
}

func (s *Store) GetIssuedCertificate(_ context.Context, orgId, serialNumber string) (*store.IssuedCertificate, error) {
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("get issued certificate: %w", err)
	}
	// a serial number that has not the form of one names no certificate
	s.Lock()
	defer s.Unlock()
	if cert := s.issuedCertificates[issuedCertificateKey{orgId: orgId, serialNumber: serialNumber}]; cert != nil {
		return copyIssuedCertificate(cert), nil
	}
	return nil, nil
}

func (s *Store) ListIssuedCertificates(_ context.Context, orgId, stationKey string, page store.PageRequest) ([]*store.IssuedCertificate, string, error) {
	const what = "list issued certificates"
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	afterCreated, afterSerial, first, err := store.DecodeIssuedCertificateCursor(page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", what, err)
	}
	afterCreated = store.TrustTimestamp(afterCreated)

	// the newest first, then by serial number, the last first
	newestFirst := func(aCreated time.Time, aSerial string, bCreated time.Time, bSerial string) int {
		return cmp.Or(bCreated.Compare(aCreated), strings.Compare(bSerial, aSerial))
	}

	s.Lock()
	defer s.Unlock()
	var matching []*store.IssuedCertificate
	for key, cert := range s.issuedCertificates {
		if key.orgId != orgId || (stationKey != "" && cert.StationKey != stationKey) {
			continue
		}
		if !first && newestFirst(cert.CreatedAt, cert.SerialNumber, afterCreated, afterSerial) <= 0 {
			continue
		}
		matching = append(matching, cert)
	}
	slices.SortFunc(matching, func(a, b *store.IssuedCertificate) int {
		return newestFirst(a.CreatedAt, a.SerialNumber, b.CreatedAt, b.SerialNumber)
	})

	limit := page.EffectiveLimit()
	nextCursor := ""
	if len(matching) > limit {
		matching = matching[:limit]
		last := matching[limit-1]
		nextCursor = store.EncodeIssuedCertificateCursor(last.CreatedAt, last.SerialNumber)
	}
	certs := make([]*store.IssuedCertificate, len(matching))
	for i, cert := range matching {
		certs[i] = copyIssuedCertificate(cert)
	}
	return certs, nextCursor, nil
}

func (s *Store) RevokeIssuedCertificate(_ context.Context, orgId, serialNumber, reason, revokedBy string, at time.Time) (bool, error) {
	what := "revoke issued certificate " + serialNumber
	if err := store.CheckRevocation(reason, revokedBy, at); err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}

	s.Lock()
	defer s.Unlock()
	cert := s.issuedCertificates[issuedCertificateKey{orgId: orgId, serialNumber: serialNumber}]
	if cert == nil {
		return false, fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if cert.RevokedAt != nil {
		return false, nil
	}
	at = store.TrustTimestamp(at)
	cert.RevokedAt = &at
	cert.RevocationReason = optionalText(reason)
	cert.RevokedBy = optionalText(revokedBy)
	return true, nil
}

func (s *Store) ListRevokedCertificates(_ context.Context, orgId string, now time.Time) ([]*store.IssuedCertificate, error) {
	const what = "list revoked certificates"
	orgId, err := canonicalOrgId(orgId)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if now.IsZero() {
		return nil, errors.New(what + ": no time")
	}
	now = store.TrustTimestamp(now)

	s.Lock()
	defer s.Unlock()
	certs := []*store.IssuedCertificate{}
	for key, cert := range s.issuedCertificates {
		if key.orgId == orgId && cert.RevokedAt != nil && !cert.NotAfter.Before(now) {
			certs = append(certs, copyIssuedCertificate(cert))
		}
	}
	slices.SortFunc(certs, func(a, b *store.IssuedCertificate) int {
		return strings.Compare(a.SerialNumber, b.SerialNumber)
	})
	return certs, nil
}
