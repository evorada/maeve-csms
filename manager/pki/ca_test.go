// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	caOrgA = "0193b2c4-0000-7000-8000-0000000000a1"
	caOrgB = "0193b2c4-0000-7000-8000-0000000000b2"
	caOrgC = "0193b2c4-0000-7000-8000-0000000000c3"

	caKeyPrefix = "station-tenant-"
	// five years, and half a year before their end
	caValidity     = 43800 * time.Hour
	caRotateBefore = 4380 * time.Hour
)

// caNow is the time of the tests of the tenant CAs.
var caNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// caTrust is the trust store of a test, which can be made to fail.
type caTrust struct {
	store.TrustStore
	// failAdd is asked before an intermediate is stored; what it returns is the error
	// of AddSigningIntermediate.
	failAdd func(anchor *store.TrustAnchor) error
	// notImplemented makes the store one that keeps no station PKI.
	notImplemented bool
	// signingReads counts the calls of GetSigningIntermediate.
	signingReads atomic.Int32
}

func (c *caTrust) AddSigningIntermediate(ctx context.Context, anchor *store.TrustAnchor) error {
	if c.failAdd != nil {
		if err := c.failAdd(anchor); err != nil {
			return err
		}
	}
	return c.TrustStore.AddSigningIntermediate(ctx, anchor)
}

func (c *caTrust) GetSigningIntermediate(ctx context.Context, orgId string) (*store.TrustAnchor, error) {
	c.signingReads.Add(1)
	return c.TrustStore.GetSigningIntermediate(ctx, orgId)
}

func (c *caTrust) GetActivePlatformIssuingCA(ctx context.Context) (*store.PlatformIssuingCA, error) {
	if c.notImplemented {
		return nil, store.ErrNotImplemented
	}
	return c.TrustStore.GetActivePlatformIssuingCA(ctx)
}

// caFixture is a station PKI of a test: a root, an active issuing CA whose key is in the
// key manager, and the tenants A ("acme") and B ("bolt").
type caFixture struct {
	clock  *clocktest.FakePassiveClock
	store  *inmemory.Store
	trust  *caTrust
	keys   *pki.FileKeyManager
	keyDir string
	root   *pkitest.Certificate
	// issuing is the certificate of the issuing CA that is active at first, and ca its
	// record.
	issuing *pkitest.Certificate
	ca      *store.PlatformIssuingCA
	p       *pki.TenantCAProvisioner
}

func newCAFixture(t *testing.T) *caFixture {
	t.Helper()
	clock := clocktest.NewFakePassiveClock(caNow)
	s := inmemory.NewStore(clock)
	keyDir := t.TempDir()
	f := &caFixture{
		clock:  clock,
		store:  s,
		trust:  &caTrust{TrustStore: s},
		keys:   &pki.FileKeyManager{Dir: keyDir},
		keyDir: keyDir,
		root:   pkitest.NewRoot(t, "Station Root", pkitest.Validity(caNow.AddDate(-1, 0, 0), caNow.AddDate(20, 0, 0))),
	}
	f.issuing, f.ca = f.addIssuingCA(t, "station-issuing-g1", caNow.AddDate(10, 0, 0))
	f.activate(t, f.ca)
	f.p = &pki.TenantCAProvisioner{
		Trust:   f.trust,
		Tenants: s,
		Keys:    f.keys,
		Tx:      s,
		Events:  &events.OutboxEmitter{Store: s, Clock: clock, Product: events.Product},
		Clock:   clock,
		Config: pki.CAConfig{
			TenantKeyPrefix:      caKeyPrefix,
			IntermediateValidity: caValidity,
			RotateBefore:         caRotateBefore,
		},
	}
	f.addTenant(t, caOrgA, "acme", "aaaa")
	f.addTenant(t, caOrgB, "bolt", "bbbb")
	return f
}

// addIssuingCA makes a key of the name in the key manager and an issuing CA with it,
// which the root signed and which ends at notAfter, and stores the CA. It is not active.
func (f *caFixture) addIssuingCA(t *testing.T, name string, notAfter time.Time) (*pkitest.Certificate, *store.PlatformIssuingCA) {
	t.Helper()
	ctx := context.Background()
	keyRef, err := f.keys.CreateSigningKey(ctx, name)
	require.NoError(t, err)
	signer, err := f.keys.Signer(ctx, keyRef)
	require.NoError(t, err)
	cert := f.root.NewCAFor(t, "Station Issuing CA "+name, signer.Public(),
		pkitest.Validity(caNow.AddDate(0, -1, 0), notAfter),
		pkitest.Template(func(template *x509.Certificate) { template.MaxPathLen = 1 }))
	ca := &store.PlatformIssuingCA{CertificatePem: cert.Pem, RootCertificatePem: f.root.Pem, KeyRef: keyRef}
	require.NoError(t, f.store.AddPlatformIssuingCA(ctx, ca))
	return cert, ca
}

func (f *caFixture) activate(t *testing.T, ca *store.PlatformIssuingCA) {
	t.Helper()
	require.NoError(t, f.store.SetActivePlatformIssuingCA(context.Background(), ca.Id))
}

func (f *caFixture) addTenant(t *testing.T, orgId, slug, orgKey string) {
	t.Helper()
	require.NoError(t, f.store.PutTenant(context.Background(), &store.Tenant{
		OrgId: orgId, Path: store.OrgPathLabel(orgId), Slug: slug, OrgKey: orgKey,
	}))
}

// ensure creates the CA of the org, which must work.
func (f *caFixture) ensure(t *testing.T, orgId string) *store.TrustAnchor {
	t.Helper()
	anchor, err := f.p.EnsureTenantIntermediate(context.Background(), orgId)
	require.NoError(t, err)
	require.NotNil(t, anchor)
	return anchor
}

// tenantKeys returns the names of the files of the keys of the tenant CAs.
func (f *caFixture) tenantKeys(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.keyDir, caKeyPrefix+"*"))
	require.NoError(t, err)
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = filepath.Base(file)
	}
	return names
}

func (f *caFixture) anchors(t *testing.T, orgId string) []*store.TrustAnchor {
	t.Helper()
	anchors, err := f.store.ListTrustAnchors(context.Background(), orgId)
	require.NoError(t, err)
	return anchors
}

// signing returns the signing intermediate of the org, nil when it has none.
func (f *caFixture) signing(t *testing.T, orgId string) *store.TrustAnchor {
	t.Helper()
	anchor, err := f.store.GetSigningIntermediate(context.Background(), orgId)
	require.NoError(t, err)
	return anchor
}

func (f *caFixture) anchor(t *testing.T, orgId, id string) *store.TrustAnchor {
	t.Helper()
	anchor, err := f.store.GetTrustAnchor(context.Background(), orgId, id)
	require.NoError(t, err)
	require.NotNil(t, anchor)
	return anchor
}

// newEvents returns the events that were stored since the last call.
func (f *caFixture) newEvents(t *testing.T) []*store.OutboxEvent {
	t.Helper()
	var stored []*store.OutboxEvent
	_, err := f.store.RelayOutboxEvents(context.Background(), store.MaxOutboxEventListLimit,
		func(_ context.Context, events []*store.OutboxEvent) (int, error) {
			stored = append(stored, events...)
			return len(events), nil
		})
	require.NoError(t, err)
	return stored
}

// rotated returns the payloads of the pki.intermediate_rotated events that were stored
// since the last call.
func (f *caFixture) rotated(t *testing.T) []events.PkiIntermediateRotatedData {
	t.Helper()
	var payloads []events.PkiIntermediateRotatedData
	for _, ev := range f.newEvents(t) {
		require.Equal(t, events.TypePkiIntermediateRotated, ev.Type)
		var payload events.PkiIntermediateRotatedData
		require.NoError(t, json.Unmarshal(ev.Data, &payload))
		assert.Equal(t, payload.OrgId, ev.OrgId)
		assert.Equal(t, "urn:cpms:"+ev.OrgId+":trust_anchor/"+payload.AnchorId, ev.Subject)
		payloads = append(payloads, payload)
	}
	return payloads
}

// verified returns the certificate of the intermediate after checking that it chains to
// the root through the chain that the anchor carries.
func (f *caFixture) verified(t *testing.T, anchor *store.TrustAnchor) *x509.Certificate {
	t.Helper()
	cert, err := pki.ParseCertificatePEM(anchor.CertificatePem)
	require.NoError(t, err)
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(f.root.Cert)
	chain, err := pki.ParseCertificateChainPEM(anchor.ChainPem)
	require.NoError(t, err)
	for _, link := range chain {
		intermediates.AddCert(link)
	}
	_, err = cert.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, CurrentTime: f.clock.Now(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	require.NoError(t, err)
	return cert
}

func TestEnsureTenantIntermediateCreatesTheFirstGeneration(t *testing.T) {
	f := newCAFixture(t)
	ctx := context.Background()

	anchor, err := f.p.EnsureTenantIntermediate(ctx, strings.ToUpper(caOrgA))
	require.NoError(t, err)

	assert.Equal(t, caOrgA, anchor.OrgId)
	assert.Equal(t, store.TrustAnchorPlatformIntermediate, anchor.Kind)
	assert.Equal(t, "G1", anchor.Label)
	assert.Equal(t, 1, anchor.Generation)
	assert.True(t, anchor.Signing)
	assert.Nil(t, anchor.RevokedAt)
	require.NotNil(t, anchor.IssuingCAId)
	assert.Equal(t, f.ca.Id, *anchor.IssuingCAId)
	assert.Equal(t, f.issuing.Pem, anchor.ChainPem, "the chain is the certificate of the issuing CA, without the root")
	assert.Equal(t, anchor, f.signing(t, caOrgA))

	cert := f.verified(t, anchor)
	assert.Equal(t, "Station CA acme G1", cert.Subject.CommonName)
	assert.Equal(t, []string{caOrgA}, cert.Subject.OrganizationalUnit)
	assert.Empty(t, cert.Subject.Organization, "no organization unless one is configured")
	assert.True(t, cert.IsCA)
	assert.True(t, cert.BasicConstraintsValid)
	assert.Zero(t, cert.MaxPathLen)
	assert.True(t, cert.MaxPathLenZero, "a tenant CA signs no CA")
	assert.Equal(t, x509.KeyUsageCertSign|x509.KeyUsageCRLSign|x509.KeyUsageDigitalSignature, cert.KeyUsage)
	assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, cert.ExtKeyUsage)
	assert.Equal(t, caNow.Add(-5*time.Minute), cert.NotBefore)
	assert.Equal(t, caNow.Add(caValidity), cert.NotAfter)
	assert.Equal(t, f.issuing.Cert.Subject.String(), cert.Issuer.String())
	assert.Positive(t, cert.SerialNumber.Sign())
	assert.LessOrEqual(t, cert.SerialNumber.BitLen(), 159)

	// the key of the generation is in the key manager, under the name of the org
	wantKey := caKeyPrefix + store.OrgPathLabel(caOrgA) + "-g1"
	keys := f.tenantKeys(t)
	require.Len(t, keys, 1)
	assert.True(t, strings.HasPrefix(keys[0], wantKey+"."), "the key file %s", keys[0])
	require.NotNil(t, anchor.KeyRef)
	signer, err := f.keys.Signer(ctx, *anchor.KeyRef)
	require.NoError(t, err)
	assert.True(t, pki.SignerMatchesCertificate(signer, cert))
	assert.False(t, pki.SignerMatchesCertificate(signer, f.issuing.Cert))

	// what the tenant CA signs chains to the root
	leaf := signLeaf(t, f, anchor, "CP001")
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(f.root.Cert)
	intermediates.AddCert(cert)
	intermediates.AddCert(f.issuing.Cert)
	_, err = leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, CurrentTime: caNow,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	require.NoError(t, err)

	assert.Equal(t, []events.PkiIntermediateRotatedData{{
		OrgId: caOrgA, AnchorId: anchor.Id, Generation: 1, FingerprintSHA256: anchor.FingerprintSHA256,
		NotAfter: anchor.NotAfter, Reason: pki.RotationCreated,
	}}, f.rotated(t))

	// again: the same intermediate, and nothing new
	again := f.ensure(t, caOrgA)
	assert.Equal(t, anchor, again)
	assert.Len(t, f.anchors(t, caOrgA), 1)
	assert.Len(t, f.tenantKeys(t), 1)
	assert.Empty(t, f.rotated(t))

	// another org has its own CA with its own key
	other := f.ensure(t, caOrgB)
	assert.NotEqual(t, anchor.Id, other.Id)
	assert.NotEqual(t, *anchor.KeyRef, *other.KeyRef)
	assert.Equal(t, "Station CA bolt G1", f.verified(t, other).Subject.CommonName)
	assert.Len(t, f.tenantKeys(t), 2)
	assert.Equal(t, anchor, f.signing(t, caOrgA))
}

// signLeaf signs the certificate of a charge station with the key of the intermediate.
func signLeaf(t *testing.T, f *caFixture, anchor *store.TrustAnchor, commonName string) *x509.Certificate {
	t.Helper()
	parent, err := pki.ParseCertificatePEM(anchor.CertificatePem)
	require.NoError(t, err)
	signer, err := f.keys.Signer(context.Background(), *anchor.KeyRef)
	require.NoError(t, err)
	station := pkitest.NewRoot(t, commonName)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(4711),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    caNow.Add(-time.Minute),
		NotAfter:     caNow.AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, parent, &station.Key.PublicKey, signer)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return leaf
}

func TestTenantIntermediateSubjectAndValidity(t *testing.T) {
	t.Run("the configured organization is in the subject", func(t *testing.T) {
		f := newCAFixture(t)
		f.p.Config.CAOrganization = "Example Charging"
		cert := f.verified(t, f.ensure(t, caOrgA))
		assert.Equal(t, []string{"Example Charging"}, cert.Subject.Organization)
		assert.Equal(t, "Station CA acme G1", cert.Subject.CommonName)
	})

	t.Run("the certificate ends with the one of the issuing CA at the latest", func(t *testing.T) {
		f := newCAFixture(t)
		_, short := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(2, 0, 0))
		f.activate(t, short)
		cert := f.verified(t, f.ensure(t, caOrgA))
		assert.Equal(t, caNow.AddDate(2, 0, 0), cert.NotAfter)
	})

	t.Run("the certificate does not start before the one of the issuing CA", func(t *testing.T) {
		f := newCAFixture(t)
		f.clock.SetTime(caNow.AddDate(0, -1, 0).Add(time.Minute))
		cert := f.verified(t, f.ensure(t, caOrgA))
		assert.Equal(t, f.issuing.Cert.NotBefore, cert.NotBefore)
	})

	t.Run("a suspended tenant gets its CA like every other", func(t *testing.T) {
		f := newCAFixture(t)
		for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
			found, err := f.store.SetTenantStatus(context.Background(), caOrgA, status)
			require.NoError(t, err)
			require.True(t, found)
			anchor, err := f.p.Rotate(context.Background(), caOrgA, "")
			require.NoError(t, err, status)
			assert.True(t, anchor.Signing)
		}
		assert.Len(t, f.anchors(t, caOrgA), 2)
	})

	t.Run("the org of a manager for one tenant needs no tenant record", func(t *testing.T) {
		f := newCAFixture(t)
		f.p.Config.DefaultOrgId = store.LegacyOrgId
		anchor := f.ensure(t, store.LegacyOrgId)
		cert := f.verified(t, anchor)
		assert.Equal(t, "Station CA G1", cert.Subject.CommonName)
		assert.Equal(t, []string{store.LegacyOrgId}, cert.Subject.OrganizationalUnit)

		// every other org must be a tenant all the same
		_, err := f.p.EnsureTenantIntermediate(context.Background(), caOrgC)
		require.ErrorIs(t, err, store.ErrNotFound)

		// and a default org that is a tenant has the name of the tenant
		f.p.Config.DefaultOrgId = caOrgA
		assert.Equal(t, "Station CA acme G1", f.verified(t, f.ensure(t, caOrgA)).Subject.CommonName)
	})
}

func TestEnsureTenantIntermediateIsCreatedOnceByConcurrentCallers(t *testing.T) {
	f := newCAFixture(t)
	const callers = 10

	run := func(orgIds ...string) map[string][]string {
		var wg sync.WaitGroup
		var mu sync.Mutex
		ids := map[string][]string{}
		start := make(chan struct{})
		for _, orgId := range orgIds {
			for range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					anchor, err := f.p.EnsureTenantIntermediate(context.Background(), orgId)
					if !assert.NoError(t, err) {
						return
					}
					mu.Lock()
					ids[orgId] = append(ids[orgId], anchor.Id)
					mu.Unlock()
				}()
			}
		}
		close(start)
		wg.Wait()
		return ids
	}

	// ten callers of one org: one key and one anchor
	ids := run(caOrgA)
	require.Len(t, ids[caOrgA], callers)
	for _, id := range ids[caOrgA] {
		assert.Equal(t, ids[caOrgA][0], id)
	}
	assert.Len(t, f.anchors(t, caOrgA), 1)
	assert.Len(t, f.tenantKeys(t), 1)
	assert.Len(t, f.rotated(t), 1)

	// two orgs in parallel: one each
	f.addTenant(t, caOrgC, "coil", "cccc")
	ids = run(caOrgB, caOrgC)
	for _, orgId := range []string{caOrgB, caOrgC} {
		require.Len(t, ids[orgId], callers)
		for _, id := range ids[orgId] {
			assert.Equal(t, ids[orgId][0], id)
		}
		assert.Len(t, f.anchors(t, orgId), 1)
	}
	assert.NotEqual(t, ids[caOrgB][0], ids[caOrgC][0])
	assert.Len(t, f.tenantKeys(t), 3)
	assert.Len(t, f.rotated(t), 2)
}

func TestEnsureTenantIntermediateRefusals(t *testing.T) {
	ctx := context.Background()
	// nothing is stored, and no key is made, for an org that is refused
	requireNothing := func(t *testing.T, f *caFixture, orgId string) {
		t.Helper()
		assert.Empty(t, f.anchors(t, orgId))
		assert.Nil(t, f.signing(t, orgId))
		assert.Empty(t, f.rotated(t))
	}

	t.Run("no active issuing CA", func(t *testing.T) {
		f := newCAFixture(t)
		_, err := f.store.RevokePlatformIssuingCA(ctx, f.ca.Id, caNow)
		require.NoError(t, err)
		_, err = f.p.EnsureTenantIntermediate(ctx, caOrgA)
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
		requireNothing(t, f, caOrgA)
		assert.Empty(t, f.tenantKeys(t))
	})

	t.Run("an org that is no tenant", func(t *testing.T) {
		f := newCAFixture(t)
		_, err := f.p.EnsureTenantIntermediate(ctx, caOrgC)
		require.ErrorIs(t, err, store.ErrNotFound)
		assert.Contains(t, err.Error(), "is not a tenant")
		requireNothing(t, f, caOrgC)
		assert.Empty(t, f.tenantKeys(t))
	})

	t.Run("an org id that is none", func(t *testing.T) {
		f := newCAFixture(t)
		for _, orgId := range []string{"", "acme"} {
			_, err := f.p.EnsureTenantIntermediate(ctx, orgId)
			require.Error(t, err)
			_, err = f.p.Rotate(ctx, orgId, "")
			require.Error(t, err)
			_, err = f.p.RevokeIntermediate(ctx, orgId, "0193b2c5-0000-7000-8000-000000000001", "")
			require.Error(t, err)
		}
		assert.Empty(t, f.tenantKeys(t))
	})

	t.Run("an issuing CA that ends before a certificate that the tenant CA signs", func(t *testing.T) {
		f := newCAFixture(t)
		// a year is the validity of a certificate of a charge station
		_, short := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(1, 0, 0))
		f.activate(t, short)
		_, err := f.p.EnsureTenantIntermediate(ctx, caOrgA)
		require.ErrorIs(t, err, pki.ErrIssuingCAExpiring)
		requireNothing(t, f, caOrgA)
		assert.Empty(t, f.tenantKeys(t), "no key is made for a CA that cannot be signed")

		// with a shorter certificate of the charge stations the same issuing CA is enough
		f.p.Config.LeafValidity = 24 * time.Hour
		cert := f.verified(t, f.ensure(t, caOrgA))
		assert.Equal(t, caNow.AddDate(1, 0, 0), cert.NotAfter)
	})

	// what is wrong is the configuration then, not the issuing CA
	t.Run("a tenant CA that is not valid for longer than a certificate that it signs", func(t *testing.T) {
		for _, validity := range []time.Duration{pki.DefaultLeafValidity, time.Hour} {
			f := newCAFixture(t)
			f.p.Config.IntermediateValidity = validity
			_, err := f.p.EnsureTenantIntermediate(ctx, caOrgA)
			require.ErrorIs(t, err, pki.ErrCAValidityTooShort)
			require.NotErrorIs(t, err, pki.ErrIssuingCAExpiring)
			require.ErrorContains(t, err, "a tenant CA is valid for "+validity.String()+" and a certificate that it signs for 8760h0m0s")
			requireNothing(t, f, caOrgA)
			assert.Empty(t, f.tenantKeys(t))

			// the job says it once, and not for every tenant
			f.p.Config.IntermediateValidity = caValidity
			f.ensure(t, caOrgA)
			f.ensure(t, caOrgB)
			f.clock.SetTime(caNow.Add(caValidity))
			f.p.Config.IntermediateValidity = validity
			created, err := f.p.RotateDue(ctx)
			require.ErrorIs(t, err, pki.ErrCAValidityTooShort)
			assert.Zero(t, created)
			assert.NotContains(t, err.Error(), "tenant CAs were not renewed")
		}

		// a second more is enough
		f := newCAFixture(t)
		f.p.Config.LeafValidity = time.Hour
		f.p.Config.IntermediateValidity = time.Hour + time.Second
		f.ensure(t, caOrgA)
	})

	t.Run("a key reference of the issuing CA that names another key", func(t *testing.T) {
		f := newCAFixture(t)
		otherRef, err := f.keys.CreateSigningKey(ctx, "another-key")
		require.NoError(t, err)
		// the certificate is the one of the key of the fixture, the reference is not
		wrong := &store.PlatformIssuingCA{
			CertificatePem:     f.root.NewCAFor(t, "Station Issuing CA wrong", f.issuing.Cert.PublicKey, pkitest.Validity(caNow.AddDate(0, -1, 0), caNow.AddDate(10, 0, 0))).Pem,
			RootCertificatePem: f.root.Pem,
			KeyRef:             otherRef,
		}
		require.NoError(t, f.store.AddPlatformIssuingCA(ctx, wrong))
		f.activate(t, wrong)

		_, err = f.p.EnsureTenantIntermediate(ctx, caOrgA)
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		requireNothing(t, f, caOrgA)
	})

	t.Run("no key backend that creates keys", func(t *testing.T) {
		f := newCAFixture(t)
		f.p.Keys = &pki.MultiKeyManager{Resolvers: map[string]pki.KeyResolver{pki.SchemeFile: f.keys}}
		_, err := f.p.EnsureTenantIntermediate(ctx, caOrgA)
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		requireNothing(t, f, caOrgA)
	})

	t.Run("a tenant key prefix that makes the name of a key too long", func(t *testing.T) {
		f := newCAFixture(t)
		f.p.Config.TenantKeyPrefix = strings.Repeat("p", 100)
		_, err := f.p.EnsureTenantIntermediate(ctx, caOrgA)
		require.ErrorIs(t, err, pki.ErrInvalidKeyName)
		requireNothing(t, f, caOrgA)
	})
}

// The longest prefix that the configuration allows leaves room for the org and for every
// generation.
func TestTenantKeyNameFitsTheLongestPrefix(t *testing.T) {
	prefix := strings.Repeat("p", pki.MaxKeyNameLength/2-1) + "-"
	require.Len(t, prefix, 64)
	require.NoError(t, pki.ValidateKeyName(prefix+store.OrgPathLabel("ffffffff-ffff-ffff-ffff-ffffffffffff")+"-g2147483647"))

	f := newCAFixture(t)
	f.p.Config.TenantKeyPrefix = prefix
	anchor := f.ensure(t, caOrgA)
	files, err := filepath.Glob(filepath.Join(f.keyDir, prefix+store.OrgPathLabel(caOrgA)+"-g1.*"))
	require.NoError(t, err)
	assert.Len(t, files, 1)
	assert.Contains(t, *anchor.KeyRef, prefix+store.OrgPathLabel(caOrgA)+"-g1")
}

// A creation that fails after the key was made and before the intermediate is stored
// leaves nothing behind that the next attempt cannot use: it takes the same generation
// and the same key.
func TestEnsureTenantIntermediateRetriesAfterAFailureInTheMiddle(t *testing.T) {
	f := newCAFixture(t)
	ctx := context.Background()
	storeFails := errors.New("the database is gone")
	var refused []*store.TrustAnchor
	f.trust.failAdd = func(anchor *store.TrustAnchor) error {
		refused = append(refused, anchor)
		return storeFails
	}

	_, err := f.p.EnsureTenantIntermediate(ctx, caOrgA)
	require.ErrorIs(t, err, storeFails)
	require.Len(t, refused, 1)
	assert.Empty(t, f.anchors(t, caOrgA), "nothing is stored")
	assert.Nil(t, f.signing(t, caOrgA))
	assert.Empty(t, f.rotated(t), "the event is not stored without the intermediate")
	keys := f.tenantKeys(t)
	require.Len(t, keys, 1, "the key was made")

	// a second failure changes nothing
	_, err = f.p.EnsureTenantIntermediate(ctx, caOrgA)
	require.ErrorIs(t, err, storeFails)
	assert.Equal(t, keys, f.tenantKeys(t))

	f.trust.failAdd = nil
	anchor := f.ensure(t, caOrgA)
	assert.Equal(t, 1, anchor.Generation, "the generation of the attempt that failed")
	assert.Equal(t, *refused[0].KeyRef, *anchor.KeyRef, "and its key")
	assert.Equal(t, keys, f.tenantKeys(t))
	assert.True(t, anchor.Signing)
	assert.Len(t, f.anchors(t, caOrgA), 1)
	f.verified(t, anchor)
	rotated := f.rotated(t)
	require.Len(t, rotated, 1)
	assert.Equal(t, anchor.Id, rotated[0].AnchorId)

	// the same for a rotation: the org keeps its signing intermediate until the next one
	// is stored
	f.trust.failAdd = func(*store.TrustAnchor) error { return storeFails }
	_, err = f.p.Rotate(ctx, caOrgA, "")
	require.ErrorIs(t, err, storeFails)
	assert.Equal(t, anchor, f.signing(t, caOrgA))
	assert.Len(t, f.anchors(t, caOrgA), 1)
	assert.Len(t, f.tenantKeys(t), 2)

	f.trust.failAdd = nil
	next, err := f.p.Rotate(ctx, caOrgA, "")
	require.NoError(t, err)
	assert.Equal(t, 2, next.Generation)
	assert.Len(t, f.tenantKeys(t), 2, "the key of the rotation that failed")
	assert.Equal(t, next, f.signing(t, caOrgA))
}

func TestEnsureTenantIntermediateReplacesAnExpiredOne(t *testing.T) {
	f := newCAFixture(t)
	first := f.ensure(t, caOrgA)
	f.rotated(t)

	// valid up to and including its last second
	f.clock.SetTime(first.NotAfter)
	assert.Equal(t, first.Id, f.ensure(t, caOrgA).Id)

	f.clock.SetTime(first.NotAfter.Add(time.Second))
	second := f.ensure(t, caOrgA)
	assert.Equal(t, 2, second.Generation)
	assert.True(t, second.Signing)
	assert.Equal(t, second, f.signing(t, caOrgA))
	rotated := f.rotated(t)
	require.Len(t, rotated, 1)
	assert.Equal(t, pki.RotationExpiring, rotated[0].Reason)
}

func TestRotate(t *testing.T) {
	f := newCAFixture(t)
	ctx := context.Background()
	first := f.ensure(t, caOrgA)
	other := f.ensure(t, caOrgB)
	f.rotated(t)

	second, err := f.p.Rotate(ctx, caOrgA, "key ceremony of December")
	require.NoError(t, err)
	assert.Equal(t, 2, second.Generation)
	assert.Equal(t, "G2", second.Label)
	assert.True(t, second.Signing)
	assert.NotEqual(t, *first.KeyRef, *second.KeyRef, "a generation has a key of its own")
	assert.Equal(t, "Station CA acme G2", f.verified(t, second).Subject.CommonName)
	assert.Equal(t, second, f.signing(t, caOrgA))

	// the one that was signing stays a trust anchor
	old := f.anchor(t, caOrgA, first.Id)
	assert.False(t, old.Signing)
	assert.Nil(t, old.RevokedAt)
	assert.True(t, pki.TrustedAt(old, caNow))
	assert.Len(t, f.anchors(t, caOrgA), 2)
	assert.Equal(t, other, f.signing(t, caOrgB), "the CA of another org is not touched")

	rotated := f.rotated(t)
	require.Len(t, rotated, 1)
	assert.Equal(t, events.PkiIntermediateRotatedData{
		OrgId: caOrgA, AnchorId: second.Id, Generation: 2, FingerprintSHA256: second.FingerprintSHA256,
		NotAfter: second.NotAfter, Reason: "key ceremony of December",
	}, rotated[0])

	// without a reason, and for an org that has no CA yet
	third, err := f.p.Rotate(ctx, caOrgA, "")
	require.NoError(t, err)
	assert.Equal(t, 3, third.Generation)
	f.addTenant(t, caOrgC, "coil", "cccc")
	created, err := f.p.Rotate(ctx, caOrgC, "")
	require.NoError(t, err)
	assert.Equal(t, 1, created.Generation)
	rotated = f.rotated(t)
	require.Len(t, rotated, 2)
	assert.Equal(t, pki.RotationManual, rotated[0].Reason)
	assert.Equal(t, pki.RotationManual, rotated[1].Reason)

	_, err = f.p.Rotate(ctx, caOrgA, strings.Repeat("x", 256))
	require.Error(t, err)
	assert.Equal(t, third, f.signing(t, caOrgA))
}

// Rotations that start from the same signing intermediate create one generation: the
// others find it once they hold the lock.
func TestRotateCreatesOneGenerationForConcurrentCallers(t *testing.T) {
	f := newCAFixture(t)
	ctx := context.Background()
	first := f.ensure(t, caOrgA)
	const callers = 5

	var wg sync.WaitGroup
	results := make([]*store.TrustAnchor, callers)
	errs := make([]error, callers)
	// every caller reads the signing intermediate, and then waits for the lock that the
	// test holds
	require.NoError(t, f.store.WithTenantCALock(ctx, caOrgA, func(context.Context) error {
		f.trust.signingReads.Store(0)
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = f.p.Rotate(context.Background(), caOrgA, "")
			}()
		}
		require.Eventually(t, func() bool { return f.trust.signingReads.Load() >= callers }, 30*time.Second, time.Millisecond)
		return nil
	}))
	wg.Wait()

	for i := range callers {
		require.NoError(t, errs[i])
		assert.Equal(t, results[0].Id, results[i].Id)
		assert.Equal(t, 2, results[i].Generation)
	}
	assert.NotEqual(t, first.Id, results[0].Id)
	assert.Len(t, f.anchors(t, caOrgA), 2)
	assert.Len(t, f.tenantKeys(t), 2)
}

func TestRevokeIntermediate(t *testing.T) {
	ctx := context.Background()

	t.Run("the signing one is revoked and the next generation signs", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		other := f.ensure(t, caOrgB)
		f.rotated(t)
		f.clock.SetTime(caNow.Add(time.Hour))

		result, err := f.p.RevokeIntermediate(ctx, caOrgA, first.Id, "keyCompromise")
		require.NoError(t, err)
		assert.True(t, result.Revoked)
		require.NotNil(t, result.Replacement)
		assert.Equal(t, 2, result.Replacement.Generation)
		assert.Equal(t, result.Replacement, f.signing(t, caOrgA))

		revoked := f.anchor(t, caOrgA, first.Id)
		require.NotNil(t, revoked.RevokedAt)
		assert.Equal(t, caNow.Add(time.Hour), *revoked.RevokedAt)
		require.NotNil(t, revoked.RevocationReason)
		assert.Equal(t, "keyCompromise", *revoked.RevocationReason)
		assert.False(t, revoked.Signing)
		assert.False(t, pki.TrustedAt(revoked, f.clock.Now()))
		assert.NotEqual(t, *first.KeyRef, *result.Replacement.KeyRef, "never the key of the revoked generation")

		rotated := f.rotated(t)
		require.Len(t, rotated, 1)
		assert.Equal(t, pki.RotationRevoked, rotated[0].Reason)
		assert.Equal(t, other, f.signing(t, caOrgB))

		// again: nothing changes
		result, err = f.p.RevokeIntermediate(ctx, caOrgA, first.Id, "another reason")
		require.NoError(t, err)
		assert.False(t, result.Revoked)
		assert.Nil(t, result.Replacement)
		assert.Equal(t, revoked, f.anchor(t, caOrgA, first.Id))
		assert.Len(t, f.anchors(t, caOrgA), 2)
	})

	t.Run("an older generation is revoked and the signing one stays", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		second, err := f.p.Rotate(ctx, caOrgA, "")
		require.NoError(t, err)

		result, err := f.p.RevokeIntermediate(ctx, caOrgA, first.Id, "")
		require.NoError(t, err)
		assert.True(t, result.Revoked)
		assert.Nil(t, result.Replacement)
		assert.Equal(t, second, f.signing(t, caOrgA))
		assert.NotNil(t, f.anchor(t, caOrgA, first.Id).RevokedAt)
		assert.Len(t, f.anchors(t, caOrgA), 2)
	})

	t.Run("a generation is never taken twice", func(t *testing.T) {
		f := newCAFixture(t)
		for generation := 1; generation <= 3; generation++ {
			anchor := f.ensure(t, caOrgA)
			require.Equal(t, generation, anchor.Generation)
			_, err := f.store.RevokeTrustAnchor(ctx, caOrgA, anchor.Id, "compromised", caNow)
			require.NoError(t, err)
		}
		assert.Len(t, f.tenantKeys(t), 3)
	})

	t.Run("without an active issuing CA the revocation is recorded", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		_, err := f.store.RevokePlatformIssuingCA(ctx, f.ca.Id, caNow)
		require.NoError(t, err)

		result, err := f.p.RevokeIntermediate(ctx, caOrgA, first.Id, "keyCompromise")
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
		assert.True(t, result.Revoked)
		assert.Nil(t, result.Replacement)
		assert.NotNil(t, f.anchor(t, caOrgA, first.Id).RevokedAt)
		assert.Nil(t, f.signing(t, caOrgA))

		// once an issuing CA is active the same call creates what is missing
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.activate(t, next)
		result, err = f.p.RevokeIntermediate(ctx, caOrgA, first.Id, "keyCompromise")
		require.NoError(t, err)
		assert.False(t, result.Revoked)
		require.NotNil(t, result.Replacement)
		assert.Equal(t, 2, result.Replacement.Generation)
		assert.Equal(t, next.Id, *result.Replacement.IssuingCAId)
	})

	t.Run("what is no intermediate of the org", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		uploaded := &store.TrustAnchor{OrgId: caOrgA, Kind: store.TrustAnchorUploaded, CertificatePem: pkitest.NewRoot(t, "Site CA").Pem}
		require.NoError(t, f.store.AddTrustAnchor(ctx, uploaded))

		_, err := f.p.RevokeIntermediate(ctx, caOrgA, "0193b2c5-0000-7000-8000-000000000404", "")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = f.p.RevokeIntermediate(ctx, caOrgB, first.Id, "")
		require.ErrorIs(t, err, store.ErrNotFound, "the intermediate of another org")
		_, err = f.p.RevokeIntermediate(ctx, caOrgA, uploaded.Id, "")
		require.ErrorIs(t, err, store.ErrInvalidState)

		assert.Nil(t, f.anchor(t, caOrgA, uploaded.Id).RevokedAt)
		assert.Equal(t, first, f.signing(t, caOrgA))
	})
}

func TestRevokeIssuingCA(t *testing.T) {
	ctx := context.Background()

	t.Run("its intermediates are revoked and the orgs get new ones under the active issuing CA", func(t *testing.T) {
		f := newCAFixture(t)
		f.addTenant(t, caOrgC, "coil", "cccc")
		firstA := f.ensure(t, caOrgA)
		secondA, err := f.p.Rotate(ctx, caOrgA, "")
		require.NoError(t, err)
		firstB := f.ensure(t, caOrgB)

		nextCert, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.activate(t, next)
		// an org whose CA the new issuing CA signed is not touched
		firstC := f.ensure(t, caOrgC)
		f.rotated(t)

		impact, err := f.p.ImpactOfIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		assert.Equal(t, pki.IssuingCAImpact{Intermediates: 3, Orgs: 2, SigningOrgs: 2}, impact)
		impact, err = f.p.ImpactOfIssuingCA(ctx, next.Id)
		require.NoError(t, err)
		assert.Equal(t, pki.IssuingCAImpact{Intermediates: 1, Orgs: 1, SigningOrgs: 1}, impact)

		f.clock.SetTime(caNow.Add(time.Hour))
		result, err := f.p.RevokeIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		assert.Equal(t, pki.IssuingCARevocation{Revoked: true, IntermediatesRevoked: 3, Orgs: 2, Reprovisioned: 2}, result)

		ca, err := f.store.GetPlatformIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		require.NotNil(t, ca.RevokedAt)
		assert.Equal(t, caNow.Add(time.Hour), *ca.RevokedAt)
		for _, old := range []*store.TrustAnchor{firstA, secondA, firstB} {
			revoked := f.anchor(t, old.OrgId, old.Id)
			require.NotNil(t, revoked.RevokedAt, "generation %d of org %s", old.Generation, old.OrgId)
			assert.False(t, revoked.Signing)
		}
		for orgId, generation := range map[string]int{caOrgA: 3, caOrgB: 2} {
			signing := f.signing(t, orgId)
			require.NotNil(t, signing)
			assert.Equal(t, generation, signing.Generation)
			assert.Equal(t, next.Id, *signing.IssuingCAId)
			assert.Equal(t, nextCert.Pem, signing.ChainPem)
			f.verified(t, signing)
		}
		assert.Equal(t, firstC, f.signing(t, caOrgC))
		assert.Len(t, f.rotated(t), 2)

		// again: nothing is left to do
		result, err = f.p.RevokeIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		assert.Equal(t, pki.IssuingCARevocation{Orgs: 2}, result)
		impact, err = f.p.ImpactOfIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		assert.Equal(t, pki.IssuingCAImpact{}, impact)
	})

	t.Run("without an active issuing CA the revocations are recorded and the job does the rest", func(t *testing.T) {
		f := newCAFixture(t)
		firstA := f.ensure(t, caOrgA)
		firstB := f.ensure(t, caOrgB)
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.rotated(t)

		// the active one is revoked, and its successor is not active yet
		result, err := f.p.RevokeIssuingCA(ctx, f.ca.Id)
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
		assert.Equal(t, pki.IssuingCARevocation{Revoked: true, IntermediatesRevoked: 2, Orgs: 2, Pending: 2}, result)
		ca, err := f.store.GetPlatformIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		assert.NotNil(t, ca.RevokedAt)
		for _, old := range []*store.TrustAnchor{firstA, firstB} {
			assert.NotNil(t, f.anchor(t, old.OrgId, old.Id).RevokedAt)
			assert.Nil(t, f.signing(t, old.OrgId))
			assert.Len(t, f.anchors(t, old.OrgId), 1, "nothing is created half")
		}
		assert.Empty(t, f.rotated(t))

		// the job has nothing to do until an issuing CA is active
		created, err := f.p.RotateDue(ctx)
		require.NoError(t, err)
		assert.Zero(t, created)

		f.activate(t, next)
		created, err = f.p.RotateDue(ctx)
		require.NoError(t, err)
		assert.Equal(t, 2, created)
		for _, orgId := range []string{caOrgA, caOrgB} {
			signing := f.signing(t, orgId)
			require.NotNil(t, signing)
			assert.Equal(t, 2, signing.Generation)
			assert.Equal(t, next.Id, *signing.IssuingCAId)
		}
		for _, payload := range f.rotated(t) {
			assert.Equal(t, pki.RotationRevoked, payload.Reason)
		}
	})

	t.Run("an org that cannot get its new intermediate now is left to the job", func(t *testing.T) {
		f := newCAFixture(t)
		f.ensure(t, caOrgA)
		f.ensure(t, caOrgB)
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.activate(t, next)
		storeFails := errors.New("the database is gone")
		f.trust.failAdd = func(anchor *store.TrustAnchor) error {
			if anchor.OrgId == caOrgA {
				return storeFails
			}
			return nil
		}

		result, err := f.p.RevokeIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		assert.Equal(t, pki.IssuingCARevocation{Revoked: true, IntermediatesRevoked: 2, Orgs: 2, Reprovisioned: 1, Pending: 1}, result)
		assert.Nil(t, f.signing(t, caOrgA))
		assert.NotNil(t, f.signing(t, caOrgB))

		f.trust.failAdd = nil
		created, err := f.p.RotateDue(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, created)
		assert.Equal(t, 2, f.signing(t, caOrgA).Generation)
	})

	t.Run("no more orgs than a run may renew", func(t *testing.T) {
		f := newCAFixture(t)
		f.p.Config.MaxRotationsPerRun = 1
		f.ensure(t, caOrgA)
		f.ensure(t, caOrgB)
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.activate(t, next)

		result, err := f.p.RevokeIssuingCA(ctx, f.ca.Id)
		require.NoError(t, err)
		assert.Equal(t, pki.IssuingCARevocation{Revoked: true, IntermediatesRevoked: 2, Orgs: 2, Reprovisioned: 1, Pending: 1}, result)
	})

	t.Run("an issuing CA that there is not", func(t *testing.T) {
		f := newCAFixture(t)
		for _, id := range []string{"0193b2c5-0000-7000-8000-000000000404", "station-issuing-g1"} {
			_, err := f.p.RevokeIssuingCA(ctx, id)
			require.ErrorIs(t, err, store.ErrNotFound)
			_, err = f.p.ImpactOfIssuingCA(ctx, id)
			require.ErrorIs(t, err, store.ErrNotFound)
		}
	})
}

func TestRotateDue(t *testing.T) {
	ctx := context.Background()
	rotateDue := func(t *testing.T, f *caFixture) int {
		t.Helper()
		created, err := f.p.RotateDue(ctx)
		require.NoError(t, err)
		return created
	}

	t.Run("nothing is due", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		assert.Zero(t, rotateDue(t, f))
		// the last moment before the rotation window
		f.clock.SetTime(first.NotAfter.Add(-caRotateBefore))
		assert.Zero(t, rotateDue(t, f))
		assert.Equal(t, first, f.signing(t, caOrgA))
		assert.Len(t, f.tenantKeys(t), 1)
	})

	t.Run("an intermediate that expires within the rotation window", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		f.ensure(t, caOrgB)
		f.rotated(t)
		// org B is not due yet: its CA was renewed in between
		f.clock.SetTime(caNow.AddDate(1, 0, 0))
		other, err := f.p.Rotate(ctx, caOrgB, "")
		require.NoError(t, err)
		f.rotated(t)

		f.clock.SetTime(first.NotAfter.Add(-caRotateBefore).Add(time.Second))
		assert.Equal(t, 1, rotateDue(t, f))

		second := f.signing(t, caOrgA)
		require.NotNil(t, second)
		assert.Equal(t, 2, second.Generation)
		assert.Equal(t, f.clock.Now().Add(caValidity), second.NotAfter)
		f.verified(t, second)
		// generation 1 is still listed and not revoked
		old := f.anchor(t, caOrgA, first.Id)
		assert.False(t, old.Signing)
		assert.Nil(t, old.RevokedAt)
		assert.True(t, pki.TrustedAt(old, f.clock.Now()))
		assert.Equal(t, other, f.signing(t, caOrgB))

		rotated := f.rotated(t)
		require.Len(t, rotated, 1)
		assert.Equal(t, pki.RotationExpiring, rotated[0].Reason)

		// the next run finds nothing
		assert.Zero(t, rotateDue(t, f))
		assert.Len(t, f.anchors(t, caOrgA), 2)
	})

	t.Run("an intermediate that an issuing CA signed that is not the active one", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		assert.Zero(t, rotateDue(t, f), "an issuing CA that is not active changes nothing")
		f.activate(t, next)
		f.rotated(t)

		assert.Equal(t, 1, rotateDue(t, f))
		second := f.signing(t, caOrgA)
		assert.Equal(t, 2, second.Generation)
		assert.Equal(t, next.Id, *second.IssuingCAId)
		f.verified(t, second)
		assert.Nil(t, f.anchor(t, caOrgA, first.Id).RevokedAt, "the old issuing CA is not revoked, and neither is what it signed")
		rotated := f.rotated(t)
		require.Len(t, rotated, 1)
		assert.Equal(t, pki.RotationIssuingCAChanged, rotated[0].Reason)

		assert.Zero(t, rotateDue(t, f))
	})

	t.Run("an org whose signing intermediate was revoked and not replaced", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		other := f.ensure(t, caOrgB)
		_, err := f.store.RevokeTrustAnchor(ctx, caOrgA, first.Id, "compromised", caNow)
		require.NoError(t, err)
		f.rotated(t)

		assert.Equal(t, 1, rotateDue(t, f))
		second := f.signing(t, caOrgA)
		require.NotNil(t, second)
		assert.Equal(t, 2, second.Generation)
		assert.Equal(t, other, f.signing(t, caOrgB))
		rotated := f.rotated(t)
		require.Len(t, rotated, 1)
		assert.Equal(t, pki.RotationRevoked, rotated[0].Reason)

		assert.Zero(t, rotateDue(t, f))
	})

	t.Run("an intermediate that ends with the issuing CA is not rotated again and again", func(t *testing.T) {
		f := newCAFixture(t)
		_, short := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(2, 0, 0))
		f.activate(t, short)
		first := f.ensure(t, caOrgA)
		require.Equal(t, caNow.AddDate(2, 0, 0), first.NotAfter)

		// inside the rotation window, and a new certificate would end at the same time
		f.clock.SetTime(first.NotAfter.Add(-caRotateBefore).Add(time.Hour))
		for range 3 {
			assert.Zero(t, rotateDue(t, f))
		}
		assert.Equal(t, first, f.signing(t, caOrgA))
		assert.Len(t, f.tenantKeys(t), 1)

		// the successor of the issuing CA renews it
		_, next := f.addIssuingCA(t, "station-issuing-g3", caNow.AddDate(10, 0, 0))
		f.activate(t, next)
		assert.Equal(t, 1, rotateDue(t, f))
		assert.Equal(t, 2, f.signing(t, caOrgA).Generation)
	})

	t.Run("an intermediate that was not capped is renewed once under an issuing CA that ends soon", func(t *testing.T) {
		f := newCAFixture(t)
		f.p.Config.LeafValidity = 24 * time.Hour
		// the issuing CA ends a hundred days after the first certificate of the tenant CA
		issuingEnds := caNow.Add(caValidity).AddDate(0, 0, 100)
		_, soon := f.addIssuingCA(t, "station-issuing-g2", issuingEnds)
		f.activate(t, soon)
		first := f.ensure(t, caOrgA)
		require.Equal(t, caNow.Add(caValidity), first.NotAfter)

		f.clock.SetTime(first.NotAfter.Add(-time.Hour))
		assert.Equal(t, 1, rotateDue(t, f))
		second := f.signing(t, caOrgA)
		assert.Equal(t, 2, second.Generation)
		assert.Equal(t, issuingEnds, second.NotAfter)
		// the new one is inside the rotation window too, and cannot live longer
		for range 3 {
			assert.Zero(t, rotateDue(t, f))
		}
		assert.Equal(t, second, f.signing(t, caOrgA))
	})

	t.Run("one org that fails does not stop the others", func(t *testing.T) {
		f := newCAFixture(t)
		f.addTenant(t, caOrgC, "coil", "cccc")
		for _, orgId := range []string{caOrgA, caOrgB, caOrgC} {
			f.ensure(t, orgId)
		}
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.activate(t, next)
		storeFails := errors.New("the database is gone")
		f.trust.failAdd = func(anchor *store.TrustAnchor) error {
			if anchor.OrgId == caOrgB {
				return storeFails
			}
			return nil
		}

		created, err := f.p.RotateDue(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1 tenant CAs were not renewed")
		assert.Equal(t, 2, created)
		assert.Equal(t, 2, f.signing(t, caOrgA).Generation)
		assert.Equal(t, 1, f.signing(t, caOrgB).Generation, "the org keeps the intermediate that it has")
		assert.Equal(t, 2, f.signing(t, caOrgC).Generation)

		f.trust.failAdd = nil
		assert.Equal(t, 1, rotateDue(t, f))
		assert.Equal(t, 2, f.signing(t, caOrgB).Generation)
	})

	t.Run("a run renews no more than its bound", func(t *testing.T) {
		f := newCAFixture(t)
		f.p.Config.MaxRotationsPerRun = 1
		f.addTenant(t, caOrgC, "coil", "cccc")
		firstA := f.ensure(t, caOrgA)
		f.ensure(t, caOrgB)
		f.ensure(t, caOrgC)
		// one org without a signing intermediate and two under the old issuing CA
		_, err := f.store.RevokeTrustAnchor(ctx, caOrgA, firstA.Id, "compromised", caNow)
		require.NoError(t, err)
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.activate(t, next)

		for run := 1; run <= 3; run++ {
			assert.Equal(t, 1, rotateDue(t, f), "run %d", run)
		}
		assert.Zero(t, rotateDue(t, f))
		for _, orgId := range []string{caOrgA, caOrgB, caOrgC} {
			assert.Equal(t, 2, f.signing(t, orgId).Generation)
		}
	})

	t.Run("an issuing CA that ends too soon ends the run", func(t *testing.T) {
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		f.ensure(t, caOrgB)
		_, short := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(0, 6, 0))
		f.activate(t, short)

		created, err := f.p.RotateDue(ctx)
		require.ErrorIs(t, err, pki.ErrIssuingCAExpiring)
		assert.Zero(t, created)
		assert.Equal(t, first, f.signing(t, caOrgA))
		assert.Len(t, f.tenantKeys(t), 2)
	})

	t.Run("a manager without a station PKI has nothing to do", func(t *testing.T) {
		// no key backend that creates keys, although an org is due
		f := newCAFixture(t)
		first := f.ensure(t, caOrgA)
		_, err := f.store.RevokeTrustAnchor(ctx, caOrgA, first.Id, "compromised", caNow)
		require.NoError(t, err)
		f.p.Keys = &pki.MultiKeyManager{Resolvers: map[string]pki.KeyResolver{pki.SchemeFile: f.keys}}
		assert.Zero(t, rotateDue(t, f))
		assert.Nil(t, f.signing(t, caOrgA))

		// no active issuing CA
		f = newCAFixture(t)
		_, err = f.store.RevokePlatformIssuingCA(ctx, f.ca.Id, caNow)
		require.NoError(t, err)
		assert.Zero(t, rotateDue(t, f))

		// a storage engine that keeps no station PKI
		f = newCAFixture(t)
		f.trust.notImplemented = true
		assert.Zero(t, rotateDue(t, f))
	})

	t.Run("a run that is cancelled ends", func(t *testing.T) {
		f := newCAFixture(t)
		f.ensure(t, caOrgA)
		_, next := f.addIssuingCA(t, "station-issuing-g2", caNow.AddDate(10, 0, 0))
		f.activate(t, next)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := f.p.RotateDue(cancelled)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, f.signing(t, caOrgA).Generation)
	})
}

func TestAutoProvisionerCreatesTheCAOfATenant(t *testing.T) {
	f := newCAFixture(t)
	auto := pki.NewAutoProvisioner(f.p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		auto.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	auto.RequestTenantCA(caOrgA)
	// an org that is no tenant is logged and nothing else
	auto.RequestTenantCA(caOrgC)
	require.Eventually(t, func() bool {
		anchor, err := f.store.GetSigningIntermediate(context.Background(), caOrgA)
		return err == nil && anchor != nil
	}, 30*time.Second, 5*time.Millisecond)
	assert.Equal(t, 1, f.signing(t, caOrgA).Generation)
	assert.Nil(t, f.signing(t, caOrgB), "only the org that was asked for")
	assert.Empty(t, f.anchors(t, caOrgC))
}

func TestRotateJob(t *testing.T) {
	f := newCAFixture(t)
	first := f.ensure(t, caOrgA)
	_, err := f.store.RevokeTrustAnchor(context.Background(), caOrgA, first.Id, "compromised", caNow)
	require.NoError(t, err)

	job := f.p.Job()
	assert.Equal(t, "pki-rotate", job.Name)
	assert.Equal(t, time.Hour, job.Interval)
	require.NoError(t, job.Run(context.Background()))
	assert.Equal(t, 2, f.signing(t, caOrgA).Generation)
}

// The keys of the tenant CAs are files that only their owner reads, like every key file.
func TestTenantKeysAreNotReadableByOthers(t *testing.T) {
	f := newCAFixture(t)
	f.ensure(t, caOrgA)
	files, err := filepath.Glob(filepath.Join(f.keyDir, caKeyPrefix+"*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	info, err := os.Stat(files[0])
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0o077)
}
