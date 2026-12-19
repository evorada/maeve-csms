// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// logged returns what the manager logs from now on, until the test ends.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &out
}

// testExportRetention is how long the file service of these tests keeps an export.
const testExportRetention = 720 * time.Hour

// test values of secrets, which no log line may show
const (
	internalSigningKey      = "files-internal-test-signing-key!"
	internalAccessKeyID     = "files-internal-test-access-key-id"
	internalSecretAccessKey = "files-internal-test-secret-access-key"
)

func secretFile(t *testing.T, value string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(file, []byte(value+"\n"), 0o600))
	return "file:" + file
}

// s3FilesConfig returns a [files] section that is enabled with the S3 backend at the
// endpoint, over plain HTTP.
func s3FilesConfig(t *testing.T, endpoint string) FilesConfig {
	t.Helper()
	cfg := DefaultConfig.Files
	cfg.Enabled = true
	cfg.PublicBaseURL = "https://files.example.com"
	cfg.SigningKey = secretFile(t, internalSigningKey)
	cfg.S3.Endpoint, cfg.S3.UseSSL = endpoint, false
	cfg.S3.PublicEndpoint = "files-s3.example.com"
	cfg.S3.Bucket = "maeve-files"
	cfg.S3.AccessKeyID, cfg.S3.SecretAccessKey = secretFile(t, internalAccessKeyID), secretFile(t, internalSecretAccessKey)
	return cfg
}

func requireNoSecrets(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{internalSigningKey, internalAccessKeyID, internalSecretAccessKey} {
		assert.NotContains(t, text, secret)
		assert.NotContains(t, text, secret[:16])
	}
}

func TestFilesServiceSaysWhatIsOnWithoutItsSecrets(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})

	t.Run("turned off it says nothing, reads nothing and checks nothing", func(t *testing.T) {
		out := logged(t)
		cfg := DefaultConfig.Files
		cfg.Backend, cfg.OperatorURLTTL = "tape", "soon"
		for _, storage := range []string{"postgres", "in_memory", "firestore"} {
			service, err := getFilesService(ctx, &cfg, testExportRetention, storage, engine, nil, nil)
			require.NoError(t, err)
			assert.Nil(t, service)
		}
		assert.Empty(t, out.String())
	})

	t.Run("the memory is no place for files, and the log says so", func(t *testing.T) {
		out := logged(t)
		cfg := DefaultConfig.Files
		cfg.Enabled, cfg.Backend = true, "memory"
		cfg.PublicBaseURL = "http://files.example.com"
		cfg.SigningKey = secretFile(t, internalSigningKey)
		service, err := getFilesService(ctx, &cfg, testExportRetention, "in_memory", engine, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, service)

		text := out.String()
		assert.Contains(t, text, "the file service is on")
		assert.Contains(t, text, `files.backend \"memory\"`)
		assert.Contains(t, text, `storage type \"in_memory\"`)
		assert.Contains(t, text, "announced over plain HTTP (files.public_base_url)")
		assert.Equal(t, 3, strings.Count(text, "level=WARN"))
		requireNoSecrets(t, text)
	})

	t.Run("an S3 object store with https URLs and a storage that keeps its records warn of nothing", func(t *testing.T) {
		out := logged(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		t.Cleanup(server.Close)
		cfg := s3FilesConfig(t, strings.TrimPrefix(server.URL, "http://"))
		service, err := getFilesService(ctx, &cfg, testExportRetention, "postgres", engine, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, service)

		text := out.String()
		assert.Contains(t, text, "the files are kept in an S3 object store")
		assert.Contains(t, text, "bucket=maeve-files")
		assert.Contains(t, text, "the file service is on")
		assert.NotContains(t, text, "level=WARN")
		assert.NotContains(t, text, "level=ERROR")
		requireNoSecrets(t, text)
	})

	t.Run("pre-signed URLs over plain HTTP are said", func(t *testing.T) {
		out := logged(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		t.Cleanup(server.Close)
		cfg := s3FilesConfig(t, strings.TrimPrefix(server.URL, "http://"))
		cfg.S3.PublicUseSSL = false
		_, err := getFilesService(ctx, &cfg, testExportRetention, "postgres", engine, nil, nil)
		require.NoError(t, err)
		assert.Contains(t, out.String(), "files.s3.public_use_ssl is false")
		assert.Equal(t, 1, strings.Count(out.String(), "level=WARN"))
		requireNoSecrets(t, out.String())
	})

	t.Run("what is refused is not repeated in the log", func(t *testing.T) {
		out := logged(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Minio-Error-Code", "InvalidAccessKeyId")
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(server.Close)
		cfg := s3FilesConfig(t, strings.TrimPrefix(server.URL, "http://"))
		service, err := getFilesService(ctx, &cfg, testExportRetention, "postgres", engine, nil, nil)
		require.Error(t, err)
		assert.Nil(t, service)
		requireNoSecrets(t, err.Error())
		requireNoSecrets(t, out.String())

		// a secret that is written into the configuration itself
		cfg.S3.SecretAccessKey = internalSecretAccessKey
		_, err = getFilesService(ctx, &cfg, testExportRetention, "postgres", engine, nil, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, "files.s3.secret_access_key")
		requireNoSecrets(t, err.Error())
		requireNoSecrets(t, out.String())
	})
}

// An object store that does not answer when the manager starts, or that answers that it
// cannot serve now, does not keep the manager, and with it the charge stations, from
// starting: the file service is there, and its calls fail until the object store is back.
func TestFilesServiceStartsWithoutItsObjectStore(t *testing.T) {
	previous := filesBucketCheckTimeout
	filesBucketCheckTimeout = 500 * time.Millisecond
	t.Cleanup(func() { filesBucketCheckTimeout = previous })

	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)

	for name, endpoint := range map[string]string{
		"nothing listens there":                 "127.0.0.1:1",
		"a proxy without its object store, 503": strings.TrimPrefix(unavailable.URL, "http://"),
	} {
		t.Run(name, func(t *testing.T) {
			out := logged(t)
			cfg := s3FilesConfig(t, endpoint)
			engine := inmemory.NewStore(clock.RealClock{})
			started := time.Now()
			service, err := getFilesService(context.Background(), &cfg, testExportRetention, "postgres", engine, nil, nil)
			require.NoError(t, err)
			require.NotNil(t, service)
			assert.Less(t, time.Since(started), 10*time.Second, "the question is bounded")
			made, err := service.Service()
			require.NoError(t, err)
			assert.IsType(t, &files.MinioObjectStore{}, made.Objects)

			text := out.String()
			assert.Contains(t, text, "level=ERROR")
			assert.Contains(t, text, "the object store of the files cannot be reached")
			assert.Contains(t, text, "the file service is on")
			requireNoSecrets(t, text)
		})
	}
}

func TestFilesServiceWithoutASecretFromVaultIsLoudAndTriesAgain(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	vault := pkitest.NewVault(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte(pkitest.VaultServiceAccountToken), 0o600))
	vaultCfg := DefaultConfig.Vault
	vaultCfg.Address, vaultCfg.ServiceAccountTokenFile = vault.URL, tokenFile
	client, err := getVaultClient(&vaultCfg)
	require.NoError(t, err)
	require.NotNil(t, client)

	out := logged(t)
	cfg := DefaultConfig.Files
	cfg.Enabled, cfg.Backend = true, "memory"
	cfg.PublicBaseURL = "https://files.example.com"
	cfg.SigningKey = "vault-kv://secret/maeve/files#signing_key"

	// Vault has no such secret yet: the manager starts, and the log says what is missing
	provider, err := getFilesService(ctx, &cfg, testExportRetention, "postgres", engine, client, nil)
	require.NoError(t, err)
	require.NotNil(t, provider)
	assert.False(t, provider.Ready())
	text := out.String()
	assert.Contains(t, text, "level=ERROR")
	assert.Contains(t, text, "the file service is off")
	assert.Contains(t, text, "files.signing_key: secret vault-kv://secret/maeve/files#signing_key")
	assert.NotContains(t, text, "the file service is on")

	// a key that Vault gives later and that is too short does not stop the manager that
	// runs: it is logged, and the next try comes
	vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": "short"})
	provider.RetryPause, provider.RetryMax = 5*time.Millisecond, 20*time.Millisecond
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		provider.Run(runCtx)
	}()
	require.Eventually(t, func() bool {
		_, err := provider.Service()
		return err != nil && strings.Contains(err.Error(), "files.signing_key names a key that is too short")
	}, 10*time.Second, 5*time.Millisecond)
	assert.False(t, provider.Ready())

	vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": internalSigningKey})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the file service was not made")
	}
	made, err := provider.Service()
	require.NoError(t, err)
	assert.Equal(t, files.Secret(internalSigningKey), made.Config.SigningKey)

	text = out.String()
	assert.Contains(t, text, "the file service is still off")
	assert.Contains(t, text, "the file service is on")
	requireNoSecrets(t, text)
}
