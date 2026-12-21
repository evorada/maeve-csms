// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// trustDay is the day of the trust store tests.
var trustDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// trustLockTimeout is how long a test waits for a tenant CA lock that must be free.
const trustLockTimeout = 30 * time.Second

// trustPKI is the upper part of a station PKI of a test: the root and an issuing CA that
// the store holds.
type trustPKI struct {
	root    *pkitest.Certificate
	issuing *pkitest.Certificate
	// ca is the issuing CA as the store returned it
	ca *store.PlatformIssuingCA
}

// newIssuingCA returns a CA certificate that root signed and the record of it as an
// issuing CA, which is not stored yet.
func newIssuingCA(t *testing.T, root *pkitest.Certificate, name string) (*pkitest.Certificate, *store.PlatformIssuingCA) {
	t.Helper()
	cert := root.NewCA(t, name)
	return cert, &store.PlatformIssuingCA{
		CertificatePem:     cert.Pem,
		RootCertificatePem: root.Pem,
		KeyRef:             "vault-transit://transit/station-issuing-" + name + "?version=1",
	}
}

// newTrustPKI makes a root and an issuing CA and stores the issuing CA.
func newTrustPKI(t *testing.T, s store.Engine) *trustPKI {
	t.Helper()
	root := pkitest.NewRoot(t, "Station Root")
	issuing, ca := newIssuingCA(t, root, "g1")
	require.NoError(t, s.AddPlatformIssuingCA(context.Background(), ca))
	return &trustPKI{root: root, issuing: issuing, ca: ca}
}

// newIntermediate returns a CA certificate that the issuing CA signed and the record of it
// as the intermediate of a generation of an org, which is not stored yet.
func (p *trustPKI) newIntermediate(t *testing.T, orgId string, generation int, opts ...pkitest.Option) (*pkitest.Certificate, *store.TrustAnchor) {
	t.Helper()
	cert := p.issuing.NewCA(t, fmt.Sprintf("Tenant CA %s G%d", orgId[len(orgId)-2:], generation), opts...)
	keyRef := fmt.Sprintf("vault-transit://transit/tenant-%s-g%d?version=1", orgId, generation)
	issuingCAId := p.ca.Id
	return cert, &store.TrustAnchor{
		OrgId:          orgId,
		Kind:           store.TrustAnchorPlatformIntermediate,
		Label:          fmt.Sprintf("Generation %d", generation),
		CertificatePem: cert.Pem,
		KeyRef:         &keyRef,
		IssuingCAId:    &issuingCAId,
		ChainPem:       p.issuing.Pem,
		Generation:     generation,
	}
}

// addIntermediate stores a new intermediate of a generation of an org and returns it as
// the store returned it.
func (p *trustPKI) addIntermediate(t *testing.T, s store.Engine, orgId string, generation int, opts ...pkitest.Option) *store.TrustAnchor {
	t.Helper()
	_, anchor := p.newIntermediate(t, orgId, generation, opts...)
	require.NoError(t, s.AddTrustAnchor(context.Background(), anchor))
	return anchor
}

// uploadedAnchor is the record of a CA certificate that an org uploads.
func uploadedAnchor(orgId, label string, cert *pkitest.Certificate) *store.TrustAnchor {
	return &store.TrustAnchor{OrgId: orgId, Kind: store.TrustAnchorUploaded, Label: label, CertificatePem: cert.Pem}
}

// testFingerprint is a fingerprint of a certificate that a test did not make.
func testFingerprint(of string) string {
	sum := sha256.Sum256([]byte(of))
	return hex.EncodeToString(sum[:])
}

// issuedCertificate is the entry of a certificate that the intermediate issued to a
// station of its org, valid for a year from the day of the tests.
func issuedCertificate(issuer *store.TrustAnchor, serialNumber, stationKey string, createdAt time.Time) *store.IssuedCertificate {
	return &store.IssuedCertificate{
		OrgId:                   issuer.OrgId,
		SerialNumber:            serialNumber,
		IssuerFingerprintSHA256: issuer.FingerprintSHA256,
		StationKey:              stationKey,
		FingerprintSHA256:       testFingerprint(issuer.OrgId + "/" + serialNumber),
		NotBefore:               trustDay,
		NotAfter:                trustDay.AddDate(1, 0, 0),
		CreatedAt:               createdAt,
	}
}

func anchorIds(anchors []*store.TrustAnchor) []string {
	ids := make([]string, len(anchors))
	for i, anchor := range anchors {
		ids[i] = anchor.Id
	}
	return ids
}

func serialNumbers(certs []*store.IssuedCertificate) []string {
	serials := make([]string, len(certs))
	for i, cert := range certs {
		serials[i] = cert.SerialNumber
	}
	return serials
}

// requireTrustError requires that err is a *store.TrustError for the field.
func requireTrustError(t *testing.T, err error, field string) {
	t.Helper()
	var trustErr *store.TrustError
	require.ErrorAs(t, err, &trustErr)
	assert.Equal(t, field, trustErr.Field, "the field of %q", err)
}

// TestTrustStore is the contract of store.TrustStore for the backends that keep a station
// PKI.
func TestTrustStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	listAnchors := func(t *testing.T, s store.Engine, orgId string) []*store.TrustAnchor {
		t.Helper()
		anchors, err := s.ListTrustAnchors(ctx, orgId)
		require.NoError(t, err)
		require.NotNil(t, anchors, "the anchors are a list, also when there are none")
		return anchors
	}
	getAnchor := func(t *testing.T, s store.Engine, orgId, id string) *store.TrustAnchor {
		t.Helper()
		anchor, err := s.GetTrustAnchor(ctx, orgId, id)
		require.NoError(t, err)
		return anchor
	}
	signingId := func(t *testing.T, s store.Engine, orgId string) string {
		t.Helper()
		anchor, err := s.GetSigningIntermediate(ctx, orgId)
		require.NoError(t, err)
		if anchor == nil {
			return ""
		}
		assert.True(t, anchor.Signing)
		return anchor.Id
	}
	activeId := func(t *testing.T, s store.Engine) string {
		t.Helper()
		ca, err := s.GetActivePlatformIssuingCA(ctx)
		require.NoError(t, err)
		if ca == nil {
			return ""
		}
		assert.True(t, ca.Active)
		return ca.Id
	}

	t.Run("an issuing CA is stored with what its certificate says", func(t *testing.T) {
		s := newStore(t)
		root := pkitest.NewRoot(t, "Station Root")
		cert, ca := newIssuingCA(t, root, "g1")
		// what is given beside the certificate is not believed, and the text around the
		// certificate is not kept
		ca.CertificatePem = "subject=CN=Station Issuing g1\n" + cert.Pem + "\n\n"
		ca.FingerprintSHA256 = strings.Repeat("0", 64)
		ca.Subject = "CN=Someone Else"
		ca.NotAfter = trustDay
		created := time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600))
		ca.CreatedAt = created
		require.NoError(t, s.AddPlatformIssuingCA(ctx, ca))

		want := &store.PlatformIssuingCA{
			Id:                 ca.Id,
			CertificatePem:     cert.Pem,
			RootCertificatePem: root.Pem,
			FingerprintSHA256:  store.CertificateFingerprint(cert.Cert),
			Subject:            "CN=g1,O=Test",
			NotBefore:          cert.Cert.NotBefore.UTC(),
			NotAfter:           cert.Cert.NotAfter.UTC(),
			KeyRef:             "vault-transit://transit/station-issuing-g1?version=1",
			// to the microsecond, in UTC
			CreatedAt: time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC),
		}
		assert.Len(t, ca.Id, 36, "the store generates the id")
		assert.Equal(t, want, ca)

		got, err := s.GetPlatformIssuingCA(ctx, ca.Id)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		// by the id in any form of a UUID
		got, err = s.GetPlatformIssuingCA(ctx, strings.ToUpper(ca.Id))
		require.NoError(t, err)
		assert.Equal(t, want, got)

		// the store's own time when none is given
		_, second := newIssuingCA(t, root, "g2")
		second.Id = strings.ToUpper(testAssetId(2))
		require.NoError(t, s.AddPlatformIssuingCA(ctx, second))
		assert.Equal(t, testAssetId(2), second.Id, "the id in its canonical form")
		assert.False(t, second.CreatedAt.IsZero())
		assert.Equal(t, second.CreatedAt, store.TrustTimestamp(second.CreatedAt))
	})

	t.Run("there is no issuing CA that was not added", func(t *testing.T) {
		s := newStore(t)
		for _, id := range []string{testAssetId(1), "not-a-uuid", ""} {
			ca, err := s.GetPlatformIssuingCA(ctx, id)
			require.NoError(t, err, id)
			assert.Nil(t, ca, id)
		}
		cas, err := s.ListPlatformIssuingCAs(ctx)
		require.NoError(t, err)
		assert.NotNil(t, cas)
		assert.Empty(t, cas)
		assert.Empty(t, activeId(t, s))
	})

	t.Run("the issuing CAs are listed in the order in which they were added", func(t *testing.T) {
		s := newStore(t)
		root := pkitest.NewRoot(t, "Station Root")
		add := func(n int, name string, createdAt time.Time) {
			_, ca := newIssuingCA(t, root, name)
			ca.Id, ca.CreatedAt = testAssetId(n), createdAt
			require.NoError(t, s.AddPlatformIssuingCA(ctx, ca))
		}
		add(3, "first", trustDay)
		add(2, "third", trustDay.Add(time.Hour))
		// two of one time: by id
		add(1, "second", trustDay.Add(time.Hour))

		cas, err := s.ListPlatformIssuingCAs(ctx)
		require.NoError(t, err)
		ids := make([]string, len(cas))
		for i, ca := range cas {
			ids[i] = ca.Id
		}
		assert.Equal(t, []string{testAssetId(3), testAssetId(1), testAssetId(2)}, ids)
	})

	t.Run("an issuing CA that is not right is not stored", func(t *testing.T) {
		s := newStore(t)
		root := pkitest.NewRoot(t, "Station Root")
		otherRoot := pkitest.NewRoot(t, "Another Root")
		cert, stored := newIssuingCA(t, root, "g1")
		stored.Id = testAssetId(1)
		require.NoError(t, s.AddPlatformIssuingCA(ctx, stored))

		// the same id, the same certificate
		_, sameId := newIssuingCA(t, root, "g2")
		sameId.Id = testAssetId(1)
		require.ErrorIs(t, s.AddPlatformIssuingCA(ctx, sameId), store.ErrAlreadyExists)
		sameCertificate := &store.PlatformIssuingCA{
			CertificatePem: cert.Pem, RootCertificatePem: root.Pem, KeyRef: "vault-transit://transit/another?version=1",
		}
		require.ErrorIs(t, s.AddPlatformIssuingCA(ctx, sameCertificate), store.ErrAlreadyExists)

		revokedAt := trustDay
		for name, tc := range map[string]struct {
			change func(ca *store.PlatformIssuingCA)
			field  string
		}{
			"no certificate": {func(ca *store.PlatformIssuingCA) { ca.CertificatePem = "" }, "certificatePem"},
			"a certificate that is no CA": {func(ca *store.PlatformIssuingCA) {
				ca.CertificatePem = root.NewLeaf(t, "station").Pem
			}, "certificatePem"},
			"two certificates": {func(ca *store.PlatformIssuingCA) { ca.CertificatePem += root.Pem }, "certificatePem"},
			"a root that did not sign it": {func(ca *store.PlatformIssuingCA) {
				ca.RootCertificatePem = otherRoot.Pem
			}, "rootCertificatePem"},
			"no root":          {func(ca *store.PlatformIssuingCA) { ca.RootCertificatePem = "" }, "rootCertificatePem"},
			"no key reference": {func(ca *store.PlatformIssuingCA) { ca.KeyRef = "" }, "keyRef"},
			"a key, not a reference": {func(ca *store.PlatformIssuingCA) {
				//#nosec G101 - no key: a few bytes between the markers of one, which a store must refuse
				ca.KeyRef = "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEE\n-----END EC PRIVATE KEY-----\n"
			}, "keyRef"},
			"a reference of an unknown scheme": {func(ca *store.PlatformIssuingCA) { ca.KeyRef = "https://vault.example/key" }, "keyRef"},
			"active":                           {func(ca *store.PlatformIssuingCA) { ca.Active = true }, "active"},
			"revoked":                          {func(ca *store.PlatformIssuingCA) { ca.RevokedAt = &revokedAt }, "revokedAt"},
			"an id that is no UUID":            {func(ca *store.PlatformIssuingCA) { ca.Id = "ca-1" }, "id"},
		} {
			_, ca := newIssuingCA(t, root, "g3")
			tc.change(ca)
			err := s.AddPlatformIssuingCA(ctx, ca)
			require.Error(t, err, name)
			requireTrustError(t, err, tc.field)
		}

		cas, err := s.ListPlatformIssuingCAs(ctx)
		require.NoError(t, err)
		assert.Len(t, cas, 1)
	})

	t.Run("one issuing CA is active", func(t *testing.T) {
		s := newStore(t)
		root := pkitest.NewRoot(t, "Station Root")
		_, first := newIssuingCA(t, root, "g1")
		_, second := newIssuingCA(t, root, "g2")
		_, revoked := newIssuingCA(t, root, "g3")
		for _, ca := range []*store.PlatformIssuingCA{first, second, revoked} {
			require.NoError(t, s.AddPlatformIssuingCA(ctx, ca))
		}
		assert.Empty(t, activeId(t, s), "a new issuing CA is not active")

		require.NoError(t, s.SetActivePlatformIssuingCA(ctx, first.Id))
		assert.Equal(t, first.Id, activeId(t, s))
		// again: nothing changes
		require.NoError(t, s.SetActivePlatformIssuingCA(ctx, first.Id))
		assert.Equal(t, first.Id, activeId(t, s))

		require.NoError(t, s.SetActivePlatformIssuingCA(ctx, second.Id))
		assert.Equal(t, second.Id, activeId(t, s))
		was, err := s.GetPlatformIssuingCA(ctx, first.Id)
		require.NoError(t, err)
		assert.False(t, was.Active, "the one that was active is not any more")

		// what cannot be active leaves the active one as it is
		require.ErrorIs(t, s.SetActivePlatformIssuingCA(ctx, testAssetId(404)), store.ErrNotFound)
		require.ErrorIs(t, s.SetActivePlatformIssuingCA(ctx, "not-a-uuid"), store.ErrNotFound)
		done, err := s.RevokePlatformIssuingCA(ctx, revoked.Id, trustDay)
		require.NoError(t, err)
		require.True(t, done)
		require.ErrorIs(t, s.SetActivePlatformIssuingCA(ctx, revoked.Id), store.ErrInvalidState)
		assert.Equal(t, second.Id, activeId(t, s))
	})

	t.Run("an issuing CA is revoked once", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		intermediate := p.addIntermediate(t, s, orgA, 1)
		require.NoError(t, s.SetSigningIntermediate(ctx, orgA, intermediate.Id))
		require.NoError(t, s.SetActivePlatformIssuingCA(ctx, p.ca.Id))

		_, err := s.RevokePlatformIssuingCA(ctx, p.ca.Id, time.Time{})
		require.Error(t, err)
		requireTrustError(t, err, "revokedAt")
		_, err = s.RevokePlatformIssuingCA(ctx, testAssetId(404), trustDay)
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.RevokePlatformIssuingCA(ctx, "not-a-uuid", trustDay)
		require.ErrorIs(t, err, store.ErrNotFound)

		at := time.Date(2026, 12, 2, 10, 0, 0, 987654321, time.FixedZone("CET", 3600))
		done, err := s.RevokePlatformIssuingCA(ctx, p.ca.Id, at)
		require.NoError(t, err)
		assert.True(t, done)
		ca, err := s.GetPlatformIssuingCA(ctx, p.ca.Id)
		require.NoError(t, err)
		require.NotNil(t, ca.RevokedAt)
		assert.Equal(t, time.Date(2026, 12, 2, 9, 0, 0, 987654000, time.UTC), *ca.RevokedAt)
		assert.False(t, ca.Active)
		assert.Empty(t, activeId(t, s), "a revoked issuing CA is not active")

		// the second time changes nothing
		done, err = s.RevokePlatformIssuingCA(ctx, p.ca.Id, at.Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, done)
		again, err := s.GetPlatformIssuingCA(ctx, p.ca.Id)
		require.NoError(t, err)
		assert.Equal(t, ca, again)

		// its intermediates are as they were, and it gets no new one
		assert.Equal(t, intermediate.Id, signingId(t, s, orgA))
		assert.Nil(t, getAnchor(t, s, orgA, intermediate.Id).RevokedAt)
		_, next := p.newIntermediate(t, orgA, 2)
		require.ErrorIs(t, s.AddTrustAnchor(ctx, next), store.ErrInvalidState)
		assert.Len(t, listAnchors(t, s, orgA), 1)
	})

	t.Run("an uploaded anchor is stored with what its certificate says", func(t *testing.T) {
		s := newStore(t)
		cert := pkitest.NewRoot(t, "Site CA")
		anchor := uploadedAnchor(strings.ToUpper(orgA), "Depot north", cert)
		anchor.CertificatePem = "Bag Attributes\n" + cert.Pem + "  \n"
		anchor.FingerprintSHA256 = strings.Repeat("0", 64)
		anchor.Subject = "CN=Someone Else"
		anchor.NotBefore = trustDay
		created := time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600))
		anchor.CreatedAt = created
		require.NoError(t, s.AddTrustAnchor(ctx, anchor))

		want := &store.TrustAnchor{
			Id:                anchor.Id,
			OrgId:             orgA,
			Kind:              store.TrustAnchorUploaded,
			Label:             "Depot north",
			CertificatePem:    cert.Pem,
			FingerprintSHA256: store.CertificateFingerprint(cert.Cert),
			Subject:           "CN=Site CA,O=Test",
			NotBefore:         cert.Cert.NotBefore.UTC(),
			NotAfter:          cert.Cert.NotAfter.UTC(),
			CreatedAt:         time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC),
		}
		assert.Len(t, anchor.Id, 36, "the store generates the id")
		assert.Equal(t, want, anchor)
		assert.Equal(t, want, getAnchor(t, s, orgA, anchor.Id))
		assert.Equal(t, want, getAnchor(t, s, strings.ToUpper(orgA), strings.ToUpper(anchor.Id)))
		assert.Equal(t, []*store.TrustAnchor{want}, listAnchors(t, s, orgA))
	})

	t.Run("an intermediate is stored with the reference of its key and its issuing CA", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		cert, anchor := p.newIntermediate(t, orgA, 1)
		anchor.Id = testAssetId(7)
		// the chain is kept without the text around its certificates
		anchor.ChainPem = "issuer\n" + p.issuing.Pem + "\n" + p.root.Pem + "\n"
		require.NoError(t, s.AddTrustAnchor(ctx, anchor))

		keyRef := "vault-transit://transit/tenant-" + orgA + "-g1?version=1"
		want := &store.TrustAnchor{
			Id:                testAssetId(7),
			OrgId:             orgA,
			Kind:              store.TrustAnchorPlatformIntermediate,
			Label:             "Generation 1",
			CertificatePem:    cert.Pem,
			FingerprintSHA256: store.CertificateFingerprint(cert.Cert),
			Subject:           "CN=Tenant CA a1 G1,O=Test",
			NotBefore:         cert.Cert.NotBefore.UTC(),
			NotAfter:          cert.Cert.NotAfter.UTC(),
			KeyRef:            &keyRef,
			IssuingCAId:       &p.ca.Id,
			ChainPem:          p.issuing.Pem + p.root.Pem,
			Generation:        1,
			CreatedAt:         anchor.CreatedAt,
		}
		assert.Equal(t, want, anchor)
		assert.False(t, anchor.CreatedAt.IsZero())
		assert.Equal(t, anchor.CreatedAt, store.TrustTimestamp(anchor.CreatedAt))
		assert.Equal(t, want, getAnchor(t, s, orgA, testAssetId(7)))
		assert.Empty(t, signingId(t, s, orgA), "a new intermediate does not sign yet")
	})

	t.Run("the anchors of an org are not those of another", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		intermediate := p.addIntermediate(t, s, orgA, 1)
		uploaded := uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA"))
		require.NoError(t, s.AddTrustAnchor(ctx, uploaded))
		require.NoError(t, s.SetSigningIntermediate(ctx, orgA, intermediate.Id))

		assert.Len(t, listAnchors(t, s, orgA), 2)
		assert.Empty(t, listAnchors(t, s, orgB))
		for _, id := range []string{intermediate.Id, uploaded.Id} {
			assert.Nil(t, getAnchor(t, s, orgB, id))
			require.ErrorIs(t, s.DeleteTrustAnchor(ctx, orgB, id), store.ErrNotFound)
			require.ErrorIs(t, s.SetSigningIntermediate(ctx, orgB, id), store.ErrNotFound)
			_, err := s.RevokeTrustAnchor(ctx, orgB, id, "not mine", trustDay)
			require.ErrorIs(t, err, store.ErrNotFound)
		}
		assert.Empty(t, signingId(t, s, orgB))

		// all of it is as it was
		assert.Equal(t, intermediate.Id, signingId(t, s, orgA))
		anchors := listAnchors(t, s, orgA)
		require.Len(t, anchors, 2)
		for _, anchor := range anchors {
			assert.Nil(t, anchor.RevokedAt)
		}

		// an id that is no UUID names no anchor, an org id that is none is an error
		assert.Nil(t, getAnchor(t, s, orgA, "not-a-uuid"))
		_, err := s.GetTrustAnchor(ctx, "not-a-uuid", intermediate.Id)
		require.Error(t, err)
		_, err = s.ListTrustAnchors(ctx, "")
		require.Error(t, err)
		_, err = s.GetSigningIntermediate(ctx, "not-a-uuid")
		require.Error(t, err)
	})

	t.Run("the anchors of an org are listed in the order in which they were added", func(t *testing.T) {
		s := newStore(t)
		add := func(n int, createdAt time.Time) {
			anchor := uploadedAnchor(orgA, fmt.Sprintf("CA %d", n), pkitest.NewRoot(t, fmt.Sprintf("Site CA %d", n)))
			anchor.Id, anchor.CreatedAt = testAssetId(n), createdAt
			require.NoError(t, s.AddTrustAnchor(ctx, anchor))
		}
		add(3, trustDay)
		add(2, trustDay.Add(time.Hour))
		// two of one time: by id
		add(1, trustDay.Add(time.Hour))
		// the revoked ones too
		_, err := s.RevokeTrustAnchor(ctx, orgA, testAssetId(3), "retired", trustDay.Add(2*time.Hour))
		require.NoError(t, err)

		assert.Equal(t, []string{testAssetId(3), testAssetId(1), testAssetId(2)}, anchorIds(listAnchors(t, s, orgA)))
	})

	t.Run("an anchor exists once", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		site := pkitest.NewRoot(t, "Site CA")
		uploaded := uploadedAnchor(orgA, "Site", site)
		uploaded.Id = testAssetId(1)
		require.NoError(t, s.AddTrustAnchor(ctx, uploaded))
		cert, intermediate := p.newIntermediate(t, orgA, 1)
		require.NoError(t, s.AddTrustAnchor(ctx, intermediate))

		exists := func(name string, anchor *store.TrustAnchor) {
			t.Helper()
			require.ErrorIs(t, s.AddTrustAnchor(ctx, anchor), store.ErrAlreadyExists, name)
		}
		sameId := uploadedAnchor(orgB, "Other", pkitest.NewRoot(t, "Other CA"))
		sameId.Id = testAssetId(1)
		exists("the id of an anchor", sameId)
		exists("a certificate that the org uploaded", uploadedAnchor(orgA, "Again", site))
		exists("the certificate of an intermediate of the org, uploaded", uploadedAnchor(orgA, "Mine", cert))

		_, sameGeneration := p.newIntermediate(t, orgA, 1)
		otherKeyRef := "vault-transit://transit/another?version=1"
		sameGeneration.KeyRef = &otherKeyRef
		exists("a generation that the org has", sameGeneration)

		_, sameKey := p.newIntermediate(t, orgB, 1)
		sameKey.KeyRef = intermediate.KeyRef
		exists("the key reference of an intermediate of another org", sameKey)

		_, sameCertificate := p.newIntermediate(t, orgB, 1)
		sameCertificate.CertificatePem = cert.Pem
		exists("the certificate of an intermediate of another org", sameCertificate)

		// what is allowed: a certificate that several orgs upload, also the one of an
		// intermediate of another org, and a generation that another org has
		require.NoError(t, s.AddTrustAnchor(ctx, uploadedAnchor(orgB, "Site", site)))
		require.NoError(t, s.AddTrustAnchor(ctx, uploadedAnchor(orgB, "Their CA", cert)))
		p.addIntermediate(t, s, orgB, 1)
		p.addIntermediate(t, s, orgA, 2)

		assert.Len(t, listAnchors(t, s, orgA), 3)
		assert.Len(t, listAnchors(t, s, orgB), 3)
	})

	t.Run("an anchor that is not right is not stored", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		otherRoot := pkitest.NewRoot(t, "Another Root")
		otherIssuing, otherCA := newIssuingCA(t, otherRoot, "other")
		require.NoError(t, s.AddPlatformIssuingCA(ctx, otherCA))
		revokedAt := trustDay
		reason := "compromised"
		keyRef := "vault-transit://transit/key?version=1"
		//#nosec G101 - no key: a few bytes between the markers of one, which a store must refuse
		key := "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEE\n-----END EC PRIVATE KEY-----\n"

		for name, tc := range map[string]struct {
			change func(anchor *store.TrustAnchor)
			field  string
		}{
			"no org":                       {func(a *store.TrustAnchor) { a.OrgId = "" }, "orgId"},
			"an org id that is no UUID":    {func(a *store.TrustAnchor) { a.OrgId = "org-a" }, "orgId"},
			"an id that is no UUID":        {func(a *store.TrustAnchor) { a.Id = "anchor-1" }, "id"},
			"an unknown kind":              {func(a *store.TrustAnchor) { a.Kind = "root" }, "kind"},
			"a label that is too long":     {func(a *store.TrustAnchor) { a.Label = strings.Repeat("x", 129) }, "label"},
			"a label that is no text":      {func(a *store.TrustAnchor) { a.Label = "a\x00b" }, "label"},
			"no certificate":               {func(a *store.TrustAnchor) { a.CertificatePem = "" }, "certificatePem"},
			"something that is no PEM":     {func(a *store.TrustAnchor) { a.CertificatePem = "MIIB" }, "certificatePem"},
			"a key beside the certificate": {func(a *store.TrustAnchor) { a.CertificatePem += key }, "certificatePem"},
			"a certificate that is no CA": {func(a *store.TrustAnchor) {
				a.CertificatePem = p.issuing.NewLeaf(t, "station").Pem
			}, "certificatePem"},
			"an intermediate without a key reference": {func(a *store.TrustAnchor) { a.KeyRef = nil }, "keyRef"},
			"an intermediate with a key":              {func(a *store.TrustAnchor) { a.KeyRef = &key }, "keyRef"},
			"an intermediate without an issuing CA":   {func(a *store.TrustAnchor) { a.IssuingCAId = nil }, "issuingCaId"},
			"an intermediate of another issuing CA":   {func(a *store.TrustAnchor) { a.IssuingCAId = &otherCA.Id }, "issuingCaId"},
			"an intermediate without a generation":    {func(a *store.TrustAnchor) { a.Generation = 0 }, "generation"},
			"an intermediate with a chain that is none": {func(a *store.TrustAnchor) {
				a.ChainPem = "the issuing CA"
			}, "chainPem"},
			"an uploaded anchor with a key reference": {func(a *store.TrustAnchor) {
				a.Kind, a.IssuingCAId, a.ChainPem, a.Generation = store.TrustAnchorUploaded, nil, "", 0
				a.KeyRef = &keyRef
			}, "keyRef"},
			"an uploaded anchor with an issuing CA": {func(a *store.TrustAnchor) {
				a.Kind, a.KeyRef, a.ChainPem, a.Generation = store.TrustAnchorUploaded, nil, "", 0
			}, "issuingCaId"},
			"an uploaded anchor with a chain": {func(a *store.TrustAnchor) {
				a.Kind, a.KeyRef, a.IssuingCAId, a.Generation = store.TrustAnchorUploaded, nil, nil, 0
			}, "chainPem"},
			"an uploaded anchor with a generation": {func(a *store.TrustAnchor) {
				a.Kind, a.KeyRef, a.IssuingCAId, a.ChainPem = store.TrustAnchorUploaded, nil, nil, ""
			}, "generation"},
			"signing": {func(a *store.TrustAnchor) { a.Signing = true }, "signing"},
			"revoked": {func(a *store.TrustAnchor) { a.RevokedAt = &revokedAt }, "revokedAt"},
			"a reason of a revocation": {func(a *store.TrustAnchor) {
				a.RevocationReason = &reason
			}, "revocationReason"},
		} {
			_, anchor := p.newIntermediate(t, orgA, 1)
			tc.change(anchor)
			err := s.AddTrustAnchor(ctx, anchor)
			require.Error(t, err, name)
			requireTrustError(t, err, tc.field)
		}

		// an issuing CA that the store does not have
		_, anchor := p.newIntermediate(t, orgA, 1)
		unknown := testAssetId(404)
		anchor.IssuingCAId = &unknown
		require.ErrorIs(t, s.AddTrustAnchor(ctx, anchor), store.ErrNotFound)
		// the other issuing CA signs its own
		own := otherIssuing.NewCA(t, "Tenant CA")
		ownKeyRef := "vault-transit://transit/own?version=1"
		require.NoError(t, s.AddTrustAnchor(ctx, &store.TrustAnchor{
			OrgId: orgB, Kind: store.TrustAnchorPlatformIntermediate, CertificatePem: own.Pem,
			KeyRef: &ownKeyRef, IssuingCAId: &otherCA.Id, Generation: 1,
		}))

		assert.Empty(t, listAnchors(t, s, orgA))
		assert.Len(t, listAnchors(t, s, orgB), 1)
	})

	t.Run("an uploaded anchor is deleted and an intermediate is not", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		intermediate := p.addIntermediate(t, s, orgA, 1)
		uploaded := uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA"))
		kept := uploadedAnchor(orgA, "Kept", pkitest.NewRoot(t, "Kept CA"))
		require.NoError(t, s.AddTrustAnchor(ctx, uploaded))
		require.NoError(t, s.AddTrustAnchor(ctx, kept))

		require.NoError(t, s.DeleteTrustAnchor(ctx, orgA, uploaded.Id))
		assert.Nil(t, getAnchor(t, s, orgA, uploaded.Id))
		require.ErrorIs(t, s.DeleteTrustAnchor(ctx, orgA, uploaded.Id), store.ErrNotFound)
		require.ErrorIs(t, s.DeleteTrustAnchor(ctx, orgA, "not-a-uuid"), store.ErrNotFound)

		require.ErrorIs(t, s.DeleteTrustAnchor(ctx, orgA, intermediate.Id), store.ErrInvalidState)
		// also not when it is revoked
		_, err := s.RevokeTrustAnchor(ctx, orgA, intermediate.Id, "rotated", trustDay)
		require.NoError(t, err)
		require.ErrorIs(t, s.DeleteTrustAnchor(ctx, orgA, intermediate.Id), store.ErrInvalidState)

		assert.ElementsMatch(t, []string{intermediate.Id, kept.Id}, anchorIds(listAnchors(t, s, orgA)))
		// the certificate can be uploaded again
		require.NoError(t, s.AddTrustAnchor(ctx, uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA"))))
	})

	t.Run("one intermediate of an org signs", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		first := p.addIntermediate(t, s, orgA, 1)
		second := p.addIntermediate(t, s, orgA, 2)
		revoked := p.addIntermediate(t, s, orgA, 3)
		uploaded := uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA"))
		require.NoError(t, s.AddTrustAnchor(ctx, uploaded))
		other := p.addIntermediate(t, s, orgB, 1)
		require.NoError(t, s.SetSigningIntermediate(ctx, orgB, other.Id))
		assert.Empty(t, signingId(t, s, orgA))

		require.NoError(t, s.SetSigningIntermediate(ctx, orgA, first.Id))
		assert.Equal(t, first.Id, signingId(t, s, orgA))
		assert.True(t, getAnchor(t, s, orgA, first.Id).Signing)
		// again: nothing changes
		require.NoError(t, s.SetSigningIntermediate(ctx, orgA, first.Id))
		assert.Equal(t, first.Id, signingId(t, s, orgA))

		require.NoError(t, s.SetSigningIntermediate(ctx, orgA, second.Id))
		assert.Equal(t, second.Id, signingId(t, s, orgA))
		assert.False(t, getAnchor(t, s, orgA, first.Id).Signing, "the one that was signing is not any more")

		// what cannot sign leaves the signing one as it is
		require.ErrorIs(t, s.SetSigningIntermediate(ctx, orgA, uploaded.Id), store.ErrInvalidState)
		done, err := s.RevokeTrustAnchor(ctx, orgA, revoked.Id, "compromised", trustDay)
		require.NoError(t, err)
		require.True(t, done)
		require.ErrorIs(t, s.SetSigningIntermediate(ctx, orgA, revoked.Id), store.ErrInvalidState)
		require.ErrorIs(t, s.SetSigningIntermediate(ctx, orgA, testAssetId(404)), store.ErrNotFound)
		require.ErrorIs(t, s.SetSigningIntermediate(ctx, orgA, "not-a-uuid"), store.ErrNotFound)
		assert.Equal(t, second.Id, signingId(t, s, orgA))

		// each org has its own
		assert.Equal(t, other.Id, signingId(t, s, orgB))
	})

	t.Run("a new intermediate becomes the signing one of its org in one step", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		other := p.addIntermediate(t, s, orgB, 1)
		require.NoError(t, s.SetSigningIntermediate(ctx, orgB, other.Id))

		cert, first := p.newIntermediate(t, orgA, 1)
		require.NoError(t, s.AddSigningIntermediate(ctx, first))
		assertUUIDv7(t, first.Id)
		assert.True(t, first.Signing)
		assert.Equal(t, store.CertificateFingerprint(cert.Cert), first.FingerprintSHA256)
		assert.False(t, first.CreatedAt.IsZero())
		assert.Equal(t, first, getAnchor(t, s, orgA, first.Id))
		assert.Equal(t, first.Id, signingId(t, s, orgA))

		// the next generation takes over: the one that was signing stays an anchor
		_, second := p.newIntermediate(t, orgA, 2)
		second.Id = testAssetId(2)
		require.NoError(t, s.AddSigningIntermediate(ctx, second))
		assert.Equal(t, testAssetId(2), signingId(t, s, orgA))
		assert.False(t, getAnchor(t, s, orgA, first.Id).Signing, "the one that was signing is not any more")
		assert.Nil(t, getAnchor(t, s, orgA, first.Id).RevokedAt)
		assert.Len(t, listAnchors(t, s, orgA), 2)

		// what is refused stores nothing and leaves the signing one as it is
		_, sameGeneration := p.newIntermediate(t, orgA, 2)
		*sameGeneration.KeyRef += "0"
		require.ErrorIs(t, s.AddSigningIntermediate(ctx, sameGeneration), store.ErrAlreadyExists)

		_, sameKey := p.newIntermediate(t, orgA, 3)
		sameKey.KeyRef = second.KeyRef
		require.ErrorIs(t, s.AddSigningIntermediate(ctx, sameKey), store.ErrAlreadyExists)

		_, unknownIssuer := p.newIntermediate(t, orgA, 3)
		unknownId := testAssetId(404)
		unknownIssuer.IssuingCAId = &unknownId
		require.ErrorIs(t, s.AddSigningIntermediate(ctx, unknownIssuer), store.ErrNotFound)

		otherIssuing, otherCA := newIssuingCA(t, pkitest.NewRoot(t, "Another Root"), "other")
		require.NoError(t, s.AddPlatformIssuingCA(ctx, otherCA))
		_, wrongIssuer := p.newIntermediate(t, orgA, 3)
		wrongIssuer.IssuingCAId = &otherCA.Id
		err := s.AddSigningIntermediate(ctx, wrongIssuer)
		require.Error(t, err)
		requireTrustError(t, err, "issuingCaId")

		err = s.AddSigningIntermediate(ctx, uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA")))
		require.Error(t, err)
		requireTrustError(t, err, "kind")

		_, noKey := p.newIntermediate(t, orgA, 3)
		noKey.KeyRef = nil
		err = s.AddSigningIntermediate(ctx, noKey)
		require.Error(t, err)
		requireTrustError(t, err, "keyRef")

		// under an issuing CA that was revoked
		revokedCert := otherIssuing.NewCA(t, "Tenant CA a1 G3")
		revokedKeyRef := "vault-transit://transit/tenant-" + orgA + "-g3?version=1"
		underRevoked := &store.TrustAnchor{
			OrgId: orgA, Kind: store.TrustAnchorPlatformIntermediate, CertificatePem: revokedCert.Pem,
			KeyRef: &revokedKeyRef, IssuingCAId: &otherCA.Id, Generation: 3,
		}
		_, err = s.RevokePlatformIssuingCA(ctx, otherCA.Id, trustDay)
		require.NoError(t, err)
		require.ErrorIs(t, s.AddSigningIntermediate(ctx, underRevoked), store.ErrInvalidState)

		assert.Equal(t, testAssetId(2), signingId(t, s, orgA))
		assert.Len(t, listAnchors(t, s, orgA), 2)

		// after a revocation the org has none that signs until the next one is added
		done, err := s.RevokeTrustAnchor(ctx, orgA, testAssetId(2), "compromised", trustDay)
		require.NoError(t, err)
		require.True(t, done)
		assert.Empty(t, signingId(t, s, orgA))
		_, third := p.newIntermediate(t, orgA, 3)
		require.NoError(t, s.AddSigningIntermediate(ctx, third))
		assert.Equal(t, third.Id, signingId(t, s, orgA))

		// each org has its own
		assert.Equal(t, other.Id, signingId(t, s, orgB))
	})

	t.Run("the orgs whose intermediates do not sign are listed by org id", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)

		page := func(limit int, cursor string) ([]string, string) {
			t.Helper()
			orgIds, next, err := s.ListOrgsWithoutSigningIntermediate(ctx, store.PageRequest{Limit: limit, Cursor: cursor})
			require.NoError(t, err)
			require.NotNil(t, orgIds, "the orgs are a list, also when there are none")
			return orgIds, next
		}
		orgIds, next := page(0, "")
		assert.Empty(t, orgIds)
		assert.Empty(t, next)

		signing := func(orgId string, generation int) *store.TrustAnchor {
			_, anchor := p.newIntermediate(t, orgId, generation)
			require.NoError(t, s.AddSigningIntermediate(ctx, anchor))
			return anchor
		}
		revoke := func(anchor *store.TrustAnchor) {
			done, err := s.RevokeTrustAnchor(ctx, anchor.OrgId, anchor.Id, "compromised", trustDay)
			require.NoError(t, err)
			require.True(t, done)
		}
		// an org with a signing intermediate
		signing(orgA, 1)
		// the signing one was revoked and not replaced; an anchor that the org uploaded
		// does not sign
		revoke(signing(orgB, 1))
		require.NoError(t, s.AddTrustAnchor(ctx, uploadedAnchor(orgB, "Site", pkitest.NewRoot(t, "Site CA"))))
		// an intermediate that was never made the signing one
		p.addIntermediate(t, s, orgC, 1)
		// the org of the rows without a tenant, whose id is the nil UUID
		revoke(signing(store.LegacyOrgId, 1))
		// uploaded anchors only: the org never had an intermediate
		require.NoError(t, s.AddTrustAnchor(ctx, uploadedAnchor(testAssetId(900), "Site", pkitest.NewRoot(t, "Other Site CA"))))
		// a revoked generation that was replaced
		revoke(signing(testAssetId(901), 1))
		signing(testAssetId(901), 2)
		// two revoked generations and none that signs: the org is listed once
		revoke(signing(testAssetId(902), 1))
		revoke(signing(testAssetId(902), 2))

		want := []string{store.LegacyOrgId, testAssetId(902), orgB, orgC}
		slices.Sort(want)
		require.Equal(t, store.LegacyOrgId, want[0])
		orgIds, next = page(0, "")
		assert.Equal(t, want, orgIds)
		assert.Empty(t, next)

		// in pages
		var all []string
		cursor := ""
		for range 4 {
			orgIds, next = page(2, cursor)
			assert.LessOrEqual(t, len(orgIds), 2)
			all = append(all, orgIds...)
			if cursor = next; cursor == "" {
				break
			}
		}
		assert.Equal(t, want, all)
		orgIds, next = page(1, "")
		assert.Equal(t, want[:1], orgIds)
		require.NotEmpty(t, next)
		orgIds, _ = page(1, next)
		assert.Equal(t, want[1:2], orgIds)
		// a page that ends with the last one has no next page
		orgIds, next = page(4, "")
		assert.Len(t, orgIds, 4)
		assert.Empty(t, next)

		// an org leaves the list when it gets an intermediate that signs
		signing(orgB, 2)
		orgIds, _ = page(0, "")
		assert.NotContains(t, orgIds, orgB)
		assert.Len(t, orgIds, 3)

		_, _, err := s.ListOrgsWithoutSigningIntermediate(ctx, store.PageRequest{Cursor: "not a cursor"})
		require.ErrorIs(t, err, store.ErrInvalidCursor)
	})

	t.Run("an anchor is revoked once", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		intermediate := p.addIntermediate(t, s, orgA, 1)
		require.NoError(t, s.SetSigningIntermediate(ctx, orgA, intermediate.Id))
		uploaded := uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA"))
		require.NoError(t, s.AddTrustAnchor(ctx, uploaded))

		_, err := s.RevokeTrustAnchor(ctx, orgA, intermediate.Id, "compromised", time.Time{})
		require.Error(t, err)
		requireTrustError(t, err, "revokedAt")
		_, err = s.RevokeTrustAnchor(ctx, orgA, intermediate.Id, strings.Repeat("x", 256), trustDay)
		require.Error(t, err)
		requireTrustError(t, err, "revocationReason")
		_, err = s.RevokeTrustAnchor(ctx, orgA, testAssetId(404), "compromised", trustDay)
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.RevokeTrustAnchor(ctx, orgA, "not-a-uuid", "compromised", trustDay)
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, intermediate.Id, signingId(t, s, orgA))

		at := time.Date(2026, 12, 2, 10, 0, 0, 987654321, time.FixedZone("CET", 3600))
		done, err := s.RevokeTrustAnchor(ctx, orgA, intermediate.Id, "key compromised", at)
		require.NoError(t, err)
		assert.True(t, done)
		got := getAnchor(t, s, orgA, intermediate.Id)
		require.NotNil(t, got.RevokedAt)
		assert.Equal(t, time.Date(2026, 12, 2, 9, 0, 0, 987654000, time.UTC), *got.RevokedAt)
		require.NotNil(t, got.RevocationReason)
		assert.Equal(t, "key compromised", *got.RevocationReason)
		assert.False(t, got.Signing)
		assert.Empty(t, signingId(t, s, orgA), "a revoked intermediate does not sign")

		// the second time changes nothing
		done, err = s.RevokeTrustAnchor(ctx, orgA, intermediate.Id, "another reason", at.Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, done)
		assert.Equal(t, got, getAnchor(t, s, orgA, intermediate.Id))

		// an uploaded anchor too, here without a reason
		done, err = s.RevokeTrustAnchor(ctx, orgA, uploaded.Id, "", at)
		require.NoError(t, err)
		assert.True(t, done)
		got = getAnchor(t, s, orgA, uploaded.Id)
		require.NotNil(t, got.RevokedAt)
		assert.Nil(t, got.RevocationReason)
	})

	t.Run("the intermediates of every org that an issuing CA signed are listed by id", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		otherRoot := pkitest.NewRoot(t, "Another Root")
		otherIssuing, otherCA := newIssuingCA(t, otherRoot, "other")
		require.NoError(t, s.AddPlatformIssuingCA(ctx, otherCA))
		other := &trustPKI{root: otherRoot, issuing: otherIssuing, ca: otherCA}

		add := func(n int, of *trustPKI, orgId string, generation int) {
			_, anchor := of.newIntermediate(t, orgId, generation)
			anchor.Id = testAssetId(n)
			// not in the order of the ids
			anchor.CreatedAt = trustDay.Add(-time.Duration(n) * time.Hour)
			require.NoError(t, s.AddTrustAnchor(ctx, anchor))
		}
		add(1, p, orgA, 1)
		add(2, other, orgA, 2)
		add(3, p, orgB, 1)
		add(4, p, orgC, 1)
		add(5, p, orgA, 3)
		add(6, other, orgC, 2)
		require.NoError(t, s.AddTrustAnchor(ctx, uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA"))))
		// the revoked ones too
		_, err := s.RevokeTrustAnchor(ctx, orgB, testAssetId(3), "rotated", trustDay)
		require.NoError(t, err)

		page := func(issuingCAId string, limit int, cursor string) ([]string, string) {
			t.Helper()
			anchors, next, err := s.ListTrustAnchorsByIssuingCA(ctx, issuingCAId, store.PageRequest{Limit: limit, Cursor: cursor})
			require.NoError(t, err)
			require.NotNil(t, anchors)
			return anchorIds(anchors), next
		}

		ids, next := page(p.ca.Id, 0, "")
		assert.Equal(t, []string{testAssetId(1), testAssetId(3), testAssetId(4), testAssetId(5)}, ids)
		assert.Empty(t, next)
		ids, next = page(strings.ToUpper(otherCA.Id), 0, "")
		assert.Equal(t, []string{testAssetId(2), testAssetId(6)}, ids)
		assert.Empty(t, next)

		// in pages
		ids, next = page(p.ca.Id, 3, "")
		assert.Equal(t, []string{testAssetId(1), testAssetId(3), testAssetId(4)}, ids)
		require.NotEmpty(t, next)
		ids, next = page(p.ca.Id, 3, next)
		assert.Equal(t, []string{testAssetId(5)}, ids)
		assert.Empty(t, next)
		// a page that ends with the last one has no next page
		ids, next = page(p.ca.Id, 4, "")
		assert.Len(t, ids, 4)
		assert.Empty(t, next)

		// an issuing CA without intermediates, and what is none
		for _, id := range []string{testAssetId(404), "not-a-uuid"} {
			ids, next = page(id, 0, "")
			assert.Empty(t, ids)
			assert.Empty(t, next)
		}
		_, _, err = s.ListTrustAnchorsByIssuingCA(ctx, p.ca.Id, store.PageRequest{Cursor: "not a cursor"})
		require.ErrorIs(t, err, store.ErrInvalidCursor)
	})

	t.Run("the signing intermediates that expire before a time are listed, the first to expire first", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		from := trustDay.AddDate(0, -1, 0)
		expiry := func(days int) time.Time { return trustDay.AddDate(0, 0, days) }
		add := func(n int, orgId string, generation int, notAfter time.Time, signing bool) {
			_, anchor := p.newIntermediate(t, orgId, generation, pkitest.Validity(from, notAfter))
			anchor.Id = testAssetId(n)
			require.NoError(t, s.AddTrustAnchor(ctx, anchor))
			if signing {
				require.NoError(t, s.SetSigningIntermediate(ctx, orgId, anchor.Id))
			}
		}
		// an older generation that does not sign any more, and expires first
		add(1, orgA, 1, expiry(1), false)
		add(2, orgA, 2, expiry(30), true)
		add(3, orgB, 1, expiry(10), true)
		// two of one time: by id
		add(5, orgC, 1, expiry(20), true)
		add(4, testAssetId(900), 1, expiry(20), true)
		add(6, testAssetId(901), 1, expiry(40), true)
		// a signing one that was revoked does not sign
		add(7, testAssetId(902), 1, expiry(5), true)
		_, err := s.RevokeTrustAnchor(ctx, testAssetId(902), testAssetId(7), "compromised", trustDay)
		require.NoError(t, err)
		require.NoError(t, s.AddTrustAnchor(ctx, uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA", pkitest.Validity(from, expiry(2))))))

		page := func(before time.Time, limit int, cursor string) ([]string, string) {
			t.Helper()
			anchors, next, err := s.ListSigningIntermediatesExpiringBefore(ctx, before, store.PageRequest{Limit: limit, Cursor: cursor})
			require.NoError(t, err)
			require.NotNil(t, anchors)
			for _, anchor := range anchors {
				assert.True(t, anchor.Signing)
				assert.True(t, anchor.NotAfter.Before(before))
			}
			return anchorIds(anchors), next
		}

		ids, next := page(expiry(31), 0, "")
		assert.Equal(t, []string{testAssetId(3), testAssetId(4), testAssetId(5), testAssetId(2)}, ids)
		assert.Empty(t, next)
		// one that ends at the time does not end before it
		ids, _ = page(expiry(30), 0, "")
		assert.Equal(t, []string{testAssetId(3), testAssetId(4), testAssetId(5)}, ids)
		ids, _ = page(expiry(10), 0, "")
		assert.Empty(t, ids)

		// in pages, also through the two of one time
		var all []string
		cursor := ""
		for range 4 {
			ids, next = page(expiry(31), 2, cursor)
			all = append(all, ids...)
			if cursor = next; cursor == "" {
				break
			}
		}
		assert.Equal(t, []string{testAssetId(3), testAssetId(4), testAssetId(5), testAssetId(2)}, all)
		ids, next = page(expiry(31), 1, "")
		assert.Equal(t, []string{testAssetId(3)}, ids)
		ids, next = page(expiry(31), 1, next)
		assert.Equal(t, []string{testAssetId(4)}, ids)
		ids, _ = page(expiry(31), 1, next)
		assert.Equal(t, []string{testAssetId(5)}, ids)

		_, _, err = s.ListSigningIntermediatesExpiringBefore(ctx, time.Time{}, store.PageRequest{})
		require.Error(t, err)
		_, _, err = s.ListSigningIntermediatesExpiringBefore(ctx, expiry(31), store.PageRequest{Cursor: "not a cursor"})
		require.ErrorIs(t, err, store.ErrInvalidCursor)
	})

	t.Run("the tenant CA lock runs the function and returns what it returns", func(t *testing.T) {
		s := newStore(t)
		lockCtx, cancel := context.WithTimeout(ctx, trustLockTimeout)
		defer cancel()

		ran := 0
		require.NoError(t, s.WithTenantCALock(lockCtx, strings.ToUpper(orgA), func(ctx context.Context) error {
			ran++
			// the store is used as always under the lock
			_, err := s.GetSigningIntermediate(ctx, orgA)
			return err
		}))
		assert.Equal(t, 1, ran)

		errStop := errors.New("stop")
		err := s.WithTenantCALock(lockCtx, orgA, func(context.Context) error { return errStop })
		assert.Equal(t, errStop, err, "the error of the function as it is")

		// what is no org, and no function
		called := func(context.Context) error { ran++; return nil }
		require.Error(t, s.WithTenantCALock(lockCtx, "not-a-uuid", called))
		require.Error(t, s.WithTenantCALock(lockCtx, "", called))
		require.Error(t, s.WithTenantCALock(lockCtx, orgA, nil))
		assert.Equal(t, 1, ran)
	})

	t.Run("the callers of an org run one after the other under the tenant CA lock", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		lockCtx, cancel := context.WithTimeout(ctx, trustLockTimeout)
		defer cancel()

		// Every caller does what the code that gives an org its first intermediate does:
		// look whether the org has a signing intermediate, and make one when it has
		// none. Under the lock one of them makes it and the others find it.
		const callers = 8
		candidates := make([]*store.TrustAnchor, callers)
		for i := range candidates {
			_, candidates[i] = p.newIntermediate(t, orgA, 1)
			keyRef := fmt.Sprintf("vault-transit://transit/tenant-candidate-%d?version=1", i)
			candidates[i].KeyRef = &keyRef
		}

		var inside, mostInside, created atomic.Int32
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = s.WithTenantCALock(lockCtx, orgA, func(ctx context.Context) error {
					now := inside.Add(1)
					defer inside.Add(-1)
					for {
						most := mostInside.Load()
						if now <= most || mostInside.CompareAndSwap(most, now) {
							break
						}
					}
					signing, err := s.GetSigningIntermediate(ctx, orgA)
					if err != nil || signing != nil {
						return err
					}
					// the time that making a key takes
					time.Sleep(5 * time.Millisecond)
					if err := s.AddTrustAnchor(ctx, candidates[i]); err != nil {
						return err
					}
					created.Add(1)
					return s.SetSigningIntermediate(ctx, orgA, candidates[i].Id)
				})
			}()
		}
		wg.Wait()

		for i, err := range errs {
			assert.NoError(t, err, "caller %d", i)
		}
		assert.EqualValues(t, 1, mostInside.Load(), "callers inside the lock at the same time")
		assert.EqualValues(t, 1, created.Load())
		anchors := listAnchors(t, s, orgA)
		require.Len(t, anchors, 1)
		assert.Equal(t, anchors[0].Id, signingId(t, s, orgA))
	})

	t.Run("the callers of different orgs do not wait for each other's tenant CA lock", func(t *testing.T) {
		s := newStore(t)
		lockCtx, cancel := context.WithTimeout(ctx, trustLockTimeout)
		defer cancel()

		ran := false
		require.NoError(t, s.WithTenantCALock(lockCtx, orgA, func(context.Context) error {
			// a caller of its own: its context is not the one of the function
			return s.WithTenantCALock(lockCtx, orgB, func(context.Context) error {
				ran = true
				return nil
			})
		}))
		assert.True(t, ran)
	})

	t.Run("a caller that waits for the tenant CA lock gives up when its context ends", func(t *testing.T) {
		s := newStore(t)
		lockCtx, cancel := context.WithTimeout(ctx, trustLockTimeout)
		defer cancel()

		held := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		letGo := func() { releaseOnce.Do(func() { close(release) }) }
		defer letGo()
		holder := make(chan error, 1)
		go func() {
			holder <- s.WithTenantCALock(lockCtx, orgA, func(context.Context) error {
				close(held)
				<-release
				return nil
			})
		}()
		select {
		case <-held:
		case err := <-holder:
			require.Failf(t, "the first caller did not get the lock", "it returned %v", err)
		}

		ran := false
		fn := func(context.Context) error { ran = true; return nil }
		waitCtx, stopWaiting := context.WithTimeout(ctx, 200*time.Millisecond)
		defer stopWaiting()
		require.ErrorIs(t, s.WithTenantCALock(waitCtx, orgA, fn), context.DeadlineExceeded)
		cancelled, cancelNow := context.WithCancel(ctx)
		cancelNow()
		require.ErrorIs(t, s.WithTenantCALock(cancelled, orgA, fn), context.Canceled)
		assert.False(t, ran, "the function of a caller that gave up")

		// the lock of another org is free all the while
		require.NoError(t, s.WithTenantCALock(lockCtx, orgB, func(context.Context) error { return nil }))

		letGo()
		require.NoError(t, <-holder)
		// and the callers that gave up hold nothing
		require.NoError(t, s.WithTenantCALock(lockCtx, orgA, fn))
		assert.True(t, ran)
	})

	t.Run("the tenant CA lock is given back when the function fails or panics", func(t *testing.T) {
		s := newStore(t)
		lockCtx, cancel := context.WithTimeout(ctx, trustLockTimeout)
		defer cancel()

		require.Error(t, s.WithTenantCALock(lockCtx, orgA, func(context.Context) error { return errors.New("failed") }))
		require.NoError(t, s.WithTenantCALock(lockCtx, orgA, func(context.Context) error { return nil }))

		require.PanicsWithValue(t, "the function panics", func() {
			_ = s.WithTenantCALock(lockCtx, orgA, func(context.Context) error { panic("the function panics") })
		})
		require.NoError(t, s.WithTenantCALock(lockCtx, orgA, func(context.Context) error { return nil }))

		// a function whose context ended while it ran
		runCtx, stop := context.WithCancel(lockCtx)
		err := s.WithTenantCALock(runCtx, orgA, func(ctx context.Context) error {
			stop()
			return ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		require.NoError(t, s.WithTenantCALock(lockCtx, orgA, func(context.Context) error { return nil }))
	})

	t.Run("a call inside the tenant CA lock joins the lock of its org and gets no other", func(t *testing.T) {
		s := newStore(t)
		lockCtx, cancel := context.WithTimeout(ctx, trustLockTimeout)
		defer cancel()

		joined, other := false, false
		require.NoError(t, s.WithTenantCALock(lockCtx, orgA, func(ctx context.Context) error {
			if err := s.WithTenantCALock(ctx, orgA, func(context.Context) error { joined = true; return nil }); err != nil {
				return err
			}
			// also inside a transaction that the function runs
			if err := s.RunInTx(ctx, func(ctx context.Context) error {
				return s.WithTenantCALock(ctx, strings.ToUpper(orgA), func(context.Context) error { return nil })
			}); err != nil {
				return err
			}
			err := s.WithTenantCALock(ctx, orgB, func(context.Context) error { other = true; return nil })
			assert.ErrorIs(t, err, store.ErrInvalidState)
			return nil
		}))
		assert.True(t, joined)
		assert.False(t, other)
		// the lock was given back once, by the caller that took it
		require.NoError(t, s.WithTenantCALock(lockCtx, orgA, func(context.Context) error { return nil }))
	})

	t.Run("the tenant CA lock is not taken inside a transaction", func(t *testing.T) {
		s := newStore(t)
		lockCtx, cancel := context.WithTimeout(ctx, trustLockTimeout)
		defer cancel()

		ran := false
		require.NoError(t, s.RunInTx(lockCtx, func(ctx context.Context) error {
			err := s.WithTenantCALock(ctx, orgA, func(context.Context) error { ran = true; return nil })
			assert.ErrorIs(t, err, store.ErrInvalidState)
			return nil
		}))
		assert.False(t, ran)
	})

	t.Run("an issued certificate is recorded for its org", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		issuer := p.addIntermediate(t, s, orgA, 1)

		cert := issuedCertificate(issuer, "1a2b3c", "k7f2.CS001", time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600)))
		cert.OrgId = strings.ToUpper(orgA)
		cert.NotBefore = time.Date(2026, 12, 1, 1, 0, 0, 0, time.FixedZone("CET", 3600))
		require.NoError(t, s.RecordIssuedCertificate(ctx, cert))

		want := &store.IssuedCertificate{
			OrgId:                   orgA,
			SerialNumber:            "1a2b3c",
			IssuerFingerprintSHA256: issuer.FingerprintSHA256,
			StationKey:              "k7f2.CS001",
			FingerprintSHA256:       testFingerprint(orgA + "/1a2b3c"),
			NotBefore:               trustDay,
			NotAfter:                trustDay.AddDate(1, 0, 0),
			CreatedAt:               time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC),
		}
		assert.Equal(t, want, cert)
		got, err := s.GetIssuedCertificate(ctx, orgA, "1a2b3c")
		require.NoError(t, err)
		assert.Equal(t, want, got)

		// the store's own time when none is given
		next := issuedCertificate(issuer, "1a2b3d", "k7f2.CS001", time.Time{})
		require.NoError(t, s.RecordIssuedCertificate(ctx, next))
		assert.False(t, next.CreatedAt.IsZero())
		assert.Equal(t, next.CreatedAt, store.TrustTimestamp(next.CreatedAt))

		// not of another org, and not by a serial number in another form
		got, err = s.GetIssuedCertificate(ctx, orgB, "1a2b3c")
		require.NoError(t, err)
		assert.Nil(t, got)
		for _, serial := range []string{"1A2B3C", "01a2b3c", "0x1a2b3c", "", "1a2b3c\x00", "ffff"} {
			got, err = s.GetIssuedCertificate(ctx, orgA, serial)
			require.NoError(t, err, "%q", serial)
			assert.Nil(t, got, "%q", serial)
		}
		_, err = s.GetIssuedCertificate(ctx, "not-a-uuid", "1a2b3c")
		require.Error(t, err)
	})

	t.Run("an issued certificate that is not right is not recorded", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		issuer := p.addIntermediate(t, s, orgA, 1)
		otherIssuer := p.addIntermediate(t, s, orgB, 1)
		revokedIssuer := p.addIntermediate(t, s, orgA, 2)
		_, err := s.RevokeTrustAnchor(ctx, orgA, revokedIssuer.Id, "compromised", trustDay)
		require.NoError(t, err)
		uploaded := uploadedAnchor(orgA, "Site", pkitest.NewRoot(t, "Site CA"))
		require.NoError(t, s.AddTrustAnchor(ctx, uploaded))
		require.NoError(t, s.RecordIssuedCertificate(ctx, issuedCertificate(issuer, "1a", "k7f2.CS001", trustDay)))

		revokedAt := trustDay
		text := "x"
		for name, tc := range map[string]struct {
			change func(cert *store.IssuedCertificate)
			field  string
		}{
			"no org":                         {func(c *store.IssuedCertificate) { c.OrgId = "" }, "orgId"},
			"no serial number":               {func(c *store.IssuedCertificate) { c.SerialNumber = "" }, "serialNumber"},
			"a serial number in capitals":    {func(c *store.IssuedCertificate) { c.SerialNumber = "2B" }, "serialNumber"},
			"a serial number with a zero":    {func(c *store.IssuedCertificate) { c.SerialNumber = "02b" }, "serialNumber"},
			"a serial number that is zero":   {func(c *store.IssuedCertificate) { c.SerialNumber = "0" }, "serialNumber"},
			"a serial number of 21 octets":   {func(c *store.IssuedCertificate) { c.SerialNumber = strings.Repeat("f", 41) }, "serialNumber"},
			"an issuer that is no SHA-256":   {func(c *store.IssuedCertificate) { c.IssuerFingerprintSHA256 = "abc" }, "issuerFingerprintSha256"},
			"a fingerprint in capitals":      {func(c *store.IssuedCertificate) { c.FingerprintSHA256 = strings.Repeat("A", 64) }, "fingerprintSha256"},
			"a fingerprint with colons":      {func(c *store.IssuedCertificate) { c.FingerprintSHA256 = strings.Repeat("ab:", 21) + "a" }, "fingerprintSha256"},
			"no station":                     {func(c *store.IssuedCertificate) { c.StationKey = "" }, "stationKey"},
			"a station key that is too long": {func(c *store.IssuedCertificate) { c.StationKey = strings.Repeat("x", 81) }, "stationKey"},
			"no start of the validity":       {func(c *store.IssuedCertificate) { c.NotBefore = time.Time{} }, "notBefore"},
			"no end of the validity":         {func(c *store.IssuedCertificate) { c.NotAfter = time.Time{} }, "notAfter"},
			"a validity that ends before it starts": {func(c *store.IssuedCertificate) {
				c.NotAfter = c.NotBefore.Add(-time.Second)
			}, "notAfter"},
			"revoked":                  {func(c *store.IssuedCertificate) { c.RevokedAt = &revokedAt }, "revokedAt"},
			"a reason of a revocation": {func(c *store.IssuedCertificate) { c.RevocationReason = &text }, "revocationReason"},
			"someone who revoked":      {func(c *store.IssuedCertificate) { c.RevokedBy = &text }, "revokedBy"},
		} {
			cert := issuedCertificate(issuer, "2b", "k7f2.CS001", trustDay)
			tc.change(cert)
			err := s.RecordIssuedCertificate(ctx, cert)
			require.Error(t, err, name)
			requireTrustError(t, err, tc.field)
		}

		// the issuer is an intermediate of the org that is not revoked
		unknown := issuedCertificate(issuer, "2b", "k7f2.CS001", trustDay)
		unknown.IssuerFingerprintSHA256 = testFingerprint("no anchor")
		require.ErrorIs(t, s.RecordIssuedCertificate(ctx, unknown), store.ErrNotFound)
		ofAnotherOrg := issuedCertificate(issuer, "2b", "k7f2.CS001", trustDay)
		ofAnotherOrg.IssuerFingerprintSHA256 = otherIssuer.FingerprintSHA256
		require.ErrorIs(t, s.RecordIssuedCertificate(ctx, ofAnotherOrg), store.ErrNotFound)
		require.ErrorIs(t, s.RecordIssuedCertificate(ctx, issuedCertificate(uploaded, "2b", "k7f2.CS001", trustDay)), store.ErrInvalidState)
		require.ErrorIs(t, s.RecordIssuedCertificate(ctx, issuedCertificate(revokedIssuer, "2b", "k7f2.CS001", trustDay)), store.ErrInvalidState)

		// a serial number once per org
		require.ErrorIs(t, s.RecordIssuedCertificate(ctx, issuedCertificate(issuer, "1a", "k7f2.CS002", trustDay)), store.ErrAlreadyExists)
		require.NoError(t, s.RecordIssuedCertificate(ctx, issuedCertificate(otherIssuer, "1a", "k7f2.CS001", trustDay)))

		certs, next, err := s.ListIssuedCertificates(ctx, orgA, "", store.PageRequest{})
		require.NoError(t, err)
		assert.Equal(t, []string{"1a"}, serialNumbers(certs))
		assert.Empty(t, next)
		got, err := s.GetIssuedCertificate(ctx, orgA, "1a")
		require.NoError(t, err)
		assert.Equal(t, "k7f2.CS001", got.StationKey, "the certificate that was there stays as it was")
	})

	t.Run("the issued certificates of an org are listed, the newest first", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		issuer := p.addIntermediate(t, s, orgA, 1)
		otherIssuer := p.addIntermediate(t, s, orgB, 1)
		record := func(issuer *store.TrustAnchor, serial, stationKey string, hour int) {
			require.NoError(t, s.RecordIssuedCertificate(ctx, issuedCertificate(issuer, serial, stationKey, trustDay.Add(time.Duration(hour)*time.Hour))))
		}
		record(issuer, "a1", "k7f2.CS001", 1)
		record(issuer, "b2", "k7f2.CS002", 2)
		record(issuer, "c3", "k7f2.CS001", 3)
		// three of one time: by serial number, the last first, compared as text
		record(issuer, "d4", "k7f2.CS001", 4)
		record(issuer, "100", "k7f2.CS002", 4)
		record(issuer, "f", "k7f2.CS001", 4)
		record(issuer, "e5", "k7f2.CS003", 5)
		record(otherIssuer, "a1", "k7f2.CS001", 9)
		record(otherIssuer, "ff", "k7f2.CS009", 9)

		page := func(orgId, stationKey string, limit int, cursor string) ([]string, string) {
			t.Helper()
			certs, next, err := s.ListIssuedCertificates(ctx, orgId, stationKey, store.PageRequest{Limit: limit, Cursor: cursor})
			require.NoError(t, err)
			require.NotNil(t, certs)
			for _, cert := range certs {
				assert.Equal(t, orgId, cert.OrgId)
			}
			return serialNumbers(certs), next
		}

		serials, next := page(orgA, "", 0, "")
		assert.Equal(t, []string{"e5", "f", "d4", "100", "c3", "b2", "a1"}, serials)
		assert.Empty(t, next)
		serials, _ = page(orgB, "", 0, "")
		assert.Equal(t, []string{"ff", "a1"}, serials)

		// of one station
		serials, next = page(orgA, "k7f2.CS001", 0, "")
		assert.Equal(t, []string{"f", "d4", "c3", "a1"}, serials)
		assert.Empty(t, next)
		serials, _ = page(orgA, "k7f2.CS009", 0, "")
		assert.Empty(t, serials, "the station of another org")
		serials, _ = page(orgA, "k7f2.CS00\x00", 0, "")
		assert.Empty(t, serials)
		serials, _ = page(orgC, "", 0, "")
		assert.Empty(t, serials)

		// in pages, also through the three of one time
		collect := func(stationKey string, limit int) []string {
			t.Helper()
			var all []string
			cursor := ""
			for range 10 {
				serials, next := page(orgA, stationKey, limit, cursor)
				assert.LessOrEqual(t, len(serials), limit)
				all = append(all, serials...)
				if cursor = next; cursor == "" {
					return all
				}
			}
			require.Fail(t, "the pages do not end")
			return nil
		}
		assert.Equal(t, []string{"e5", "f", "d4", "100", "c3", "b2", "a1"}, collect("", 2))
		assert.Equal(t, []string{"e5", "f", "d4", "100", "c3", "b2", "a1"}, collect("", 3))
		assert.Equal(t, []string{"f", "d4", "c3", "a1"}, collect("k7f2.CS001", 1))
		// a page that ends with the last one has no next page
		serials, next = page(orgA, "", 7, "")
		assert.Len(t, serials, 7)
		assert.Empty(t, next)

		_, _, err := s.ListIssuedCertificates(ctx, orgA, "", store.PageRequest{Cursor: "not a cursor"})
		require.ErrorIs(t, err, store.ErrInvalidCursor)
		_, _, err = s.ListIssuedCertificates(ctx, "not-a-uuid", "", store.PageRequest{})
		require.Error(t, err)
	})

	t.Run("an issued certificate is revoked once", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		issuer := p.addIntermediate(t, s, orgA, 1)
		otherIssuer := p.addIntermediate(t, s, orgB, 1)
		require.NoError(t, s.RecordIssuedCertificate(ctx, issuedCertificate(issuer, "1a", "k7f2.CS001", trustDay)))
		require.NoError(t, s.RecordIssuedCertificate(ctx, issuedCertificate(issuer, "2b", "k7f2.CS001", trustDay)))
		require.NoError(t, s.RecordIssuedCertificate(ctx, issuedCertificate(otherIssuer, "1a", "k7f2.CS001", trustDay)))
		get := func(orgId, serial string) *store.IssuedCertificate {
			t.Helper()
			cert, err := s.GetIssuedCertificate(ctx, orgId, serial)
			require.NoError(t, err)
			require.NotNil(t, cert)
			return cert
		}

		_, err := s.RevokeIssuedCertificate(ctx, orgA, "1a", "stolen", "user:42", time.Time{})
		require.Error(t, err)
		requireTrustError(t, err, "revokedAt")
		_, err = s.RevokeIssuedCertificate(ctx, orgA, "1a", strings.Repeat("x", 256), "user:42", trustDay)
		require.Error(t, err)
		requireTrustError(t, err, "revocationReason")
		_, err = s.RevokeIssuedCertificate(ctx, orgA, "1a", "stolen", "user\x00", trustDay)
		require.Error(t, err)
		requireTrustError(t, err, "revokedBy")
		for _, serial := range []string{"3c", "1A", "", "1a\x00"} {
			_, err = s.RevokeIssuedCertificate(ctx, orgA, serial, "stolen", "user:42", trustDay)
			require.ErrorIs(t, err, store.ErrNotFound, "%q", serial)
		}
		_, err = s.RevokeIssuedCertificate(ctx, orgC, "1a", "stolen", "user:42", trustDay)
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Nil(t, get(orgA, "1a").RevokedAt)

		at := time.Date(2026, 12, 2, 10, 0, 0, 987654321, time.FixedZone("CET", 3600))
		done, err := s.RevokeIssuedCertificate(ctx, orgA, "1a", "station stolen", "user:42", at)
		require.NoError(t, err)
		assert.True(t, done)
		got := get(orgA, "1a")
		require.NotNil(t, got.RevokedAt)
		assert.Equal(t, time.Date(2026, 12, 2, 9, 0, 0, 987654000, time.UTC), *got.RevokedAt)
		require.NotNil(t, got.RevocationReason)
		assert.Equal(t, "station stolen", *got.RevocationReason)
		require.NotNil(t, got.RevokedBy)
		assert.Equal(t, "user:42", *got.RevokedBy)

		// the second time changes nothing
		done, err = s.RevokeIssuedCertificate(ctx, orgA, "1a", "another reason", "user:43", at.Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, done)
		assert.Equal(t, got, get(orgA, "1a"))

		// the certificate of the serial number of another org is not revoked with it
		assert.Nil(t, get(orgB, "1a").RevokedAt)
		assert.Nil(t, get(orgA, "2b").RevokedAt)

		// without a reason and without a name
		done, err = s.RevokeIssuedCertificate(ctx, orgA, "2b", "", "", at)
		require.NoError(t, err)
		assert.True(t, done)
		got = get(orgA, "2b")
		assert.NotNil(t, got.RevokedAt)
		assert.Nil(t, got.RevocationReason)
		assert.Nil(t, got.RevokedBy)
	})

	t.Run("the revoked certificates of an org that are still valid are listed by serial number", func(t *testing.T) {
		s := newStore(t)
		p := newTrustPKI(t, s)
		issuer := p.addIntermediate(t, s, orgA, 1)
		otherIssuer := p.addIntermediate(t, s, orgB, 1)
		now := trustDay.AddDate(0, 6, 0)
		record := func(issuer *store.TrustAnchor, serial string, notAfter time.Time, revoked bool) {
			cert := issuedCertificate(issuer, serial, "k7f2.CS001", trustDay)
			cert.NotAfter = notAfter
			require.NoError(t, s.RecordIssuedCertificate(ctx, cert))
			if revoked {
				done, err := s.RevokeIssuedCertificate(ctx, issuer.OrgId, serial, "compromised", "system:test", trustDay.Add(time.Hour))
				require.NoError(t, err)
				require.True(t, done)
			}
		}
		record(issuer, "b2", now.Add(time.Hour), true)
		record(issuer, "a1", now.AddDate(1, 0, 0), true)
		// compared as text: "100" before "a1"
		record(issuer, "100", now.AddDate(1, 0, 0), true)
		// valid up to and including the end of its validity
		record(issuer, "c3", now, true)
		record(issuer, "d4", now.Add(-time.Microsecond), true)
		record(issuer, "e5", now.AddDate(1, 0, 0), false)
		record(otherIssuer, "f6", now.AddDate(1, 0, 0), true)

		certs, err := s.ListRevokedCertificates(ctx, orgA, now)
		require.NoError(t, err)
		assert.Equal(t, []string{"100", "a1", "b2", "c3"}, serialNumbers(certs))
		for _, cert := range certs {
			assert.Equal(t, orgA, cert.OrgId)
			assert.NotNil(t, cert.RevokedAt)
		}
		certs, err = s.ListRevokedCertificates(ctx, orgB, now)
		require.NoError(t, err)
		assert.Equal(t, []string{"f6"}, serialNumbers(certs))
		certs, err = s.ListRevokedCertificates(ctx, orgC, now)
		require.NoError(t, err)
		assert.NotNil(t, certs)
		assert.Empty(t, certs)
		// later, fewer of them are still valid
		certs, err = s.ListRevokedCertificates(ctx, orgA, now.Add(2*time.Hour))
		require.NoError(t, err)
		assert.Equal(t, []string{"100", "a1"}, serialNumbers(certs))

		_, err = s.ListRevokedCertificates(ctx, orgA, time.Time{})
		require.Error(t, err)
		_, err = s.ListRevokedCertificates(ctx, "not-a-uuid", now)
		require.Error(t, err)
	})
}
