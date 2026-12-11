// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	clone "github.com/huandu/go-clone/generic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
)

// newPKIConfig returns the default configuration with the TOML text loaded over it, as
// the manager has it outside development (ENVIRONMENT is not "dev").
func newPKIConfig(t *testing.T, toml string) *config.BaseConfig {
	t.Helper()
	t.Setenv("ENVIRONMENT", "production")
	cfg := clone.Clone(&config.DefaultConfig)
	require.NoError(t, cfg.Load(strings.NewReader(toml)))
	return cfg
}

// serviceAccountToken writes the token of the service account that the fake Vault knows
// to a file and returns its path.
func serviceAccountToken(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(file, []byte(pkitest.VaultServiceAccountToken), 0o600))
	return file
}

// vaultSection returns a [vault] section for the fake Vault, with the defaults of the
// manager for everything but where Vault and the token of the service account are.
func vaultSection(t *testing.T, vault *pkitest.Vault) string {
	t.Helper()
	return "[vault]\naddress = " + strconv.Quote(vault.URL) + "\nservice_account_token_file = " + strconv.Quote(serviceAccountToken(t)) + "\n"
}

// requireSignsWith checks that the key manager signs with the key of the reference.
func requireSignsWith(t *testing.T, keys *pki.MultiKeyManager, keyRef string) {
	t.Helper()
	signer, err := keys.Signer(context.Background(), keyRef)
	require.NoError(t, err)
	digest := sha256.Sum256([]byte("to be signed"))
	signature, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	require.NoError(t, err)
	public, ok := signer.Public().(*ecdsa.PublicKey)
	require.True(t, ok)
	assert.True(t, ecdsa.VerifyASN1(public, digest[:], signature))
}

func TestPKIDefaults(t *testing.T) {
	assert.Equal(t, config.VaultConfig{
		Address:                 "",
		AuthMethod:              "kubernetes",
		KubernetesRole:          "maeve-manager",
		KubernetesMount:         "kubernetes",
		ServiceAccountTokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token",
		TokenEnv:                "VAULT_TOKEN",
		RequestTimeout:          "5s",
	}, config.DefaultConfig.Vault)
	assert.Equal(t, config.PKIConfig{
		KeyBackend:           "vault-transit",
		TransitMount:         "transit",
		TransitKeyType:       "ecdsa-p256",
		FileKeyDir:           "",
		TenantKeyPrefix:      "station-tenant-",
		IntermediateValidity: "43800h",
		RotateBefore:         "4380h",
		AutoProvision:        true,
		CAOrganization:       "",
	}, config.DefaultConfig.PKI)
}

// Nothing changes for a deployment that has neither [vault] nor [pki]: no connection to
// Vault, and a key manager that tells its callers that there is no key backend.
func TestConfigurePKIWithoutVault(t *testing.T) {
	ctx := context.Background()

	check := func(t *testing.T, settings *config.PKI) {
		t.Helper()
		require.NotNil(t, settings)
		assert.Nil(t, settings.Vault, "no connection to Vault")
		require.NotNil(t, settings.Keys)
		assert.Nil(t, settings.Keys.Create, "nothing creates keys")
		assert.Len(t, settings.Keys.Resolvers, 1)
		assert.Contains(t, settings.Keys.Resolvers, pki.SchemeGCPSecret)

		keyRef, err := settings.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.ErrorContains(t, err, "no key backend is configured that creates signing keys")
		assert.Empty(t, keyRef)
		for _, ref := range []string{"vault-transit://transit/station-issuing-g1?version=1", "file:///keys/station-issuing-g1.pem"} {
			signer, err := settings.Keys.Signer(ctx, ref)
			require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable, ref)
			assert.Nil(t, signer)
		}

		assert.Equal(t, "station-tenant-", settings.TenantKeyPrefix)
		assert.Equal(t, 5*365*24*time.Hour, settings.IntermediateValidity)
		assert.Equal(t, 4380*time.Hour, settings.RotateBefore)
		assert.True(t, settings.AutoProvision)
		assert.Empty(t, settings.CAOrganization)
	}

	t.Run("the key management alone", func(t *testing.T) {
		settings, err := config.ConfigurePKI(newPKIConfig(t, ""))
		require.NoError(t, err)
		check(t, settings)
	})

	t.Run("the manager", func(t *testing.T) {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		check(t, settings.PKI)
	})

	t.Run("the environment of the command line of Vault does not configure one", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		t.Setenv("VAULT_ADDR", vault.URL)
		t.Setenv("VAULT_TOKEN", pkitest.VaultRootToken)
		settings, err := config.ConfigurePKI(newPKIConfig(t, ""))
		require.NoError(t, err)
		check(t, settings)
		assert.Empty(t, vault.Requests())
	})

	t.Run("the settings of [pki] that need no key backend", func(t *testing.T) {
		settings, err := config.ConfigurePKI(newPKIConfig(t, `[pki]
tenant_key_prefix = "eu_station.tenant-"
intermediate_validity = "8760h"
rotate_before = "720h"
auto_provision = false
`))
		require.NoError(t, err)
		assert.Nil(t, settings.Vault)
		assert.Nil(t, settings.Keys.Create)
		assert.Equal(t, "eu_station.tenant-", settings.TenantKeyPrefix)
		assert.Equal(t, 365*24*time.Hour, settings.IntermediateValidity)
		assert.Equal(t, 30*24*time.Hour, settings.RotateBefore)
		assert.False(t, settings.AutoProvision)
	})
}

func TestConfigurePKIWithVault(t *testing.T) {
	ctx := context.Background()

	t.Run("the keys are created and used in Vault, after a login as the service account", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		settings, err := config.ConfigurePKI(newPKIConfig(t, vaultSection(t, vault)))
		require.NoError(t, err)
		require.NotNil(t, settings.Vault)
		assert.Empty(t, vault.Requests(), "nothing is asked of Vault when the manager is put together")

		assert.NotNil(t, settings.Keys.Create)
		assert.Len(t, settings.Keys.Resolvers, 2)
		assert.Contains(t, settings.Keys.Resolvers, pki.SchemeVaultTransit)
		assert.Contains(t, settings.Keys.Resolvers, pki.SchemeGCPSecret)

		keyRef, err := settings.Keys.CreateSigningKey(ctx, settings.TenantKeyPrefix+"a-g1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://transit/station-tenant-a-g1?version=1", keyRef)
		requireSignsWith(t, settings.Keys, keyRef)

		// with the defaults of [vault]: the role and the mount of the auth method
		logins := vault.RequestsTo("auth/kubernetes/login")
		require.Len(t, logins, 1)
		assert.Equal(t, "maeve-manager", logins[0].Body["role"])
		assert.Equal(t, pkitest.VaultServiceAccountToken, logins[0].Body["jwt"])
		// and of [pki]: a P-256 key in the mount "transit" that cannot be exported
		creates := vault.RequestsTo("transit/keys/station-tenant-a-g1")
		require.NotEmpty(t, creates)
		assert.Equal(t, map[string]any{"type": "ecdsa-p256", "exportable": false, "allow_plaintext_backup": false}, creates[0].Body)

		// a key file is no key of this manager
		signer, err := settings.Keys.Signer(ctx, "file:///keys/station-issuing-g1.pem")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Nil(t, signer)
	})

	t.Run("the manager", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(vaultSection(t, vault))))

		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		require.NotNil(t, settings.PKI)
		require.NotNil(t, settings.PKI.Vault)
		assert.Empty(t, vault.Requests(), "nothing is asked of Vault when the manager is put together")

		keyRef, err := settings.PKI.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		requireSignsWith(t, settings.PKI.Keys, keyRef)
	})

	t.Run("every setting", func(t *testing.T) {
		vault := pkitest.NewTLSVault(t)
		vault.AddTransitMount("engines/transit-eu")
		caFile := filepath.Join(t.TempDir(), "vault-ca.pem")
		require.NoError(t, os.WriteFile(caFile, []byte(vault.CACertPem), 0o600))
		// a login at another mount, which the fake does not have: it is answered here
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if r.Path != "auth/clusters/eu/login" || r.Body["role"] != "station-manager" || r.Body["jwt"] != pkitest.VaultServiceAccountToken {
				return false
			}
			pkitest.VaultJSON(w, map[string]any{"auth": map[string]any{"client_token": pkitest.VaultRootToken, "lease_duration": 3600, "renewable": true}})
			return true
		})

		settings, err := config.ConfigurePKI(newPKIConfig(t, `[vault]
address = `+strconv.Quote(vault.URL)+`
ca_cert_file = `+strconv.Quote(caFile)+`
namespace = "charging"
auth_method = "kubernetes"
kubernetes_role = "station-manager"
kubernetes_mount = "clusters/eu"
service_account_token_file = `+strconv.Quote(serviceAccountToken(t))+`
request_timeout = "3s"

[pki]
key_backend = "vault-transit"
transit_mount = "engines/transit-eu"
transit_key_type = "ecdsa-p384"
tenant_key_prefix = "eu-station-tenant-"
`))
		require.NoError(t, err)

		keyRef, err := settings.Keys.CreateSigningKey(ctx, settings.TenantKeyPrefix+"a-g1")
		require.NoError(t, err)
		assert.Equal(t, "vault-transit://engines/transit-eu/eu-station-tenant-a-g1?version=1", keyRef)
		_, err = settings.Keys.Signer(ctx, keyRef)
		require.NoError(t, err)

		require.Len(t, vault.RequestsTo("auth/clusters/eu/login"), 1)
		creates := vault.RequestsTo("engines/transit-eu/keys/eu-station-tenant-a-g1")
		require.NotEmpty(t, creates)
		assert.Equal(t, "ecdsa-p384", creates[0].Body["type"])
		for _, request := range vault.Requests() {
			assert.Equal(t, "charging", request.Namespace, request.Path)
		}
	})

	// the manager serves its charge stations whether Vault can be reached or not
	t.Run("a Vault that cannot be reached does not stop the manager", func(t *testing.T) {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(`[vault]
address = "http://127.0.0.1:1"
request_timeout = "1s"
service_account_token_file = `+strconv.Quote(serviceAccountToken(t))+"\n")))

		started := time.Now()
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		require.NotNil(t, settings.PKI.Vault)
		assert.Less(t, time.Since(started), 10*time.Second)

		// who needs a key is told
		keyRef, err := settings.PKI.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, keyRef)
		assert.NotContains(t, err.Error(), "127.0.0.1")
	})

	t.Run("a service account token that is not there does not stop the manager", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		settings, err := config.ConfigurePKI(newPKIConfig(t, "[vault]\naddress = "+strconv.Quote(vault.URL)+"\n"))
		require.NoError(t, err, "the manager does not run in Kubernetes here")
		_, err = settings.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Empty(t, vault.Requests())
	})

	for name, tc := range map[string]struct {
		toml string
		want string
	}{
		"no role": {"kubernetes_role = \"\"\n", "vault: the kubernetes auth method needs a role"},
		"an auth mount that is a path out of auth": {"kubernetes_mount = \"../sys\"\n", "not a mount path"},
		"no service account token file":            {"service_account_token_file = \"\"\n", "needs the file of the service account token"},
		"a CA certificate file that is not there":  {"ca_cert_file = \"/nonexistent/vault-ca.pem\"\n", "vault: reading the CA certificate file"},
		"a Transit mount that is a path out of it": {"[pki]\ntransit_mount = \"transit/../sys\"\n", "pki transit_mount and transit_key_type: vault transit: the mount is not a mount path"},
		"no Transit mount":                         {"[pki]\ntransit_mount = \"\"\n", "the mount is not a mount path"},
	} {
		t.Run(name, func(t *testing.T) {
			vault := pkitest.NewVault(t)
			settings, err := config.ConfigurePKI(newPKIConfig(t, "[vault]\naddress = "+strconv.Quote(vault.URL)+"\n"+tc.toml))
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, settings)
			assert.Empty(t, vault.Requests())
		})
	}
}

func TestConfigureVaultSettings(t *testing.T) {
	// refused whether the manager uses Vault or not
	for name, tc := range map[string]struct {
		toml string
		want string
	}{
		"another auth method":            {"[vault]\nauth_method = \"approle\"\n", "unknown vault auth_method: approle"},
		"no auth method":                 {"[vault]\nauth_method = \"\"\n", "unknown vault auth_method: "},
		"a request timeout that is none": {"[vault]\nrequest_timeout = \"soon\"\n", "failed to parse vault request_timeout"},
		"no request timeout":             {"[vault]\nrequest_timeout = \"\"\n", "failed to parse vault request_timeout"},
		"a request timeout of zero":      {"[vault]\nrequest_timeout = \"0s\"\n", "vault request_timeout must be positive: 0s"},
		"a negative request timeout":     {"[vault]\nrequest_timeout = \"-5s\"\n", "vault request_timeout must be positive: -5s"},
		"an address that is no URL":      {"[vault]\naddress = \"vault.vault.svc:8200\"\n", "vault: the address must be an http or https URL"},
		"an address with credentials":    {"[vault]\naddress = \"https://manager:s3cret@vault.vault.svc:8200\"\n", "without credentials"},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := config.ConfigurePKI(newPKIConfig(t, tc.toml))
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, settings)
			assert.NotContains(t, err.Error(), "s3cret")
		})
	}

	// and by the check of the configuration, before anything of the manager is made
	for name, tc := range map[string]struct {
		toml string
		want string
	}{
		"another auth method":          {"[vault]\nauth_method = \"approle\"\n", "AuthMethod"},
		"an address that is no URL":    {"[vault]\naddress = \"vault.vault.svc:8200\"\n", "Address"},
		"an address of another scheme": {"[vault]\naddress = \"unix:///run/vault.sock\"\n", "Address"},
		"another key backend":          {"[pki]\nkey_backend = \"hsm\"\n", "KeyBackend"},
		"an RSA key type":              {"[pki]\ntransit_key_type = \"rsa-2048\"\n", "TransitKeyType"},
	} {
		t.Run("the manager: "+name, func(t *testing.T) {
			cfg := newTestConfig(t)
			cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
			require.NoError(t, cfg.Load(strings.NewReader(tc.toml)))
			settings, err := config.Configure(context.TODO(), cfg)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, settings)
		})
	}
}

// A token of the environment is for development: whoever configures the manager has it,
// and it is not renewed.
func TestConfigureVaultTokenAuth(t *testing.T) {
	ctx := context.Background()
	tokenSection := func(vault *pkitest.Vault) string {
		return "[vault]\naddress = " + strconv.Quote(vault.URL) + "\nauth_method = \"token\"\n"
	}

	t.Run("refused outside development", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		for _, environment := range []string{"", "production", "staging", "DEV", "development"} {
			cfg := newPKIConfig(t, tokenSection(vault))
			t.Setenv("ENVIRONMENT", environment)
			t.Setenv("VAULT_TOKEN", pkitest.VaultRootToken)
			settings, err := config.ConfigurePKI(cfg)
			require.Error(t, err, environment)
			assert.ErrorContains(t, err, `vault auth_method "token" needs the ENVIRONMENT environment variable to be "dev"`)
			assert.Nil(t, settings)
			assert.NotContains(t, err.Error(), pkitest.VaultRootToken)
		}
		assert.Empty(t, vault.Requests())
	})

	t.Run("refused outside development also without a Vault", func(t *testing.T) {
		settings, err := config.ConfigurePKI(newPKIConfig(t, "[vault]\nauth_method = \"token\"\n"))
		require.Error(t, err)
		assert.ErrorContains(t, err, `needs the ENVIRONMENT environment variable to be "dev"`)
		assert.Nil(t, settings)
	})

	t.Run("the manager outside development", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		// the callers of the API are authenticated as outside development
		cfg.Api.Auth.Mode = "jwt"
		cfg.Api.Auth.JWKSURL = "https://platform.example.com/.well-known/jwks.json"
		require.NoError(t, cfg.Load(strings.NewReader(tokenSection(vault))))
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("VAULT_TOKEN", pkitest.VaultRootToken)

		settings, err := config.Configure(context.TODO(), cfg)
		require.Error(t, err)
		assert.ErrorContains(t, err, `vault auth_method "token" needs the ENVIRONMENT environment variable to be "dev"`)
		assert.Nil(t, settings)
	})

	t.Run("in development, with the token of the environment", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := newPKIConfig(t, tokenSection(vault))
		t.Setenv("ENVIRONMENT", "dev")
		t.Setenv("VAULT_TOKEN", pkitest.VaultRootToken)

		settings, err := config.ConfigurePKI(cfg)
		require.NoError(t, err)
		require.NotNil(t, settings.Vault)
		keyRef, err := settings.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		requireSignsWith(t, settings.Keys, keyRef)

		requests := vault.Requests()
		require.NotEmpty(t, requests)
		for _, request := range requests {
			assert.Equal(t, pkitest.VaultRootToken, request.Token, request.Path)
		}
		assert.Zero(t, vault.Logins())
	})

	t.Run("in development, with the token of another variable", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		cfg := newPKIConfig(t, tokenSection(vault)+"token_env = \"STATION_VAULT_TOKEN\"\n")
		t.Setenv("ENVIRONMENT", "dev")
		t.Setenv("VAULT_TOKEN", "not-the-token")
		t.Setenv("STATION_VAULT_TOKEN", pkitest.VaultRootToken)

		settings, err := config.ConfigurePKI(cfg)
		require.NoError(t, err)
		_, err = settings.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.Equal(t, pkitest.VaultRootToken, vault.Requests()[0].Token)
	})

	for name, tc := range map[string]struct {
		toml  string
		token string
		want  string
	}{
		"no token in the environment": {"", "", `vault auth_method "token": the environment variable VAULT_TOKEN is not set`},
		"no variable":                 {"token_env = \"\"\n", pkitest.VaultRootToken, `vault auth_method "token" needs token_env`},
		"a token with a line end":     {"", "hvs.the-token\n", "needs a token, without white space"},
	} {
		t.Run("in development: "+name, func(t *testing.T) {
			vault := pkitest.NewVault(t)
			cfg := newPKIConfig(t, tokenSection(vault)+tc.toml)
			t.Setenv("ENVIRONMENT", "dev")
			t.Setenv("VAULT_TOKEN", tc.token)

			settings, err := config.ConfigurePKI(cfg)
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, settings)
			assert.NotContains(t, err.Error(), "hvs.the-token", "the error does not repeat the token")
		})
	}
}

// Key files are for development: who can read the files has the keys of the CAs.
func TestConfigurePKIFileKeys(t *testing.T) {
	ctx := context.Background()
	fileSection := func(dir string) string {
		return "[pki]\nkey_backend = \"file\"\nfile_key_dir = " + strconv.Quote(dir) + "\n"
	}

	t.Run("refused outside development", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "keys")
		for _, environment := range []string{"", "production", "DEV"} {
			cfg := newPKIConfig(t, fileSection(dir))
			t.Setenv("ENVIRONMENT", environment)
			settings, err := config.ConfigurePKI(cfg)
			require.Error(t, err, environment)
			assert.ErrorContains(t, err, `pki key_backend "file" needs the ENVIRONMENT environment variable to be "dev"`)
			assert.Nil(t, settings)
		}
		_, err := os.Stat(dir)
		assert.ErrorIs(t, err, os.ErrNotExist, "nothing is created")
	})

	t.Run("in development the keys are files", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "keys")
		cfg := newPKIConfig(t, fileSection(dir))
		t.Setenv("ENVIRONMENT", "dev")

		settings, err := config.ConfigurePKI(cfg)
		require.NoError(t, err)
		assert.Nil(t, settings.Vault)
		assert.NotNil(t, settings.Keys.Create)
		assert.Len(t, settings.Keys.Resolvers, 2)
		assert.Contains(t, settings.Keys.Resolvers, pki.SchemeFile)
		assert.Contains(t, settings.Keys.Resolvers, pki.SchemeGCPSecret)
		_, err = os.Stat(dir)
		assert.ErrorIs(t, err, os.ErrNotExist, "the directory is created with the first key")

		keyRef, err := settings.Keys.CreateSigningKey(ctx, settings.TenantKeyPrefix+"a-g1")
		require.NoError(t, err)
		assert.Equal(t, "file://"+filepath.ToSlash(filepath.Join(dir, "station-tenant-a-g1.pem")), keyRef)
		requireSignsWith(t, settings.Keys, keyRef)
		info, err := os.Stat(filepath.Join(dir, "station-tenant-a-g1.pem"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		// there is no Vault
		signer, err := settings.Keys.Signer(ctx, "vault-transit://transit/station-issuing-g1?version=1")
		require.ErrorIs(t, err, pki.ErrKeyBackendUnavailable)
		assert.Nil(t, signer)
	})

	t.Run("the manager in development", func(t *testing.T) {
		dir := t.TempDir()
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(fileSection(dir))))

		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		keyRef, err := settings.PKI.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		requireSignsWith(t, settings.PKI.Keys, keyRef)
	})

	t.Run("a relative directory", func(t *testing.T) {
		parent := t.TempDir()
		t.Chdir(parent)
		cfg := newPKIConfig(t, fileSection("dev-keys"))
		t.Setenv("ENVIRONMENT", "dev")

		settings, err := config.ConfigurePKI(cfg)
		require.NoError(t, err)
		keyRef, err := settings.Keys.CreateSigningKey(ctx, "k1")
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(keyRef, "file:///"), keyRef)
		assert.True(t, strings.HasSuffix(keyRef, "/dev-keys/k1.pem"), keyRef)
		requireSignsWith(t, settings.Keys, keyRef)
	})

	t.Run("without a directory", func(t *testing.T) {
		cfg := newPKIConfig(t, "[pki]\nkey_backend = \"file\"\n")
		t.Setenv("ENVIRONMENT", "dev")
		settings, err := config.ConfigurePKI(cfg)
		require.Error(t, err)
		assert.ErrorContains(t, err, `pki key_backend "file" needs file_key_dir`)
		assert.Nil(t, settings)
	})

	t.Run("with a Vault the keys of Vault are used, and new keys are files", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.AddKey(t, "transit", "station-issuing-g1", "ecdsa-p256", false)
		dir := t.TempDir()
		cfg := newPKIConfig(t, vaultSection(t, vault)+fileSection(dir))
		t.Setenv("ENVIRONMENT", "dev")

		settings, err := config.ConfigurePKI(cfg)
		require.NoError(t, err)
		require.NotNil(t, settings.Vault)
		assert.Len(t, settings.Keys.Resolvers, 3)

		keyRef, err := settings.Keys.CreateSigningKey(ctx, "station-tenant-a-g1")
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(keyRef, "file://"), keyRef)
		assert.Empty(t, vault.Requests(), "the new key is not asked of Vault")
		requireSignsWith(t, settings.Keys, "vault-transit://transit/station-issuing-g1?version=1")
	})

	t.Run("a directory of key files is not used with the keys in Vault", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "keys")
		cfg := newPKIConfig(t, "[pki]\nfile_key_dir = "+strconv.Quote(dir)+"\n")
		t.Setenv("ENVIRONMENT", "dev")
		settings, err := config.ConfigurePKI(cfg)
		require.NoError(t, err)
		assert.Nil(t, settings.Keys.Create)
		assert.NotContains(t, settings.Keys.Resolvers, pki.SchemeFile)
	})
}

func TestConfigurePKISettings(t *testing.T) {
	for name, tc := range map[string]struct {
		toml string
		want string
	}{
		"another key backend": {"key_backend = \"hsm\"\n", "unknown pki key_backend: hsm"},
		"no key backend":      {"key_backend = \"\"\n", "unknown pki key_backend: "},
		"no prefix":           {"tenant_key_prefix = \"\"\n", "pki tenant_key_prefix must not be empty"},
		"a prefix that is too long": {"tenant_key_prefix = \"" + strings.Repeat("p", 65) + "\"\n",
			"pki tenant_key_prefix must have 64 characters at most"},
		"a prefix that is a path":         {"tenant_key_prefix = \"tenants/\"\n", `pki tenant_key_prefix "tenants/" cannot start the name of a key`},
		"a prefix that goes up":           {"tenant_key_prefix = \"../\"\n", "cannot start the name of a key"},
		"a prefix that starts with a -":   {"tenant_key_prefix = \"-tenant-\"\n", "cannot start the name of a key"},
		"a prefix with white space":       {"tenant_key_prefix = \"station tenant \"\n", "cannot start the name of a key"},
		"a validity that is none":         {"intermediate_validity = \"5y\"\n", "failed to parse pki intermediate_validity"},
		"no validity":                     {"intermediate_validity = \"\"\n", "failed to parse pki intermediate_validity"},
		"a validity of zero":              {"intermediate_validity = \"0s\"\n", "pki intermediate_validity must be positive: 0s"},
		"a negative validity":             {"intermediate_validity = \"-1h\"\n", "pki intermediate_validity must be positive: -1h"},
		"a rotation time that is none":    {"rotate_before = \"180d\"\n", "failed to parse pki rotate_before"},
		"a rotation time of zero":         {"rotate_before = \"0s\"\n", "pki rotate_before must be positive: 0s"},
		"a negative rotation time":        {"rotate_before = \"-1h\"\n", "pki rotate_before must be positive: -1h"},
		"a rotation at once":              {"rotate_before = \"43800h\"\n", "pki rotate_before (43800h) must be shorter than intermediate_validity (43800h)"},
		"a rotation before the beginning": {"intermediate_validity = \"720h\"\n", "pki rotate_before (4380h) must be shorter than intermediate_validity (720h)"},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := config.ConfigurePKI(newPKIConfig(t, "[pki]\n"+tc.toml))
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, settings)
		})
	}

	t.Run("the longest prefix", func(t *testing.T) {
		prefix := strings.Repeat("p", 64)
		settings, err := config.ConfigurePKI(newPKIConfig(t, "[pki]\ntenant_key_prefix = \""+prefix+"\"\n"))
		require.NoError(t, err)
		assert.Equal(t, prefix, settings.TenantKeyPrefix)
		// what is left of the name of a key holds the id of a tenant and a generation
		assert.NoError(t, pki.ValidateKeyName(prefix+"0190c1f4-7c2e-7d3a-9f55-3b1c8e5a2d10-g4294967295"))
	})
}

func TestConfigurePKICAOrganization(t *testing.T) {
	settings, err := config.ConfigurePKI(newPKIConfig(t, "[pki]\nca_organization = \"Example Charging GmbH & Co. KG\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "Example Charging GmbH & Co. KG", settings.CAOrganization)

	for name, organization := range map[string]string{
		"too long":             strings.Repeat("x", 65),
		"a control character":  "Example\tCharging",
		"white space around":   " Example Charging",
		"a line break":         "Example\nCharging",
		"white space only":     " ",
		"trailing white space": "Example Charging ",
	} {
		settings, err := config.ConfigurePKI(newPKIConfig(t, "[pki]\nca_organization = "+strconv.Quote(organization)+"\n"))
		require.Error(t, err, name)
		assert.ErrorContains(t, err, "pki ca_organization must be a text of 64 characters at most", name)
		assert.Nil(t, settings, name)
	}
}

// The manager has what creates the CAs of the tenants. Without a key backend that creates
// keys nothing of it runs: no creation in the background and no job.
func TestConfigureTenantCAs(t *testing.T) {
	fileSection := func(t *testing.T) string {
		return "[pki]\nkey_backend = \"file\"\nfile_key_dir = " + strconv.Quote(t.TempDir()) + "\n"
	}
	configure := func(t *testing.T, toml string) *config.Config {
		t.Helper()
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		return settings
	}

	t.Run("without a key backend", func(t *testing.T) {
		settings := configure(t, "")
		require.NotNil(t, settings.PKI.Provisioner)
		assert.Equal(t, pki.CAConfig{
			TenantKeyPrefix:      "station-tenant-",
			IntermediateValidity: 43800 * time.Hour,
			RotateBefore:         4380 * time.Hour,
			DefaultOrgId:         settings.DefaultOrgId,
		}, settings.PKI.Provisioner.Config)
		assert.NotEmpty(t, settings.DefaultOrgId)
		assert.Nil(t, settings.PKI.AutoProvisioner)
		_, ok := settings.PKI.RotateJob()
		assert.False(t, ok)

		// asked all the same, the provisioner says what is missing
		created, err := settings.PKI.Provisioner.RotateDue(context.Background())
		require.NoError(t, err)
		assert.Zero(t, created)
		_, err = settings.PKI.Provisioner.EnsureTenantIntermediate(context.Background(), settings.DefaultOrgId)
		require.ErrorIs(t, err, pki.ErrNoIssuingCA)
	})

	t.Run("with a key backend", func(t *testing.T) {
		settings := configure(t, fileSection(t)+"ca_organization = \"Example Charging\"\nintermediate_validity = \"17520h\"\nrotate_before = \"720h\"\n")
		assert.Equal(t, pki.CAConfig{
			TenantKeyPrefix:      "station-tenant-",
			IntermediateValidity: 17520 * time.Hour,
			RotateBefore:         720 * time.Hour,
			CAOrganization:       "Example Charging",
			DefaultOrgId:         settings.DefaultOrgId,
		}, settings.PKI.Provisioner.Config)
		assert.NotNil(t, settings.PKI.AutoProvisioner)
		job, ok := settings.PKI.RotateJob()
		require.True(t, ok)
		assert.Equal(t, "pki-rotate", job.Name)
		assert.Equal(t, time.Hour, job.Interval)
		// there is no issuing CA yet: the job has nothing to do
		require.NoError(t, job.Run(context.Background()))
	})

	t.Run("with a key backend and without automatic creation", func(t *testing.T) {
		settings := configure(t, fileSection(t)+"auto_provision = false\n")
		assert.Nil(t, settings.PKI.AutoProvisioner)
		// a nil one is asked like every other, and does nothing
		settings.PKI.AutoProvisioner.RequestTenantCA(settings.DefaultOrgId)
		_, ok := settings.PKI.RotateJob()
		assert.True(t, ok, "the CAs that exist are renewed all the same")
	})

	t.Run("where the tenants are provisioned every org must be a tenant", func(t *testing.T) {
		settings := configure(t, multiTenantConfig)
		assert.Empty(t, settings.PKI.Provisioner.Config.DefaultOrgId)
	})

	t.Run("no manager", func(t *testing.T) {
		var none *config.PKI
		_, ok := none.RotateJob()
		assert.False(t, ok)
		keysOnly, err := config.ConfigurePKI(newPKIConfig(t, ""))
		require.NoError(t, err)
		_, ok = keysOnly.RotateJob()
		assert.False(t, ok)
	})
}

// The pki commands work on a database: what they would write to another storage is gone
// when the command ends, or cannot be written at all.
func TestConfigurePKICommandsNeedsPostgres(t *testing.T) {
	cfg := newTestConfig(t)
	commands, err := config.ConfigurePKICommands(context.Background(), cfg)
	require.Error(t, err)
	assert.ErrorContains(t, err, "the pki commands need the postgres storage: the in_memory storage")
	assert.Nil(t, commands)

	cfg.Storage.Type = "firestore"
	cfg.Storage.FirestoreStorage = &config.FirestoreStorageConfig{ProjectId: "test-project-id"}
	commands, err = config.ConfigurePKICommands(context.Background(), cfg)
	require.Error(t, err)
	assert.ErrorContains(t, err, "the firestore storage")
	assert.Nil(t, commands)

	// a configuration that the manager refuses is refused here too
	cfg = newTestConfig(t)
	cfg.Storage.Type = "postgres"
	_, err = config.ConfigurePKICommands(context.Background(), cfg)
	require.Error(t, err)
}

// The pki commands create the CAs of the tenants for the validity of the certificates that
// tenant_local signs, as the manager does, and refuse what the manager refuses.
func TestConfigurePKICommandsRefuseTheValidityOfTenantLocal(t *testing.T) {
	cfg := newTestConfig(t)
	require.NoError(t, cfg.Load(strings.NewReader(`[storage]
type = "postgres"
[storage.postgres]
host = "127.0.0.1"
port = 1
database = "none"
user = "none"
password = "none"
ssl_mode = "disable"
[pki]
key_backend = "file"
file_key_dir = `+strconv.Quote(t.TempDir())+`
intermediate_validity = "8760h"
rotate_before = "720h"
[charge_station_cert_provider]
type = "tenant_local"
`)))
	// the default validity of a year is as long as the CAs
	commands, err := config.ConfigurePKICommands(context.Background(), cfg)
	require.Error(t, err)
	assert.ErrorContains(t, err, "charge_station_cert_provider tenant_local validity (8760h) must be shorter than pki intermediate_validity (8760h0m0s)")
	assert.Nil(t, commands)
}
