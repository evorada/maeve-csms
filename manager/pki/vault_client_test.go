// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
)

// writeFile writes a file that the test removes, and returns its path.
func writeFile(t testing.TB, name, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

// vaultConfig returns the configuration of a client of the fake Vault that logs in with
// the token of a service account, as the manager does in Kubernetes.
func vaultConfig(t testing.TB, vault *pkitest.Vault) pki.VaultConfig {
	t.Helper()
	cfg := pki.VaultConfig{
		Address:         vault.URL,
		AuthMethod:      pki.VaultAuthKubernetes,
		KubernetesRole:  pkitest.VaultRole,
		KubernetesMount: pkitest.VaultAuthMount,
		// as Kubernetes writes it: with nothing after the token, or a line end
		ServiceAccountTokenFile: writeFile(t, "token", pkitest.VaultServiceAccountToken+"\n"),
		RequestTimeout:          5 * time.Second,
	}
	if vault.CACertPem != "" {
		cfg.CACertFile = writeFile(t, "vault-ca.pem", vault.CACertPem)
	}
	return cfg
}

// newVaultKeys returns a Transit key manager of the fake Vault with the configuration,
// which creates P-256 keys in the mount "transit".
func newVaultKeys(t testing.TB, cfg pki.VaultConfig) *pki.VaultTransitKeyManager {
	t.Helper()
	client, err := pki.NewVaultClient(cfg)
	require.NoError(t, err)
	keys, err := pki.NewVaultTransitKeyManager(client, pkitest.VaultTransitMount, "ecdsa-p256")
	require.NoError(t, err)
	return keys
}

// assertNoSecrets checks that an error of a key manager says nothing that only the log may
// say: no token, no address, no path, no key reference and no name of a key.
func assertNoSecrets(t *testing.T, vault *pkitest.Vault, err error, names ...string) {
	t.Helper()
	require.Error(t, err)
	text := err.Error()
	for _, secret := range append([]string{
		pkitest.VaultServiceAccountToken,
		pkitest.VaultRootToken,
		"token-of-login",
		vault.URL,
		strings.TrimPrefix(strings.TrimPrefix(vault.URL, "https://"), "http://"),
		"/v1/",
		"://",
		"transit/",
		"auth/",
	}, names...) {
		assert.NotContains(t, text, secret)
	}
}

func TestNewVaultClient(t *testing.T) {
	vault := pkitest.NewVault(t)

	t.Run("makes no request", func(t *testing.T) {
		_, err := pki.NewVaultClient(vaultConfig(t, vault))
		require.NoError(t, err)
		assert.Empty(t, vault.Requests())
	})

	t.Run("an address where no Vault is", func(t *testing.T) {
		cfg := vaultConfig(t, vault)
		cfg.Address = "https://vault.invalid:8200"
		client, err := pki.NewVaultClient(cfg)
		require.NoError(t, err, "found when a key is used, not when the client is made")
		assert.NotNil(t, client)
	})

	t.Run("a service account token that is not there yet", func(t *testing.T) {
		cfg := vaultConfig(t, vault)
		cfg.ServiceAccountTokenFile = filepath.Join(t.TempDir(), "missing")
		_, err := pki.NewVaultClient(cfg)
		require.NoError(t, err, "read at the login")
	})

	for name, tc := range map[string]struct {
		change func(cfg *pki.VaultConfig)
		want   string
	}{
		"no address":            {func(cfg *pki.VaultConfig) { cfg.Address = "" }, "the address must be an http or https URL"},
		"an address without //": {func(cfg *pki.VaultConfig) { cfg.Address = "vault.vault.svc:8200" }, "the address must be an http or https URL"},
		"another scheme":        {func(cfg *pki.VaultConfig) { cfg.Address = "unix:///run/vault.sock" }, "the address must be an http or https URL"},
		"credentials in the address": {func(cfg *pki.VaultConfig) { cfg.Address = "https://user:password@vault.vault.svc:8200" },
			"without credentials"},
		"a query in the address":     {func(cfg *pki.VaultConfig) { cfg.Address = "https://vault.vault.svc:8200?token=x" }, "the address must be an http or https URL"},
		"a negative timeout":         {func(cfg *pki.VaultConfig) { cfg.RequestTimeout = -time.Second }, "the request timeout must be positive"},
		"no auth method":             {func(cfg *pki.VaultConfig) { cfg.AuthMethod = "" }, "the auth method must be kubernetes or token"},
		"another auth method":        {func(cfg *pki.VaultConfig) { cfg.AuthMethod = "approle" }, "the auth method must be kubernetes or token"},
		"no role":                    {func(cfg *pki.VaultConfig) { cfg.KubernetesRole = "" }, "needs a role"},
		"no auth mount":              {func(cfg *pki.VaultConfig) { cfg.KubernetesMount = "" }, "not a mount path"},
		"an auth mount that goes up": {func(cfg *pki.VaultConfig) { cfg.KubernetesMount = "../sys" }, "not a mount path"},
		"an auth mount with a query": {func(cfg *pki.VaultConfig) { cfg.KubernetesMount = "kubernetes?x=1" }, "not a mount path"},
		"no service account token file": {func(cfg *pki.VaultConfig) { cfg.ServiceAccountTokenFile = "" },
			"needs the file of the service account token"},
		"token auth without a token": {func(cfg *pki.VaultConfig) { cfg.AuthMethod = pki.VaultAuthToken }, "needs a token"},
		"a token with a line end": {func(cfg *pki.VaultConfig) {
			cfg.AuthMethod, cfg.Token = pki.VaultAuthToken, "the-token\n"
		}, "needs a token, without white space"},
		"a CA certificate file that is not there": {func(cfg *pki.VaultConfig) { cfg.CACertFile = filepath.Join(t.TempDir(), "missing.pem") },
			"reading the CA certificate file"},
		"a CA certificate file without a certificate": {func(cfg *pki.VaultConfig) { cfg.CACertFile = writeFile(t, "ca.pem", "no certificate") },
			"holds no certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := vaultConfig(t, vault)
			tc.change(&cfg)
			client, err := pki.NewVaultClient(cfg)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, client)
			assert.NotContains(t, err.Error(), "the-token")
			assert.NotContains(t, err.Error(), "password")
		})
	}
}

// The library of Vault reads the environment of its command line, whatever the client is
// given: what it cannot read is an error that names it, and not a client that is
// configured in another way than its configuration says.
func TestNewVaultClientWithAnEnvironmentThatCannotBeRead(t *testing.T) {
	vault := pkitest.NewVault(t)
	for name, value := range map[string]string{
		"VAULT_CLIENT_TIMEOUT": "soon",
		"VAULT_SKIP_VERIFY":    "maybe",
		"VAULT_CACERT":         filepath.Join(t.TempDir(), "missing.pem"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			client, err := pki.NewVaultClient(vaultConfig(t, vault))
			require.Error(t, err)
			assert.ErrorContains(t, err, "vault: creating the client")
			assert.Nil(t, client)
		})
	}
	assert.Empty(t, vault.Requests())
}

func TestVaultClientKubernetesLogin(t *testing.T) {
	ctx := context.Background()

	t.Run("logs in when a key is first used, once", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		keys := newVaultKeys(t, vaultConfig(t, vault))

		_, err := keys.CreateSigningKey(ctx, "k1")
		require.NoError(t, err)
		_, err = keys.CreateSigningKey(ctx, "k2")
		require.NoError(t, err)

		logins := vault.RequestsTo("auth/kubernetes/login")
		require.Len(t, logins, 1)
		assert.Equal(t, http.MethodPut, logins[0].Method)
		assert.Equal(t, map[string]any{"role": pkitest.VaultRole, "jwt": pkitest.VaultServiceAccountToken}, logins[0].Body,
			"the token of the service account without the line end of its file")
		assert.Empty(t, logins[0].Token)
		assert.Empty(t, logins[0].Namespace)
		assert.Equal(t, 1, vault.Logins())

		// everything after the login is asked with its token
		requests := vault.Requests()
		require.Greater(t, len(requests), 2)
		assert.Equal(t, "auth/kubernetes/login", requests[0].Path)
		for _, request := range requests[1:] {
			assert.Equal(t, "token-of-login-1", request.Token, request.Path)
		}
	})

	t.Run("several callers at the same time log in once", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.AddKey(t, pkitest.VaultTransitMount, "k1", "ecdsa-p256", false)
		keys := newVaultKeys(t, vaultConfig(t, vault))

		const callers = 12
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = keys.Signer(ctx, "vault-transit://transit/k1?version=1")
			}()
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		assert.Equal(t, 1, vault.Logins())
		assert.Len(t, vault.RequestsTo("auth/kubernetes/login"), 1)
	})

	t.Run("the auth method at another mount", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if r.Path != "auth/clusters/station-eu/login" {
				return false
			}
			pkitest.VaultJSON(w, map[string]any{"auth": map[string]any{
				"client_token": pkitest.VaultRootToken, "lease_duration": 3600, "renewable": true,
			}})
			return true
		})
		cfg := vaultConfig(t, vault)
		cfg.KubernetesMount = "clusters/station-eu"
		_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
		require.NoError(t, err)

		logins := vault.RequestsTo("auth/clusters/station-eu/login")
		require.Len(t, logins, 1)
		assert.Equal(t, pkitest.VaultRole, logins[0].Body["role"])
		assert.Empty(t, vault.RequestsTo("auth/kubernetes/login"))
		assert.Equal(t, pkitest.VaultRootToken, vault.RequestsTo("transit/keys/k1")[0].Token)
	})

	t.Run("the namespace of every request", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := vaultConfig(t, vault)
		cfg.Namespace = "charging/station-pki"
		_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
		require.NoError(t, err)

		requests := vault.Requests()
		require.NotEmpty(t, requests)
		for _, request := range requests {
			assert.Equal(t, "charging/station-pki", request.Namespace, request.Path)
		}
	})

	t.Run("the environment of the command line of Vault is not used", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		t.Setenv("VAULT_ADDR", "http://127.0.0.1:1")
		t.Setenv("VAULT_TOKEN", "token-of-the-environment")
		t.Setenv("VAULT_NAMESPACE", "namespace-of-the-environment")
		t.Setenv("VAULT_MAX_RETRIES", "5")
		_, err := newVaultKeys(t, vaultConfig(t, vault)).CreateSigningKey(ctx, "k1")
		require.NoError(t, err)

		requests := vault.Requests()
		require.NotEmpty(t, requests)
		for _, request := range requests {
			assert.NotEqual(t, "token-of-the-environment", request.Token, request.Path)
			assert.Empty(t, request.Namespace, request.Path)
		}
		assert.Equal(t, 1, vault.Logins())
	})

	t.Run("a role that Vault does not know", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := vaultConfig(t, vault)
		cfg.KubernetesRole = "another-role"
		keyRef, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorContains(t, err, "logging in: Vault answered 403")
		assert.Empty(t, keyRef)
		assertNoSecrets(t, vault, err, "k1", "another-role")
		assert.Empty(t, vault.KeyNames(pkitest.VaultTransitMount), "nothing is asked without a login")
	})

	t.Run("an auth method that is not mounted", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := vaultConfig(t, vault)
		cfg.KubernetesMount = "not-mounted"
		_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.NotErrorIs(t, err, pki.ErrKeyNotFound)
		assertNoSecrets(t, vault, err, "k1", "not-mounted")
	})

	t.Run("no token of the service account", func(t *testing.T) {
		for name, file := range map[string]string{
			"no file":       filepath.Join(t.TempDir(), "missing"),
			"an empty file": writeFile(t, "token", " \n"),
		} {
			t.Run(name, func(t *testing.T) {
				vault := pkitest.NewVault(t)
				cfg := vaultConfig(t, vault)
				cfg.ServiceAccountTokenFile = file
				_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
				require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
				assert.ErrorContains(t, err, "the token of the service account cannot be read")
				assert.NotContains(t, err.Error(), file, "the error does not say where the token is")
				assert.Empty(t, vault.Requests(), "nothing is asked of Vault")
			})
		}
	})

	t.Run("a login that failed is not tried again at once", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if r.Path != "auth/kubernetes/login" {
				return false
			}
			pkitest.VaultErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
			return true
		})
		keys := newVaultKeys(t, vaultConfig(t, vault))

		for range 5 {
			_, err := keys.CreateSigningKey(ctx, "k1")
			require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
			assert.ErrorContains(t, err, "logging in: Vault answered 503")
			assertNoSecrets(t, vault, err, "k1", "sealed")
		}
		assert.Len(t, vault.RequestsTo("auth/kubernetes/login"), 1, "the calls of the next seconds fail with the error of the login")
	})

	t.Run("a call that its caller gave up is not held against the next", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		keys := newVaultKeys(t, vaultConfig(t, vault))

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := keys.CreateSigningKey(cancelled, "k1")
		require.Error(t, err)
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorIs(t, err, context.Canceled)

		keyRef, err := keys.CreateSigningKey(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://transit/k1?version=1", keyRef)
	})

	t.Run("a token that Vault refuses right after the login is kept", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		keys := newVaultKeys(t, vaultConfig(t, vault))
		_, err := keys.CreateSigningKey(ctx, "k1")
		require.NoError(t, err)

		// a permission that the manager lacks is not gained by logging in again
		vault.RevokeTokens()
		for range 3 {
			_, err = keys.CreateSigningKey(ctx, "k2")
			require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
			assert.ErrorContains(t, err, "Vault answered 403")
			assertNoSecrets(t, vault, err, "k2")
		}
		assert.Len(t, vault.RequestsTo("auth/kubernetes/login"), 1)
	})
}

func TestVaultClientTLS(t *testing.T) {
	ctx := context.Background()
	vault := pkitest.NewTLSVault(t)
	require.True(t, strings.HasPrefix(vault.URL, "https://"))

	t.Run("with the CA certificate of Vault", func(t *testing.T) {
		keyRef, err := newVaultKeys(t, vaultConfig(t, vault)).CreateSigningKey(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://transit/k1?version=1", keyRef)
	})

	// the environment of the command line of Vault does not say whom the manager trusts
	for name, env := range map[string][2]string{
		"VAULT_SKIP_VERIFY does not switch the check off":  {"VAULT_SKIP_VERIFY", "true"},
		"VAULT_CACERT is not the CA certificate of Vault":  {"VAULT_CACERT", writeFile(t, "env-ca.pem", vault.CACertPem)},
		"VAULT_CACERT_BYTES is not the certificate either": {"VAULT_CACERT_BYTES", vault.CACertPem},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(env[0], env[1])
			cfg := vaultConfig(t, vault)
			cfg.CACertFile = ""
			before := len(vault.Requests())
			_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k3")
			require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
			assert.ErrorContains(t, err, "Vault cannot be reached")
			assert.Len(t, vault.Requests(), before)
		})
	}

	t.Run("a certificate of Vault that is not trusted", func(t *testing.T) {
		cfg := vaultConfig(t, vault)
		cfg.CACertFile = ""
		before := len(vault.Requests())
		_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k2")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorContains(t, err, "Vault cannot be reached")
		assertNoSecrets(t, vault, err, "k2")
		assert.Len(t, vault.Requests(), before, "nothing is sent to a Vault that is not trusted")
	})
}

func TestVaultClientTokenAuth(t *testing.T) {
	ctx := context.Background()
	vault := pkitest.NewVault(t)
	cfg := pki.VaultConfig{Address: vault.URL, AuthMethod: pki.VaultAuthToken, Token: pkitest.VaultRootToken}

	t.Run("asks with the token and does not log in", func(t *testing.T) {
		// the settings of the other auth method are not looked at
		t.Setenv("VAULT_TOKEN", "token-of-the-environment")
		keyRef, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://transit/k1?version=1", keyRef)

		requests := vault.Requests()
		require.NotEmpty(t, requests)
		for _, request := range requests {
			assert.Equal(t, pkitest.VaultRootToken, request.Token, request.Path)
			assert.NotContains(t, request.Path, "login")
		}
		assert.Zero(t, vault.Logins())
	})

	t.Run("a token that Vault refuses", func(t *testing.T) {
		refused := cfg
		refused.Token = "not-a-token-of-the-fake"
		_, err := newVaultKeys(t, refused).CreateSigningKey(ctx, "k2")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorContains(t, err, "Vault answered 403")
		assertNoSecrets(t, vault, err, "k2", "not-a-token-of-the-fake")
	})

	t.Run("there is nothing to keep alive", func(t *testing.T) {
		client, err := pki.NewVaultClient(cfg)
		require.NoError(t, err)
		before := len(vault.Requests())

		done := make(chan struct{})
		go func() {
			defer close(done)
			client.Run(ctx)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return")
		}
		assert.Len(t, vault.Requests(), before)
	})
}

func TestVaultClientUnreachable(t *testing.T) {
	ctx := context.Background()

	t.Run("nothing listens at the address", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := vaultConfig(t, vault)
		// a port of this host that nothing listens on
		cfg.Address = "http://127.0.0.1:1"
		started := time.Now()
		_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorContains(t, err, "Vault cannot be reached")
		assert.NotContains(t, err.Error(), "127.0.0.1")
		assert.Less(t, time.Since(started), 5*time.Second)
	})

	t.Run("a Vault that does not answer in time", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		release := make(chan struct{})
		// before the fake is closed, which waits for its requests
		t.Cleanup(func() { close(release) })
		vault.Intercept(func(http.ResponseWriter, pkitest.VaultRequest) bool {
			<-release
			return false
		})
		cfg := vaultConfig(t, vault)
		cfg.RequestTimeout = 200 * time.Millisecond

		started := time.Now()
		_, err := newVaultKeys(t, cfg).CreateSigningKey(ctx, "k1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorContains(t, err, "Vault did not answer in time")
		assertNoSecrets(t, vault, err, "k1")
		assert.Less(t, time.Since(started), 3*time.Second, "bounded by the request timeout")
		assert.Len(t, vault.Requests(), 1, "sent once")
	})
}

func TestVaultClientReadKVv2(t *testing.T) {
	ctx := context.Background()
	const value = "the-value-of-the-secret"
	vault := pkitest.NewVault(t)
	vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": value, "count": 3})
	vault.SetSecret("secret", "maeve/deleted", nil)
	vault.SetSecret("team/kv", "one", map[string]any{"k": "v"})
	client, err := pki.NewVaultClient(vaultConfig(t, vault))
	require.NoError(t, err)

	t.Run("returns the keys of the current version", func(t *testing.T) {
		secret, err := client.ReadKVv2(ctx, "secret", "maeve/files")
		require.NoError(t, err)
		assert.Equal(t, value, secret["signing_key"])
		assert.Len(t, secret, 2, "the metadata of the version is not part of the secret")

		requests := vault.RequestsTo("secret/data/maeve/files")
		require.Len(t, requests, 1)
		assert.Equal(t, http.MethodGet, requests[0].Method)
		assert.NotEmpty(t, requests[0].Token)
		assert.Equal(t, 1, vault.Logins())
	})

	t.Run("a mount of more than one segment", func(t *testing.T) {
		secret, err := client.ReadKVv2(ctx, "team/kv", "one")
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"k": "v"}, secret)
		assert.Equal(t, 1, vault.Logins(), "the login of the client is used again")
	})

	t.Run("a secret that is not there, and one that was deleted, is nil", func(t *testing.T) {
		for _, path := range []string{"maeve/none", "maeve/deleted"} {
			secret, err := client.ReadKVv2(ctx, "secret", path)
			require.NoError(t, err, path)
			assert.Nil(t, secret, path)
		}
	})

	t.Run("a mount or a path that is none is refused before anything is sent", func(t *testing.T) {
		before := len(vault.Requests())
		for _, c := range [][2]string{
			{"", "maeve/files"}, {"secret", ""}, {"../sys", "maeve"}, {"secret", "../../sys/seal"},
			{"secret", "maeve/files?version=1"}, {"secret", "/maeve"}, {"secret", "maeve/"}, {"secret", "a b"},
			{"secret", strings.Repeat("a", pki.MaxVaultSecretPathLength+1)},
		} {
			_, err := client.ReadKVv2(ctx, c[0], c[1])
			require.Error(t, err, "%q %q", c[0], c[1])
		}
		assert.Len(t, vault.Requests(), before)
	})

	t.Run("a refusal of Vault names neither the secret nor its value", func(t *testing.T) {
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if !strings.HasPrefix(r.Path, "secret/data/") {
				return false
			}
			pkitest.VaultErrors(w, http.StatusForbidden, "permission denied")
			return true
		})
		t.Cleanup(func() { vault.Intercept(nil) })
		_, err := client.ReadKVv2(ctx, "secret", "maeve/files")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorContains(t, err, "Vault answered 403")
		assertNoSecrets(t, vault, err, value, "maeve/files", "signing_key")
	})
}
