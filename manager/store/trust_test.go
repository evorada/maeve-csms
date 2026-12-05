// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	trustOrg       = "0193b2c4-0000-7000-8000-0000000000a1"
	trustIssuingCA = "0193b2c5-0000-7000-8000-000000000001"
	// what a key looks like: never a key reference, never a certificate
	trustPrivateKey = "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIBcN\n-----END EC PRIVATE KEY-----\n"
)

func trustErrorField(t *testing.T, err error) string {
	t.Helper()
	var trustErr *store.TrustError
	require.ErrorAs(t, err, &trustErr)
	assert.Equal(t, trustErr.Field+" "+trustErr.Reason, trustErr.Error())
	return trustErr.Field
}

func TestValidateKeyRef(t *testing.T) {
	for _, ref := range []string{
		"vault-transit://transit/station-issuing-g1?version=1",
		"vault-transit://transit/tenant-0193b2c4-0000-7000-8000-0000000000a1-g2",
		"file:///var/lib/keys/station-issuing.pem",
		"gcp-secret://projects/p/secrets/station-issuing/versions/3",
		// the longest
		"file:///" + strings.Repeat("x", store.MaxKeyRefLength-len("file:///")),
	} {
		assert.NoError(t, store.ValidateKeyRef(ref), ref)
	}

	for name, ref := range map[string]string{
		"nothing":                       "",
		"a name without a scheme":       "transit/station-issuing-g1",
		"a scheme that is not known":    "https://vault.example/v1/transit/keys/station-issuing-g1",
		"a known scheme in capitals":    "Vault-Transit://transit/station-issuing-g1",
		"a scheme without //":           "vault-transit:transit/station-issuing-g1",
		"a scheme and no key":           "vault-transit://",
		"a file without a path":         "file:///",
		"credentials":                   "vault-transit://user:secret@transit/station-issuing-g1",
		"a space":                       "vault-transit://transit/station issuing",
		"a line break":                  "vault-transit://transit/key\n",
		"a character that is not ASCII": "vault-transit://transit/clé",
		"a key":                         trustPrivateKey,
		"too long":                      "file:///" + strings.Repeat("x", store.MaxKeyRefLength),
	} {
		err := store.ValidateKeyRef(ref)
		require.Error(t, err, name)
		assert.Equal(t, "keyRef", trustErrorField(t, err), name)
		if len(ref) > 8 {
			assert.NotContains(t, err.Error(), ref, "the error does not repeat the reference (%s)", name)
		}
	}
	assert.NotContains(t, store.ValidateKeyRef("vault-transit://user:secret@transit/key").Error(), "secret")

	// the schemes are a copy
	schemes := store.KeyRefSchemes()
	assert.Equal(t, []string{"vault-transit", "file", "gcp-secret"}, schemes)
	schemes[0] = "changed"
	assert.Equal(t, "vault-transit", store.KeyRefSchemes()[0])
}

func TestCertificateFingerprintAndSerialNumber(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	// a serial number with leading zero octets, and digits that are letters
	cert := root.NewLeaf(t, "station", pkitest.Serial(new(big.Int).SetBytes([]byte{0x00, 0x00, 0x0a, 0xbc, 0xde, 0xf0})))

	sum := sha256.Sum256(cert.Cert.Raw)
	fingerprint := store.CertificateFingerprint(cert.Cert)
	assert.Equal(t, hex.EncodeToString(sum[:]), fingerprint)
	assert.Equal(t, strings.ToLower(fingerprint), fingerprint)
	assert.True(t, store.IsCertificateFingerprint(fingerprint))

	serial := store.CertificateSerialNumber(cert.Cert)
	assert.Equal(t, "abcdef0", serial)
	assert.True(t, store.IsCertificateSerialNumber(serial))
	assert.Empty(t, store.CertificateSerialNumber(&x509.Certificate{}))

	// the largest serial number: 20 octets
	largest := root.NewLeaf(t, "station", pkitest.Serial(new(big.Int).SetBytes([]byte(strings.Repeat("\x7f", 20)))))
	assert.Equal(t, strings.Repeat("7f", 20), store.CertificateSerialNumber(largest.Cert))
	assert.True(t, store.IsCertificateSerialNumber(store.CertificateSerialNumber(largest.Cert)))

	for _, s := range []string{"", strings.Repeat("a", 63), strings.Repeat("a", 65), strings.Repeat("A", 64), strings.Repeat("g", 64), strings.Repeat("ab:", 21) + "a"} {
		assert.False(t, store.IsCertificateFingerprint(s), "%q", s)
	}
	for _, s := range []string{"1", "a", "10", "abcdef0", strings.Repeat("f", 40)} {
		assert.True(t, store.IsCertificateSerialNumber(s), "%q", s)
	}
	for _, s := range []string{"", "0", "01", "0a", "A", "1A", "0x1a", "1a ", "-1", "1g", strings.Repeat("f", 41)} {
		assert.False(t, store.IsCertificateSerialNumber(s), "%q", s)
	}
}

func TestParseCertificatePEM(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")

	cert, err := store.ParseCertificatePEM(root.Pem)
	require.NoError(t, err)
	assert.Equal(t, root.Cert.Raw, cert.Raw)
	// text before the certificate and white space after it are passed over
	cert, err = store.ParseCertificatePEM("subject=CN=Station Root\nissuer=CN=Station Root\n" + root.Pem + " \r\n\n")
	require.NoError(t, err)
	assert.Equal(t, root.Cert.Raw, cert.Raw)
	assert.Equal(t, root.Pem, store.EncodeCertificatePEM(cert), "the canonical form is the block alone")

	chain, err := store.ParseCertificateChainPEM(issuing.Pem + "\n" + root.Pem)
	require.NoError(t, err)
	require.Len(t, chain, 2)
	assert.Equal(t, issuing.Cert.Raw, chain[0].Raw)
	assert.Equal(t, root.Cert.Raw, chain[1].Raw)

	for name, pemData := range map[string]string{
		"nothing":                        "",
		"text":                           "a certificate",
		"base64 without the PEM lines":   "MIIBszCCAVmgAwIBAgIU",
		"two certificates":               issuing.Pem + root.Pem,
		"a key":                          trustPrivateKey,
		"a key after the certificate":    root.Pem + trustPrivateKey,
		"a key before the certificate":   trustPrivateKey + root.Pem,
		"text after the certificate":     root.Pem + "and more",
		"a block that is no certificate": "-----BEGIN CERTIFICATE-----\nMHcCAQEEIBcN\n-----END CERTIFICATE-----\n",
	} {
		_, err := store.ParseCertificatePEM(pemData)
		assert.Error(t, err, name)
	}
	for name, pemData := range map[string]string{
		"nothing":                   "",
		"a key in the chain":        issuing.Pem + trustPrivateKey + root.Pem,
		"text after the last of it": issuing.Pem + root.Pem + "and more",
		"a certificate cut short":   issuing.Pem + root.Pem[:len(root.Pem)/2],
	} {
		_, err := store.ParseCertificateChainPEM(pemData)
		assert.Error(t, err, name)
	}
}

func TestCheckCACertificate(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	require.NoError(t, store.CheckCACertificate(root.Cert))
	require.NoError(t, store.CheckCACertificate(root.NewCA(t, "Station Issuing").Cert))

	require.Error(t, store.CheckCACertificate(root.NewLeaf(t, "station").Cert))
	// a CA whose key must not sign certificates
	noSigning := root.NewCA(t, "CRL Signer", pkitest.Template(func(template *x509.Certificate) {
		template.KeyUsage = x509.KeyUsageCRLSign
	}))
	require.Error(t, store.CheckCACertificate(noSigning.Cert))
	// a certificate that only says so in its name
	inNameOnly := root.NewLeaf(t, "Station Root CA", pkitest.Template(func(template *x509.Certificate) {
		template.KeyUsage = x509.KeyUsageCertSign
	}))
	require.Error(t, store.CheckCACertificate(inNameOnly.Cert))
}

func TestStorablePlatformIssuingCA(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")
	valid := func() *store.PlatformIssuingCA {
		return &store.PlatformIssuingCA{
			CertificatePem:     issuing.Pem,
			RootCertificatePem: root.Pem,
			KeyRef:             "vault-transit://transit/station-issuing-g1?version=1",
		}
	}

	t.Run("a copy with what the certificate says", func(t *testing.T) {
		ca := valid()
		ca.Id = "0193B2C5-0000-7000-8000-000000000001"
		ca.CertificatePem = "subject=CN=Station Issuing\n" + issuing.Pem + "\n"
		ca.RootCertificatePem = root.Pem + "\n\n"
		ca.FingerprintSHA256, ca.Subject = "given", "given"
		ca.NotBefore, ca.NotAfter = time.Now(), time.Now()
		ca.CreatedAt = time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600))
		given := *ca

		stored, err := store.StorablePlatformIssuingCA(ca)
		require.NoError(t, err)
		assert.Equal(t, &store.PlatformIssuingCA{
			Id:                 trustIssuingCA,
			CertificatePem:     issuing.Pem,
			RootCertificatePem: root.Pem,
			FingerprintSHA256:  store.CertificateFingerprint(issuing.Cert),
			Subject:            "CN=Station Issuing,O=Test",
			NotBefore:          issuing.Cert.NotBefore.UTC(),
			NotAfter:           issuing.Cert.NotAfter.UTC(),
			KeyRef:             "vault-transit://transit/station-issuing-g1?version=1",
			CreatedAt:          time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC),
		}, stored)
		assert.Equal(t, given, *ca, "what was given is not changed")

		// the id and the time stay empty for the store to set
		stored, err = store.StorablePlatformIssuingCA(valid())
		require.NoError(t, err)
		assert.Empty(t, stored.Id)
		assert.True(t, stored.CreatedAt.IsZero())
	})

	t.Run("what is refused", func(t *testing.T) {
		otherRoot := pkitest.NewRoot(t, "Another Root")
		revokedAt := time.Now()
		_, err := store.StorablePlatformIssuingCA(nil)
		require.Error(t, err)
		for name, tc := range map[string]struct {
			change func(ca *store.PlatformIssuingCA)
			field  string
		}{
			"an id that is no UUID":        {func(ca *store.PlatformIssuingCA) { ca.Id = "ca-1" }, "id"},
			"no certificate":               {func(ca *store.PlatformIssuingCA) { ca.CertificatePem = "" }, "certificatePem"},
			"a key as the certificate":     {func(ca *store.PlatformIssuingCA) { ca.CertificatePem = trustPrivateKey }, "certificatePem"},
			"a key beside the certificate": {func(ca *store.PlatformIssuingCA) { ca.CertificatePem += trustPrivateKey }, "certificatePem"},
			"the certificate of a station": {func(ca *store.PlatformIssuingCA) { ca.CertificatePem = root.NewLeaf(t, "station").Pem }, "certificatePem"},
			"a certificate that is too big": {func(ca *store.PlatformIssuingCA) {
				ca.CertificatePem = strings.Repeat("x", store.MaxCertificatePemLength) + issuing.Pem
			}, "certificatePem"},
			"no root":                     {func(ca *store.PlatformIssuingCA) { ca.RootCertificatePem = "" }, "rootCertificatePem"},
			"a root that is no CA":        {func(ca *store.PlatformIssuingCA) { ca.RootCertificatePem = root.NewLeaf(t, "station").Pem }, "rootCertificatePem"},
			"a root that did not sign it": {func(ca *store.PlatformIssuingCA) { ca.RootCertificatePem = otherRoot.Pem }, "rootCertificatePem"},
			"the certificate as its root": {func(ca *store.PlatformIssuingCA) { ca.RootCertificatePem = issuing.Pem }, "rootCertificatePem"},
			"no key reference":            {func(ca *store.PlatformIssuingCA) { ca.KeyRef = "" }, "keyRef"},
			"a key as the reference":      {func(ca *store.PlatformIssuingCA) { ca.KeyRef = trustPrivateKey }, "keyRef"},
			"active":                      {func(ca *store.PlatformIssuingCA) { ca.Active = true }, "active"},
			"revoked":                     {func(ca *store.PlatformIssuingCA) { ca.RevokedAt = &revokedAt }, "revokedAt"},
		} {
			ca := valid()
			tc.change(ca)
			_, err := store.StorablePlatformIssuingCA(ca)
			require.Error(t, err, name)
			assert.Equal(t, tc.field, trustErrorField(t, err), name)
			assert.NotContains(t, err.Error(), "MHcCAQEEIBcN", "the error does not repeat what it was given (%s)", name)
		}
	})
}

func TestStorableTrustAnchor(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")
	tenant := issuing.NewCA(t, "Tenant CA")
	keyRef := "vault-transit://transit/tenant-a1-g1?version=1"
	issuingCAId := "0193B2C5-0000-7000-8000-000000000001"
	intermediate := func() *store.TrustAnchor {
		ref, id := keyRef, issuingCAId
		return &store.TrustAnchor{
			OrgId:          trustOrg,
			Kind:           store.TrustAnchorPlatformIntermediate,
			Label:          "Generation 1",
			CertificatePem: tenant.Pem,
			KeyRef:         &ref,
			IssuingCAId:    &id,
			ChainPem:       issuing.Pem,
			Generation:     1,
		}
	}
	uploaded := func() *store.TrustAnchor {
		return &store.TrustAnchor{OrgId: trustOrg, Kind: store.TrustAnchorUploaded, Label: "Site", CertificatePem: root.Pem}
	}

	t.Run("an intermediate as a copy with what the certificate says", func(t *testing.T) {
		anchor := intermediate()
		anchor.OrgId = strings.ToUpper(trustOrg)
		anchor.CertificatePem = "Bag Attributes\n" + tenant.Pem
		anchor.ChainPem = issuing.Pem + "\n" + root.Pem + "\n"
		anchor.FingerprintSHA256, anchor.Subject = "given", "given"
		anchor.CreatedAt = time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600))

		stored, err := store.StorableTrustAnchor(anchor)
		require.NoError(t, err)
		canonicalIssuingCAId := trustIssuingCA
		assert.Equal(t, &store.TrustAnchor{
			OrgId:             trustOrg,
			Kind:              store.TrustAnchorPlatformIntermediate,
			Label:             "Generation 1",
			CertificatePem:    tenant.Pem,
			FingerprintSHA256: store.CertificateFingerprint(tenant.Cert),
			Subject:           "CN=Tenant CA,O=Test",
			NotBefore:         tenant.Cert.NotBefore.UTC(),
			NotAfter:          tenant.Cert.NotAfter.UTC(),
			KeyRef:            &keyRef,
			IssuingCAId:       &canonicalIssuingCAId,
			ChainPem:          issuing.Pem + root.Pem,
			Generation:        1,
			CreatedAt:         time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC),
		}, stored)

		// the copy shares nothing with what was given
		*anchor.KeyRef, *anchor.IssuingCAId = "changed", "changed"
		assert.Equal(t, keyRef, *stored.KeyRef)
		assert.Equal(t, trustIssuingCA, *stored.IssuingCAId)

		// a chain is not required
		anchor = intermediate()
		anchor.ChainPem = ""
		stored, err = store.StorableTrustAnchor(anchor)
		require.NoError(t, err)
		assert.Empty(t, stored.ChainPem)
	})

	t.Run("an uploaded anchor has its certificate only", func(t *testing.T) {
		stored, err := store.StorableTrustAnchor(uploaded())
		require.NoError(t, err)
		assert.Equal(t, &store.TrustAnchor{
			OrgId:             trustOrg,
			Kind:              store.TrustAnchorUploaded,
			Label:             "Site",
			CertificatePem:    root.Pem,
			FingerprintSHA256: store.CertificateFingerprint(root.Cert),
			Subject:           "CN=Station Root,O=Test",
			NotBefore:         root.Cert.NotBefore.UTC(),
			NotAfter:          root.Cert.NotAfter.UTC(),
		}, stored)

		// a label is not required, and may have 128 characters of any script
		anchor := uploaded()
		anchor.Label = strings.Repeat("é", store.MaxTrustAnchorLabelLength)
		_, err = store.StorableTrustAnchor(anchor)
		require.NoError(t, err)
		anchor.Label = ""
		_, err = store.StorableTrustAnchor(anchor)
		require.NoError(t, err)
	})

	t.Run("the subject is a text that a store can keep", func(t *testing.T) {
		odd := pkitest.NewRoot(t, "Site\x00CA\nof a\ttenant")
		stored, err := store.StorableTrustAnchor(&store.TrustAnchor{OrgId: trustOrg, Kind: store.TrustAnchorUploaded, CertificatePem: odd.Pem})
		require.NoError(t, err)
		assert.Equal(t, "CN=Site�CA�of a�tenant,O=Test", stored.Subject)
	})

	t.Run("what is refused", func(t *testing.T) {
		revokedAt := time.Now()
		reason := "compromised"
		empty := ""
		_, err := store.StorableTrustAnchor(nil)
		require.Error(t, err)

		backwards := pkitest.NewRoot(t, "Backwards", pkitest.Validity(time.Now().Add(time.Hour), time.Now().Add(-time.Hour)))
		for name, tc := range map[string]struct {
			anchor func() *store.TrustAnchor
			change func(a *store.TrustAnchor)
			field  string
		}{
			"an id that is no UUID":                              {uploaded, func(a *store.TrustAnchor) { a.Id = "anchor-1" }, "id"},
			"no org":                                             {uploaded, func(a *store.TrustAnchor) { a.OrgId = "" }, "orgId"},
			"an org id that is no UUID":                          {uploaded, func(a *store.TrustAnchor) { a.OrgId = "org-a" }, "orgId"},
			"no kind":                                            {uploaded, func(a *store.TrustAnchor) { a.Kind = "" }, "kind"},
			"an unknown kind":                                    {uploaded, func(a *store.TrustAnchor) { a.Kind = "root" }, "kind"},
			"a label that is too long":                           {uploaded, func(a *store.TrustAnchor) { a.Label = strings.Repeat("x", store.MaxTrustAnchorLabelLength+1) }, "label"},
			"a label that is no UTF-8":                           {uploaded, func(a *store.TrustAnchor) { a.Label = "\xff" }, "label"},
			"no certificate":                                     {uploaded, func(a *store.TrustAnchor) { a.CertificatePem = "" }, "certificatePem"},
			"two certificates":                                   {uploaded, func(a *store.TrustAnchor) { a.CertificatePem += issuing.Pem }, "certificatePem"},
			"a key beside the certificate":                       {uploaded, func(a *store.TrustAnchor) { a.CertificatePem += trustPrivateKey }, "certificatePem"},
			"the certificate of a station":                       {uploaded, func(a *store.TrustAnchor) { a.CertificatePem = issuing.NewLeaf(t, "station").Pem }, "certificatePem"},
			"a validity that ends before it starts":              {uploaded, func(a *store.TrustAnchor) { a.CertificatePem = backwards.Pem }, "certificatePem"},
			"an uploaded anchor with a key reference":            {uploaded, func(a *store.TrustAnchor) { a.KeyRef = &keyRef }, "keyRef"},
			"an uploaded anchor with an empty key reference":     {uploaded, func(a *store.TrustAnchor) { a.KeyRef = &empty }, "keyRef"},
			"an uploaded anchor with an issuing CA":              {uploaded, func(a *store.TrustAnchor) { a.IssuingCAId = &issuingCAId }, "issuingCaId"},
			"an uploaded anchor with a chain":                    {uploaded, func(a *store.TrustAnchor) { a.ChainPem = issuing.Pem }, "chainPem"},
			"an uploaded anchor with a generation":               {uploaded, func(a *store.TrustAnchor) { a.Generation = 1 }, "generation"},
			"an intermediate without a key reference":            {intermediate, func(a *store.TrustAnchor) { a.KeyRef = nil }, "keyRef"},
			"an intermediate with an empty key reference":        {intermediate, func(a *store.TrustAnchor) { a.KeyRef = &empty }, "keyRef"},
			"an intermediate with a key":                         {intermediate, func(a *store.TrustAnchor) { key := trustPrivateKey; a.KeyRef = &key }, "keyRef"},
			"an intermediate without an issuing CA":              {intermediate, func(a *store.TrustAnchor) { a.IssuingCAId = nil }, "issuingCaId"},
			"an intermediate with an issuing CA that is no UUID": {intermediate, func(a *store.TrustAnchor) { id := "ca-1"; a.IssuingCAId = &id }, "issuingCaId"},
			"an intermediate with an empty issuing CA":           {intermediate, func(a *store.TrustAnchor) { a.IssuingCAId = &empty }, "issuingCaId"},
			"an intermediate of generation 0":                    {intermediate, func(a *store.TrustAnchor) { a.Generation = 0 }, "generation"},
			"an intermediate of a negative generation":           {intermediate, func(a *store.TrustAnchor) { a.Generation = -1 }, "generation"},
			"a chain with a key":                                 {intermediate, func(a *store.TrustAnchor) { a.ChainPem += trustPrivateKey }, "chainPem"},
			"a chain that is text":                               {intermediate, func(a *store.TrustAnchor) { a.ChainPem = "the issuing CA" }, "chainPem"},
			"a chain that is too big":                            {intermediate, func(a *store.TrustAnchor) { a.ChainPem = strings.Repeat(issuing.Pem, 200) }, "chainPem"},
			"signing":                                            {intermediate, func(a *store.TrustAnchor) { a.Signing = true }, "signing"},
			"revoked":                                            {intermediate, func(a *store.TrustAnchor) { a.RevokedAt = &revokedAt }, "revokedAt"},
			"a reason of a revocation":                           {uploaded, func(a *store.TrustAnchor) { a.RevocationReason = &reason }, "revocationReason"},
		} {
			anchor := tc.anchor()
			tc.change(anchor)
			_, err := store.StorableTrustAnchor(anchor)
			require.Error(t, err, name)
			assert.Equal(t, tc.field, trustErrorField(t, err), name)
			assert.NotContains(t, err.Error(), "MHcCAQEEIBcN", "the error does not repeat what it was given (%s)", name)
		}
	})
}

func TestCheckTrustAnchorIssuer(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")
	otherIssuing := root.NewCA(t, "Another Issuing")
	keyRef := "vault-transit://transit/tenant-a1-g1?version=1"
	issuingCAId := trustIssuingCA
	anchor, err := store.StorableTrustAnchor(&store.TrustAnchor{
		OrgId: trustOrg, Kind: store.TrustAnchorPlatformIntermediate, CertificatePem: issuing.NewCA(t, "Tenant CA").Pem,
		KeyRef: &keyRef, IssuingCAId: &issuingCAId, Generation: 1,
	})
	require.NoError(t, err)
	ca := func(cert *pkitest.Certificate) *store.PlatformIssuingCA {
		stored, err := store.StorablePlatformIssuingCA(&store.PlatformIssuingCA{
			Id: trustIssuingCA, CertificatePem: cert.Pem, RootCertificatePem: root.Pem, KeyRef: "file:///keys/issuing.pem",
		})
		require.NoError(t, err)
		return stored
	}

	require.NoError(t, store.CheckTrustAnchorIssuer(anchor, ca(issuing)))

	err = store.CheckTrustAnchorIssuer(anchor, ca(otherIssuing))
	require.Error(t, err)
	assert.Equal(t, "issuingCaId", trustErrorField(t, err))

	revoked := ca(issuing)
	at := time.Now()
	revoked.RevokedAt = &at
	require.ErrorIs(t, store.CheckTrustAnchorIssuer(anchor, revoked), store.ErrInvalidState)
}

func TestCheckCertificateIssuer(t *testing.T) {
	at := time.Now()
	require.NoError(t, store.CheckCertificateIssuer(&store.TrustAnchor{Kind: store.TrustAnchorPlatformIntermediate}))
	require.ErrorIs(t, store.CheckCertificateIssuer(nil), store.ErrNotFound)
	require.ErrorIs(t, store.CheckCertificateIssuer(&store.TrustAnchor{Kind: store.TrustAnchorUploaded}), store.ErrInvalidState)
	require.ErrorIs(t, store.CheckCertificateIssuer(&store.TrustAnchor{Kind: store.TrustAnchorPlatformIntermediate, RevokedAt: &at}), store.ErrInvalidState)
}

func TestStorableIssuedCertificate(t *testing.T) {
	fingerprint := strings.Repeat("ab", 32)
	valid := func() *store.IssuedCertificate {
		return &store.IssuedCertificate{
			OrgId:                   trustOrg,
			SerialNumber:            "1a2b3c",
			IssuerFingerprintSHA256: strings.Repeat("cd", 32),
			StationKey:              "k7f2.CS001",
			FingerprintSHA256:       fingerprint,
			NotBefore:               time.Date(2026, 12, 1, 1, 0, 0, 0, time.FixedZone("CET", 3600)),
			NotAfter:                time.Date(2027, 12, 1, 0, 0, 0, 999999999, time.UTC),
		}
	}

	cert := valid()
	cert.OrgId = strings.ToUpper(trustOrg)
	cert.CreatedAt = time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600))
	stored, err := store.StorableIssuedCertificate(cert)
	require.NoError(t, err)
	assert.Equal(t, &store.IssuedCertificate{
		OrgId:                   trustOrg,
		SerialNumber:            "1a2b3c",
		IssuerFingerprintSHA256: strings.Repeat("cd", 32),
		StationKey:              "k7f2.CS001",
		FingerprintSHA256:       fingerprint,
		NotBefore:               time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:                time.Date(2027, 12, 1, 0, 0, 0, 999999000, time.UTC),
		CreatedAt:               time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC),
	}, stored)

	// the time stays empty for the store to set; a certificate may be valid for an instant
	cert = valid()
	cert.NotAfter = cert.NotBefore
	cert.StationKey = strings.Repeat("é", 80)
	stored, err = store.StorableIssuedCertificate(cert)
	require.NoError(t, err)
	assert.True(t, stored.CreatedAt.IsZero())

	revokedAt := time.Now()
	text := "x"
	_, err = store.StorableIssuedCertificate(nil)
	require.Error(t, err)
	for name, tc := range map[string]struct {
		change func(c *store.IssuedCertificate)
		field  string
	}{
		"no org":                                {func(c *store.IssuedCertificate) { c.OrgId = "" }, "orgId"},
		"an org id that is no UUID":             {func(c *store.IssuedCertificate) { c.OrgId = "org-a" }, "orgId"},
		"no serial number":                      {func(c *store.IssuedCertificate) { c.SerialNumber = "" }, "serialNumber"},
		"a serial number in capitals":           {func(c *store.IssuedCertificate) { c.SerialNumber = "1A2B3C" }, "serialNumber"},
		"a serial number with a zero":           {func(c *store.IssuedCertificate) { c.SerialNumber = "01a2b3c" }, "serialNumber"},
		"a serial number with colons":           {func(c *store.IssuedCertificate) { c.SerialNumber = "1a:2b:3c" }, "serialNumber"},
		"no issuer":                             {func(c *store.IssuedCertificate) { c.IssuerFingerprintSHA256 = "" }, "issuerFingerprintSha256"},
		"an issuer in capitals":                 {func(c *store.IssuedCertificate) { c.IssuerFingerprintSHA256 = strings.Repeat("CD", 32) }, "issuerFingerprintSha256"},
		"no fingerprint":                        {func(c *store.IssuedCertificate) { c.FingerprintSHA256 = "" }, "fingerprintSha256"},
		"a fingerprint of SHA-1":                {func(c *store.IssuedCertificate) { c.FingerprintSHA256 = strings.Repeat("ab", 20) }, "fingerprintSha256"},
		"no station":                            {func(c *store.IssuedCertificate) { c.StationKey = "" }, "stationKey"},
		"a station key that is too long":        {func(c *store.IssuedCertificate) { c.StationKey = strings.Repeat("x", 81) }, "stationKey"},
		"a station key that is no text":         {func(c *store.IssuedCertificate) { c.StationKey = "cs\x00" }, "stationKey"},
		"no start of the validity":              {func(c *store.IssuedCertificate) { c.NotBefore = time.Time{} }, "notBefore"},
		"no end of the validity":                {func(c *store.IssuedCertificate) { c.NotAfter = time.Time{} }, "notAfter"},
		"a validity that ends before it starts": {func(c *store.IssuedCertificate) { c.NotAfter = c.NotBefore.Add(-time.Nanosecond) }, "notAfter"},
		"revoked":                               {func(c *store.IssuedCertificate) { c.RevokedAt = &revokedAt }, "revokedAt"},
		"a reason of a revocation":              {func(c *store.IssuedCertificate) { c.RevocationReason = &text }, "revocationReason"},
		"someone who revoked":                   {func(c *store.IssuedCertificate) { c.RevokedBy = &text }, "revokedBy"},
	} {
		cert := valid()
		tc.change(cert)
		_, err := store.StorableIssuedCertificate(cert)
		require.Error(t, err, name)
		assert.Equal(t, tc.field, trustErrorField(t, err), name)
	}
}

func TestCheckRevocation(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	longest := strings.Repeat("é", store.MaxRevocationReasonLength)
	require.NoError(t, store.CheckRevocation("", "", at))
	require.NoError(t, store.CheckRevocation("station stolen", "user:42", at))
	require.NoError(t, store.CheckRevocation(longest, longest, at))

	for name, tc := range map[string]struct {
		reason, revokedBy string
		at                time.Time
		field             string
	}{
		"no time":                   {"stolen", "user:42", time.Time{}, "revokedAt"},
		"a reason that is too long": {longest + "x", "user:42", at, "revocationReason"},
		"a reason that is no text":  {"sto\x00len", "user:42", at, "revocationReason"},
		"a name that is too long":   {"stolen", longest + "x", at, "revokedBy"},
		"a name that is no UTF-8":   {"stolen", "\xff", at, "revokedBy"},
	} {
		err := store.CheckRevocation(tc.reason, tc.revokedBy, tc.at)
		require.Error(t, err, name)
		assert.Equal(t, tc.field, trustErrorField(t, err), name)
	}
}

func TestTrustCursors(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC)

	createdAt, serial, first, err := store.DecodeIssuedCertificateCursor("")
	require.NoError(t, err)
	assert.True(t, first)
	assert.True(t, createdAt.IsZero())
	assert.Empty(t, serial)

	cursor := store.EncodeIssuedCertificateCursor(at.In(time.FixedZone("CET", 3600)), "1a2b3c")
	createdAt, serial, first, err = store.DecodeIssuedCertificateCursor(cursor)
	require.NoError(t, err)
	assert.False(t, first)
	assert.Equal(t, at, createdAt)
	assert.Equal(t, "1a2b3c", serial)

	encode := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }
	for name, cursor := range map[string]string{
		"not base64":              "not a cursor",
		"no serial number":        encode("2026-12-01T09:00:00Z"),
		"no time":                 encode("|1a2b3c"),
		"a time that is none":     encode("yesterday|1a2b3c"),
		"a serial in capitals":    encode("2026-12-01T09:00:00Z|1A2B3C"),
		"the cursor of an anchor": store.EncodeTrustAnchorExpiryCursor(at, trustIssuingCA),
	} {
		_, _, _, err := store.DecodeIssuedCertificateCursor(cursor)
		require.ErrorIs(t, err, store.ErrInvalidCursor, name)
	}

	notAfter, id, first, err := store.DecodeTrustAnchorExpiryCursor("")
	require.NoError(t, err)
	assert.True(t, first)
	assert.True(t, notAfter.IsZero())
	assert.Empty(t, id)

	notAfter, id, first, err = store.DecodeTrustAnchorExpiryCursor(store.EncodeTrustAnchorExpiryCursor(at, trustIssuingCA))
	require.NoError(t, err)
	assert.False(t, first)
	assert.Equal(t, at, notAfter)
	assert.Equal(t, trustIssuingCA, id)

	for name, cursor := range map[string]string{
		"not base64":                  "not a cursor",
		"the cursor of a certificate": store.EncodeIssuedCertificateCursor(at, "1a2b3c"),
	} {
		_, _, _, err := store.DecodeTrustAnchorExpiryCursor(cursor)
		require.ErrorIs(t, err, store.ErrInvalidCursor, name)
	}

	orgId, first, err := store.DecodeOrgCursor("")
	require.NoError(t, err)
	assert.True(t, first)
	assert.Empty(t, orgId)

	// the nil UUID is the id of an org: the page after it is not the first page
	for _, of := range []string{trustOrg, store.LegacyOrgId} {
		orgId, first, err = store.DecodeOrgCursor(store.EncodeOrgCursor(strings.ToUpper(of)))
		require.NoError(t, err)
		assert.False(t, first)
		assert.Equal(t, of, orgId)
	}

	for name, cursor := range map[string]string{
		"not base64":                  "not a cursor",
		"no UUID":                     encode("org-a"),
		"the cursor of a certificate": store.EncodeIssuedCertificateCursor(at, "1a2b3c"),
	} {
		_, _, err := store.DecodeOrgCursor(cursor)
		require.ErrorIs(t, err, store.ErrInvalidCursor, name)
	}
}

func TestStorableSigningIntermediate(t *testing.T) {
	root := pkitest.NewRoot(t, "Station Root")
	issuing := root.NewCA(t, "Station Issuing")
	tenant := issuing.NewCA(t, "Tenant CA")
	keyRef, issuingCAId := "vault-transit://transit/tenant-a1-g1?version=1", trustIssuingCA
	intermediate := &store.TrustAnchor{
		OrgId:          trustOrg,
		Kind:           store.TrustAnchorPlatformIntermediate,
		CertificatePem: tenant.Pem,
		KeyRef:         &keyRef,
		IssuingCAId:    &issuingCAId,
		Generation:     1,
	}

	stored, err := store.StorableSigningIntermediate(intermediate)
	require.NoError(t, err)
	want, err := store.StorableTrustAnchor(intermediate)
	require.NoError(t, err)
	assert.Equal(t, want, stored)

	_, err = store.StorableSigningIntermediate(&store.TrustAnchor{OrgId: trustOrg, Kind: store.TrustAnchorUploaded, CertificatePem: root.Pem})
	require.Error(t, err)
	assert.Equal(t, "kind", trustErrorField(t, err))

	noKey := *intermediate
	noKey.KeyRef = nil
	_, err = store.StorableSigningIntermediate(&noKey)
	require.Error(t, err)
	assert.Equal(t, "keyRef", trustErrorField(t, err))

	_, err = store.StorableSigningIntermediate(nil)
	require.Error(t, err)
}

func TestTrustTimestamp(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.FixedZone("CET", 3600))
	assert.Equal(t, time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC), store.TrustTimestamp(at))
}
