// SPDX-License-Identifier: Apache-2.0

package inmemory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestTrustStore(t *testing.T) {
	storetest.TestTrustStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

// trustFixture stores an issuing CA, an intermediate of the org that signs, and the entry
// of a certificate that the intermediate issued.
func trustFixture(t *testing.T, s *inmemory.Store) (*store.PlatformIssuingCA, *store.TrustAnchor, *store.IssuedCertificate) {
	t.Helper()
	ctx := context.Background()
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")
	ca := &store.PlatformIssuingCA{
		CertificatePem:     issuing.Pem,
		RootCertificatePem: root.Pem,
		KeyRef:             "file:///var/lib/keys/station-issuing.pem",
	}
	require.NoError(t, s.AddPlatformIssuingCA(ctx, ca))

	keyRef := "file:///var/lib/keys/tenant-g1.pem"
	anchor := &store.TrustAnchor{
		OrgId:          messageLogOrg,
		Kind:           store.TrustAnchorPlatformIntermediate,
		CertificatePem: issuing.NewCA(t, "Tenant CA").Pem,
		KeyRef:         &keyRef,
		IssuingCAId:    &ca.Id,
		Generation:     1,
	}
	require.NoError(t, s.AddTrustAnchor(ctx, anchor))
	require.NoError(t, s.SetSigningIntermediate(ctx, messageLogOrg, anchor.Id))

	cert := &store.IssuedCertificate{
		OrgId:                   messageLogOrg,
		SerialNumber:            "1a",
		IssuerFingerprintSHA256: anchor.FingerprintSHA256,
		StationKey:              "cs001",
		FingerprintSHA256:       anchor.FingerprintSHA256,
		NotBefore:               time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:                time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	require.NoError(t, s.RecordIssuedCertificate(ctx, cert))
	return ca, anchor, cert
}

// A record without a time of its own gets the time of the clock of the store, to the
// microsecond.
func TestTrustRecordsGetTheTimeOfTheStore(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 123456789, time.UTC)
	s := inmemory.NewStore(clocktesting.NewFakePassiveClock(now))
	ca, anchor, cert := trustFixture(t, s)

	want := time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC)
	assert.Equal(t, want, ca.CreatedAt)
	assert.Equal(t, want, anchor.CreatedAt)
	assert.Equal(t, want, cert.CreatedAt)
}

// What the trust store returns is a copy, and so is what it keeps of what it is given:
// changing either does not change the store.
func TestTrustRecordsAreReadAsCopies(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})
	ca, anchor, cert := trustFixture(t, s)
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	done, err := s.RevokeIssuedCertificate(ctx, messageLogOrg, cert.SerialNumber, "stolen", "user:42", at)
	require.NoError(t, err)
	require.True(t, done)

	changed := "changed"
	later := at.Add(time.Hour)

	// what was given to the store, and written back by it
	ca.KeyRef, ca.Active, ca.RevokedAt = changed, true, &later
	*anchor.KeyRef, *anchor.IssuingCAId, anchor.Signing, anchor.RevokedAt = changed, changed, false, &later
	cert.StationKey = changed

	gotCA, err := s.GetPlatformIssuingCA(ctx, ca.Id)
	require.NoError(t, err)
	assert.Equal(t, "file:///var/lib/keys/station-issuing.pem", gotCA.KeyRef)
	assert.False(t, gotCA.Active)
	assert.Nil(t, gotCA.RevokedAt)
	gotAnchor, err := s.GetTrustAnchor(ctx, messageLogOrg, anchor.Id)
	require.NoError(t, err)
	assert.Equal(t, "file:///var/lib/keys/tenant-g1.pem", *gotAnchor.KeyRef)
	assert.Equal(t, ca.Id, *gotAnchor.IssuingCAId)
	assert.True(t, gotAnchor.Signing)
	assert.Nil(t, gotAnchor.RevokedAt)
	gotCert, err := s.GetIssuedCertificate(ctx, messageLogOrg, "1a")
	require.NoError(t, err)
	assert.Equal(t, "cs001", gotCert.StationKey)

	// what the store returned
	*gotAnchor.KeyRef, gotAnchor.Signing = changed, false
	*gotCert.RevokedAt, *gotCert.RevocationReason, *gotCert.RevokedBy = later, changed, changed
	anchors, err := s.ListTrustAnchors(ctx, messageLogOrg)
	require.NoError(t, err)
	require.Len(t, anchors, 1)
	assert.Equal(t, "file:///var/lib/keys/tenant-g1.pem", *anchors[0].KeyRef)
	assert.True(t, anchors[0].Signing)
	revoked, err := s.ListRevokedCertificates(ctx, messageLogOrg, at)
	require.NoError(t, err)
	require.Len(t, revoked, 1)
	assert.Equal(t, at, *revoked[0].RevokedAt)
	assert.Equal(t, "stolen", *revoked[0].RevocationReason)
	assert.Equal(t, "user:42", *revoked[0].RevokedBy)
}

// Like most of the in-memory store, the trust store is not part of a transaction.
func TestTrustRecordsStayWhenTheirTransactionFails(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})

	errStop := errors.New("stop")
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, s.AddTrustAnchor(ctx, &store.TrustAnchor{
			OrgId:          messageLogOrg,
			Kind:           store.TrustAnchorUploaded,
			CertificatePem: pkitest.NewRoot(t, "Site CA").Pem,
		}))
		return errStop
	})
	require.ErrorIs(t, err, errStop)

	anchors, err := s.ListTrustAnchors(ctx, messageLogOrg)
	require.NoError(t, err)
	assert.Len(t, anchors, 1)
}

// The lock of a store is its own: a context that holds the lock of one store holds none
// of another.
func TestTenantCALockIsOfOneStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	first := inmemory.NewStore(clock.RealClock{})
	second := inmemory.NewStore(clock.RealClock{})
	const otherOrg = "0193b2c4-0000-7000-8000-0000000000b2"

	ran := false
	require.NoError(t, first.WithTenantCALock(ctx, messageLogOrg, func(ctx context.Context) error {
		return second.WithTenantCALock(ctx, otherOrg, func(context.Context) error {
			ran = true
			return nil
		})
	}))
	assert.True(t, ran)
}
