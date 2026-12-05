// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	testOrg    = "0193b2c4-0000-7000-8000-0000000000a1"
	testAnchor = "0193b2c5-0000-7000-8000-000000000001"
	// what a key looks like
	privateKey = "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIBcN\n-----END EC PRIVATE KEY-----\n"
)

func TestParseCertificatePEM(t *testing.T) {
	ca := pkitest.NewRoot(t, "Site CA")
	leaf := ca.NewLeaf(t, "station")

	cert, err := pki.ParseCertificatePEM(leaf.Pem)
	require.NoError(t, err)
	assert.Equal(t, leaf.Cert.Raw, cert.Raw)
	// with the text that tools write before a certificate
	cert, err = pki.ParseCertificatePEM("subject=CN=Site CA\n" + ca.Pem + "\n")
	require.NoError(t, err)
	assert.Equal(t, ca.Cert.Raw, cert.Raw)

	for name, pemData := range map[string]string{
		"nothing":                    "",
		"garbage":                    "not a certificate",
		"two certificates":           leaf.Pem + ca.Pem,
		"a key":                      privateKey,
		"a key after a certificate":  ca.Pem + privateKey,
		"text after the certificate": ca.Pem + "trailing",
		"a certificate cut short":    ca.Pem[:len(ca.Pem)/2],
	} {
		_, err := pki.ParseCertificatePEM(pemData)
		require.ErrorIs(t, err, pki.ErrInvalidCertificate, name)
	}
}

func TestParseCertificateChainPEM(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")
	tenant := issuing.NewCA(t, "Tenant CA")

	chain, err := pki.ParseCertificateChainPEM(tenant.Pem + issuing.Pem + "\n" + root.Pem)
	require.NoError(t, err)
	require.Len(t, chain, 3)
	// in the order of the text
	assert.Equal(t, tenant.Cert.Raw, chain[0].Raw)
	assert.Equal(t, issuing.Cert.Raw, chain[1].Raw)
	assert.Equal(t, root.Cert.Raw, chain[2].Raw)

	chain, err = pki.ParseCertificateChainPEM(root.Pem)
	require.NoError(t, err)
	assert.Len(t, chain, 1)

	for name, pemData := range map[string]string{
		"nothing":            "",
		"garbage":            "not a chain",
		"a key in the chain": tenant.Pem + privateKey + issuing.Pem,
		"text after it":      tenant.Pem + issuing.Pem + "trailing",
	} {
		_, err := pki.ParseCertificateChainPEM(pemData)
		require.ErrorIs(t, err, pki.ErrInvalidCertificate, name)
	}
}

func TestFingerprintSHA256(t *testing.T) {
	ca := pkitest.NewRoot(t, "Site CA")
	sum := sha256.Sum256(ca.Cert.Raw)

	fingerprint := pki.FingerprintSHA256(ca.Cert)
	assert.Equal(t, hex.EncodeToString(sum[:]), fingerprint)
	assert.Len(t, fingerprint, 64)
	assert.Equal(t, strings.ToLower(fingerprint), fingerprint, "in lowercase, without separators")
	assert.True(t, store.IsCertificateFingerprint(fingerprint))
	// the fingerprint of the certificate, whatever the text around it
	parsed, err := pki.ParseCertificatePEM("subject=CN=Site CA\n" + ca.Pem + "\n\n")
	require.NoError(t, err)
	assert.Equal(t, fingerprint, pki.FingerprintSHA256(parsed))
}

func TestSerialHex(t *testing.T) {
	ca := pkitest.NewRoot(t, "Site CA")
	for want, serial := range map[string]*big.Int{
		"1":        big.NewInt(1),
		"ff":       big.NewInt(255),
		"abcdef0":  new(big.Int).SetBytes([]byte{0x00, 0x00, 0x0a, 0xbc, 0xde, 0xf0}),
		"1000000":  new(big.Int).SetBytes([]byte{0x00, 0x01, 0x00, 0x00, 0x00}),
		"7fabcdef": new(big.Int).SetBytes([]byte{0x7f, 0xab, 0xcd, 0xef}),
	} {
		leaf := ca.NewLeaf(t, "station", pkitest.Serial(serial))
		got := pki.SerialHex(leaf.Cert)
		assert.Equal(t, want, got, "leading zeros dropped, in lowercase")
		assert.True(t, store.IsCertificateSerialNumber(got), got)
	}
}

func TestNewUploadedTrustAnchor(t *testing.T) {
	ca := pkitest.NewRoot(t, "Site CA")

	t.Run("a CA certificate", func(t *testing.T) {
		anchor, err := pki.NewUploadedTrustAnchor(strings.ToUpper(testAnchor), strings.ToUpper(testOrg), "Depot north", "subject=CN=Site CA\n"+ca.Pem+"\n")
		require.NoError(t, err)
		assert.Equal(t, &store.TrustAnchor{
			Id:                testAnchor,
			OrgId:             testOrg,
			Kind:              store.TrustAnchorUploaded,
			Label:             "Depot north",
			CertificatePem:    ca.Pem,
			FingerprintSHA256: pki.FingerprintSHA256(ca.Cert),
			Subject:           "CN=Site CA,O=Test",
			NotBefore:         ca.Cert.NotBefore.UTC(),
			NotAfter:          ca.Cert.NotAfter.UTC(),
		}, anchor)

		// without an id: the store generates it
		anchor, err = pki.NewUploadedTrustAnchor("", testOrg, "", ca.Pem)
		require.NoError(t, err)
		assert.Empty(t, anchor.Id)
		// an intermediate CA is a CA too
		_, err = pki.NewUploadedTrustAnchor("", testOrg, "Sub CA", ca.NewCA(t, "Site Sub CA").Pem)
		require.NoError(t, err)
	})

	t.Run("what is refused", func(t *testing.T) {
		noSigning := ca.NewCA(t, "CRL Signer", pkitest.Template(func(template *x509.Certificate) {
			template.KeyUsage = x509.KeyUsageCRLSign
		}))
		for name, tc := range map[string]struct {
			id, orgId, label, pemData string
			field                     string
		}{
			"the certificate of a station":         {"", testOrg, "", ca.NewLeaf(t, "station").Pem, "certificatePem"},
			"a CA that must not sign certificates": {"", testOrg, "", noSigning.Pem, "certificatePem"},
			"two certificates":                     {"", testOrg, "", ca.Pem + ca.NewCA(t, "Site Sub CA").Pem, "certificatePem"},
			"garbage":                              {"", testOrg, "", "not a certificate", "certificatePem"},
			"nothing":                              {"", testOrg, "", "", "certificatePem"},
			"a key":                                {"", testOrg, "", privateKey, "certificatePem"},
			"a key beside the certificate":         {"", testOrg, "", ca.Pem + privateKey, "certificatePem"},
			"an org id that is no UUID":            {"", "org-a", "", ca.Pem, "orgId"},
			"an id that is no UUID":                {"anchor-1", testOrg, "", ca.Pem, "id"},
			"a label that is too long":             {"", testOrg, strings.Repeat("x", store.MaxTrustAnchorLabelLength+1), ca.Pem, "label"},
		} {
			anchor, err := pki.NewUploadedTrustAnchor(tc.id, tc.orgId, tc.label, tc.pemData)
			require.Error(t, err, name)
			assert.Nil(t, anchor, name)
			var trustErr *store.TrustError
			require.True(t, errors.As(err, &trustErr), name)
			assert.Equal(t, tc.field, trustErr.Field, name)
		}
	})
}

func TestTrustedAt(t *testing.T) {
	notBefore := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	notAfter := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	ca := pkitest.NewRoot(t, "Site CA", pkitest.Validity(notBefore, notAfter))
	anchor, err := pki.NewUploadedTrustAnchor("", testOrg, "", ca.Pem)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		at      time.Time
		expired bool
	}{
		"while it is valid":                  {notBefore.Add(time.Hour), false},
		"before its validity starts":         {notBefore.Add(-time.Hour), false},
		"at the last moment of its validity": {notAfter, false},
		"in another time zone":               {notAfter.In(time.FixedZone("east", 2*60*60)), false},
		"right after its validity":           {notAfter.Add(time.Nanosecond), true},
		"long after its validity":            {notAfter.AddDate(1, 0, 0), true},
	} {
		assert.Equal(t, tc.expired, pki.ExpiredAt(anchor, tc.at), name)
		assert.Equal(t, !tc.expired, pki.TrustedAt(anchor, tc.at), name)
	}

	// a revoked anchor is not trusted, whenever it was revoked, and is not expired by that
	revokedAt := notBefore.Add(24 * time.Hour)
	revoked := *anchor
	revoked.RevokedAt = &revokedAt
	for _, at := range []time.Time{notBefore, revokedAt, revokedAt.Add(time.Hour), notAfter} {
		assert.False(t, pki.TrustedAt(&revoked, at), at)
		assert.False(t, pki.ExpiredAt(&revoked, at), at)
	}
	assert.True(t, pki.TrustedAt(anchor, revokedAt.Add(time.Hour)), "the anchor itself is as it was")
}

func TestOfPlatformCA(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")
	tenant := issuing.NewCA(t, "Tenant CA")
	earlierRoot := pkitest.NewRoot(t, "Earlier Station Root")
	earlierIssuing := earlierRoot.NewCA(t, "Earlier Station Issuing")
	issuingCAs := []*store.PlatformIssuingCA{
		{Id: "earlier", CertificatePem: earlierIssuing.Pem, RootCertificatePem: earlierRoot.Pem},
		{Id: "current", CertificatePem: issuing.Pem, RootCertificatePem: root.Pem},
	}

	// the key of the root in a certificate with another name and another serial number
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(7),
		Subject:               pkix.Name{CommonName: "Site CA"},
		NotBefore:             root.Cert.NotBefore,
		NotAfter:              root.Cert.NotAfter,
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &root.Key.PublicKey, root.Key)
	require.NoError(t, err)
	renamedRoot, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	for name, cert := range map[string]*x509.Certificate{
		"the root":                                root.Cert,
		"the issuing CA":                          issuing.Cert,
		"the root of an earlier issuing CA":       earlierRoot.Cert,
		"an earlier issuing CA":                   earlierIssuing.Cert,
		"the intermediate of a tenant":            tenant.Cert,
		"an issuing CA of the root that is new":   root.NewCA(t, "Station Issuing 2").Cert,
		"the key of the root, another name":       renamedRoot,
		"what the issuing CA signed, whatever it": issuing.NewLeaf(t, "CP001").Cert,
	} {
		of, err := pki.OfPlatformCA(cert, issuingCAs)
		require.NoError(t, err, name)
		assert.True(t, of, name)
	}

	own := pkitest.NewRoot(t, "Site CA")
	for name, cert := range map[string]*x509.Certificate{
		"the CA of an org":                          own.Cert,
		"a CA below the CA of an org":               own.NewCA(t, "Site Sub CA").Cert,
		"a CA with the name of the root":            pkitest.NewRoot(t, "Station Root").Cert,
		"a certificate that an intermediate signed": tenant.NewLeaf(t, "CP001").Cert,
	} {
		of, err := pki.OfPlatformCA(cert, issuingCAs)
		require.NoError(t, err, name)
		assert.False(t, of, name)
	}

	// a platform without issuing CAs has no hierarchy
	of, err := pki.OfPlatformCA(root.Cert, nil)
	require.NoError(t, err)
	assert.False(t, of)

	// an issuing CA that cannot be read is an error, not "no"
	_, err = pki.OfPlatformCA(own.Cert, []*store.PlatformIssuingCA{{Id: "broken", CertificatePem: "no certificate", RootCertificatePem: root.Pem}})
	require.ErrorIs(t, err, pki.ErrInvalidCertificate)
	assert.Contains(t, err.Error(), "broken")
}
