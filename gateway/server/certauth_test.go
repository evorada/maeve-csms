// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/x509"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/gateway/registry"
)

// testPKI is the PKI of a platform with two tenants, as the manager keeps it:
//
//	root ── issuing ─┬─ tenantA   (the anchor of tenant A)
//	                 └─ tenantB   (the anchor of tenant B)
//	uploaded                      (a CA of its own that tenant A uploaded: an anchor of A)
//
// The root and the issuing CA are above the anchors and shared by the tenants: they are
// never an anchor of a tenant.
type testPKI struct {
	root, issuing, tenantA, tenantB, uploaded *CertAuthority
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	root := NewRootCA(t, CertSpec{CommonName: "Platform Root CA"})
	issuing := root.NewCA(t, CertSpec{CommonName: "Platform Issuing CA"})
	return &testPKI{
		root:     root,
		issuing:  issuing,
		tenantA:  issuing.NewCA(t, CertSpec{CommonName: "Tenant A CA"}),
		tenantB:  issuing.NewCA(t, CertSpec{CommonName: "Tenant B CA"}),
		uploaded: NewRootCA(t, CertSpec{CommonName: "Uploaded CA"}),
	}
}

// trustOfA is the trust of tenant A with the revoked certificates.
func (p *testPKI) trustOfA(revoked ...registry.RevokedCertificate) *registry.TenantTrust {
	return registry.NewTenantTrust("org-a", []*x509.Certificate{p.tenantA.Cert, p.uploaded.Cert}, revoked)
}

// stationOfA is the charge station CP001 of tenant A, which has no check of the
// organisation of a certificate.
func stationOfA() *registry.ChargeStation {
	return &registry.ChargeStation{
		ClientId:          "CP001",
		StationKey:        "aaaa.CP001",
		OrgId:             "org-a",
		OrgKey:            "aaaa",
		SecurityProfile:   registry.TLSWithClientSideCertificates,
		HasTenantOrgNames: true,
	}
}

// singleTenantStation is the charge station CP001 of a manager in single-tenant mode,
// which names no org key and no organisation names.
func singleTenantStation() *registry.ChargeStation {
	return &registry.ChargeStation{
		ClientId:        "CP001",
		StationKey:      "CP001",
		OrgId:           "org-default",
		SecurityProfile: registry.TLSWithClientSideCertificates,
	}
}

func leafOf(t *testing.T, ca *CertAuthority, spec CertSpec) *x509.Certificate {
	t.Helper()
	cert, _ := ca.NewLeaf(t, spec)
	return cert
}

func verifyAt(peer []*x509.Certificate, cs *registry.ChargeStation, trust *registry.TenantTrust, fallback *x509.CertPool, now time.Time) certFailure {
	failure, _ := verifyStationCertificate(peer, cs, trust, fallback, []string{"Thoughtworks"}, now)
	return failure
}

func TestCertificateOfTheTenantIsAccepted(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()

	fromPlatform := leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001"})
	fromUploaded := leafOf(t, pki.uploaded, CertSpec{CommonName: "CP001"})

	cases := map[string][]*x509.Certificate{
		"issued by the CA of the tenant":                    {fromPlatform},
		"with the CA of the tenant presented":               {fromPlatform, pki.tenantA.Cert},
		"with the whole chain up to the root presented":     {fromPlatform, pki.tenantA.Cert, pki.issuing.Cert, pki.root.Cert},
		"issued by the CA that the tenant uploaded":         {fromUploaded},
		"with the uploaded CA presented":                    {fromUploaded, pki.uploaded.Cert},
		"with certificates presented that do not belong":    {fromPlatform, pki.tenantB.Cert, pki.uploaded.Cert},
		"with a missing certificate among the presented":    {fromPlatform, nil, pki.tenantA.Cert},
		"with the certificate itself presented once more":   {fromPlatform, fromPlatform},
		"with the certificates presented in another order":  {fromPlatform, pki.root.Cert, pki.issuing.Cert, pki.tenantA.Cert},
		"with the same certificate presented more than one": {fromPlatform, pki.tenantA.Cert, pki.tenantA.Cert},
	}
	for name, peer := range cases {
		t.Run(name, func(t *testing.T) {
			failure, err := verifyStationCertificate(peer, stationOfA(), pki.trustOfA(), nil, nil, now)
			assert.NoError(t, err)
			assert.Equal(t, certAccepted, failure)
		})
	}
}

// The anchors of the org of the station are the only roots. What a charge station
// presents after its certificate never becomes one, also not the CAs above the anchors
// that every tenant chains to.
func TestCertificateOfAnotherTenantIsNotAccepted(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()

	// a certificate that names the station CP001 of tenant A in every way that a
	// certificate can, issued under the CA of tenant B
	ofTenantB := leafOf(t, pki.tenantB, CertSpec{CommonName: "CP001"})
	// a CA that tenant B made with the name of the CA of tenant A
	impostor := pki.tenantB.NewCA(t, CertSpec{CommonName: "Tenant A CA"})
	selfSignedImpostor := NewRootCA(t, CertSpec{CommonName: "Tenant A CA"})
	stranger := NewRootCA(t, CertSpec{CommonName: "Some CA"})

	cases := map[string][]*x509.Certificate{
		"alone":                                {ofTenantB},
		"with its chain up to the shared root": {ofTenantB, pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert},
		"with the CA of tenant A presented":    {ofTenantB, pki.tenantA.Cert, pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert},
		"issued by the shared issuing CA":      {leafOf(t, pki.issuing, CertSpec{CommonName: "CP001"}), pki.issuing.Cert, pki.root.Cert},
		"issued by the shared root":            {leafOf(t, pki.root, CertSpec{CommonName: "CP001"}), pki.root.Cert},
		"issued by a CA with the name of the CA of tenant A, under tenant B": {
			leafOf(t, impostor, CertSpec{CommonName: "CP001"}), impostor.Cert, pki.tenantB.Cert, pki.issuing.Cert, pki.root.Cert,
		},
		"issued by a self-signed CA with the name of the CA of tenant A": {
			leafOf(t, selfSignedImpostor, CertSpec{CommonName: "CP001"}), selfSignedImpostor.Cert,
		},
		"issued by a CA that nobody knows": {leafOf(t, stranger, CertSpec{CommonName: "CP001"}), stranger.Cert},
	}
	for name, peer := range cases {
		t.Run(name, func(t *testing.T) {
			failure, err := verifyStationCertificate(peer, stationOfA(), pki.trustOfA(), nil, nil, now)
			assert.Equal(t, certUntrustedChain, failure)
			assert.Error(t, err, "the reason of the chain verification is returned for the log")
		})
	}

	// the same certificate is the certificate of the station CP001 of tenant B
	trustOfB := registry.NewTenantTrust("org-b", []*x509.Certificate{pki.tenantB.Cert}, nil)
	stationOfB := stationOfA()
	stationOfB.OrgId, stationOfB.OrgKey, stationOfB.StationKey = "org-b", "bbbb", "bbbb.CP001"
	assert.Equal(t, certAccepted, verifyAt([]*x509.Certificate{ofTenantB}, stationOfB, trustOfB, nil, now))
}

// The fallback roots of the gateway (--tls-trust-cert) are never the roots of a charge
// station of a tenant, whatever its org has or does not have.
func TestFallbackRootsAreNotUsedForATenant(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()
	fallback := CertPoolOf(pki.root.Cert, pki.issuing.Cert, pki.tenantB.Cert)
	ofTenantB := []*x509.Certificate{leafOf(t, pki.tenantB, CertSpec{CommonName: "CP001"}), pki.tenantB.Cert}

	// tenant A has anchors: the certificate must chain to one of them
	assert.Equal(t, certUntrustedChain, verifyAt(ofTenantB, stationOfA(), pki.trustOfA(), fallback, now))

	// tenant A has none: nothing is trusted
	for name, trust := range map[string]*registry.TenantTrust{
		"the manager keeps no trust": nil,
		"an org without anchors":     registry.NewTenantTrust("org-a", nil, nil),
		"an org with revoked certificates only": registry.NewTenantTrust("org-a", nil, []registry.RevokedCertificate{
			{IssuerFingerprint: registry.CertificateFingerprint(pki.tenantA.Cert), SerialNumber: "1"},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			failure, err := verifyStationCertificate(ofTenantB, stationOfA(), trust, fallback, nil, now)
			assert.NoError(t, err)
			assert.Equal(t, certNoTrustAnchors, failure)
		})
	}
}

// An anchor that the manager no longer serves (a revoked CA of a tenant, a rotated-out
// generation) is not trusted any more; a generation that it still serves is.
func TestOnlyTheAnchorsThatAreServedAreTrusted(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()
	nextGeneration := pki.issuing.NewCA(t, CertSpec{CommonName: "Tenant A CA"})

	fromFirst := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001"}), pki.tenantA.Cert}
	fromNext := []*x509.Certificate{leafOf(t, nextGeneration, CertSpec{CommonName: "CP001"}), nextGeneration.Cert}

	// during a rotation both generations are anchors
	rotating := registry.NewTenantTrust("org-a", []*x509.Certificate{pki.tenantA.Cert, nextGeneration.Cert}, nil)
	assert.Equal(t, certAccepted, verifyAt(fromFirst, stationOfA(), rotating, nil, now))
	assert.Equal(t, certAccepted, verifyAt(fromNext, stationOfA(), rotating, nil, now))

	// the first generation was revoked: the manager leaves it out
	rotated := registry.NewTenantTrust("org-a", []*x509.Certificate{nextGeneration.Cert}, nil)
	assert.Equal(t, certUntrustedChain, verifyAt(fromFirst, stationOfA(), rotated, nil, now))
	assert.Equal(t, certAccepted, verifyAt(fromNext, stationOfA(), rotated, nil, now))
}

func TestCertificateMustBeValidAndForClientAuthentication(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()

	cases := []struct {
		name string
		spec CertSpec
		at   time.Time
		want certFailure
	}{
		{
			name: "valid now",
			spec: CertSpec{CommonName: "CP001", NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Minute)},
			at:   now,
			want: certAccepted,
		},
		{
			name: "expired",
			spec: CertSpec{CommonName: "CP001", NotBefore: now.Add(-time.Hour), NotAfter: now.Add(-time.Minute)},
			at:   now,
			want: certUntrustedChain,
		},
		{
			name: "not valid yet",
			spec: CertSpec{CommonName: "CP001", NotBefore: now.Add(time.Minute), NotAfter: now.Add(time.Hour)},
			at:   now,
			want: certUntrustedChain,
		},
		{
			name: "expired at the time of the connection, not at the time of the test",
			spec: CertSpec{CommonName: "CP001", NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Minute)},
			at:   now.Add(2 * time.Minute),
			want: certUntrustedChain,
		},
		{
			name: "for server authentication only",
			spec: CertSpec{CommonName: "CP001", ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}},
			at:   now,
			want: certUntrustedChain,
		},
		{
			name: "for client and server authentication",
			spec: CertSpec{CommonName: "CP001", ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}},
			at:   now,
			want: certAccepted,
		},
		{
			// a certificate without extended key usages is for every use
			name: "without an extended key usage",
			spec: CertSpec{CommonName: "CP001", ExtKeyUsage: []x509.ExtKeyUsage{}},
			at:   now,
			want: certAccepted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer := []*x509.Certificate{leafOf(t, pki.tenantA, tc.spec)}
			assert.Equal(t, tc.want, verifyAt(peer, stationOfA(), pki.trustOfA(), nil, tc.at))
		})
	}

	t.Run("under an anchor that has expired", func(t *testing.T) {
		expired := NewRootCA(t, CertSpec{CommonName: "Old CA", NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(-time.Hour)})
		trust := registry.NewTenantTrust("org-a", []*x509.Certificate{expired.Cert}, nil)
		peer := []*x509.Certificate{leafOf(t, expired, CertSpec{CommonName: "CP001"})}
		assert.Equal(t, certUntrustedChain, verifyAt(peer, stationOfA(), trust, nil, now))
	})
}

// The certificate of a charge station does not make its holder a CA: what is signed with
// the key of a charge station is not trusted.
func TestCertificateOfAStationIssuesNoCertificates(t *testing.T) {
	pki := newTestPKI(t)
	other, otherKey := pki.tenantA.NewLeaf(t, CertSpec{CommonName: "CP002"})
	forged := (&CertAuthority{Cert: other, Key: otherKey}).NewCA(t, CertSpec{CommonName: "CP001"})
	forgedLeaf := leafOf(t, &CertAuthority{Cert: other, Key: otherKey}, CertSpec{CommonName: "CP001"})

	for name, peer := range map[string][]*x509.Certificate{
		"a certificate":    {forgedLeaf, other, pki.tenantA.Cert},
		"a CA certificate": {forged.Cert, other, pki.tenantA.Cert},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, certUntrustedChain, verifyAt(peer, stationOfA(), pki.trustOfA(), nil, time.Now()))
		})
	}
}

// A chain of the certificate alone means that the certificate is a trust anchor itself.
// A trust anchor is a CA, not a charge station, and there is no certificate that signed
// it to look a revocation up with.
func TestTrustAnchorItselfIsNotAStationCertificate(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()

	selfSigned := NewRootCA(t, CertSpec{CommonName: "CP001"})
	leaf := leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001"})

	t.Run("a self-signed CA certificate that is an anchor of the tenant", func(t *testing.T) {
		trust := registry.NewTenantTrust("org-a", []*x509.Certificate{selfSigned.Cert}, nil)
		failure, err := verifyStationCertificate([]*x509.Certificate{selfSigned.Cert}, stationOfA(), trust, nil, nil, now)
		assert.NoError(t, err)
		assert.Equal(t, certUntrustedChain, failure)
	})
	t.Run("a station certificate that is an anchor of the tenant", func(t *testing.T) {
		trust := registry.NewTenantTrust("org-a", []*x509.Certificate{leaf}, nil)
		assert.Equal(t, certUntrustedChain, verifyAt([]*x509.Certificate{leaf}, stationOfA(), trust, nil, now))
	})
	t.Run("a station certificate that is an anchor next to its CA", func(t *testing.T) {
		// one of its chains is the certificate alone: it is not accepted for the other one
		trust := registry.NewTenantTrust("org-a", []*x509.Certificate{leaf, pki.tenantA.Cert}, nil)
		assert.Equal(t, certUntrustedChain, verifyAt([]*x509.Certificate{leaf, pki.tenantA.Cert}, stationOfA(), trust, nil, now))
	})
	t.Run("a certificate among the fallback roots in single-tenant mode", func(t *testing.T) {
		assert.Equal(t, certUntrustedChain,
			verifyAt([]*x509.Certificate{selfSigned.Cert}, singleTenantStation(), nil, CertPoolOf(selfSigned.Cert), now))
		assert.Equal(t, certUntrustedChain,
			verifyAt([]*x509.Certificate{leaf}, singleTenantStation(), nil, CertPoolOf(leaf), now))
	})
}

func TestRevokedCertificateIsNotAccepted(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()
	serialNumber := big.NewInt(0x0A1B2C)

	orgs := []string{"Thoughtworks"}
	fromPlatform := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001", Organization: orgs, SerialNumber: serialNumber})}
	// another CA of the tenant issued the same serial number
	fromUploaded := []*x509.Certificate{leafOf(t, pki.uploaded, CertSpec{CommonName: "CP001", Organization: orgs, SerialNumber: serialNumber})}
	otherSerial := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001", Organization: orgs, SerialNumber: big.NewInt(0x0A1B2D)})}

	revoked := registry.RevokedCertificate{
		IssuerFingerprint: registry.CertificateFingerprint(pki.tenantA.Cert),
		SerialNumber:      "a1b2c",
	}
	trust := pki.trustOfA(revoked)

	failure, err := verifyStationCertificate(fromPlatform, stationOfA(), trust, nil, nil, now)
	assert.NoError(t, err)
	assert.Equal(t, certRevoked, failure)

	assert.Equal(t, certAccepted, verifyAt(fromUploaded, stationOfA(), trust, nil, now),
		"the serial number is revoked under the CA that issued it, not under another one")
	assert.Equal(t, certAccepted, verifyAt(otherSerial, stationOfA(), trust, nil, now))
	assert.Equal(t, certAccepted, verifyAt(fromPlatform, stationOfA(), pki.trustOfA(), nil, now))

	t.Run("a revoked certificate with another common name is revoked, not misnamed", func(t *testing.T) {
		peer := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP002", SerialNumber: serialNumber})}
		assert.Equal(t, certRevoked, verifyAt(peer, stationOfA(), trust, nil, now))
	})
	t.Run("the manager may write the hex digits in upper case", func(t *testing.T) {
		upper := pki.trustOfA(registry.RevokedCertificate{
			IssuerFingerprint: strings.ToUpper(revoked.IssuerFingerprint),
			SerialNumber:      "A1B2C",
		})
		assert.Equal(t, certRevoked, verifyAt(fromPlatform, stationOfA(), upper, nil, now))
	})
	t.Run("in single-tenant mode under the fallback roots", func(t *testing.T) {
		onlyRevoked := registry.NewTenantTrust("org-default", nil, []registry.RevokedCertificate{revoked})
		fallback := CertPoolOf(pki.tenantA.Cert)
		assert.Equal(t, certRevoked, verifyAt(fromPlatform, singleTenantStation(), onlyRevoked, fallback, now))
		assert.Equal(t, certAccepted, verifyAt(otherSerial, singleTenantStation(), onlyRevoked, fallback, now))
	})
}

// A CA whose certificate was issued again with the same key gives every certificate that
// it signed two chains. The certificate is revoked under the CA certificate that was the
// current one when it was issued, and that is found whichever chain comes first.
func TestRevocationLooksAtEveryChain(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()

	first := pki.issuing.NewCA(t, CertSpec{CommonName: "Tenant A CA"})
	reissued := pki.issuing.NewCA(t, CertSpec{CommonName: "Tenant A CA", Key: first.Key})
	require.NotEqual(t, registry.CertificateFingerprint(first.Cert), registry.CertificateFingerprint(reissued.Cert))

	leaf := leafOf(t, first, CertSpec{CommonName: "CP001", SerialNumber: big.NewInt(77)})
	peer := []*x509.Certificate{leaf}
	anchors := []*x509.Certificate{first.Cert, reissued.Cert}

	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots:       CertPoolOf(anchors...),
		CurrentTime: now,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	require.NoError(t, err)
	require.Len(t, chains, 2, "the certificate chains to both certificates of the CA")

	assert.Equal(t, certAccepted, verifyAt(peer, stationOfA(), registry.NewTenantTrust("org-a", anchors, nil), nil, now))
	for name, issuer := range map[string]*x509.Certificate{"the first": first.Cert, "the reissued": reissued.Cert} {
		t.Run("revoked under "+name+" certificate of the CA", func(t *testing.T) {
			trust := registry.NewTenantTrust("org-a", anchors, []registry.RevokedCertificate{
				{IssuerFingerprint: registry.CertificateFingerprint(issuer), SerialNumber: "4d"},
			})
			assert.Equal(t, certRevoked, verifyAt(peer, stationOfA(), trust, nil, now))
		})
	}
}

// The common name is the station id that the charge station connected with, byte for
// byte: not the station key, and nothing that only looks like the id.
func TestCommonNameMustBeTheStationId(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()

	for _, commonName := range []string{
		"CP002",
		"aaaa.CP001", // the station key
		"cp001",
		"Cp001",
		"CP001 ",
		" CP001",
		"CP001\n",
		"CP001\x00",
		"CP0010",
		"CP00",
		"",
		"*",
		"CP*",
	} {
		t.Run(commonName, func(t *testing.T) {
			peer := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: commonName})}
			failure, err := verifyStationCertificate(peer, stationOfA(), pki.trustOfA(), nil, nil, now)
			assert.NoError(t, err)
			assert.Equal(t, certBadCommonName, failure)
		})
	}

	t.Run("the station id may be what a station key looks like", func(t *testing.T) {
		cs := stationOfA()
		cs.ClientId, cs.StationKey = "aaaa.CP001", "aaaa.aaaa.CP001"
		peer := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "aaaa.CP001"})}
		assert.Equal(t, certAccepted, verifyAt(peer, cs, pki.trustOfA(), nil, now))
	})
	t.Run("in single-tenant mode too", func(t *testing.T) {
		fallback := CertPoolOf(pki.tenantA.Cert)
		ok := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001", Organization: []string{"Thoughtworks"}})}
		other := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP002", Organization: []string{"Thoughtworks"}})}
		assert.Equal(t, certAccepted, verifyAt(ok, singleTenantStation(), nil, fallback, now))
		assert.Equal(t, certBadCommonName, verifyAt(other, singleTenantStation(), nil, fallback, now))
	})
}

// In single-tenant mode there are no other orgs, and the trusted certificates of the
// gateway (--tls-trust-cert) are the roots while the org has no anchors of its own.
func TestSingleTenantModeFallsBackToTheRootsOfTheGateway(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()
	fallback := CertPoolOf(pki.tenantA.Cert)
	spec := CertSpec{CommonName: "CP001", Organization: []string{"Thoughtworks"}}
	fromFallback := []*x509.Certificate{leafOf(t, pki.tenantA, spec)}
	fromUploaded := []*x509.Certificate{leafOf(t, pki.uploaded, spec)}

	for name, trust := range map[string]*registry.TenantTrust{
		"the manager keeps no trust": nil,
		"the org has no anchors":     registry.NewTenantTrust("org-default", nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, certAccepted, verifyAt(fromFallback, singleTenantStation(), trust, fallback, now))
			assert.Equal(t, certUntrustedChain, verifyAt(fromUploaded, singleTenantStation(), trust, fallback, now))

			// without roots of its own the gateway trusts nothing: it never falls back to
			// the CAs that the operating system trusts
			for _, none := range []*x509.CertPool{nil, x509.NewCertPool()} {
				failure, err := verifyStationCertificate(fromFallback, singleTenantStation(), trust, none, []string{"Thoughtworks"}, now)
				assert.NoError(t, err)
				assert.Equal(t, certNoTrustAnchors, failure)
			}
		})
	}

	t.Run("an org with anchors of its own does not use the roots of the gateway", func(t *testing.T) {
		trust := registry.NewTenantTrust("org-default", []*x509.Certificate{pki.uploaded.Cert}, nil)
		assert.Equal(t, certUntrustedChain, verifyAt(fromFallback, singleTenantStation(), trust, fallback, now))
		assert.Equal(t, certAccepted, verifyAt(fromUploaded, singleTenantStation(), trust, fallback, now))
	})
}

// The gateway never verifies a chain without roots of its own, also not for a
// certificate that a CA of the operating system would accept.
func TestOrgWithUnusableAnchorsTrustsNothing(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()
	peer := []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001", Organization: []string{"Thoughtworks"}})}

	// what the registry makes of an org whose anchors cannot be read
	unusable := registry.NewTenantTrust("org-a", []*x509.Certificate{nil}, nil)
	require.True(t, unusable.HasAnchors())

	failure, err := verifyStationCertificate(peer, stationOfA(), unusable, CertPoolOf(pki.tenantA.Cert), nil, now)
	assert.Error(t, err)
	assert.Equal(t, certUntrustedChain, failure)

	// nothing takes the place of the anchors, also not in single-tenant mode
	assert.Equal(t, certUntrustedChain, verifyAt(peer, singleTenantStation(), unusable, CertPoolOf(pki.tenantA.Cert), now))
}

func TestNoClientCertificate(t *testing.T) {
	pki := newTestPKI(t)
	for name, peer := range map[string][]*x509.Certificate{
		"none":                              nil,
		"an empty list":                     {},
		"a missing certificate":             {nil},
		"a missing certificate before a CA": {nil, pki.tenantA.Cert},
	} {
		t.Run(name, func(t *testing.T) {
			failure, err := verifyStationCertificate(peer, stationOfA(), pki.trustOfA(), CertPoolOf(pki.tenantA.Cert), nil, time.Now())
			assert.NoError(t, err)
			assert.Equal(t, certNoClientCertificate, failure)
		})
	}
}

// The organisation rule: the names of the tenant take the place of the names of the
// gateway, and an empty list of a tenant means no check.
func TestOrganizationOfTheCertificate(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()
	gatewayOrgNames := []string{"Thoughtworks"}

	ofTenant := func(names ...string) *registry.ChargeStation {
		cs := stationOfA()
		cs.AcceptedCertOrgNames = names
		return cs
	}
	withOrgs := func(orgs ...string) []*x509.Certificate {
		return []*x509.Certificate{leafOf(t, pki.tenantA, CertSpec{CommonName: "CP001", Organization: orgs})}
	}

	cases := []struct {
		name    string
		station *registry.ChargeStation
		trust   *registry.TenantTrust
		peer    []*x509.Certificate
		want    certFailure
	}{
		{"the tenant accepts the organisation", ofTenant("Charge Co"), pki.trustOfA(), withOrgs("Charge Co"), certAccepted},
		{"the tenant accepts one of the organisations", ofTenant("Other", "Charge Co"), pki.trustOfA(), withOrgs("Some", "Charge Co"), certAccepted},
		{"the tenant accepts another organisation", ofTenant("Other"), pki.trustOfA(), withOrgs("Charge Co"), certBadOrganization},
		{"the names of the gateway add nothing to the names of the tenant", ofTenant("Other"), pki.trustOfA(), withOrgs("Thoughtworks"), certBadOrganization},
		{"the name is compared as it is", ofTenant("Charge Co"), pki.trustOfA(), withOrgs("charge co"), certBadOrganization},
		{"a certificate without an organisation", ofTenant("Charge Co"), pki.trustOfA(), withOrgs(), certBadOrganization},
		{"a tenant without names has no check", ofTenant(), pki.trustOfA(), withOrgs("Anything"), certAccepted},
		{"a tenant without names accepts a certificate without an organisation", ofTenant(), pki.trustOfA(), withOrgs(), certAccepted},
		{"single-tenant: the gateway accepts the organisation", singleTenantStation(), nil, withOrgs("Thoughtworks"), certAccepted},
		{"single-tenant: the gateway accepts another organisation", singleTenantStation(), nil, withOrgs("Charge Co"), certBadOrganization},
		{"single-tenant: a certificate without an organisation", singleTenantStation(), nil, withOrgs(), certBadOrganization},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure, err := verifyStationCertificate(tc.peer, tc.station, tc.trust, CertPoolOf(pki.tenantA.Cert), gatewayOrgNames, now)
			assert.NoError(t, err)
			assert.Equal(t, tc.want, failure)
		})
	}

	t.Run("single-tenant: a gateway without names accepts nothing", func(t *testing.T) {
		failure, _ := verifyStationCertificate(withOrgs("Thoughtworks"), singleTenantStation(), nil, CertPoolOf(pki.tenantA.Cert), nil, now)
		assert.Equal(t, certBadOrganization, failure)
	})
	t.Run("a certificate of another tenant with an accepted organisation", func(t *testing.T) {
		peer := []*x509.Certificate{leafOf(t, pki.tenantB, CertSpec{CommonName: "CP001", Organization: []string{"Charge Co"}})}
		assert.Equal(t, certUntrustedChain, verifyAt(peer, ofTenant("Charge Co"), pki.trustOfA(), nil, now))
	})
}

func TestChainVerified(t *testing.T) {
	for failure, want := range map[certFailure]bool{
		certAccepted:            true,
		certRevoked:             true,
		certBadCommonName:       true,
		certBadOrganization:     true,
		certNoClientCertificate: false,
		certNoTrustAnchors:      false,
		certUntrustedChain:      false,
	} {
		assert.Equal(t, want, failure.chainVerified(), string(failure))
	}
}

// The reasons are what an operator reads in a span and in the log.
func TestFailureReasons(t *testing.T) {
	assert.Equal(t, "no_client_certificate", string(certNoClientCertificate))
	assert.Equal(t, "no_trust_anchors", string(certNoTrustAnchors))
	assert.Equal(t, "untrusted_chain", string(certUntrustedChain))
	assert.Equal(t, "revoked", string(certRevoked))
	assert.Equal(t, "bad_common_name", string(certBadCommonName))
	assert.Equal(t, "bad_organization", string(certBadOrganization))
}

func TestTruncate(t *testing.T) {
	assert.Equal(t, "short", truncate("short", 10))
	assert.Equal(t, "0123456789", truncate("0123456789", 10))
	assert.Equal(t, "0123456789...", truncate("0123456789a", 10))
	// never half a character
	assert.Equal(t, "é...", truncate("éé", 3))
}
