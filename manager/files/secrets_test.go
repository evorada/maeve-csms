// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
)

// a value that no error, log line or printed value may show
const secretValue = "s3cr3t-value-that-must-not-leak"

func secretFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestResolveSecretFromAFile(t *testing.T) {
	ctx := context.Background()

	for name, tc := range map[string]struct{ content, want string }{
		"as it is":                          {secretValue, secretValue},
		"the line break of a rendered file": {secretValue + "\n", secretValue},
		"a line break of Windows":           {secretValue + "\r\n", secretValue},
		"only one line break is dropped":    {secretValue + "\n\n", secretValue + "\n"},
		"spaces are part of the secret":     {"  " + secretValue + " \n", "  " + secretValue + " "},
		"a line break inside stays":         {"a\nb\n", "a\nb"},
		"bytes that are no text":            {"\x00\xff\x10 key", "\x00\xff\x10 key"},
	} {
		t.Run(name, func(t *testing.T) {
			secret, err := files.ResolveSecret(ctx, "file:"+secretFile(t, tc.content), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(secret))
		})
	}

	t.Run("file:// with an absolute path", func(t *testing.T) {
		secret, err := files.ResolveSecret(ctx, "file://"+secretFile(t, secretValue), nil)
		require.NoError(t, err)
		assert.Equal(t, secretValue, string(secret))
	})

	t.Run("a file that is not there", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "none")
		_, err := files.ResolveSecret(ctx, "file:"+path, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, os.ErrNotExist)
		assert.ErrorContains(t, err, path, "the error says which file")
	})

	t.Run("an empty file, and one with a line break only", func(t *testing.T) {
		for _, content := range []string{"", "\n", "\r\n"} {
			_, err := files.ResolveSecret(ctx, "file:"+secretFile(t, content), nil)
			require.ErrorContains(t, err, "empty")
		}
	})

	t.Run("a file that is too large to be a secret", func(t *testing.T) {
		_, err := files.ResolveSecret(ctx, "file:"+secretFile(t, strings.Repeat(secretValue, 3000)), nil)
		require.ErrorContains(t, err, "larger than")
		assert.NotContains(t, err.Error(), secretValue)
	})

	t.Run("a path that is not absolute", func(t *testing.T) {
		for _, ref := range []string{"file:secret", "file:./secret", "file:../secret", "file:", "file://host/secret/../x\x00"} {
			_, err := files.ResolveSecret(ctx, ref, nil)
			require.ErrorIs(t, err, files.ErrSecretReference, "%q", ref)
		}
	})

	t.Run("a directory", func(t *testing.T) {
		_, err := files.ResolveSecret(ctx, "file:"+t.TempDir(), nil)
		require.Error(t, err)
	})
}

func TestResolveSecretFromTheEnvironment(t *testing.T) {
	ctx := context.Background()
	t.Setenv("FILES_TEST_SECRET", secretValue+"\n")
	t.Setenv("FILES_TEST_EMPTY", "")

	secret, err := files.ResolveSecret(ctx, "env:FILES_TEST_SECRET", nil)
	require.NoError(t, err)
	assert.Equal(t, secretValue+"\n", string(secret), "the value of a variable is taken as it is")

	for _, ref := range []string{"env:FILES_TEST_EMPTY", "env:FILES_TEST_NOT_SET"} {
		_, err := files.ResolveSecret(ctx, ref, nil)
		require.ErrorContains(t, err, "not set or empty")
		assert.ErrorContains(t, err, ref, "the error names the reference")
	}
	for _, ref := range []string{"env:", "env:1ABC", "env:A B", "env:A=B", "env:$HOME"} {
		_, err := files.ResolveSecret(ctx, ref, nil)
		require.ErrorIs(t, err, files.ErrSecretReference, "%q", ref)
	}
}

func TestResolveSecretRefusesWhatIsNoReference(t *testing.T) {
	ctx := context.Background()
	// a secret that somebody wrote into the configuration where a reference belongs
	for _, ref := range []string{secretValue, "", "vault://secret/x#k", "s3://bucket/key", "FILE:/etc/x", " file:/etc/x", "https://example.com/" + secretValue} {
		secret, err := files.ResolveSecret(ctx, ref, nil)
		require.ErrorIs(t, err, files.ErrSecretReference, "%q", ref)
		assert.Nil(t, secret)
		assert.NotContains(t, err.Error(), secretValue, "what is no reference is not repeated: it may be the secret")
	}
}

func TestCheckSecretReferenceReadsNothing(t *testing.T) {
	// what has the form of a reference is accepted, whether the secret is there or not
	t.Setenv("FILES_TEST_CHECKED", "")
	for _, ref := range []string{
		"file:/no/such/file", "file:///no/such/file",
		"env:FILES_TEST_CHECKED", "env:FILES_TEST_NOT_SET",
		"vault-kv://secret/maeve/files#signing_key", "vault-kv://kv.prod/a/b-c/d_e#key.1",
	} {
		require.NoError(t, files.CheckSecretReference(ref), "%q", ref)
	}

	// and what ResolveSecret refuses as no reference is refused here with the same error
	for _, ref := range []string{
		secretValue, "", "vault://secret/x#k", "s3://bucket/key", "FILE:/etc/x", " file:/etc/x",
		"file:secret", "file:", "env:", "env:1ABC", "env:A=B",
		"vault-kv://", "vault-kv://secret#key", "vault-kv://secret/path", "vault-kv://secret/../sys#key",
		"vault-kv://secret/path#" + secretValue + "/x",
	} {
		err := files.CheckSecretReference(ref)
		require.ErrorIs(t, err, files.ErrSecretReference, "%q", ref)
		assert.NotContains(t, err.Error(), secretValue, "what is no reference is not repeated: it may be the secret")
		_, resolveErr := files.ResolveSecret(context.Background(), ref, &kvReader{})
		require.Error(t, resolveErr, "%q", ref)
		assert.Equal(t, resolveErr.Error(), err.Error(), "%q", ref)
	}
}

// kvReader is a KVReader with the secrets of a test.
type kvReader struct {
	secrets map[string]map[string]any
	err     error
	asked   []string
}

func (k *kvReader) ReadKVv2(_ context.Context, mount, path string) (map[string]any, error) {
	k.asked = append(k.asked, mount+" "+path)
	if k.err != nil {
		return nil, k.err
	}
	return k.secrets[mount+"/"+path], nil
}

func TestResolveSecretFromVault(t *testing.T) {
	ctx := context.Background()

	t.Run("without a Vault", func(t *testing.T) {
		const ref = "vault-kv://secret/maeve/files#signing_key"
		assert.True(t, files.IsVaultSecretReference(ref))
		assert.False(t, files.IsVaultSecretReference("file:/vault/secrets/x"))
		_, err := files.ResolveSecret(ctx, ref, nil)
		require.ErrorIs(t, err, files.ErrNoVault)
		assert.ErrorContains(t, err, ref)
	})

	t.Run("the first segment is the mount, the rest the path", func(t *testing.T) {
		vault := &kvReader{secrets: map[string]map[string]any{
			"secret/maeve/files": {"signing_key": secretValue, "number": 7, "empty": "", "nothing": nil},
		}}
		secret, err := files.ResolveSecret(ctx, "vault-kv://secret/maeve/files#signing_key", vault)
		require.NoError(t, err)
		assert.Equal(t, secretValue, string(secret))
		assert.Equal(t, []string{"secret maeve/files"}, vault.asked)

		for ref, want := range map[string]string{
			"vault-kv://secret/maeve/files#other":   "no such key",
			"vault-kv://secret/maeve/files#nothing": "no such key",
			"vault-kv://secret/maeve/files#number":  "not a string",
			"vault-kv://secret/maeve/files#empty":   "empty",
			"vault-kv://secret/maeve/none#key":      "no such secret",
		} {
			_, err := files.ResolveSecret(ctx, ref, vault)
			require.ErrorContains(t, err, want, ref)
			assert.ErrorContains(t, err, ref, "the error names the reference")
			assert.NotContains(t, err.Error(), secretValue)
		}
	})

	t.Run("a reference that is not one is refused before Vault is asked", func(t *testing.T) {
		vault := &kvReader{}
		for _, ref := range []string{
			"vault-kv://", "vault-kv://secret", "vault-kv://secret#key", "vault-kv://secret/path", "vault-kv://secret/path#",
			"vault-kv:///path#key", "vault-kv://secret//path#key", "vault-kv://secret/../sys#key", "vault-kv://secret/path#a#b",
			"vault-kv://secret/path?version=1#key", "vault-kv://secret/pa th#key", "vault-kv://secret/path/#key",
			"vault-kv://secret/path#" + secretValue + "/x",
		} {
			_, err := files.ResolveSecret(ctx, ref, vault)
			require.ErrorIs(t, err, files.ErrSecretReference, "%q", ref)
			assert.NotContains(t, err.Error(), secretValue)
		}
		assert.Empty(t, vault.asked)
	})

	t.Run("a Vault that fails", func(t *testing.T) {
		failure := errors.New("vault is sealed")
		_, err := files.ResolveSecret(ctx, "vault-kv://secret/maeve/files#signing_key", &kvReader{err: failure})
		require.ErrorIs(t, err, failure)
	})
}

// The client of the manager for Vault is the KVReader of a deployment: with the fake Vault
// the whole way of a vault-kv:// reference is covered, with a KV engine of version 2.
func TestResolveSecretThroughTheVaultClient(t *testing.T) {
	ctx := context.Background()
	vault := pkitest.NewVault(t)
	vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": secretValue})
	vault.SetSecret("secret", "maeve/deleted", nil)
	client, err := pki.NewVaultClient(pki.VaultConfig{
		Address: vault.URL, AuthMethod: pki.VaultAuthToken, Token: pkitest.VaultRootToken, RequestTimeout: 5 * time.Second,
	})
	require.NoError(t, err)
	var reader files.KVReader = client

	secret, err := files.ResolveSecret(ctx, "vault-kv://secret/maeve/files#signing_key", reader)
	require.NoError(t, err)
	assert.Equal(t, secretValue, string(secret))
	requests := vault.RequestsTo("secret/data/maeve/files")
	require.Len(t, requests, 1)
	assert.Equal(t, http.MethodGet, requests[0].Method)

	for _, ref := range []string{"vault-kv://secret/maeve/deleted#signing_key", "vault-kv://secret/maeve/none#signing_key", "vault-kv://other/maeve/files#signing_key"} {
		_, err := files.ResolveSecret(ctx, ref, reader)
		require.ErrorContains(t, err, "no such secret", ref)
	}

	t.Run("a Vault that refuses", func(t *testing.T) {
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			pkitest.VaultErrors(w, http.StatusForbidden, "permission denied")
			return true
		})
		t.Cleanup(func() { vault.Intercept(nil) })
		_, err := files.ResolveSecret(ctx, "vault-kv://secret/maeve/files#signing_key", reader)
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.NotContains(t, err.Error(), secretValue)
		assert.NotContains(t, err.Error(), pkitest.VaultRootToken)
	})
}

func TestSecretIsNeverPrinted(t *testing.T) {
	secret := files.Secret(secretValue)
	type holder struct {
		Name   string
		Secret files.Secret
		Ptr    *files.Secret
	}
	held := holder{Name: "n", Secret: secret, Ptr: &secret}

	var printed []string
	for _, verb := range []string{"%s", "%v", "%+v", "%#v", "%q", "%x", "%X", "%d", "%c", "%U", "%b", "%o", "%T%v", "% x", "%10s", "%.3s"} {
		printed = append(printed, fmt.Sprintf(verb, secret), fmt.Sprintf(verb, &secret), fmt.Sprintf(verb, held), fmt.Sprintf(verb, &held))
	}
	printed = append(printed, fmt.Sprint(secret), fmt.Sprintln(held), secret.String(), secret.GoString())
	printed = append(printed, fmt.Errorf("failed with %v: %w", secret, errors.New("x")).Error())

	asJSON, err := json.Marshal(held)
	require.NoError(t, err)
	printed = append(printed, string(asJSON))
	asJSON, err = json.Marshal(map[string]any{"secret": secret, "list": []files.Secret{secret}})
	require.NoError(t, err)
	printed = append(printed, string(asJSON))

	for _, handler := range []func(*bytes.Buffer) slog.Handler{
		func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
	} {
		var out bytes.Buffer
		logger := slog.New(handler(&out))
		logger.Info("secret", "secret", secret, "pointer", &secret, "held", held, "any", slog.AnyValue(secret))
		printed = append(printed, out.String())
	}

	hexValue := fmt.Sprintf("%x", []byte(secretValue))
	for _, text := range printed {
		assert.NotContains(t, text, secretValue)
		assert.NotContains(t, text, secretValue[:6])
		assert.NotContains(t, strings.ToLower(text), hexValue[:12], "not in hex either")
		// the decimal bytes of %d and %v of a byte slice
		assert.NotContains(t, text, "115 51 99")
	}
	assert.Equal(t, "[redacted]", fmt.Sprint(secret))
	// the value itself is there for who converts it
	assert.Equal(t, secretValue, string(secret))
	assert.Equal(t, []byte(secretValue), []byte(secret))
}

func TestSettingsWithSecretsAreNeverPrinted(t *testing.T) {
	cfg := files.Config{SigningKey: files.Secret(secretValue), PublicBaseURL: "https://files.example.com"}
	creds := files.Credentials{AccessKeyID: files.Secret("AKIA" + secretValue), SecretAccessKey: files.Secret(secretValue)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, value := range []any{cfg, &cfg, creds, &creds} {
			assert.NotContains(t, fmt.Sprintf(verb, value), secretValue, verb)
		}
	}
	asJSON, err := json.Marshal(map[string]any{"cfg": cfg, "creds": creds})
	require.NoError(t, err)
	assert.NotContains(t, string(asJSON), secretValue)
}
