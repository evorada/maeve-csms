// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"crypto/x509"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
)

// tenantCATestTrust is the trust store of a test, which can fail after it stored an
// intermediate.
type tenantCATestTrust struct {
	store.TrustStore
	// failAfterAdd is the error of AddSigningIntermediate after the intermediate was
	// written, when it is not nil.
	failAfterAdd error
}

func (s *tenantCATestTrust) AddSigningIntermediate(ctx context.Context, anchor *store.TrustAnchor) error {
	if err := s.TrustStore.AddSigningIntermediate(ctx, anchor); err != nil {
		return err
	}
	return s.failAfterAdd
}

// newTenantCAProvisioner returns what creates the CAs of the tenants on an instance of
// the store, with the keys in the directory.
func newTenantCAProvisioner(s *postgres.Store, trust store.TrustStore, keyDir string) *pki.TenantCAProvisioner {
	return &pki.TenantCAProvisioner{
		Trust:   trust,
		Tenants: s,
		Keys:    &pki.FileKeyManager{Dir: keyDir},
		Tx:      s,
		Events:  &events.OutboxEmitter{Store: s, Product: events.Product},
		Clock:   clock.RealClock{},
		Config: pki.CAConfig{
			TenantKeyPrefix:      "station-tenant-",
			IntermediateValidity: 43800 * time.Hour,
			RotateBefore:         4380 * time.Hour,
		},
	}
}

// addTenantCATestIssuingCA stores and activates an issuing CA whose key is a file in the
// directory.
func addTenantCATestIssuingCA(t *testing.T, s store.Engine, keyDir string) *store.PlatformIssuingCA {
	t.Helper()
	ctx := context.Background()
	keys := &pki.FileKeyManager{Dir: keyDir}
	keyRef, err := keys.CreateSigningKey(ctx, "station-issuing-g1")
	require.NoError(t, err)
	signer, err := keys.Signer(ctx, keyRef)
	require.NoError(t, err)
	now := time.Now()
	root := pkitest.NewRoot(t, "Station Root", pkitest.Validity(now.AddDate(-1, 0, 0), now.AddDate(20, 0, 0)))
	cert := root.NewCAFor(t, "Station Issuing CA G1", signer.Public(), pkitest.Validity(now.AddDate(0, -1, 0), now.AddDate(10, 0, 0)),
		pkitest.Template(func(template *x509.Certificate) { template.MaxPathLen = 1 }))
	ca := &store.PlatformIssuingCA{CertificatePem: cert.Pem, RootCertificatePem: root.Pem, KeyRef: keyRef}
	require.NoError(t, s.AddPlatformIssuingCA(ctx, ca))
	require.NoError(t, s.SetActivePlatformIssuingCA(ctx, ca.Id))
	return ca
}

// tenantCAEvents returns how many events about a new CA of the org are in the outbox.
func tenantCAEvents(t *testing.T, orgId string) int {
	t.Helper()
	var count int
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE org_id = $1 AND type LIKE '%pki.intermediate_rotated'`, orgId).Scan(&count))
	return count
}

func tenantCAKeyFiles(t *testing.T, keyDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(keyDir)
	require.NoError(t, err)
	names := []string{}
	for _, entry := range entries {
		if entry.Name() != "station-issuing-g1.pem" {
			names = append(names, entry.Name())
		}
	}
	return names
}

// Two instances of the manager that create the CA of an org at the same time create one:
// one generation, one key, one event. And two that renew it at the same time renew it
// once.
func TestTenantCAIsCreatedOnceAcrossInstances(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	other, err := postgres.NewStore(ctx, connString)
	require.NoError(t, err)
	defer other.Close()
	require.NoError(t, s.PutTenant(ctx, txTestTenant(testOrgA, "tenant-a", "aaaa")))
	require.NoError(t, s.PutTenant(ctx, txTestTenant(testOrgB, "tenant-b", "bbbb")))
	keyDir := t.TempDir()
	issuing := addTenantCATestIssuingCA(t, s, keyDir)
	provisioners := []*pki.TenantCAProvisioner{
		newTenantCAProvisioner(testStore, testStore, keyDir),
		newTenantCAProvisioner(other, other, keyDir),
	}

	// every caller of an org gets the same CA
	const callers = 12
	anchors := make([]*store.TrustAnchor, callers)
	errs := make([]error, callers)
	orgOf := func(i int) string {
		if i%3 == 2 {
			return testOrgB
		}
		return testOrgA
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			anchors[i], errs[i] = provisioners[i%2].EnsureTenantIntermediate(ctx, orgOf(i))
		}()
	}
	close(start)
	wg.Wait()

	for _, orgId := range []string{testOrgA, testOrgB} {
		signing, err := s.GetSigningIntermediate(ctx, orgId)
		require.NoError(t, err)
		require.NotNil(t, signing)
		assert.Equal(t, 1, signing.Generation)
		assert.Equal(t, "G1", signing.Label)
		require.NotNil(t, signing.IssuingCAId)
		assert.Equal(t, issuing.Id, *signing.IssuingCAId)
		for i := 0; i < callers; i++ {
			if orgOf(i) != orgId {
				continue
			}
			require.NoError(t, errs[i])
			assert.Equal(t, signing.Id, anchors[i].Id)
		}
		all, err := s.ListTrustAnchors(ctx, orgId)
		require.NoError(t, err)
		assert.Len(t, all, 1)
		assert.Equal(t, 1, tenantCAEvents(t, orgId))
	}
	assert.ElementsMatch(t, []string{
		"station-tenant-" + store.OrgPathLabel(testOrgA) + "-g1.pem",
		"station-tenant-" + store.OrgPathLabel(testOrgB) + "-g1.pem",
	}, tenantCAKeyFiles(t, keyDir))
	requireNoAdvisoryLock(t)

	// both instances renew the CA that they see: the org gets one new generation
	renewed := make([]*store.TrustAnchor, callers)
	start = make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			renewed[i], errs[i] = provisioners[i%2].Rotate(ctx, testOrgA, pki.RotationManual)
		}()
	}
	close(start)
	wg.Wait()

	signing, err := s.GetSigningIntermediate(ctx, testOrgA)
	require.NoError(t, err)
	require.NotNil(t, signing)
	assert.Equal(t, 2, signing.Generation)
	for i := 0; i < callers; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, signing.Id, renewed[i].Id)
	}
	all, err := s.ListTrustAnchors(ctx, testOrgA)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, 2, tenantCAEvents(t, testOrgA))
	assert.Equal(t, 1, tenantCAEvents(t, testOrgB))
	requireNoAdvisoryLock(t)
}

// The CA and the event about it are stored together or not at all, and what a failed
// attempt left behind (the key) is used by the next one: the generation and its key stay
// the same.
func TestTenantCAAndItsEventAreStoredTogether(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), trustTestTimeout)
	defer cancel()
	s := emptyTestStore(t)
	require.NoError(t, s.PutTenant(ctx, txTestTenant(testOrgA, "tenant-a", "aaaa")))
	keyDir := t.TempDir()
	addTenantCATestIssuingCA(t, s, keyDir)
	trust := &tenantCATestTrust{TrustStore: testStore, failAfterAdd: errors.New("the connection is gone")}
	provisioner := newTenantCAProvisioner(testStore, trust, keyDir)

	_, err := provisioner.EnsureTenantIntermediate(ctx, testOrgA)
	require.ErrorContains(t, err, "the connection is gone")
	signing, err := s.GetSigningIntermediate(ctx, testOrgA)
	require.NoError(t, err)
	assert.Nil(t, signing)
	all, err := s.ListTrustAnchors(ctx, testOrgA)
	require.NoError(t, err)
	assert.Empty(t, all)
	assert.Zero(t, tenantCAEvents(t, testOrgA))
	keyFile := "station-tenant-" + store.OrgPathLabel(testOrgA) + "-g1.pem"
	assert.Equal(t, []string{keyFile}, tenantCAKeyFiles(t, keyDir))
	requireNoAdvisoryLock(t)

	trust.failAfterAdd = nil
	anchor, err := provisioner.EnsureTenantIntermediate(ctx, testOrgA)
	require.NoError(t, err)
	assert.Equal(t, 1, anchor.Generation)
	assert.True(t, anchor.Signing)
	assert.Equal(t, 1, tenantCAEvents(t, testOrgA))
	assert.Equal(t, []string{keyFile}, tenantCAKeyFiles(t, keyDir))

	// an org whose signing CA was revoked is found by the rotation and gets the next
	// generation; an org that has its CA is left alone
	revoked, err := s.RevokeTrustAnchor(ctx, testOrgA, anchor.Id, "key lost", time.Now())
	require.NoError(t, err)
	require.True(t, revoked)
	created, err := provisioner.RotateDue(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, created)
	signing, err = s.GetSigningIntermediate(ctx, testOrgA)
	require.NoError(t, err)
	require.NotNil(t, signing)
	assert.Equal(t, 2, signing.Generation)
	assert.Equal(t, 2, tenantCAEvents(t, testOrgA))
	created, err = provisioner.RotateDue(ctx)
	require.NoError(t, err)
	assert.Zero(t, created)
	requireNoAdvisoryLock(t)
}
