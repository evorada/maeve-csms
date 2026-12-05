// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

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
