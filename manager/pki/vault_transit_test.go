// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// newTransit returns a fake Vault and a Transit key manager of it.
func newTransit(t *testing.T) (*pkitest.Vault, *pki.VaultTransitKeyManager) {
	t.Helper()
	vault := pkitest.NewVault(t)
	return vault, newVaultKeys(t, vaultConfig(t, vault))
}

func TestNewVaultTransitKeyManager(t *testing.T) {
	vault := pkitest.NewVault(t)
	client, err := pki.NewVaultClient(vaultConfig(t, vault))
	require.NoError(t, err)

	for _, keyType := range []string{"ecdsa-p256", "ecdsa-p384", "ecdsa-p521"} {
		keys, err := pki.NewVaultTransitKeyManager(client, "transit", keyType)
		require.NoError(t, err, keyType)
		assert.NotNil(t, keys)
	}
	keys, err := pki.NewVaultTransitKeyManager(client, "engines/transit-eu", "ecdsa-p256")
	require.NoError(t, err)
	assert.NotNil(t, keys)

	for name, tc := range map[string]struct {
		client         *pki.VaultClient
		mount, keyType string
		want           string
	}{
		"no client":              {nil, "transit", "ecdsa-p256", "no client"},
		"no mount":               {client, "", "ecdsa-p256", "the mount is not a mount path"},
		"a mount that starts /":  {client, "/transit", "ecdsa-p256", "the mount is not a mount path"},
		"a mount that ends in /": {client, "transit/", "ecdsa-p256", "the mount is not a mount path"},
		"a mount that goes up":   {client, "transit/../sys", "ecdsa-p256", "the mount is not a mount path"},
		"a mount with a query":   {client, "transit?x=1", "ecdsa-p256", "the mount is not a mount path"},
		"no key type":            {client, "transit", "", "the key type must be one of ecdsa-p256, ecdsa-p384, ecdsa-p521"},
		"an RSA key type":        {client, "transit", "rsa-2048", "the key type must be one of"},
		"a symmetric key type":   {client, "transit", "aes256-gcm96", "the key type must be one of"},
		"a key type of EdDSA":    {client, "transit", "ed25519", "the key type must be one of"},
	} {
		t.Run(name, func(t *testing.T) {
			keys, err := pki.NewVaultTransitKeyManager(tc.client, tc.mount, tc.keyType)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, keys)
		})
	}
	assert.Empty(t, vault.Requests(), "nothing is asked of Vault")
}

func TestVaultTransitCreateSigningKey(t *testing.T) {
	ctx := context.Background()

	t.Run("a new key that cannot be exported", func(t *testing.T) {
		vault, keys := newTransit(t)

		keyRef, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://transit/station-tenant-a-g1?version=1", keyRef)
		assert.NoError(t, store.ValidateKeyRef(keyRef), "the trust store keeps the reference")

		creates := vault.RequestsTo("transit/keys/station-tenant-a-g1")
		require.Len(t, creates, 2, "the key is created and then read")
		assert.Equal(t, http.MethodPut, creates[0].Method)
		assert.Equal(t, map[string]any{"type": "ecdsa-p256", "exportable": false, "allow_plaintext_backup": false}, creates[0].Body)
		assert.Equal(t, http.MethodGet, creates[1].Method)
		assert.Equal(t, []string{"station-tenant-a-g1"}, vault.KeyNames("transit"))

		public, ok := vault.PublicKey("transit", "station-tenant-a-g1", 1).(*ecdsa.PublicKey)
		require.True(t, ok)
		assert.Equal(t, elliptic.P256(), public.Curve)
	})

	t.Run("the key of a name is created once", func(t *testing.T) {
		vault, keys := newTransit(t)

		first, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		public := vault.PublicKey("transit", "station-tenant-a-g1", 1)

		second, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.Equal(t, first, second)
		// also by another manager
		third, err := newVaultKeys(t, vaultConfig(t, vault)).CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.Equal(t, first, third)

		assert.Equal(t, []string{"station-tenant-a-g1"}, vault.KeyNames("transit"))
		assert.True(t, public.(*ecdsa.PublicKey).Equal(vault.PublicKey("transit", "station-tenant-a-g1", 1)), "the key is left as it is")
		assert.Nil(t, vault.PublicKey("transit", "station-tenant-a-g1", 2), "and gets no new version")
	})

	t.Run("a key that was rotated in Vault gives the reference of its latest version", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.AddKey(t, "transit", "station-tenant-a-g1", "ecdsa-p256", false)
		vault.Rotate(t, "transit", "station-tenant-a-g1")
		require.Equal(t, 3, vault.Rotate(t, "transit", "station-tenant-a-g1"))

		keyRef, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://transit/station-tenant-a-g1?version=3", keyRef)

		signer, err := keys.Signer(ctx, keyRef)
		require.NoError(t, err)
		assert.True(t, vault.PublicKey("transit", "station-tenant-a-g1", 3).(*ecdsa.PublicKey).Equal(signer.Public()))
	})

	for _, tc := range []struct {
		keyType string
		curve   elliptic.Curve
	}{
		{"ecdsa-p384", elliptic.P384()},
		{"ecdsa-p521", elliptic.P521()},
	} {
		t.Run("a key of the type "+tc.keyType+" in another mount", func(t *testing.T) {
			vault := pkitest.NewVault(t)
			vault.AddTransitMount("engines/transit-eu")
			client, err := pki.NewVaultClient(vaultConfig(t, vault))
			require.NoError(t, err)
			keys, err := pki.NewVaultTransitKeyManager(client, "engines/transit-eu", tc.keyType)
			require.NoError(t, err)

			keyRef, err := keys.CreateSigningKey(ctx, "k1")
			require.NoError(t, err)
			assert.Equal(t, "vault-transit://engines/transit-eu/k1?version=1", keyRef)
			assert.NoError(t, store.ValidateKeyRef(keyRef))
			assert.Equal(t, tc.keyType, vault.RequestsTo("engines/transit-eu/keys/k1")[0].Body["type"])
			assert.Empty(t, vault.KeyNames("transit"))

			signer, err := keys.Signer(ctx, keyRef)
			require.NoError(t, err)
			assert.Equal(t, tc.curve, signer.Public().(*ecdsa.PublicKey).Curve)
		})
	}

	for name, existing := range map[string]struct {
		keyType    string
		exportable bool
		want       string
	}{
		"that can be exported":        {"ecdsa-p256", true, "can be exported"},
		"of another curve":            {"ecdsa-p384", false, "another type"},
		"of another kind":             {"rsa-2048", false, "another type"},
		"of another kind, exportable": {"rsa-2048", true, "another type"},
	} {
		t.Run("a key of the name "+name+" is refused", func(t *testing.T) {
			vault, keys := newTransit(t)
			vault.AddKey(t, "transit", "station-tenant-a-g1", existing.keyType, existing.exportable)
			public := vault.PublicKey("transit", "station-tenant-a-g1", 1)

			keyRef, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
			require.ErrorIs(t, err, pki.ErrKeyUnusable)
			assert.ErrorContains(t, err, existing.want)
			assert.Empty(t, keyRef)
			assertNoSecrets(t, vault, err, "station-tenant-a-g1")
			assert.Equal(t, public, vault.PublicKey("transit", "station-tenant-a-g1", 1), "the key is left as it is")
		})
	}

	t.Run("a name that is none is refused before anything is asked", func(t *testing.T) {
		vault, keys := newTransit(t)
		for _, name := range []string{"", ".", "..", "../sys/seal", "a/b", "k1/rotate", "with space", "k1?x=1", "k1#x", "k%2F1", "-k1", "k1.", strings.Repeat("k", 129)} {
			keyRef, err := keys.CreateSigningKey(ctx, name)
			require.ErrorIs(t, err, pki.ErrInvalidKeyName, name)
			assert.Empty(t, keyRef)
		}
		assert.Empty(t, vault.Requests(), "not even a login")
	})

	for name, tc := range map[string]struct {
		answer func(w http.ResponseWriter)
		want   string
	}{
		"an error of Vault": {func(w http.ResponseWriter) {
			pkitest.VaultErrors(w, http.StatusInternalServerError, "internal error: storage of station-tenant-a-g1 failed")
		}, "creating a key: Vault answered 500"},
		"a Vault that is sealed": {func(w http.ResponseWriter) {
			pkitest.VaultErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
		}, "creating a key: Vault answered 503"},
		"a policy that does not allow it": {func(w http.ResponseWriter) {
			pkitest.VaultErrors(w, http.StatusForbidden, "1 error occurred:\n\t* permission denied\n\n")
		}, "creating a key: Vault answered 403"},
		"a standby that is behind": {func(w http.ResponseWriter) {
			pkitest.VaultErrors(w, http.StatusPreconditionFailed, "required index state not present")
		}, "creating a key: Vault answered 412"},
		"an answer of something that is not Vault": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html><body>upstream vault-0.internal is down, session=secret-of-the-proxy</body></html>"))
		}, "creating a key: Vault answered 502"},
	} {
		t.Run(name, func(t *testing.T) {
			vault, keys := newTransit(t)
			vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
				if r.Path != "transit/keys/station-tenant-a-g1" {
					return false
				}
				tc.answer(w)
				return true
			})

			keyRef, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
			require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
			assert.ErrorContains(t, err, tc.want)
			assert.Empty(t, keyRef)
			assertNoSecrets(t, vault, err, "station-tenant-a-g1", "sealed", "storage", "permission", "upstream", "secret-of-the-proxy", "index")
			assert.Len(t, vault.RequestsTo("transit/keys/station-tenant-a-g1"), 1, "the request is sent once")
		})
	}

	t.Run("a Transit engine that is not mounted", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		client, err := pki.NewVaultClient(vaultConfig(t, vault))
		require.NoError(t, err)
		keys, err := pki.NewVaultTransitKeyManager(client, "not-mounted", "ecdsa-p256")
		require.NoError(t, err)

		keyRef, err := keys.CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.NotErrorIs(t, err, pki.ErrKeyNotFound)
		assert.ErrorContains(t, err, "Vault answered 404")
		assert.Empty(t, keyRef)
		assertNoSecrets(t, vault, err, "k1", "not-mounted")
	})

	t.Run("an answer that describes no key", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if r.Path != "transit/keys/k1" || r.Method != http.MethodGet {
				return false
			}
			pkitest.VaultJSON(w, map[string]any{"data": map[string]any{"name": "k1"}})
			return true
		})
		keyRef, err := keys.CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, keyRef)
	})
}

// digestOf returns the digest of a text that the hash makes.
func digestOf(hash crypto.Hash, text string) []byte {
	h := hash.New()
	h.Write([]byte(text))
	return h.Sum(nil)
}

func TestVaultTransitSigner(t *testing.T) {
	ctx := context.Background()

	t.Run("signs in Vault with the version of the reference", func(t *testing.T) {
		vault, keys := newTransit(t)
		keyRef, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)

		signer, err := keys.Signer(ctx, keyRef)
		require.NoError(t, err)
		public, ok := signer.Public().(*ecdsa.PublicKey)
		require.True(t, ok, "a public key of the type %T", signer.Public())
		assert.True(t, vault.PublicKey("transit", "station-tenant-a-g1", 1).(*ecdsa.PublicKey).Equal(public))

		digest := sha256.Sum256([]byte("to be signed"))
		signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
		require.NoError(t, err)
		assert.True(t, ecdsa.VerifyASN1(public, digest[:], signature), "an ASN.1 signature of the public key")

		signs := vault.RequestsTo("transit/sign/station-tenant-a-g1/sha2-256")
		require.Len(t, signs, 1)
		assert.Equal(t, http.MethodPut, signs[0].Method)
		assert.Equal(t, map[string]any{
			"input":                base64.StdEncoding.EncodeToString(digest[:]),
			"prehashed":            true,
			"marshaling_algorithm": "asn1",
			"key_version":          float64(1),
		}, signs[0].Body)
		assert.Equal(t, "token-of-login-1", signs[0].Token)

		// the random source of the caller is not needed: Vault has its own
		signature, err = signer.Sign(nil, digest[:], crypto.SHA256)
		require.NoError(t, err)
		assert.True(t, ecdsa.VerifyASN1(public, digest[:], signature))
	})

	t.Run("the public key is read once", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.AddKey(t, "transit", "k1", "ecdsa-p256", false)

		first, err := keys.Signer(ctx, "vault-transit://transit/k1?version=1")
		require.NoError(t, err)
		second, err := keys.Signer(ctx, "vault-transit://transit/k1?version=1")
		require.NoError(t, err)
		assert.True(t, first.Public().(*ecdsa.PublicKey).Equal(second.Public()))
		assert.Len(t, vault.RequestsTo("transit/keys/k1"), 1)
	})

	t.Run("a key that is rotated in Vault still signs with its version", func(t *testing.T) {
		vault, keys := newTransit(t)
		keyRef, err := keys.CreateSigningKey(ctx, "k1")
		require.NoError(t, err)
		v1, err := keys.Signer(ctx, keyRef)
		require.NoError(t, err)
		v1Public := vault.PublicKey("transit", "k1", 1).(*ecdsa.PublicKey)

		require.Equal(t, 2, vault.Rotate(t, "transit", "k1"))
		v2Public := vault.PublicKey("transit", "k1", 2).(*ecdsa.PublicKey)
		require.False(t, v1Public.Equal(v2Public))

		digest := sha256.Sum256([]byte("after the rotation"))
		// the signer from before the rotation, and one that is made after it, also by a
		// manager that has not seen the key yet
		again, err := keys.Signer(ctx, keyRef)
		require.NoError(t, err)
		fresh, err := newVaultKeys(t, vaultConfig(t, vault)).Signer(ctx, keyRef)
		require.NoError(t, err)
		for _, signer := range []crypto.Signer{v1, again, fresh} {
			assert.True(t, v1Public.Equal(signer.Public()), "the public key of version 1")
			signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
			require.NoError(t, err)
			assert.True(t, ecdsa.VerifyASN1(v1Public, digest[:], signature), "signed with version 1")
			assert.False(t, ecdsa.VerifyASN1(v2Public, digest[:], signature))
		}
		for _, sign := range vault.RequestsTo("transit/sign/k1/sha2-256") {
			assert.Equal(t, float64(1), sign.Body["key_version"])
		}

		// the new version has its own reference
		v2, err := keys.Signer(ctx, "vault-transit://transit/k1?version=2")
		require.NoError(t, err)
		assert.True(t, v2Public.Equal(v2.Public()))
		signature, err := v2.Sign(rand.Reader, digest[:], crypto.SHA256)
		require.NoError(t, err)
		assert.True(t, ecdsa.VerifyASN1(v2Public, digest[:], signature))
		signs := vault.RequestsTo("transit/sign/k1/sha2-256")
		assert.Equal(t, float64(2), signs[len(signs)-1].Body["key_version"])
	})

	t.Run("signs the certificate of a CA, the certificates under it and its CRL", func(t *testing.T) {
		_, keys := newTransit(t)
		keyRef, err := keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		signer, err := keys.Signer(ctx, keyRef)
		require.NoError(t, err)

		now := time.Now()
		caTemplate := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "Tenant A Station CA G1"},
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(24 * time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			MaxPathLenZero:        true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, signer.Public(), signer)
		require.NoError(t, err)
		ca, err := x509.ParseCertificate(der)
		require.NoError(t, err)
		assert.Equal(t, x509.ECDSAWithSHA256, ca.SignatureAlgorithm)
		require.NoError(t, ca.CheckSignatureFrom(ca))

		stationKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		der, err = x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      pkix.Name{CommonName: "CP001"},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}, ca, &stationKey.PublicKey, signer)
		require.NoError(t, err)
		station, err := x509.ParseCertificate(der)
		require.NoError(t, err)
		roots := x509.NewCertPool()
		roots.AddCert(ca)
		_, err = station.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		require.NoError(t, err)

		der, err = x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
			Number:     big.NewInt(1),
			ThisUpdate: now,
			NextUpdate: now.Add(time.Hour),
			RevokedCertificateEntries: []x509.RevocationListEntry{
				{SerialNumber: big.NewInt(2), RevocationTime: now},
			},
		}, ca, signer)
		require.NoError(t, err)
		crl, err := x509.ParseRevocationList(der)
		require.NoError(t, err)
		require.NoError(t, crl.CheckSignatureFrom(ca))
	})

	for _, tc := range []struct {
		keyType   string
		hash      crypto.Hash
		algorithm string
		signature x509.SignatureAlgorithm
	}{
		{"ecdsa-p384", crypto.SHA384, "sha2-384", x509.ECDSAWithSHA384},
		{"ecdsa-p521", crypto.SHA512, "sha2-512", x509.ECDSAWithSHA512},
	} {
		t.Run("a key of the type "+tc.keyType+" signs a "+tc.algorithm+" digest", func(t *testing.T) {
			vault, keys := newTransit(t)
			vault.AddKey(t, "transit", "k1", tc.keyType, false)
			signer, err := keys.Signer(ctx, "vault-transit://transit/k1?version=1")
			require.NoError(t, err)

			digest := digestOf(tc.hash, "to be signed")
			signature, err := signer.Sign(rand.Reader, digest, tc.hash)
			require.NoError(t, err)
			assert.True(t, ecdsa.VerifyASN1(signer.Public().(*ecdsa.PublicKey), digest, signature))
			assert.Len(t, vault.RequestsTo("transit/sign/k1/"+tc.algorithm), 1)

			// as the certificates of such a key are signed
			template := &x509.Certificate{
				SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "CA"},
				NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
				IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
			}
			der, err := x509.CreateCertificate(rand.Reader, template, template, signer.Public(), signer)
			require.NoError(t, err)
			ca, err := x509.ParseCertificate(der)
			require.NoError(t, err)
			assert.Equal(t, tc.signature, ca.SignatureAlgorithm)
			require.NoError(t, ca.CheckSignatureFrom(ca))
		})
	}

	t.Run("the mount of the reference", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.AddTransitMount("engines/transit-eu")
		vault.AddKey(t, "engines/transit-eu", "station-issuing-g1", "ecdsa-p256", false)
		// a key of the same name in the mount of the manager is another key
		vault.AddKey(t, "transit", "station-issuing-g1", "ecdsa-p256", false)

		signer, err := keys.Signer(ctx, "vault-transit://engines/transit-eu/station-issuing-g1?version=1")
		require.NoError(t, err)
		public := vault.PublicKey("engines/transit-eu", "station-issuing-g1", 1).(*ecdsa.PublicKey)
		assert.True(t, public.Equal(signer.Public()))

		digest := sha256.Sum256([]byte("to be signed"))
		signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
		require.NoError(t, err)
		assert.True(t, ecdsa.VerifyASN1(public, digest[:], signature))
		assert.Len(t, vault.RequestsTo("engines/transit-eu/sign/station-issuing-g1/sha2-256"), 1)
		assert.Empty(t, vault.RequestsTo("transit/sign/station-issuing-g1/sha2-256"))
	})

	t.Run("a reference that does not pin a version is refused", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.AddKey(t, "transit", "k1", "ecdsa-p256", false)
		for name, ref := range map[string]string{
			"no version":               "vault-transit://transit/k1",
			"an empty query":           "vault-transit://transit/k1?",
			"an empty version":         "vault-transit://transit/k1?version=",
			"version 0":                "vault-transit://transit/k1?version=0",
			"a version with a zero":    "vault-transit://transit/k1?version=01",
			"a negative version":       "vault-transit://transit/k1?version=-1",
			"the latest version":       "vault-transit://transit/k1?version=latest",
			"a version that is huge":   "vault-transit://transit/k1?version=12345678901234567890",
			"something after it":       "vault-transit://transit/k1?version=1&version=2",
			"another parameter":        "vault-transit://transit/k1?key_version=1",
			"a fragment":               "vault-transit://transit/k1?version=1#x",
			"no key":                   "vault-transit://transit?version=1",
			"no mount":                 "vault-transit:///k1?version=1",
			"nothing":                  "vault-transit://",
			"a name that is a path":    "vault-transit://transit/../sys/k1?version=1",
			"a name with an escape":    "vault-transit://transit/k%2F1?version=1",
			"a name that ends in a /":  "vault-transit://transit/k1/?version=1",
			"credentials":              "vault-transit://user:password@transit/k1?version=1",
			"another scheme":           "file://transit/k1?version=1",
			"the scheme in upper case": "VAULT-TRANSIT://transit/k1?version=1",
		} {
			signer, err := keys.Signer(ctx, ref)
			require.ErrorIs(t, err, pki.ErrInvalidKeyRef, name)
			assert.Nil(t, signer, name)
			assert.NotContains(t, err.Error(), "k1", name)
		}
		assert.Empty(t, vault.Requests(), "nothing is asked of Vault")
	})

	t.Run("a key that Vault does not have", func(t *testing.T) {
		vault, keys := newTransit(t)
		signer, err := keys.Signer(ctx, "vault-transit://transit/station-issuing-g1?version=1")
		require.ErrorIs(t, err, pki.ErrKeyNotFound)
		assert.Nil(t, signer)
		assertNoSecrets(t, vault, err, "station-issuing-g1")
	})

	t.Run("a version that Vault does not have", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.AddKey(t, "transit", "station-issuing-g1", "ecdsa-p256", false)
		signer, err := keys.Signer(ctx, "vault-transit://transit/station-issuing-g1?version=2")
		require.ErrorIs(t, err, pki.ErrKeyNotFound)
		assert.Nil(t, signer)
		assertNoSecrets(t, vault, err, "station-issuing-g1")

		// it is there after the rotation
		vault.Rotate(t, "transit", "station-issuing-g1")
		signer, err = keys.Signer(ctx, "vault-transit://transit/station-issuing-g1?version=2")
		require.NoError(t, err)
		assert.NotNil(t, signer)
	})

	t.Run("a key that is no ECDSA key", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.AddKey(t, "transit", "station-issuing-g1", "rsa-2048", false)
		signer, err := keys.Signer(ctx, "vault-transit://transit/station-issuing-g1?version=1")
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signer)
		assertNoSecrets(t, vault, err, "station-issuing-g1")
	})

	t.Run("a key of an administrator that can be exported still signs", func(t *testing.T) {
		// what the manager creates cannot be exported; a key that someone else made and
		// named in a reference is theirs to judge
		vault, keys := newTransit(t)
		vault.AddKey(t, "transit", "station-issuing-g1", "ecdsa-p256", true)
		signer, err := keys.Signer(ctx, "vault-transit://transit/station-issuing-g1?version=1")
		require.NoError(t, err)
		requireSigns(t, signer)
	})

	t.Run("a call that was cancelled", func(t *testing.T) {
		vault, keys := newTransit(t)
		vault.AddKey(t, "transit", "k1", "ecdsa-p256", false)
		// logged in before
		_, err := keys.Signer(ctx, "vault-transit://transit/k1?version=1")
		require.NoError(t, err)
		vault.Rotate(t, "transit", "k1")

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		signer, err := keys.Signer(cancelled, "vault-transit://transit/k1?version=2")
		require.ErrorIs(t, err, context.Canceled)
		assert.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Nil(t, signer)
	})
}

func TestVaultTransitSignerFailures(t *testing.T) {
	ctx := context.Background()
	digest := sha256.Sum256([]byte("to be signed"))
	const signPath = "transit/sign/station-tenant-a-g1/sha2-256"

	// newSigner returns a fake Vault with a key, and the signer of version 1 of it
	newSigner := func(t *testing.T, change func(cfg *pki.VaultConfig)) (*pkitest.Vault, *pki.VaultTransitKeyManager, crypto.Signer) {
		t.Helper()
		vault := pkitest.NewVault(t)
		vault.AddKey(t, "transit", "station-tenant-a-g1", "ecdsa-p256", false)
		cfg := vaultConfig(t, vault)
		if change != nil {
			change(&cfg)
		}
		keys := newVaultKeys(t, cfg)
		signer, err := keys.Signer(ctx, "vault-transit://transit/station-tenant-a-g1?version=1")
		require.NoError(t, err)
		return vault, keys, signer
	}
	// answerSign has the fake answer the requests for a signature with answer
	answerSign := func(vault *pkitest.Vault, answer func(w http.ResponseWriter, r pkitest.VaultRequest)) {
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if r.Path != signPath {
				return false
			}
			answer(w, r)
			return true
		})
	}

	for name, tc := range map[string]struct {
		status int
		errors []string
	}{
		"an error of Vault":               {http.StatusInternalServerError, []string{"internal error"}},
		"a Vault that is sealed":          {http.StatusServiceUnavailable, []string{"Vault is sealed"}},
		"a standby that is behind":        {http.StatusPreconditionFailed, []string{"required index state not present"}},
		"a policy that does not allow it": {http.StatusForbidden, []string{"permission denied"}},
		"a key that was deleted":          {http.StatusBadRequest, []string{"signing key not found"}},
		"too many requests":               {http.StatusTooManyRequests, []string{"rate limit quota exceeded"}},
	} {
		t.Run(name+" is not answered by signing again", func(t *testing.T) {
			vault, _, signer := newSigner(t, nil)
			answerSign(vault, func(w http.ResponseWriter, _ pkitest.VaultRequest) {
				pkitest.VaultErrors(w, tc.status, tc.errors...)
			})

			signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
			require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
			assert.ErrorContains(t, err, "signing: Vault answered")
			assert.Nil(t, signature)
			assertNoSecrets(t, vault, err, append([]string{"station-tenant-a-g1"}, tc.errors...)...)
			assert.Len(t, vault.RequestsTo(signPath), 1, "the request is sent once")
		})
	}

	t.Run("a Vault that does not answer in time", func(t *testing.T) {
		vault, _, signer := newSigner(t, func(cfg *pki.VaultConfig) { cfg.RequestTimeout = 300 * time.Millisecond })
		release := make(chan struct{})
		// before the fake is closed, which waits for its requests
		t.Cleanup(func() { close(release) })
		answerSign(vault, func(http.ResponseWriter, pkitest.VaultRequest) { <-release })

		started := time.Now()
		signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorContains(t, err, "signing: Vault did not answer in time")
		assert.Nil(t, signature)
		assertNoSecrets(t, vault, err, "station-tenant-a-g1")
		assert.Less(t, time.Since(started), 3*time.Second, "bounded by the request timeout")
		assert.Len(t, vault.RequestsTo(signPath), 1, "the request is sent once")
	})

	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	otherSignature, err := ecdsa.SignASN1(rand.Reader, otherKey, digest[:])
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		// what Vault answers as the signature
		signature any
		want      string
	}{
		// a Vault that ignores the version that was asked for
		"a signature of another version": {"vault:v2:" + base64.StdEncoding.EncodeToString(otherSignature), "Vault did not sign with the version of the key"},
		"a signature of another key":     {"vault:v1:" + base64.StdEncoding.EncodeToString(otherSignature), "not one of the public key"},
		"a signature that is no base64":  {"vault:v1:???", "not one of the public key"},
		"a signature that is no ASN.1":   {"vault:v1:" + base64.StdEncoding.EncodeToString([]byte("signature")), "not one of the public key"},
		"a signature without a version":  {base64.StdEncoding.EncodeToString(otherSignature), "Vault did not sign with the version of the key"},
		"no signature":                   {"", "Vault did not sign with the version of the key"},
		"a signature that is no text":    {42, "Vault did not sign with the version of the key"},
	} {
		t.Run(name+" is not handed on", func(t *testing.T) {
			vault, keys, signer := newSigner(t, nil)
			answerSign(vault, func(w http.ResponseWriter, r pkitest.VaultRequest) {
				assert.Equal(t, float64(1), r.Body["key_version"])
				pkitest.VaultJSON(w, map[string]any{"data": map[string]any{"signature": tc.signature, "key_version": 1}})
			})

			signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
			require.ErrorIs(t, err, pki.ErrKeyUnusable)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, signature)
			assertNoSecrets(t, vault, err, "station-tenant-a-g1")
			assert.Len(t, vault.RequestsTo(signPath), 1)

			// the public key is read again for the next signer
			reads := len(vault.RequestsTo("transit/keys/station-tenant-a-g1"))
			_, err = keys.Signer(ctx, "vault-transit://transit/station-tenant-a-g1?version=1")
			require.NoError(t, err)
			assert.Len(t, vault.RequestsTo("transit/keys/station-tenant-a-g1"), reads+1)
		})
	}

	t.Run("an answer without data", func(t *testing.T) {
		vault, _, signer := newSigner(t, nil)
		answerSign(vault, func(w http.ResponseWriter, _ pkitest.VaultRequest) { w.WriteHeader(http.StatusNoContent) })
		signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signature)
	})

	t.Run("a key that was replaced under its name", func(t *testing.T) {
		vault, keys, signer := newSigner(t, nil)
		old := signer.Public().(*ecdsa.PublicKey)
		vault.DeleteKey("transit", "station-tenant-a-g1")
		vault.AddKey(t, "transit", "station-tenant-a-g1", "ecdsa-p256", false)

		// the signer of the key that the certificate of its CA is bound to does not sign
		// with the new key
		signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signature)
		assert.True(t, old.Equal(signer.Public()), "the signer keeps its public key")

		// a signer that is made now is one of the new key, which the caller compares with
		// the certificate of the CA
		replaced, err := keys.Signer(ctx, "vault-transit://transit/station-tenant-a-g1?version=1")
		require.NoError(t, err)
		assert.False(t, old.Equal(replaced.Public()))
		assert.True(t, vault.PublicKey("transit", "station-tenant-a-g1", 1).(*ecdsa.PublicKey).Equal(replaced.Public()))
	})

	t.Run("what is no digest that Vault signs is refused before anything is asked", func(t *testing.T) {
		vault, _, signer := newSigner(t, nil)
		weak := sha1.Sum([]byte("to be signed"))
		long := sha512.Sum512([]byte("to be signed"))
		for name, tc := range map[string]struct {
			digest []byte
			opts   crypto.SignerOpts
		}{
			"a SHA-1 digest":                    {weak[:], crypto.SHA1},
			"a digest of another length":        {long[:], crypto.SHA256},
			"a digest that is too short":        {digest[:16], crypto.SHA256},
			"no digest":                         {nil, crypto.SHA256},
			"a message that was not hashed":     {[]byte("to be signed"), crypto.Hash(0)},
			"no options":                        {digest[:], nil},
			"a hash that Vault has no name for": {make([]byte, 28), crypto.SHA224},
		} {
			signature, err := signer.Sign(rand.Reader, tc.digest, tc.opts)
			require.Error(t, err, name)
			assert.Nil(t, signature, name)
		}
		assert.Empty(t, vault.RequestsTo(signPath))
	})

	t.Run("a token that Vault refuses fails the signature", func(t *testing.T) {
		vault, _, signer := newSigner(t, nil)
		vault.RevokeTokens()
		signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorContains(t, err, "Vault answered 403")
		assert.Nil(t, signature)
		assert.Len(t, vault.RequestsTo(signPath), 1)
	})
}
