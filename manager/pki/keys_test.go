// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// pemOf returns a block of the type with the bytes, in PEM.
func pemOf(blockType string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}))
}

// newECKeyPEM returns a new P-256 key and its PKCS #8 form in PEM.
func newECKeyPEM(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return key, pemOf("PRIVATE KEY", der)
}

// requireSigns checks that the signer signs, and that what it signs is of its public key.
func requireSigns(t *testing.T, signer crypto.Signer) {
	t.Helper()
	digest := sha256.Sum256([]byte("to be signed"))
	signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	require.NoError(t, err)
	switch public := signer.Public().(type) {
	case *ecdsa.PublicKey:
		assert.True(t, ecdsa.VerifyASN1(public, digest[:], signature), "the signature is not of the public key")
	case *rsa.PublicKey:
		assert.NoError(t, rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], signature))
	default:
		t.Fatalf("a public key of the type %T", public)
	}
}

// fileRef returns the reference of a key file.
func fileRef(file string) string {
	return "file://" + filepath.ToSlash(file)
}

func TestKeyRefSchemesAreThoseOfTheTrustStore(t *testing.T) {
	assert.ElementsMatch(t, store.KeyRefSchemes(), []string{pki.SchemeVaultTransit, pki.SchemeFile, pki.SchemeGCPSecret})
}

func TestValidateKeyName(t *testing.T) {
	for _, name := range []string{
		"a",
		"station-tenant-0190c1f4-7c2e-7d3a-9f55-3b1c8e5a2d10-g1",
		"station-issuing-g1",
		"with_underscore",
		"with.dot",
		"_starts-with-underscore",
		"UPPER",
		"0",
		strings.Repeat("k", pki.MaxKeyNameLength),
	} {
		t.Run("valid "+name, func(t *testing.T) {
			assert.NoError(t, pki.ValidateKeyName(name))
		})
	}

	for _, name := range []string{
		"",
		".",
		"..",
		"../escape",
		"a/b",
		`a\b`,
		".hidden",
		"-starts-with-dash",
		"ends-with-dash-",
		"ends-with-dot.",
		"with space",
		"with\nnewline",
		"with?query",
		"with#fragment",
		"with%2Fescape",
		"with:colon",
		"ümlaut",
		"zero\x00",
		strings.Repeat("k", pki.MaxKeyNameLength+1),
	} {
		t.Run("invalid "+name, func(t *testing.T) {
			err := pki.ValidateKeyName(name)
			require.ErrorIs(t, err, pki.ErrInvalidKeyName)
			// (the names of one or two characters are part of every sentence)
			if len(name) > 2 {
				assert.NotContains(t, err.Error(), name, "the error does not repeat the name")
			}
		})
	}
}

func TestParsePrivateKeyPEM(t *testing.T) {
	ecKey, pkcs8 := newECKeyPEM(t)
	sec1, err := x509.MarshalECPrivateKey(ecKey)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	edDer, err := x509.MarshalPKCS8PrivateKey(edKey)
	require.NoError(t, err)

	t.Run("pkcs8", func(t *testing.T) {
		key, err := pki.ParsePrivateKeyPEM(pkcs8)
		require.NoError(t, err)
		assert.True(t, ecKey.Equal(key))
	})

	t.Run("sec1", func(t *testing.T) {
		key, err := pki.ParsePrivateKeyPEM(pemOf("EC PRIVATE KEY", sec1))
		require.NoError(t, err)
		assert.True(t, ecKey.Equal(key))
	})

	t.Run("pkcs1", func(t *testing.T) {
		key, err := pki.ParsePrivateKeyPEM(pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey)))
		require.NoError(t, err)
		assert.True(t, rsaKey.Equal(key))
	})

	t.Run("ed25519", func(t *testing.T) {
		key, err := pki.ParsePrivateKeyPEM(pemOf("PRIVATE KEY", edDer))
		require.NoError(t, err)
		assert.True(t, edKey.Equal(key))
	})

	t.Run("the first private key, after blocks of other types", func(t *testing.T) {
		_, other := newECKeyPEM(t)
		key, err := pki.ParsePrivateKeyPEM("some text\n" + pemOf("CERTIFICATE", []byte("not looked at")) + pemOf("EC PARAMETERS", []byte{6, 8}) + pkcs8 + other)
		require.NoError(t, err)
		assert.True(t, ecKey.Equal(key))
	})

	for name, tc := range map[string]struct {
		pem  string
		want string
	}{
		"nothing":             {"", "no private key"},
		"no PEM":              {"a private key, honestly", "no private key"},
		"only a certificate":  {pemOf("CERTIFICATE", []byte("certificate")), "no private key"},
		"not PKCS #8":         {pemOf("PRIVATE KEY", []byte("garbage")), "cannot parse private key"},
		"not PKCS #1":         {pemOf("RSA PRIVATE KEY", []byte("garbage")), "cannot parse rsa private key"},
		"not SEC 1":           {pemOf("EC PRIVATE KEY", []byte("garbage")), "cannot parse ec private key"},
		"SEC 1 named PKCS #8": {pemOf("PRIVATE KEY", sec1), "cannot parse private key"},
	} {
		t.Run(name, func(t *testing.T) {
			key, err := pki.ParsePrivateKeyPEM(tc.pem)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, key)
		})
	}
}

func TestFileKeyManagerCreateSigningKey(t *testing.T) {
	ctx := context.Background()

	t.Run("a new key", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "station", "keys")
		manager := &pki.FileKeyManager{Dir: dir}

		keyRef, err := manager.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)

		keyFile := filepath.Join(dir, "station-tenant-a-g1.pem")
		assert.Equal(t, fileRef(keyFile), keyRef)
		assert.NoError(t, store.ValidateKeyRef(keyRef), "the trust store keeps the reference")

		// for the user of the manager only
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		info, err = os.Stat(keyFile)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		// a P-256 key in PKCS #8
		pemData, err := os.ReadFile(keyFile)
		require.NoError(t, err)
		key, err := pki.ParsePrivateKeyPEM(string(pemData))
		require.NoError(t, err)
		ecKey, ok := key.(*ecdsa.PrivateKey)
		require.True(t, ok, "a key of the type %T", key)
		assert.Equal(t, elliptic.P256(), ecKey.Curve)
		assert.True(t, strings.HasPrefix(string(pemData), "-----BEGIN PRIVATE KEY-----\n"))

		signer, err := manager.Signer(ctx, keyRef)
		require.NoError(t, err)
		assert.True(t, ecKey.PublicKey.Equal(signer.Public()))
		requireSigns(t, signer)

		// nothing but the key is left in the directory
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "station-tenant-a-g1.pem", entries[0].Name())
	})

	t.Run("the key of a name is created once", func(t *testing.T) {
		dir := t.TempDir()
		manager := &pki.FileKeyManager{Dir: dir}

		first, err := manager.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		before, err := os.ReadFile(filepath.Join(dir, "station-tenant-a-g1.pem"))
		require.NoError(t, err)

		// also by another key manager of the directory
		second, err := (&pki.FileKeyManager{Dir: dir}).CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.Equal(t, first, second)
		after, err := os.ReadFile(filepath.Join(dir, "station-tenant-a-g1.pem"))
		require.NoError(t, err)
		assert.Equal(t, before, after, "the key file is not written again")

		other, err := manager.CreateSigningKey(ctx, "station-tenant-a-g2")
		require.NoError(t, err)
		assert.NotEqual(t, first, other)
		otherKey, err := os.ReadFile(filepath.Join(dir, "station-tenant-a-g2.pem"))
		require.NoError(t, err)
		assert.NotEqual(t, before, otherKey, "another name has another key")
	})

	t.Run("several callers at the same time get one key", func(t *testing.T) {
		dir := t.TempDir()
		const callers = 16
		refs := make([]string, callers)
		publicKeys := make([]crypto.PublicKey, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				manager := &pki.FileKeyManager{Dir: dir}
				refs[i], errs[i] = manager.CreateSigningKey(ctx, "station-tenant-a-g1")
				if errs[i] != nil {
					return
				}
				var signer crypto.Signer
				signer, errs[i] = manager.Signer(ctx, refs[i])
				if errs[i] == nil {
					publicKeys[i] = signer.Public()
				}
			}()
		}
		wg.Wait()

		for i := range callers {
			require.NoError(t, errs[i])
			assert.Equal(t, refs[0], refs[i])
			assert.True(t, publicKeys[0].(*ecdsa.PublicKey).Equal(publicKeys[i]), "caller %d has another key", i)
		}
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "no other file is left")
	})

	t.Run("a relative directory gives an absolute reference", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		keyRef, err := (&pki.FileKeyManager{Dir: "keys"}).CreateSigningKey(ctx, "k1")
		require.NoError(t, err)

		file := strings.TrimPrefix(keyRef, "file://")
		assert.True(t, filepath.IsAbs(file), "not absolute: %s", keyRef)
		assert.Equal(t, "k1.pem", filepath.Base(file))
		assert.Equal(t, "keys", filepath.Base(filepath.Dir(file)))
		_, err = os.Stat(filepath.Join(dir, "keys", "k1.pem"))
		assert.NoError(t, err)
	})

	for _, name := range []string{"", ".", "..", "../outside", "sub/key", `sub\key`, "/absolute", ".hidden", "with space", "a..", strings.Repeat("k", 129)} {
		t.Run("the name "+name+" is refused before anything is created", func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "keys")
			keyRef, err := (&pki.FileKeyManager{Dir: dir}).CreateSigningKey(ctx, name)
			require.ErrorIs(t, err, pki.ErrInvalidKeyName)
			assert.Empty(t, keyRef)

			entries, err := os.ReadDir(parent)
			require.NoError(t, err)
			assert.Empty(t, entries, "nothing is created, not even the directory")
		})
	}

	t.Run("a file of the name that is no key is not overwritten", func(t *testing.T) {
		dir := t.TempDir()
		keyFile := filepath.Join(dir, "station-tenant-a-g1.pem")
		require.NoError(t, os.WriteFile(keyFile, []byte("not a key"), 0o600))

		keyRef, err := (&pki.FileKeyManager{Dir: dir}).CreateSigningKey(ctx, "station-tenant-a-g1")
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Empty(t, keyRef)
		assert.NotContains(t, err.Error(), dir, "the error does not say where the keys are")

		content, err := os.ReadFile(keyFile)
		require.NoError(t, err)
		assert.Equal(t, "not a key", string(content))
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, entries, 1)
	})

	t.Run("an existing key of another kind is the key of the name", func(t *testing.T) {
		dir := t.TempDir()
		rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		keyFile := filepath.Join(dir, "imported.pem")
		require.NoError(t, os.WriteFile(keyFile, []byte(pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey))), 0o600))

		manager := &pki.FileKeyManager{Dir: dir}
		keyRef, err := manager.CreateSigningKey(ctx, "imported")
		require.NoError(t, err)
		signer, err := manager.Signer(ctx, keyRef)
		require.NoError(t, err)
		assert.True(t, rsaKey.PublicKey.Equal(signer.Public()))
	})

	t.Run("without a directory", func(t *testing.T) {
		keyRef, err := (&pki.FileKeyManager{}).CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, keyRef)
	})

	t.Run("a directory that cannot be created", func(t *testing.T) {
		parent := t.TempDir()
		blocker := filepath.Join(parent, "a-file")
		require.NoError(t, os.WriteFile(blocker, []byte("in the way"), 0o600))

		keyRef, err := (&pki.FileKeyManager{Dir: filepath.Join(blocker, "keys")}).CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, keyRef)
		assert.NotContains(t, err.Error(), parent, "the error does not say where the keys are")
	})

	t.Run("a call that was cancelled", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		dir := filepath.Join(t.TempDir(), "keys")
		_, err := (&pki.FileKeyManager{Dir: dir}).CreateSigningKey(cancelled, "k1")
		require.ErrorIs(t, err, context.Canceled)
		_, err = os.Stat(dir)
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestFileKeyManagerSigner(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// the key files need not be in the directory of the key manager
	manager := &pki.FileKeyManager{Dir: filepath.Join(dir, "created-keys")}

	ecKey, ecPEM := newECKeyPEM(t)
	ecFile := filepath.Join(dir, "ec.pem")
	require.NoError(t, os.WriteFile(ecFile, []byte(ecPEM), 0o600))

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	rsaFile := filepath.Join(dir, "rsa.pem")
	require.NoError(t, os.WriteFile(rsaFile, []byte(pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey))), 0o600))

	t.Run("an EC key", func(t *testing.T) {
		signer, err := manager.Signer(ctx, fileRef(ecFile))
		require.NoError(t, err)
		assert.True(t, ecKey.PublicKey.Equal(signer.Public()))
		requireSigns(t, signer)
	})

	t.Run("an RSA key", func(t *testing.T) {
		signer, err := manager.Signer(ctx, fileRef(rsaFile))
		require.NoError(t, err)
		assert.True(t, rsaKey.PublicKey.Equal(signer.Public()))
		requireSigns(t, signer)
	})

	t.Run("a path with characters that a URI escapes", func(t *testing.T) {
		spaced := filepath.Join(dir, "my keys")
		require.NoError(t, os.Mkdir(spaced, 0o700))
		created := &pki.FileKeyManager{Dir: spaced}
		keyRef, err := created.CreateSigningKey(ctx, "k1")
		require.NoError(t, err)
		assert.Contains(t, keyRef, "my%20keys/k1.pem")
		assert.NoError(t, store.ValidateKeyRef(keyRef))

		signer, err := manager.Signer(ctx, keyRef)
		require.NoError(t, err)
		requireSigns(t, signer)
	})

	t.Run("no such file", func(t *testing.T) {
		missing := filepath.Join(dir, "missing.pem")
		signer, err := manager.Signer(ctx, fileRef(missing))
		require.ErrorIs(t, err, pki.ErrKeyNotFound)
		assert.Nil(t, signer)
		assert.NotContains(t, err.Error(), dir, "the error does not repeat the reference")
	})

	for name, ref := range map[string]string{
		"a relative path":        "file://keys/ec.pem",
		"a path that goes up":    "file://" + filepath.ToSlash(dir) + "/sub/../ec.pem",
		"a path with a dot":      "file://" + filepath.ToSlash(dir) + "/./ec.pem",
		"a path that ends in /":  fileRef(ecFile) + "/",
		"a query":                fileRef(ecFile) + "?version=1",
		"a fragment":             fileRef(ecFile) + "#key",
		"the root":               "file:///",
		"another scheme":         "vault-transit://transit/key?version=1",
		"no scheme":              ecFile,
		"an escape that is none": "file:///%zz",
	} {
		t.Run(name, func(t *testing.T) {
			signer, err := manager.Signer(ctx, ref)
			require.ErrorIs(t, err, pki.ErrInvalidKeyRef)
			assert.Nil(t, signer)
			assert.NotContains(t, err.Error(), dir, "the error does not repeat the reference")
		})
	}

	t.Run("a file that holds no key", func(t *testing.T) {
		file := filepath.Join(dir, "certificate.pem")
		require.NoError(t, os.WriteFile(file, []byte(pemOf("CERTIFICATE", []byte("certificate"))), 0o600))
		signer, err := manager.Signer(ctx, fileRef(file))
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signer)
		assert.NotContains(t, err.Error(), dir)
	})

	t.Run("a directory", func(t *testing.T) {
		signer, err := manager.Signer(ctx, fileRef(dir))
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signer)
	})

	t.Run("a link to a key file", func(t *testing.T) {
		link := filepath.Join(dir, "link.pem")
		require.NoError(t, os.Symlink(ecFile, link))
		signer, err := manager.Signer(ctx, fileRef(link))
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signer)
	})

	t.Run("a file that is too large for a key", func(t *testing.T) {
		file := filepath.Join(dir, "large.pem")
		require.NoError(t, os.WriteFile(file, []byte(ecPEM+strings.Repeat("\n", 64<<10)), 0o600))
		signer, err := manager.Signer(ctx, fileRef(file))
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signer)
	})

	t.Run("a call that was cancelled", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := manager.Signer(cancelled, fileRef(ecFile))
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// recordingKeys is a key manager that records what it is asked.
type recordingKeys struct {
	signerRefs []string
	names      []string
	signer     crypto.Signer
	keyRef     string
	err        error
}

func (k *recordingKeys) Signer(_ context.Context, keyRef string) (crypto.Signer, error) {
	k.signerRefs = append(k.signerRefs, keyRef)
	return k.signer, k.err
}

func (k *recordingKeys) CreateSigningKey(_ context.Context, name string) (string, error) {
	k.names = append(k.names, name)
	return k.keyRef, k.err
}

func TestMultiKeyManagerSigner(t *testing.T) {
	ctx := context.Background()
	vaultKey, _ := newECKeyPEM(t)
	fileKey, _ := newECKeyPEM(t)
	vaultKeys := &recordingKeys{signer: vaultKey}
	fileKeys := &recordingKeys{signer: fileKey}
	manager := &pki.MultiKeyManager{Resolvers: map[string]pki.KeyResolver{
		pki.SchemeVaultTransit: vaultKeys,
		pki.SchemeFile:         fileKeys,
	}}

	t.Run("the resolver of the scheme", func(t *testing.T) {
		signer, err := manager.Signer(ctx, "vault-transit://transit/station-issuing-g1?version=1")
		require.NoError(t, err)
		assert.Same(t, vaultKey, signer)
		assert.Equal(t, []string{"vault-transit://transit/station-issuing-g1?version=1"}, vaultKeys.signerRefs)
		assert.Empty(t, fileKeys.signerRefs)

		signer, err = manager.Signer(ctx, "file:///keys/issuing.pem")
		require.NoError(t, err)
		assert.Same(t, fileKey, signer)
		assert.Equal(t, []string{"file:///keys/issuing.pem"}, fileKeys.signerRefs)
	})

	t.Run("the error of the resolver", func(t *testing.T) {
		failing := &pki.MultiKeyManager{Resolvers: map[string]pki.KeyResolver{
			pki.SchemeFile: &recordingKeys{err: pki.ErrKeyNotFound},
		}}
		_, err := failing.Signer(ctx, "file:///keys/issuing.pem")
		assert.ErrorIs(t, err, pki.ErrKeyNotFound)
	})

	for name, ref := range map[string]string{
		"a scheme that is not one of key references": "pkcs11://token/key",
		"another one": "https://vault.example.com/v1/transit/keys/key",
		"aws":         "aws-kms://alias/station-issuing-g1",
	} {
		t.Run(name, func(t *testing.T) {
			signer, err := manager.Signer(ctx, ref)
			require.ErrorIs(t, err, pki.ErrUnsupportedKeyRef)
			assert.Nil(t, signer)
			assert.NotContains(t, err.Error(), ref)
			assert.NotContains(t, err.Error(), strings.SplitN(ref, "://", 2)[1])
		})
	}

	_, keyPEM := newECKeyPEM(t)
	for name, ref := range map[string]string{
		"nothing":             "",
		"no URI":              "station-issuing-g1",
		"the key itself":      keyPEM,
		"white space":         "file:///keys/my key.pem",
		"credentials":         "vault-transit://user:password@transit/key?version=1",
		"names no key":        "file:///",
		"too long":            "file:///" + strings.Repeat("k", store.MaxKeyRefLength),
		"scheme and no //":    "file:/keys/issuing.pem",
		"not a scheme at all": "1file://keys",
	} {
		t.Run(name, func(t *testing.T) {
			signer, err := manager.Signer(ctx, ref)
			require.ErrorIs(t, err, pki.ErrInvalidKeyRef)
			assert.NotErrorIs(t, err, pki.ErrUnsupportedKeyRef)
			assert.Nil(t, signer)
			if ref != "" {
				assert.NotContains(t, err.Error(), ref, "the error does not repeat the reference")
			}
		})
	}

	t.Run("a scheme without a resolver", func(t *testing.T) {
		signer, err := manager.Signer(ctx, "gcp-secret://projects/p/secrets/s/versions/1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Nil(t, signer)
		assert.NotContains(t, err.Error(), "projects/p")

		// a key manager that was given nothing
		signer, err = (&pki.MultiKeyManager{}).Signer(ctx, "file:///keys/issuing.pem")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Nil(t, signer)
	})
}

func TestMultiKeyManagerCreateSigningKey(t *testing.T) {
	ctx := context.Background()

	t.Run("with the key manager that creates", func(t *testing.T) {
		creating := &recordingKeys{keyRef: "vault-transit://transit/station-tenant-a-g1?version=1"}
		resolving := &recordingKeys{}
		manager := &pki.MultiKeyManager{Create: creating, Resolvers: map[string]pki.KeyResolver{pki.SchemeFile: resolving}}

		keyRef, err := manager.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://transit/station-tenant-a-g1?version=1", keyRef)
		assert.Equal(t, []string{"station-tenant-a-g1"}, creating.names)
		assert.Empty(t, resolving.names)
	})

	t.Run("without one", func(t *testing.T) {
		keyRef, err := (&pki.MultiKeyManager{}).CreateSigningKey(ctx, "station-tenant-a-g1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, keyRef)
		assert.NotContains(t, err.Error(), "station-tenant-a-g1")
	})

	t.Run("a name that is none is not passed on", func(t *testing.T) {
		creating := &recordingKeys{keyRef: "file:///keys/x.pem"}
		manager := &pki.MultiKeyManager{Create: creating}
		for _, name := range []string{"", "../x", "a/b", "with space", strings.Repeat("k", 129)} {
			keyRef, err := manager.CreateSigningKey(ctx, name)
			require.ErrorIs(t, err, pki.ErrInvalidKeyName, name)
			assert.Empty(t, keyRef)
		}
		assert.Empty(t, creating.names)

		// also without a key manager: the name is checked first
		_, err := (&pki.MultiKeyManager{}).CreateSigningKey(ctx, "../x")
		assert.ErrorIs(t, err, pki.ErrInvalidKeyName)
	})

	t.Run("the error of the key manager", func(t *testing.T) {
		unavailable := errors.Join(pki.ErrKeyBackendUnavailable, errors.New("down"))
		manager := &pki.MultiKeyManager{Create: &recordingKeys{err: unavailable}}
		keyRef, err := manager.CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, keyRef)
	})

	t.Run("a reference that the trust store would not keep", func(t *testing.T) {
		for _, keyRef := range []string{"", "k1", "pkcs11://token/k1", "file:///keys/my key.pem"} {
			manager := &pki.MultiKeyManager{Create: &recordingKeys{keyRef: keyRef}}
			got, err := manager.CreateSigningKey(ctx, "k1")
			require.ErrorIs(t, err, pki.ErrInvalidKeyRef, keyRef)
			assert.Empty(t, got)
		}
	})

	t.Run("with the file key manager", func(t *testing.T) {
		files := &pki.FileKeyManager{Dir: t.TempDir()}
		manager := &pki.MultiKeyManager{Create: files, Resolvers: map[string]pki.KeyResolver{pki.SchemeFile: files}}
		keyRef, err := manager.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		signer, err := manager.Signer(ctx, keyRef)
		require.NoError(t, err)
		requireSigns(t, signer)
	})
}

func TestSecretKeyResolver(t *testing.T) {
	ctx := context.Background()
	key, keyPEM := newECKeyPEM(t)
	const secret = "projects/my-project/secrets/station-issuing-g1/versions/3"

	t.Run("the key of the version of the secret", func(t *testing.T) {
		var asked []string
		resolver := &pki.SecretKeyResolver{Source: func(_ context.Context, name string) (string, error) {
			asked = append(asked, name)
			return keyPEM, nil
		}}
		signer, err := resolver.Signer(ctx, "gcp-secret://"+secret)
		require.NoError(t, err)
		assert.Equal(t, []string{secret}, asked)
		assert.True(t, key.PublicKey.Equal(signer.Public()))
		requireSigns(t, signer)
	})

	for name, ref := range map[string]string{
		"the alias latest":        "gcp-secret://projects/my-project/secrets/station-issuing-g1/versions/latest",
		"no version":              "gcp-secret://projects/my-project/secrets/station-issuing-g1",
		"a query":                 "gcp-secret://" + secret + "?alt=json",
		"something after it":      "gcp-secret://" + secret + "/x",
		"another resource":        "gcp-secret://projects/my-project/locations/europe/secrets/s/versions/1",
		"a path that goes up":     "gcp-secret://projects/../secrets/s/versions/1",
		"another scheme":          "file:///" + secret,
		"only the scheme":         "gcp-secret://",
		"white space in the name": "gcp-secret://projects/my project/secrets/s/versions/1",
	} {
		t.Run(name, func(t *testing.T) {
			resolver := &pki.SecretKeyResolver{Source: func(context.Context, string) (string, error) {
				t.Error("the secret manager is not asked")
				return "", nil
			}}
			signer, err := resolver.Signer(ctx, ref)
			require.ErrorIs(t, err, pki.ErrInvalidKeyRef)
			assert.Nil(t, signer)
		})
	}

	t.Run("without a secret manager", func(t *testing.T) {
		signer, err := (&pki.SecretKeyResolver{}).Signer(ctx, "gcp-secret://"+secret)
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Nil(t, signer)
	})

	t.Run("a secret that cannot be read", func(t *testing.T) {
		resolver := &pki.SecretKeyResolver{Source: func(_ context.Context, name string) (string, error) {
			return "", errors.New("reading secret " + name + ": permission denied for the account manager@my-project")
		}}
		signer, err := resolver.Signer(ctx, "gcp-secret://"+secret)
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Nil(t, signer)
		assert.NotContains(t, err.Error(), "my-project", "the error says neither the secret nor what the secret manager said")
		assert.NotContains(t, err.Error(), "permission denied")
	})

	t.Run("a secret that is no key", func(t *testing.T) {
		resolver := &pki.SecretKeyResolver{Source: func(context.Context, string) (string, error) {
			return "the-password-of-something-else", nil
		}}
		signer, err := resolver.Signer(ctx, "gcp-secret://"+secret)
		require.ErrorIs(t, err, pki.ErrKeyUnusable)
		assert.Nil(t, signer)
		assert.NotContains(t, err.Error(), "the-password-of-something-else", "the error does not repeat the secret")
	})
}
