// SPDX-License-Identifier: Apache-2.0

package services_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	tlOrgA = "0193b2c4-0000-7000-8000-0000000000a1"
	tlOrgB = "0193b2c4-0000-7000-8000-0000000000b2"
	// tlDefaultOrg is the org of a manager in single-tenant mode
	tlDefaultOrg = "0193b2c4-0000-7000-8000-0000000000d4"

	// the charge station CP001 of org A ("aaaa") and CP002 of org B ("bbbb")
	tlStationA = "aaaa.CP001"
	tlStationB = "bbbb.CP002"

	tlFallbackOrg = "Platform Stations"
	tlCAValidity  = 43800 * time.Hour
)

var tlNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// tlTrust is the trust store of a test, which can be made to fail to record.
type tlTrust struct {
	store.TrustStore
	failRecord error
}

func (s *tlTrust) RecordIssuedCertificate(ctx context.Context, cert *store.IssuedCertificate) error {
	if s.failRecord != nil {
		return s.failRecord
	}
	return s.TrustStore.RecordIssuedCertificate(ctx, cert)
}

// tlCerts is the certificate table of a test, which can be made to fail.
type tlCerts struct {
	store.CertificateStore
	failSet error
}

func (s *tlCerts) SetCertificate(ctx context.Context, orgId, pemCertificate string) error {
	if s.failSet != nil {
		return s.failSet
	}
	return s.CertificateStore.SetCertificate(ctx, orgId, pemCertificate)
}

// tlCAs gives the CA of an org through change, which may alter it.
type tlCAs struct {
	services.TenantCAs
	change func(anchor *store.TrustAnchor)
}

func (c *tlCAs) EnsureTenantIntermediate(ctx context.Context, orgId string) (*store.TrustAnchor, error) {
	anchor, err := c.TenantCAs.EnsureTenantIntermediate(ctx, orgId)
	if err == nil && c.change != nil {
		changed := *anchor
		c.change(&changed)
		anchor = &changed
	}
	return anchor, err
}

// tlFixture is a station PKI of a test (a root and an active issuing CA whose key is in
// the key manager), the tenants A ("aaaa", accepting the organization "Acme") and B
// ("bbbb", with no config) with a charge station each, and the provider.
type tlFixture struct {
	clock       *clocktest.FakePassiveClock
	store       *inmemory.Store
	trust       *tlTrust
	certs       *tlCerts
	keys        *pki.FileKeyManager
	root        *pkitest.Certificate
	issuing     *pkitest.Certificate
	resolver    *tenancy.Resolver
	provisioner *pki.TenantCAProvisioner
	cas         *tlCAs
	provider    *services.TenantLocalChargeStationCertificateProvider
}

type tlOption func(f *tlFixture)

// tlSingleMode makes the manager of the fixture one for a single tenant: the charge
// station CP001 belongs to tlDefaultOrg, which is no tenant.
func tlSingleMode(f *tlFixture) {
	f.resolver.Mode = tenancy.ModeSingle
	f.provisioner.Config.DefaultOrgId = tlDefaultOrg
}

// tlNoIssuingCA leaves the station PKI without an active issuing CA.
func tlNoIssuingCA(f *tlFixture) {
	f.issuing = nil
}

func newTLFixture(t *testing.T, opts ...tlOption) *tlFixture {
	t.Helper()
	ctx := context.Background()
	clock := clocktest.NewFakePassiveClock(tlNow)
	s := inmemory.NewStore(clock)
	f := &tlFixture{
		clock: clock,
		store: s,
		trust: &tlTrust{TrustStore: s},
		certs: &tlCerts{CertificateStore: s},
		keys:  &pki.FileKeyManager{Dir: t.TempDir()},
		root:  pkitest.NewRoot(t, "Station Root", pkitest.Validity(tlNow.AddDate(-1, 0, 0), tlNow.AddDate(20, 0, 0))),
	}

	keyRef, err := f.keys.CreateSigningKey(ctx, "station-issuing-g1")
	require.NoError(t, err)
	signer, err := f.keys.Signer(ctx, keyRef)
	require.NoError(t, err)
	f.issuing = f.root.NewCAFor(t, "Station Issuing CA G1", signer.Public(),
		pkitest.Validity(tlNow.AddDate(0, -1, 0), tlNow.AddDate(10, 0, 0)),
		pkitest.Template(func(template *x509.Certificate) { template.MaxPathLen = 1 }))

	for _, tenant := range []*store.Tenant{
		{OrgId: tlOrgA, Path: store.OrgPathLabel(tlOrgA), Slug: "acme", OrgKey: "aaaa",
			ConfigVersion: 1, Config: json.RawMessage(`{"version":1,"accepted_cert_org_names":["Acme"]}`)},
		{OrgId: tlOrgB, Path: store.OrgPathLabel(tlOrgB), Slug: "bolt", OrgKey: "bbbb"},
	} {
		require.NoError(t, s.PutTenant(ctx, tenant))
	}
	require.NoError(t, s.SetChargeStationAuth(ctx, tlStationA, &store.ChargeStationAuth{SecurityProfile: store.TLSWithClientSideCertificates, OrgId: tlOrgA}))
	require.NoError(t, s.SetChargeStationAuth(ctx, tlStationB, &store.ChargeStationAuth{SecurityProfile: store.TLSWithClientSideCertificates, OrgId: tlOrgB}))

	f.resolver = &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: s, Stations: s, DefaultOrgId: tlDefaultOrg}
	f.provisioner = &pki.TenantCAProvisioner{
		Trust:   s,
		Tenants: s,
		Keys:    f.keys,
		Tx:      s,
		Events:  &events.OutboxEmitter{Store: s, Clock: clock, Product: events.Product},
		Clock:   clock,
		Config: pki.CAConfig{
			TenantKeyPrefix:      "station-tenant-",
			IntermediateValidity: tlCAValidity,
			RotateBefore:         4380 * time.Hour,
		},
	}
	f.cas = &tlCAs{TenantCAs: f.provisioner}
	f.provider = &services.TenantLocalChargeStationCertificateProvider{
		Trust:            f.trust,
		Certs:            f.certs,
		Tx:               s,
		Events:           &events.OutboxEmitter{Store: s, Clock: clock, Product: events.Product},
		Stations:         f.resolver,
		OrgNames:         &tenancy.ConfigProvider{Resolver: f.resolver},
		FallbackOrgNames: []string{tlFallbackOrg},
		CAs:              f.cas,
		Keys:             f.keys,
		Clock:            clock,
	}
	for _, opt := range opts {
		opt(f)
	}

	if f.issuing != nil {
		ca := &store.PlatformIssuingCA{CertificatePem: f.issuing.Pem, RootCertificatePem: f.root.Pem, KeyRef: keyRef}
		require.NoError(t, s.AddPlatformIssuingCA(ctx, ca))
		require.NoError(t, s.SetActivePlatformIssuingCA(ctx, ca.Id))
	}
	return f
}

// sign asks the provider for the certificate of the charge station.
func (f *tlFixture) sign(t *testing.T, stationKey, csr string) (string, error) {
	t.Helper()
	return f.provider.ProvideCertificate(context.Background(), services.CertificateTypeCSO, csr, stationKey)
}

// mustSign asks the provider for the certificate of the charge station, which it must
// give, and returns the chain.
func (f *tlFixture) mustSign(t *testing.T, stationKey, csr string) []*x509.Certificate {
	t.Helper()
	chainPem, err := f.sign(t, stationKey, csr)
	require.NoError(t, err)
	chain, err := pki.ParseCertificateChainPEM(chainPem)
	require.NoError(t, err)
	return chain
}

// ca returns the certificate of the signing CA of the org, nil when it has none.
func (f *tlFixture) ca(t *testing.T, orgId string) *x509.Certificate {
	t.Helper()
	anchor, err := f.store.GetSigningIntermediate(context.Background(), orgId)
	require.NoError(t, err)
	if anchor == nil {
		return nil
	}
	cert, err := pki.ParseCertificatePEM(anchor.CertificatePem)
	require.NoError(t, err)
	return cert
}

// anchors returns the certificates of the trust anchors of the org: what the gateway
// trusts for its charge stations.
func (f *tlFixture) anchors(t *testing.T, orgId string) []*x509.Certificate {
	t.Helper()
	anchors, err := f.store.ListTrustAnchors(context.Background(), orgId)
	require.NoError(t, err)
	certs := make([]*x509.Certificate, 0, len(anchors))
	for _, anchor := range anchors {
		if anchor.RevokedAt != nil {
			continue
		}
		cert, err := pki.ParseCertificatePEM(anchor.CertificatePem)
		require.NoError(t, err)
		certs = append(certs, cert)
	}
	return certs
}

// issued returns the register of the certificates of the charge station.
func (f *tlFixture) issued(t *testing.T, orgId, stationKey string) []*store.IssuedCertificate {
	t.Helper()
	certs, _, err := f.store.ListIssuedCertificates(context.Background(), orgId, stationKey, store.PageRequest{Limit: store.MaxPageLimit})
	require.NoError(t, err)
	return certs
}

// issuedEvents returns the payloads of the pki.certificate_issued events that were stored
// since the last call, after checking the envelope of each.
func (f *tlFixture) issuedEvents(t *testing.T) []events.PkiCertificateIssuedData {
	t.Helper()
	var payloads []events.PkiCertificateIssuedData
	_, err := f.store.RelayOutboxEvents(context.Background(), store.MaxOutboxEventListLimit,
		func(_ context.Context, stored []*store.OutboxEvent) (int, error) {
			for _, ev := range stored {
				if ev.Type != events.TypePkiCertificateIssued {
					continue
				}
				var payload events.PkiCertificateIssuedData
				require.NoError(t, json.Unmarshal(ev.Data, &payload))
				assert.Equal(t, payload.OrgId, ev.OrgId)
				assert.Equal(t, "urn:cpms:"+ev.OrgId+":station_certificate/"+payload.SerialNumber, ev.Subject)
				assert.Equal(t, "station:"+payload.StationKey, ev.Actor)
				payloads = append(payloads, payload)
			}
			return len(stored), nil
		})
	require.NoError(t, err)
	return payloads
}

// legacyCertificate returns the certificate of the org in the certificate table with the hash of
// cert, which the gateway looks up when a proxy in front of it terminates TLS.
func (f *tlFixture) legacyCertificate(t *testing.T, orgId string, cert *x509.Certificate) string {
	t.Helper()
	hash := sha256.Sum256(cert.Raw)
	stored, err := f.store.LookupCertificateForOrgs(context.Background(), []string{orgId}, base64.RawURLEncoding.EncodeToString(hash[:]))
	require.NoError(t, err)
	return stored
}

// assertNothingIssued checks that the org has no certificate in the register and that no
// pki.certificate_issued event was stored.
func (f *tlFixture) assertNothingIssued(t *testing.T, orgId, stationKey string) {
	t.Helper()
	assert.Empty(t, f.issued(t, orgId, stationKey))
	assert.Empty(t, f.issuedEvents(t))
}

func newP256(t *testing.T) crypto.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

// newCSR returns a certificate request in PEM, signed with key, for the template.
func newCSR(t *testing.T, key crypto.Signer, template *x509.CertificateRequest) string {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// stationCSR returns a certificate request of a new P-256 key for the common name and the
// organization.
func stationCSR(t *testing.T, commonName string, organization ...string) string {
	t.Helper()
	return newCSR(t, newP256(t), &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: commonName, Organization: organization},
	})
}

// verifyLikeGateway checks the chain that a charge station presents as the gateway
// checks it when the station connects with it: against the trust anchors of the org of the
// station only, as a TLS client certificate, with the common name of the station and an
// organization of acceptedOrgNames (not checked when it is nil).
func verifyLikeGateway(chain []*x509.Certificate, anchors []*x509.Certificate, clientId string, acceptedOrgNames []string, now time.Time) error {
	if len(chain) == 0 || len(anchors) == 0 {
		return errors.New("no certificate or no trust anchor")
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	for _, anchor := range anchors {
		roots.AddCert(anchor)
	}
	for _, cert := range chain[1:] {
		intermediates.AddCert(cert)
	}
	leaf := chain[0]
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return err
	}
	for _, verified := range chains {
		if len(verified) < 2 {
			return errors.New("the certificate is a trust anchor itself")
		}
	}
	if leaf.Subject.CommonName != clientId {
		return errors.New("bad common name")
	}
	if acceptedOrgNames != nil && !slices.ContainsFunc(leaf.Subject.Organization, func(o string) bool {
		return slices.Contains(acceptedOrgNames, o)
	}) {
		return errors.New("bad organization")
	}
	return nil
}

func TestTenantLocalSignsTheFirstRequestOfAnOrgWithANewCA(t *testing.T) {
	f := newTLFixture(t)
	require.Nil(t, f.ca(t, tlOrgA), "the org has no CA before its first request")

	chain := f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))

	ca := f.ca(t, tlOrgA)
	require.NotNil(t, ca, "the first request creates the CA of the org")
	require.Len(t, chain, 3, "the certificate, the CA of the org and the issuing CA")
	leaf := chain[0]
	assert.Equal(t, ca.Raw, chain[1].Raw)
	assert.Equal(t, f.issuing.Cert.Raw, chain[2].Raw)
	for _, cert := range chain {
		assert.NotEqual(t, f.root.Cert.Raw, cert.Raw, "the root is never in the chain")
		assert.False(t, bytes.Equal(cert.RawSubject, cert.RawIssuer), "no self-signed certificate in the chain")
	}

	assert.Equal(t, "CP001", leaf.Subject.CommonName)
	assert.Equal(t, []string{"Acme"}, leaf.Subject.Organization)
	require.NoError(t, leaf.CheckSignatureFrom(ca))

	// the charge station can build the chain to the root of the platform
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(f.root.Cert)
	intermediates.AddCert(chain[1])
	intermediates.AddCert(chain[2])
	_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: tlNow,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	require.NoError(t, err)

	// the register has it, with the serial number and the issuer in their stored forms
	issued := f.issued(t, tlOrgA, tlStationA)
	require.Len(t, issued, 1)
	assert.Equal(t, tlOrgA, issued[0].OrgId)
	assert.Equal(t, tlStationA, issued[0].StationKey)
	assert.Equal(t, leaf.SerialNumber.Text(16), issued[0].SerialNumber)
	assert.True(t, store.IsCertificateSerialNumber(issued[0].SerialNumber))
	assert.Equal(t, pki.FingerprintSHA256(ca), issued[0].IssuerFingerprintSHA256)
	assert.Equal(t, pki.FingerprintSHA256(leaf), issued[0].FingerprintSHA256)
	assert.True(t, leaf.NotBefore.Equal(issued[0].NotBefore))
	assert.True(t, leaf.NotAfter.Equal(issued[0].NotAfter))
	assert.Nil(t, issued[0].RevokedAt)

	// the event, with the same facts
	assert.Equal(t, []events.PkiCertificateIssuedData{{
		OrgId:                   tlOrgA,
		StationKey:              tlStationA,
		StationId:               "CP001",
		SerialNumber:            issued[0].SerialNumber,
		IssuerFingerprintSHA256: issued[0].IssuerFingerprintSHA256,
		FingerprintSHA256:       issued[0].FingerprintSHA256,
		NotBefore:               leaf.NotBefore.UTC(),
		NotAfter:                leaf.NotAfter.UTC(),
	}}, f.issuedEvents(t))

	// the certificate table that the gateway looks a hash up in
	assert.Equal(t, store.EncodeCertificatePEM(leaf), f.legacyCertificate(t, tlOrgA, leaf))

	// a second request is signed by the same CA, with another serial number
	second := f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
	assert.Equal(t, ca.Raw, second[1].Raw)
	assert.NotEqual(t, leaf.SerialNumber, second[0].SerialNumber)
	assert.Len(t, f.issued(t, tlOrgA, tlStationA), 2)
}

func TestTenantLocalCertificateIsAcceptedByTheGatewayOfItsOrgOnly(t *testing.T) {
	f := newTLFixture(t)
	chain := f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
	chainB := f.mustSign(t, tlStationB, stationCSR(t, "CP002", "Bolt Energy"))

	// as the gateway checks a charge station of org A: the anchors of org A, the common
	// name of the station, the organizations that the tenant accepts
	require.NoError(t, verifyLikeGateway(chain, f.anchors(t, tlOrgA), "CP001", []string{"Acme"}, tlNow))
	// tenant B was never sent a config: its list is empty, and the gateway does not check
	// the organization
	require.NoError(t, verifyLikeGateway(chainB, f.anchors(t, tlOrgB), "CP002", nil, tlNow))

	// never with the CA of another org
	require.NotEmpty(t, f.anchors(t, tlOrgB))
	err := verifyLikeGateway(chain, f.anchors(t, tlOrgB), "CP001", nil, tlNow)
	var unknownAuthority x509.UnknownAuthorityError
	require.ErrorAs(t, err, &unknownAuthority)
	require.ErrorAs(t, verifyLikeGateway(chainB, f.anchors(t, tlOrgA), "CP002", nil, tlNow), &unknownAuthority)

	// nor at a time outside its validity
	require.Error(t, verifyLikeGateway(chain, f.anchors(t, tlOrgA), "CP001", nil, chain[0].NotAfter.Add(time.Second)))
}

func TestTenantLocalCertificateHasNothingOfTheRequestButSubjectAndKey(t *testing.T) {
	f := newTLFixture(t)
	key := newP256(t)
	oidEmail := asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 1}
	basicConstraintsCA, err := asn1.Marshal(struct {
		IsCA       bool `asn1:"optional"`
		MaxPathLen int  `asn1:"optional,default:-1"`
	}{IsCA: true, MaxPathLen: 2})
	require.NoError(t, err)
	keyCertSign, err := asn1.Marshal(asn1.BitString{Bytes: []byte{0x06}, BitLength: 7})
	require.NoError(t, err)
	csr := newCSR(t, key, &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName: "CP001", Organization: []string{"Acme"}, OrganizationalUnit: []string{"Depot 4"},
			Country: []string{"DE"}, Locality: []string{"Berlin"}, SerialNumber: "SN-1",
			ExtraNames: []pkix.AttributeTypeAndValue{{Type: oidEmail, Value: "ops@example.com"}},
		},
		DNSNames:       []string{"cp001.example.com", "*.example.com"},
		EmailAddresses: []string{"ops@example.com"},
		IPAddresses:    []net.IP{net.ParseIP("10.0.0.1")},
		ExtraExtensions: []pkix.Extension{
			{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Critical: true, Value: basicConstraintsCA},
			{Id: asn1.ObjectIdentifier{2, 5, 29, 15}, Critical: true, Value: keyCertSign},
			{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 99999, 1}, Value: []byte{0x05, 0x00}},
		},
	})

	chain := f.mustSign(t, tlStationA, csr)
	leaf := chain[0]

	assert.Equal(t, key.Public(), leaf.PublicKey)
	assert.Equal(t, pkix.Name{
		CommonName: "CP001", Organization: []string{"Acme"}, OrganizationalUnit: []string{"Depot 4"},
		Country: []string{"DE"}, Locality: []string{"Berlin"}, SerialNumber: "SN-1",
	}.String(), leaf.Subject.String(), "the subject without the attribute that it does not know")
	for _, attribute := range leaf.Subject.Names {
		assert.False(t, attribute.Type.Equal(oidEmail), "no e-mail address attribute")
	}
	assert.Empty(t, leaf.DNSNames)
	assert.Empty(t, leaf.EmailAddresses)
	assert.Empty(t, leaf.IPAddresses)
	assert.Empty(t, leaf.URIs)
	assert.True(t, leaf.BasicConstraintsValid)
	assert.False(t, leaf.IsCA, "never a CA")
	assert.Equal(t, x509.KeyUsageDigitalSignature, leaf.KeyUsage)
	assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, leaf.ExtKeyUsage)
	assert.Empty(t, leaf.UnknownExtKeyUsage)

	allowed := []string{"2.5.29.15", "2.5.29.37", "2.5.29.19", "2.5.29.35", "2.5.29.14"}
	for _, extension := range leaf.Extensions {
		assert.Contains(t, allowed, extension.Id.String(), "an extension that the provider sets")
	}
}

func TestTenantLocalKeyUsageOfAnRSAKey(t *testing.T) {
	f := newTLFixture(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	chain := f.mustSign(t, tlStationA, newCSR(t, key, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "CP001", Organization: []string{"Acme"}},
	}))
	assert.Equal(t, x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment, chain[0].KeyUsage)
}

func TestTenantLocalValidity(t *testing.T) {
	t.Run("from five minutes ago for the validity of the provider", func(t *testing.T) {
		f := newTLFixture(t)
		f.provider.Validity = 90 * 24 * time.Hour

		leaf := f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))[0]
		assert.Equal(t, tlNow.Add(-5*time.Minute), leaf.NotBefore)
		assert.Equal(t, tlNow.Add(90*24*time.Hour), leaf.NotAfter)
	})

	t.Run("a year when the provider is not told", func(t *testing.T) {
		f := newTLFixture(t)
		leaf := f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))[0]
		assert.Equal(t, tlNow.Add(services.DefaultTenantLocalValidity), leaf.NotAfter)
	})

	t.Run("never beyond the CA that signs it", func(t *testing.T) {
		f := newTLFixture(t)
		f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
		ca := f.ca(t, tlOrgA)

		// half a year before the end of the CA, which the provisioner still uses
		later := ca.NotAfter.Add(-180 * 24 * time.Hour)
		f.clock.SetTime(later)
		leaf := f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))[0]

		require.Equal(t, ca.Raw, f.ca(t, tlOrgA).Raw, "the same CA signed it")
		assert.Equal(t, ca.NotAfter, leaf.NotAfter)
		assert.Equal(t, later.Add(-5*time.Minute).UTC(), leaf.NotBefore)
		require.NoError(t, verifyLikeGateway([]*x509.Certificate{leaf}, f.anchors(t, tlOrgA), "CP001", nil, later))
	})
}

func TestTenantLocalRefusesACommonNameThatIsNotTheStationId(t *testing.T) {
	oidCommonName := asn1.ObjectIdentifier{2, 5, 4, 3}
	tests := map[string]*x509.CertificateRequest{
		"another station":  {Subject: pkix.Name{CommonName: "CP002", Organization: []string{"Acme"}}},
		"the station key":  {Subject: pkix.Name{CommonName: tlStationA, Organization: []string{"Acme"}}},
		"another case":     {Subject: pkix.Name{CommonName: "cp001", Organization: []string{"Acme"}}},
		"a space after it": {Subject: pkix.Name{CommonName: "CP001 ", Organization: []string{"Acme"}}},
		"no common name":   {Subject: pkix.Name{Organization: []string{"Acme"}}},
		// pkix.Name writes the common names of ExtraNames instead of CommonName
		"two common names":   {Subject: pkix.Name{Organization: []string{"Acme"}, ExtraNames: []pkix.AttributeTypeAndValue{{Type: oidCommonName, Value: "CP001"}, {Type: oidCommonName, Value: "CP001"}}}},
		"one other, one CN":  {Subject: pkix.Name{Organization: []string{"Acme"}, ExtraNames: []pkix.AttributeTypeAndValue{{Type: oidCommonName, Value: "CP002"}, {Type: oidCommonName, Value: "CP001"}}}},
		"only in a DNS name": {Subject: pkix.Name{Organization: []string{"Acme"}}, DNSNames: []string{"CP001"}},
	}
	for name, template := range tests {
		t.Run(name, func(t *testing.T) {
			f := newTLFixture(t)
			chain, err := f.sign(t, tlStationA, newCSR(t, newP256(t), template))
			require.ErrorIs(t, err, services.ErrCommonNameMismatch)
			assert.Empty(t, chain)
			assert.Nil(t, f.ca(t, tlOrgA), "no CA is created for a request that is refused")
			f.assertNothingIssued(t, tlOrgA, tlStationA)
		})
	}
}

func TestTenantLocalOrganization(t *testing.T) {
	tests := map[string]struct {
		// config of tenant A; "" leaves the one of the fixture (accepting "Acme")
		config       string
		fallback     []string
		organization []string
		accepted     bool
	}{
		"accepted by the tenant":              {organization: []string{"Acme"}, accepted: true},
		"one of two accepted":                 {organization: []string{"Other", "Acme"}, accepted: true},
		"not accepted by the tenant":          {organization: []string{"Other"}},
		"none, the tenant has a list":         {},
		"another case":                        {organization: []string{"acme"}},
		"the fallback, the tenant has a list": {organization: []string{tlFallbackOrg}},
		"an empty list of the tenant: any":    {config: `{"version":2,"accepted_cert_org_names":[]}`, organization: []string{"Anything"}, accepted: true},
		"an empty list of the tenant: none":   {config: `{"version":2,"accepted_cert_org_names":[]}`, accepted: true},
		// a config without the list is an empty list, as for the gateway
		"a config without a list: any": {config: `{"version":2}`, organization: []string{"Anything"}, accepted: true},
		// a config that cannot be read has no list: the names of the gateway apply
		"an unreadable config: the fallback": {config: `{"version":2,"accepted_cert_org_names":"Acme"}`, organization: []string{tlFallbackOrg}, accepted: true},
		"an unreadable config: another":      {config: `{"version":2,"accepted_cert_org_names":"Acme"}`, organization: []string{"Acme"}},
		"an unreadable config, no fallback":  {config: `{"version":2,"accepted_cert_org_names":"Acme"}`, fallback: []string{}, organization: []string{tlFallbackOrg}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newTLFixture(t)
			if tc.config != "" {
				tenant, err := f.store.GetTenant(context.Background(), tlOrgA)
				require.NoError(t, err)
				tenant.ConfigVersion, tenant.Config = 2, json.RawMessage(tc.config)
				require.NoError(t, f.store.PutTenant(context.Background(), tenant))
			}
			if tc.fallback != nil {
				f.provider.FallbackOrgNames = tc.fallback
			}

			chain, err := f.sign(t, tlStationA, stationCSR(t, "CP001", tc.organization...))
			if tc.accepted {
				require.NoError(t, err)
				assert.Len(t, f.issued(t, tlOrgA, tlStationA), 1)
				return
			}
			require.ErrorIs(t, err, services.ErrOrganizationRejected)
			assert.Empty(t, chain)
			assert.Nil(t, f.ca(t, tlOrgA))
			f.assertNothingIssued(t, tlOrgA, tlStationA)
		})
	}
}

func TestTenantLocalRefusesARequestItCannotTrust(t *testing.T) {
	subject := &x509.CertificateRequest{Subject: pkix.Name{CommonName: "CP001", Organization: []string{"Acme"}}}
	ecKey := func(curve elliptic.Curve) func(t *testing.T) crypto.Signer {
		return func(t *testing.T) crypto.Signer {
			key, err := ecdsa.GenerateKey(curve, rand.Reader)
			require.NoError(t, err)
			return key
		}
	}
	keyTests := map[string]struct {
		key     func(t *testing.T) crypto.Signer
		allowed bool
	}{
		"ECDSA P-256": {key: ecKey(elliptic.P256()), allowed: true},
		"ECDSA P-384": {key: ecKey(elliptic.P384()), allowed: true},
		"ECDSA P-224": {key: ecKey(elliptic.P224())},
		"ECDSA P-521": {key: ecKey(elliptic.P521())},
		"RSA 1024": {key: func(t *testing.T) crypto.Signer {
			key, err := rsa.GenerateKey(rand.Reader, 1024)
			require.NoError(t, err)
			return key
		}},
		"Ed25519": {key: func(t *testing.T) crypto.Signer {
			_, key, err := ed25519.GenerateKey(rand.Reader)
			require.NoError(t, err)
			return key
		}},
	}
	for name, tc := range keyTests {
		t.Run(name, func(t *testing.T) {
			f := newTLFixture(t)
			_, err := f.sign(t, tlStationA, newCSR(t, tc.key(t), subject))
			if tc.allowed {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, services.ErrUnsupportedCSRKey)
			f.assertNothingIssued(t, tlOrgA, tlStationA)
		})
	}

	valid := newCSR(t, newP256(t), subject)
	block, _ := pem.Decode([]byte(valid))
	require.NotNil(t, block)
	// the common name changed after the request was signed
	tampered := bytes.Replace(block.Bytes, []byte("CP001"), []byte("CP002"), 1)
	require.NotEqual(t, block.Bytes, tampered)
	certificate := pkitest.NewRoot(t, "CP001")

	csrTests := map[string]string{
		"a signature that does not verify": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: tampered})),
		"no PEM":                           "CP001",
		"empty":                            "",
		"not DER":                          string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: []byte("CP001")})),
		"a certificate":                    certificate.Pem,
		"a certificate as a request":       string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: certificate.Cert.Raw})),
		"two requests":                     valid + newCSR(t, newP256(t), subject),
		"text after it":                    valid + "CP001\n",
		"PEM headers": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST",
			Headers: map[string]string{"Proc-Type": "4,ENCRYPTED"}, Bytes: block.Bytes})),
	}
	for name, csr := range csrTests {
		t.Run(name, func(t *testing.T) {
			f := newTLFixture(t)
			chain, err := f.sign(t, tlStationA, csr)
			require.ErrorIs(t, err, services.ErrInvalidCSR)
			assert.Empty(t, chain)
			assert.Nil(t, f.ca(t, tlOrgA))
			f.assertNothingIssued(t, tlOrgA, tlStationA)
		})
	}

	t.Run("white space around it", func(t *testing.T) {
		f := newTLFixture(t)
		_, err := f.sign(t, tlStationA, "\n"+valid+"\n\n")
		require.NoError(t, err)
	})
}

func TestTenantLocalSignsNoV2GCertificate(t *testing.T) {
	f := newTLFixture(t)
	chain, err := f.provider.ProvideCertificate(context.Background(), services.CertificateTypeV2G,
		stationCSR(t, "CP001", "Acme"), tlStationA)
	require.ErrorIs(t, err, services.ErrCertificateTypeNotSupported)
	assert.Empty(t, chain)
	assert.Nil(t, f.ca(t, tlOrgA))
	f.assertNothingIssued(t, tlOrgA, tlStationA)
}

func TestTenantLocalRefusesAKeyThatIsNotTheOneOfTheCA(t *testing.T) {
	f := newTLFixture(t)
	otherRef, err := f.keys.CreateSigningKey(context.Background(), "station-other")
	require.NoError(t, err)

	tests := map[string]func(anchor *store.TrustAnchor){
		"another key":   func(anchor *store.TrustAnchor) { anchor.KeyRef = &otherRef },
		"no key":        func(anchor *store.TrustAnchor) { anchor.KeyRef = nil },
		"a missing key": func(anchor *store.TrustAnchor) { missing := "file://station-missing"; anchor.KeyRef = &missing },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			f.cas.change = change
			chain, err := f.sign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
			require.Error(t, err)
			if name != "a missing key" {
				require.ErrorIs(t, err, pki.ErrKeyUnusable)
			}
			assert.NotContains(t, err.Error(), otherRef, "no key reference in the error")
			assert.Empty(t, chain)
			f.assertNothingIssued(t, tlOrgA, tlStationA)
		})
	}
}

func TestTenantLocalIgnoresTheStatusOfTheTenant(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			f := newTLFixture(t)
			changed, err := f.store.SetTenantStatus(context.Background(), tlOrgA, status)
			require.NoError(t, err)
			require.True(t, changed)

			chain := f.mustSign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
			require.NoError(t, verifyLikeGateway(chain, f.anchors(t, tlOrgA), "CP001", []string{"Acme"}, tlNow))
			assert.Len(t, f.issued(t, tlOrgA, tlStationA), 1)
		})
	}
}

func TestTenantLocalWithoutAnIssuingCA(t *testing.T) {
	f := newTLFixture(t, tlNoIssuingCA)
	chain, err := f.sign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
	require.ErrorIs(t, err, pki.ErrNoIssuingCA)
	assert.Empty(t, chain)
	assert.Nil(t, f.ca(t, tlOrgA))
	f.assertNothingIssued(t, tlOrgA, tlStationA)
}

func TestTenantLocalHandsOutNothingThatIsNotRecorded(t *testing.T) {
	failure := errors.New("the database is gone")

	t.Run("the register", func(t *testing.T) {
		f := newTLFixture(t)
		f.trust.failRecord = failure
		chain, err := f.sign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
		require.ErrorIs(t, err, failure)
		assert.Empty(t, chain)
		f.assertNothingIssued(t, tlOrgA, tlStationA)
	})

	t.Run("the certificate table", func(t *testing.T) {
		f := newTLFixture(t)
		f.certs.failSet = failure
		chain, err := f.sign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
		require.ErrorIs(t, err, failure)
		assert.Empty(t, chain)
		assert.Empty(t, f.issuedEvents(t), "the event is not stored without the rest")
	})

	t.Run("the event", func(t *testing.T) {
		f := newTLFixture(t)
		f.provider.Events = failingEmitter{err: failure}
		chain, err := f.sign(t, tlStationA, stationCSR(t, "CP001", "Acme"))
		require.ErrorIs(t, err, failure)
		assert.Empty(t, chain)
		f.assertNothingIssued(t, tlOrgA, tlStationA)
	})
}

type failingEmitter struct{ err error }

func (e failingEmitter) Emit(context.Context, ...events.Event) error { return e.err }

func TestTenantLocalInSingleTenantMode(t *testing.T) {
	f := newTLFixture(t, tlSingleMode)

	// the key of a charge station is its id, also with a "."
	for _, stationId := range []string{"CP001", "site.CP003"} {
		chain := f.mustSign(t, stationId, stationCSR(t, stationId, tlFallbackOrg))
		assert.Equal(t, stationId, chain[0].Subject.CommonName)
		require.NoError(t, verifyLikeGateway(chain, f.anchors(t, tlDefaultOrg), stationId, []string{tlFallbackOrg}, tlNow))
		assert.Len(t, f.issued(t, tlDefaultOrg, stationId), 1)
	}
	assert.NotNil(t, f.ca(t, tlDefaultOrg), "the default org has the CA")
	assert.Nil(t, f.ca(t, tlOrgA))

	_, err := f.sign(t, "CP001", stationCSR(t, "CP001", "Acme"))
	require.ErrorIs(t, err, services.ErrOrganizationRejected, "no tenant list in single mode: the fallback")
}

func TestTenantLocalErrorsHoldNoRequest(t *testing.T) {
	f := newTLFixture(t)
	csr := stationCSR(t, "CP002", "Acme")
	_, err := f.sign(t, tlStationA, csr)
	require.Error(t, err)
	assert.False(t, strings.Contains(err.Error(), "BEGIN"), "no PEM in the error")
}
