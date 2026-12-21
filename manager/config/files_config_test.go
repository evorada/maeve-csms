// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// test values of secrets, which no error and no log line may show
const (
	filesSigningKey      = "files-config-test-signing-key-32"
	filesAccessKeyID     = "files-config-test-access-key-id"
	filesSecretAccessKey = "files-config-test-secret-access-key"
	filesTestOrg         = "0193b2d8-0000-7000-8000-00000000000a"
)

func newFilesConfig(t *testing.T, toml string) *config.BaseConfig {
	t.Helper()
	cfg := newTestConfig(t)
	cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
	require.NoError(t, cfg.Load(strings.NewReader(toml)))
	return cfg
}

// secretFileRef writes a secret to a file as a Vault agent renders it, with a line break
// at its end, and returns the reference to it.
func secretFileRef(t *testing.T, value string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(file, []byte(value+"\n"), 0o600))
	return "file:" + file
}

// filesSection renders the lines of [files] and of its tables. A key that comes again
// replaces its earlier value, so that a test changes one key of the section that its
// fixture gives (TOML refuses a key that is there twice).
func filesSection(lines ...string) string {
	return tomlTables("[files]", lines...)
}

// tomlTables renders the lines of a table and of the tables that the lines name, as
// filesSection does for [files].
func tomlTables(table string, lines ...string) string {
	tables := []string{table}
	keys := map[string][]string{}
	values := map[string]string{}
	for _, line := range lines {
		if strings.HasPrefix(line, "[") {
			table = line
			if !slices.Contains(tables, table) {
				tables = append(tables, table)
			}
			continue
		}
		key, _, _ := strings.Cut(line, " = ")
		id := table + " " + key
		if _, ok := values[id]; !ok {
			keys[table] = append(keys[table], key)
		}
		values[id] = line
	}
	var out strings.Builder
	for _, table := range tables {
		out.WriteString(table + "\n")
		for _, key := range keys[table] {
			out.WriteString(values[table+" "+key] + "\n")
		}
	}
	return out.String()
}

// memoryFiles returns a [files] section that is enabled with the memory backend and a
// signing key from the environment, changed by the lines that a test adds.
func memoryFiles(t *testing.T, lines ...string) string {
	t.Helper()
	t.Setenv("FILES_TEST_SIGNING_KEY", filesSigningKey)
	return filesSection(append([]string{
		`enabled = true`,
		`backend = "memory"`,
		`public_base_url = "https://files.example.com"`,
		`signing_key = "env:FILES_TEST_SIGNING_KEY"`,
	}, lines...)...)
}

func TestFilesDefaults(t *testing.T) {
	cfg := newFilesConfig(t, "")
	assert.Equal(t, config.FilesConfig{
		Enabled:            false,
		Backend:            "s3",
		PublicBaseURL:      "",
		HttpAddr:           ":9413",
		SigningKey:         "file:/vault/secrets/maeve-files-signing-key",
		MaxUploadBytes:     config.FilesMaxUploadBytesConfig{Firmware: 536870912, Station: 104857600},
		DownloadMode:       "presigned",
		OperatorUploadMode: "presigned",
		OperatorURLTTL:     "15m",
		Retention:          config.FilesRetentionConfig{Diagnostics: "720h", Log: "720h", Firmware: "0s", Pending: "48h"},
		FirmwareURLTTL:     "24h",
		UploadURLTTL:       "24h",
		DefaultUploadProtocol: config.FilesUploadProtocolConfig{
			GetDiagnostics: "",
			GetLog:         "https",
		},
		DefaultDownloadProtocol: config.FilesDownloadProtocolConfig{
			UpdateFirmware:       "https",
			SignedUpdateFirmware: "https",
		},
		S3: config.FilesS3Config{
			Endpoint:        "",
			UseSSL:          true,
			PublicEndpoint:  "",
			PublicUseSSL:    true,
			Region:          "us-east-1",
			Bucket:          "",
			PathStyle:       true,
			KeyPrefix:       "",
			AccessKeyID:     "file:/vault/secrets/maeve-files-s3-access-key-id",
			SecretAccessKey: "file:/vault/secrets/maeve-files-s3-secret-access-key",
		},
		FTP: config.FilesFTPConfig{
			Enabled:                  false,
			ListenAddr:               ":21",
			PublicHostName:           "",
			PublicIP:                 "",
			PassivePortStart:         30000,
			PassivePortEnd:           30049,
			TLSMode:                  "optional",
			TLSCertFile:              "/tls/tls.crt",
			TLSKeyFile:               "/tls/tls.key",
			ImplicitTLSAddr:          "",
			MaxClients:               200,
			IdleTimeout:              "60s",
			MaxSession:               "15m",
			MaxFailedLoginsPerMinute: 10,
			HealthAddr:               ":9414",
		},
	}, cfg.Files)

	t.Run("the file service is off: an existing deployment is as it was", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		assert.Nil(t, settings.Files)
	})
}

func TestConfigureFilesDisabledReadsNothing(t *testing.T) {
	// a section that would be refused, and secrets that cannot be read
	settings, err := config.Configure(context.TODO(), newFilesConfig(t, `
[files]
enabled = false
backend = "tape"
public_base_url = "not a url"
signing_key = "file:/nowhere/signing-key"
operator_url_ttl = "soon"

[files.retention]
pending = "never"

[files.s3]
endpoint = "https://with-a-scheme"
access_key_id = "vault-kv://secret/maeve/files#access_key_id"
`))
	require.NoError(t, err)
	assert.Nil(t, settings.Files)
}

// filesService returns the file service of the settings, which must be made.
func filesService(t *testing.T, settings *config.Config) *files.Service {
	t.Helper()
	require.NotNil(t, settings.Files)
	service, err := settings.Files.Service()
	require.NoError(t, err)
	return service
}

func TestConfigureFilesWithTheMemoryBackend(t *testing.T) {
	ctx := context.Background()
	settings, err := config.Configure(ctx, newFilesConfig(t, memoryFiles(t, `[files.s3]`, `key_prefix = "dev/"`)))
	require.NoError(t, err)
	service := filesService(t, settings)

	assert.Same(t, settings.Storage, service.Store)
	assert.Same(t, settings.Storage, service.Tenants)
	assert.IsType(t, &files.MemoryObjectStore{}, service.Objects)
	assert.NotNil(t, service.Clock)
	assert.Equal(t, files.Config{
		PublicBaseURL:         "https://files.example.com",
		SigningKey:            files.Secret(filesSigningKey),
		KeyPrefix:             "dev/",
		MaxFirmwareBytes:      536870912,
		MaxStationUploadBytes: 104857600,
		DownloadMode:          files.URLModePresigned,
		OperatorUploadMode:    files.URLModePresigned,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Firmware: 0, Export: 720 * time.Hour, Pending: 48 * time.Hour},
		FTPPublicHostName:     "",
		FirmwareURLTTL:        24 * time.Hour,
		UploadURLTTL:          24 * time.Hour,
		UploadProtocols:       map[string]store.TransferProtocol{"GetLog": store.TransferProtocolHTTPS},
		DownloadProtocols: map[string]store.TransferProtocol{
			"UpdateFirmware": store.TransferProtocolHTTPS, "SignedUpdateFirmware": store.TransferProtocolHTTPS,
		},
	}, service.Config)

	t.Run("the commands that move a file take their references", func(t *testing.T) {
		require.Len(t, settings.Commands.Preprocessors, 2)
		assert.Equal(t, commands.RequestIds{}, settings.Commands.Preprocessors[0], "the request ids come first")
		hooks, ok := settings.Commands.Preprocessors[1].(*files.CommandHooks)
		require.True(t, ok)
		assert.Same(t, settings.Files, hooks.Files)
		assert.Equal(t, []commands.PayloadResolver{hooks}, settings.CommandDispatcher.Resolvers)
		assert.Same(t, hooks, settings.CommandTracker.Files)
		assert.Same(t, settings.CommandTracker, service.Uploads, "an upload completes its command")
	})

	job := service.Job()
	assert.Equal(t, "files-retention", job.Name)
	assert.Equal(t, time.Hour, job.Interval)
	require.NoError(t, job.Run(ctx))

	t.Run("it works: an upload through the endpoint of the manager", func(t *testing.T) {
		record, target, err := service.CreateFirmwareUpload(ctx, files.NewFile{OrgId: filesTestOrg, FileName: "fw.bin"})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(target.URL, "https://files.example.com/u/"), "the memory backend cannot pre-sign")
		assert.True(t, strings.HasPrefix(record.ObjectKey, "dev/"+filesTestOrg+"/firmware/"), record.ObjectKey)
		received, err := service.ReceiveUpload(ctx, record.Id, strings.NewReader("image"), "", "")
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, received.Status)
	})
}

func TestConfigureFilesNeedsAStorageForItsRecords(t *testing.T) {
	t.Setenv("FIRESTORE_EMULATOR_HOST", "localhost:8080")
	cfg := newFilesConfig(t, memoryFiles(t))
	cfg.Storage.Type = "firestore"
	cfg.Storage.FirestoreStorage = &config.FirestoreStorageConfig{ProjectId: "test-project-id"}

	settings, err := config.Configure(context.TODO(), cfg)
	require.Error(t, err)
	assert.ErrorContains(t, err, "files.enabled")
	assert.ErrorContains(t, err, "the firestore storage keeps none")
	assert.Nil(t, settings)

	t.Run("and turned off, the manager starts with Firestore as before", func(t *testing.T) {
		cfg.Files.Enabled = false
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		assert.Nil(t, settings.Files)
	})
}

func TestConfigureFilesNamesTheKeyOfWhatItRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  []string
	}{
		"a backend that is none":            {[]string{`backend = "tape"`}, []string{`files.backend must be "s3" or "memory"`, `"tape"`}},
		"no public base URL":                {[]string{`public_base_url = ""`}, []string{"files.public_base_url is required"}},
		"a public base URL without scheme":  {[]string{`public_base_url = "files.example.com"`}, []string{"files.public_base_url must be an http or https URL"}},
		"a public base URL with a slash":    {[]string{`public_base_url = "https://files.example.com/"`}, []string{"files.public_base_url must not end with a slash"}},
		"a public base URL with a user":     {[]string{`public_base_url = "https://u:p@files.example.com"`}, []string{"files.public_base_url must not hold credentials"}},
		"an address without a port":         {[]string{`http_addr = "localhost"`}, []string{"files.http_addr must be empty or a host and a port"}},
		"a port that is no number":          {[]string{`http_addr = ":files"`}, []string{"files.http_addr must be empty or a host and a port", `"files"`}},
		"a port above 65535":                {[]string{`http_addr = ":70000"`}, []string{"files.http_addr must be empty or a host and a port", `"70000"`}},
		"a download mode that is none":      {[]string{`download_mode = "direct"`}, []string{`files.download_mode must be "presigned" or "endpoint"`}},
		"an upload mode that is none":       {[]string{`operator_upload_mode = ""`}, []string{`files.operator_upload_mode must be "presigned" or "endpoint"`}},
		"a lifetime that is no duration":    {[]string{`operator_url_ttl = "soon"`}, []string{"files.operator_url_ttl"}},
		"no lifetime":                       {[]string{`operator_url_ttl = "0s"`}, []string{"files.operator_url_ttl must be positive"}},
		"a lifetime of more than a week":    {[]string{`operator_url_ttl = "200h"`, `[files.retention]`, `pending = "300h"`}, []string{"files.operator_url_ttl must be 168h0m0s at most"}},
		"a URL that outlives its file":      {[]string{`operator_url_ttl = "2h"`, `[files.retention]`, `pending = "1h"`}, []string{"files.operator_url_ttl (2h) must not be longer than files.retention.pending (1h)"}},
		"no firmware limit":                 {[]string{`[files.max_upload_bytes]`, `firmware = 0`}, []string{"files.max_upload_bytes.firmware must be between 1 and"}},
		"a negative station limit":          {[]string{`[files.max_upload_bytes]`, `station = -5`}, []string{"files.max_upload_bytes.station must be between 1 and", "-5"}},
		"a limit above what an object has":  {[]string{`[files.max_upload_bytes]`, `firmware = 83886080001`}, []string{"files.max_upload_bytes.firmware must be between 1 and 83886080000"}},
		"a retention that is no duration":   {[]string{`[files.retention]`, `diagnostics = "a month"`}, []string{"files.retention.diagnostics"}},
		"a negative retention":              {[]string{`[files.retention]`, `log = "-1h"`}, []string{"files.retention.log must be positive"}},
		"a negative firmware retention":     {[]string{`[files.retention]`, `firmware = "-1h"`}, []string{"files.retention.firmware must be positive"}},
		"pending files kept for ever":       {[]string{`[files.retention]`, `pending = "0s"`}, []string{"files.retention.pending must be positive"}},
		"a key prefix without a slash":      {[]string{`[files.s3]`, `key_prefix = "prod"`}, []string{"files.s3.key_prefix must be empty or path segments", `"prod"`}},
		"a key prefix that climbs":          {[]string{`[files.s3]`, `key_prefix = "../other/"`}, []string{"files.s3.key_prefix"}},
		"a key prefix from the root":        {[]string{`[files.s3]`, `key_prefix = "/prod/"`}, []string{"files.s3.key_prefix"}},
		"no firmware URL lifetime":          {[]string{`firmware_url_ttl = "0s"`}, []string{"files.firmware_url_ttl must be positive"}},
		"an upload URL of more than a week": {[]string{`upload_url_ttl = "169h"`}, []string{"files.upload_url_ttl must be 168h0m0s at most"}},
		"an upload protocol that is none":   {[]string{`[files.default_upload_protocol]`, `GetLog = "scp"`}, []string{`files.default_upload_protocol.GetLog must be "https", "ftp" or "ftps"`, `"scp"`}},
		"FTP downloads without FTP":         {[]string{`[files.default_download_protocol]`, `UpdateFirmware = "ftp"`}, []string{"files.default_download_protocol.UpdateFirmware", "files.ftp.enabled"}},
		"FTPS uploads without FTP":          {[]string{`[files.default_upload_protocol]`, `GetDiagnostics = "ftps"`}, []string{"files.default_upload_protocol.GetDiagnostics", "files.ftp.enabled"}},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newFilesConfig(t, memoryFiles(t, tc.lines...)))
			require.Error(t, err)
			for _, want := range tc.want {
				assert.ErrorContains(t, err, want)
			}
			assert.Nil(t, settings)
			assert.NotContains(t, err.Error(), filesSigningKey)
		})
	}

	t.Run("an address of the file endpoints, or none", func(t *testing.T) {
		for _, addr := range []string{"", ":9413", "127.0.0.1:0", "[::1]:8080"} {
			_, err := config.Configure(context.TODO(), newFilesConfig(t, memoryFiles(t, `http_addr = "`+addr+`"`)))
			assert.NoError(t, err, addr)
		}
	})

	t.Run("0s keeps the files of a kind", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newFilesConfig(t, memoryFiles(t, `[files.retention]`, `diagnostics = "0s"`, `log = "0s"`, `firmware = "24h"`)))
		require.NoError(t, err)
		assert.Equal(t, files.Retention{Firmware: 24 * time.Hour, Export: 720 * time.Hour, Pending: 48 * time.Hour}, filesService(t, settings).Config.Retention)
	})
}

func TestConfigureFilesSigningKey(t *testing.T) {
	ctx := context.Background()
	configure := func(t *testing.T, ref string, more ...string) (*config.Config, error) {
		t.Helper()
		toml := "[files]\nenabled = true\nbackend = \"memory\"\npublic_base_url = \"https://files.example.com\"\nsigning_key = " + strconv.Quote(ref) + "\n" + strings.Join(more, "\n")
		return config.Configure(ctx, newFilesConfig(t, toml))
	}

	t.Run("from a file that a Vault agent renders, without the line break at its end", func(t *testing.T) {
		settings, err := configure(t, secretFileRef(t, filesSigningKey))
		require.NoError(t, err)
		assert.Equal(t, files.Secret(filesSigningKey), filesService(t, settings).Config.SigningKey)
	})

	t.Run("from the environment", func(t *testing.T) {
		t.Setenv("FILES_TEST_OTHER_KEY", filesSigningKey)
		settings, err := configure(t, "env:FILES_TEST_OTHER_KEY")
		require.NoError(t, err)
		assert.Equal(t, files.Secret(filesSigningKey), filesService(t, settings).Config.SigningKey)
	})

	t.Run("from Vault, with the connection that the manager has to it", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": filesSigningKey})
		settings, err := configure(t, "vault-kv://secret/maeve/files#signing_key", vaultSection(t, vault))
		require.NoError(t, err)
		assert.Equal(t, files.Secret(filesSigningKey), filesService(t, settings).Config.SigningKey)
		assert.Len(t, vault.RequestsTo("secret/data/maeve/files"), 1)
		assert.Equal(t, 1, vault.Logins(), "one login, which the keys of the station PKI use too")
		require.NotNil(t, settings.PKI.Vault)
	})

	t.Run("a reference to Vault without [vault] names the keys to set", func(t *testing.T) {
		settings, err := configure(t, "vault-kv://secret/maeve/files#signing_key")
		require.Error(t, err)
		assert.ErrorContains(t, err, "files.signing_key is a vault-kv:// reference")
		assert.ErrorContains(t, err, "vault.address")
		assert.Nil(t, settings)
	})

	// runUntilReady runs the provider, with short pauses, until the file service is made.
	runUntilReady := func(t *testing.T, provider *files.Provider) {
		t.Helper()
		provider.RetryPause, provider.RetryMax = 5*time.Millisecond, 20*time.Millisecond
		runCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		done := make(chan struct{})
		go func() {
			defer close(done)
			provider.Run(runCtx)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the file service was not made")
		}
		require.True(t, provider.Ready())
	}

	t.Run("a secret that Vault does not have does not stop the manager, and is read once Vault has it", func(t *testing.T) {
		for ref, want := range map[string]string{
			"vault-kv://secret/maeve/files#signing_key": "no such key",
			"vault-kv://secret/maeve/none#signing_key":  "no such secret",
		} {
			vault := pkitest.NewVault(t)
			vault.SetSecret("secret", "maeve/files", map[string]any{"other": filesSigningKey})
			settings, err := configure(t, ref, vaultSection(t, vault))
			require.NoError(t, err, "the manager starts, so that the charge stations are served")
			require.NotNil(t, settings.Files)
			assert.False(t, settings.Files.Ready())

			service, err := settings.Files.Service()
			assert.Nil(t, service)
			require.ErrorIs(t, err, files.ErrNotReady)
			assert.ErrorContains(t, err, "files.signing_key: secret "+ref)
			assert.ErrorContains(t, err, want)
			assert.NotContains(t, err.Error(), filesSigningKey)

			vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": filesSigningKey})
			vault.SetSecret("secret", "maeve/none", map[string]any{"signing_key": filesSigningKey})
			runUntilReady(t, settings.Files)
			assert.Equal(t, files.Secret(filesSigningKey), filesService(t, settings).Config.SigningKey)
		}
	})

	t.Run("a Vault that refuses does not stop the manager, and its answer is not in the error", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": filesSigningKey})
		var refuse atomic.Bool
		refuse.Store(true)
		vault.Intercept(func(w http.ResponseWriter, r pkitest.VaultRequest) bool {
			if !refuse.Load() || !strings.HasPrefix(r.Path, "secret/") {
				return false
			}
			pkitest.VaultErrors(w, http.StatusForbidden, "permission denied")
			return true
		})
		settings, err := configure(t, "vault-kv://secret/maeve/files#signing_key", vaultSection(t, vault))
		require.NoError(t, err)
		require.NotNil(t, settings.Files)

		_, err = settings.Files.Service()
		require.ErrorIs(t, err, files.ErrNotReady)
		assert.ErrorContains(t, err, "files.signing_key")
		assert.ErrorContains(t, err, "Vault answered 403")
		assert.NotContains(t, err.Error(), "permission denied")

		// the retention has nothing to work with meanwhile, and does not fail
		require.NoError(t, settings.Files.Job().Run(ctx))

		refuse.Store(false)
		runUntilReady(t, settings.Files)
		assert.Equal(t, files.Secret(filesSigningKey), filesService(t, settings).Config.SigningKey)
		require.NoError(t, settings.Files.Job().Run(ctx))
	})

	t.Run("what is wrong with the section stops the manager, whatever Vault says", func(t *testing.T) {
		// Vault has none of the secrets: on its own that would not stop the manager
		vault := pkitest.NewVault(t)
		section := func(lines ...string) string {
			return "[files]\nenabled = true\npublic_base_url = \"https://files.example.com\"\n" +
				"signing_key = \"vault-kv://secret/maeve/files#signing_key\"\n[files.s3]\n" + strings.Join(lines, "\n") + "\n" + vaultSection(t, vault)
		}
		for name, tc := range map[string]struct {
			lines []string
			want  string
		}{
			"no bucket": {
				[]string{`endpoint = "minio.example.com:9000"`, `public_endpoint = "files-s3.example.com"`,
					`access_key_id = "vault-kv://secret/maeve/files#access_key_id"`, `secret_access_key = "vault-kv://secret/maeve/files#secret_access_key"`},
				"files.s3.bucket is required",
			},
			"an access key that is no reference": {
				[]string{`endpoint = "minio.example.com:9000"`, `public_endpoint = "files-s3.example.com"`, `bucket = "maeve-files"`,
					`access_key_id = "vault-kv://secret/maeve/files#access_key_id"`, `secret_access_key = "vault-kv://secret#secret_access_key"`},
				"files.s3.secret_access_key: invalid secret reference",
			},
		} {
			settings, err := config.Configure(ctx, newFilesConfig(t, section(tc.lines...)))
			require.Error(t, err, name)
			assert.ErrorContains(t, err, tc.want, name)
			assert.Nil(t, settings, name)
		}
		assert.Empty(t, vault.RequestsTo("secret/data/maeve/files"), "no secret is asked for before the section is checked")
	})

	t.Run("a Vault that does not answer does not stop the manager", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": filesSigningKey})
		var down atomic.Bool
		down.Store(true)
		vault.Intercept(func(w http.ResponseWriter, _ pkitest.VaultRequest) bool {
			if !down.Load() {
				return false
			}
			pkitest.VaultErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
			return true
		})
		settings, err := configure(t, "vault-kv://secret/maeve/files#signing_key", vaultSection(t, vault))
		require.NoError(t, err)
		require.NotNil(t, settings.Files)
		_, err = settings.Files.Service()
		require.ErrorIs(t, err, files.ErrNotReady)
		assert.ErrorContains(t, err, "files.signing_key")

		down.Store(false)
		runUntilReady(t, settings.Files)
	})

	t.Run("a key from Vault that is too short stops the manager when Vault gave it", func(t *testing.T) {
		vault := pkitest.NewVault(t)
		vault.SetSecret("secret", "maeve/files", map[string]any{"signing_key": "short"})
		settings, err := configure(t, "vault-kv://secret/maeve/files#signing_key", vaultSection(t, vault))
		require.Error(t, err)
		assert.ErrorContains(t, err, "files.signing_key names a key that is too short")
		assert.Nil(t, settings)
	})

	t.Run("what cannot be read names the key and the reference", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "none")
		for ref, want := range map[string][]string{
			"file:" + missing:           {"files.signing_key: secret file:" + missing, "no such file"},
			"env:FILES_TEST_NOT_SET":    {"files.signing_key: secret env:FILES_TEST_NOT_SET", "not set or empty"},
			secretFileRef(t, ""):        {"files.signing_key", "the file is empty"},
			"":                          {"files.signing_key is required"},
			"file:relative/signing-key": {"files.signing_key", "absolute path"},
		} {
			settings, err := configure(t, ref)
			require.Error(t, err, ref)
			for _, text := range want {
				assert.ErrorContains(t, err, text)
			}
			assert.Nil(t, settings)
		}
	})

	t.Run("a key that is written into the file itself is refused, and not repeated", func(t *testing.T) {
		settings, err := configure(t, filesSigningKey)
		require.Error(t, err)
		assert.ErrorContains(t, err, "files.signing_key")
		assert.ErrorContains(t, err, `"file:", "env:" or "vault-kv://"`)
		assert.NotContains(t, err.Error(), filesSigningKey)
		assert.Nil(t, settings)
	})

	t.Run("a key that is too short", func(t *testing.T) {
		for _, key := range []string{filesSigningKey[:31], "x"} {
			settings, err := configure(t, secretFileRef(t, key))
			require.Error(t, err)
			assert.ErrorContains(t, err, "files.signing_key names a key that is too short: it must have at least 32 bytes")
			assert.NotContains(t, err.Error(), key)
			assert.Nil(t, settings)
		}
	})
}

// fakeS3 answers the question whether the bucket exists.
func fakeS3(t *testing.T, status int, code string) (endpoint string, requests func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if code != "" {
			w.Header().Set("X-Minio-Error-Code", code)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://"), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// s3Files returns a [files] section that is enabled with the S3 backend at the endpoint,
// with the secrets in files, changed by the lines that a test adds: they are keys of
// [files.s3] until a line names another table.
func s3Files(t *testing.T, endpoint string, lines ...string) string {
	t.Helper()
	return filesSection(append([]string{
		`enabled = true`,
		`public_base_url = "https://files.example.com"`,
		`signing_key = ` + strconv.Quote(secretFileRef(t, filesSigningKey)),
		`[files.s3]`,
		`endpoint = ` + strconv.Quote(endpoint),
		`use_ssl = false`,
		`public_endpoint = "files-s3.example.com"`,
		`bucket = "maeve-files"`,
		`access_key_id = ` + strconv.Quote(secretFileRef(t, filesAccessKeyID)),
		`secret_access_key = ` + strconv.Quote(secretFileRef(t, filesSecretAccessKey)),
	}, lines...)...)
}

func TestConfigureFilesWithTheS3Backend(t *testing.T) {
	ctx := context.Background()

	t.Run("a bucket that is there", func(t *testing.T) {
		endpoint, requests := fakeS3(t, http.StatusOK, "")
		settings, err := config.Configure(ctx, newFilesConfig(t, s3Files(t, endpoint, `key_prefix = "prod/"`)))
		require.NoError(t, err)
		require.NotNil(t, settings.Files)
		objects, ok := filesService(t, settings).Objects.(*files.MinioObjectStore)
		require.True(t, ok)
		assert.Equal(t, "prod/", filesService(t, settings).Config.KeyPrefix)
		assert.Equal(t, []string{"HEAD /maeve-files/"}, requests(), "the bucket is asked for and nothing else is done")

		// the URLs are signed for the public endpoint, with the access key of the files
		signed, err := objects.PresignGet(ctx, "prod/"+filesTestOrg+"/firmware/fw.bin", time.Minute)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(signed, "https://files-s3.example.com/maeve-files/prod/"+filesTestOrg+"/firmware/fw.bin?"), signed)
		assert.Contains(t, signed, "X-Amz-Credential="+filesAccessKeyID)
	})

	t.Run("a bucket that is not there stops the manager", func(t *testing.T) {
		endpoint, requests := fakeS3(t, http.StatusNotFound, "NoSuchBucket")
		settings, err := config.Configure(ctx, newFilesConfig(t, s3Files(t, endpoint)))
		require.ErrorIs(t, err, files.ErrBucketNotFound)
		assert.ErrorContains(t, err, "files.s3")
		assert.ErrorContains(t, err, `"maeve-files"`)
		assert.ErrorContains(t, err, "never creates a bucket")
		assert.Nil(t, settings)
		for _, request := range requests() {
			assert.False(t, strings.HasPrefix(request, "PUT "), "the manager does not create the bucket: %s", request)
		}
	})

	t.Run("an access key that the object store refuses stops the manager", func(t *testing.T) {
		endpoint, _ := fakeS3(t, http.StatusForbidden, "InvalidAccessKeyId")
		settings, err := config.Configure(ctx, newFilesConfig(t, s3Files(t, endpoint)))
		require.Error(t, err)
		assert.ErrorContains(t, err, "files.s3")
		assert.ErrorContains(t, err, "403")
		assert.NotContains(t, err.Error(), filesSecretAccessKey)
		assert.NotContains(t, err.Error(), filesAccessKeyID)
		assert.Nil(t, settings)
	})

	t.Run("what is missing names its key", func(t *testing.T) {
		endpoint, _ := fakeS3(t, http.StatusOK, "")
		missing := filepath.Join(t.TempDir(), "none")
		for name, tc := range map[string]struct {
			lines []string
			want  []string
		}{
			"no endpoint":                                  {[]string{`endpoint = ""`}, []string{`files.s3.endpoint is required with files.backend "s3"`}},
			"an endpoint with a scheme":                    {[]string{`endpoint = "http://minio:9000"`}, []string{"files.s3.endpoint must be a host and a port without a scheme", "files.s3.use_ssl"}},
			"an endpoint with a path":                      {[]string{`endpoint = "minio:9000/files"`}, []string{"files.s3.endpoint must be a host and a port"}},
			"no public endpoint":                           {[]string{`public_endpoint = ""`}, []string{`files.s3.public_endpoint is required with files.backend "s3"`}},
			"a public endpoint with scheme":                {[]string{`public_endpoint = "https://files-s3.example.com"`}, []string{"files.s3.public_endpoint must be a host and a port without a scheme", "files.s3.public_use_ssl"}},
			"no bucket":                                    {[]string{`bucket = ""`}, []string{"files.s3.bucket is required"}},
			"no region":                                    {[]string{`region = ""`}, []string{"files.s3.region is required"}},
			"no access key id":                             {[]string{`access_key_id = ""`}, []string{"files.s3.access_key_id is required"}},
			"an access key id that cannot be read":         {[]string{`access_key_id = ` + strconv.Quote("file:"+missing)}, []string{"files.s3.access_key_id: secret file:" + missing}},
			"a secret access key that cannot be read":      {[]string{`secret_access_key = "env:FILES_TEST_NOT_SET"`}, []string{"files.s3.secret_access_key: secret env:FILES_TEST_NOT_SET"}},
			"a secret access key in Vault without [vault]": {[]string{`secret_access_key = "vault-kv://secret/maeve/files#secret"`}, []string{"files.s3.secret_access_key is a vault-kv:// reference", "vault.address"}},
			"a secret access key in the file itself":       {[]string{`secret_access_key = ` + strconv.Quote(filesSecretAccessKey)}, []string{"files.s3.secret_access_key", `"file:", "env:" or "vault-kv://"`}},
		} {
			t.Run(name, func(t *testing.T) {
				settings, err := config.Configure(ctx, newFilesConfig(t, s3Files(t, endpoint, tc.lines...)))
				require.Error(t, err)
				for _, want := range tc.want {
					assert.ErrorContains(t, err, want)
				}
				assert.NotContains(t, err.Error(), filesSecretAccessKey)
				assert.Nil(t, settings)
			})
		}
	})

	t.Run("the access key is read from Vault too", func(t *testing.T) {
		endpoint, _ := fakeS3(t, http.StatusOK, "")
		vault := pkitest.NewVault(t)
		vault.SetSecret("secret", "maeve/files", map[string]any{
			"signing_key": filesSigningKey, "access_key_id": filesAccessKeyID, "secret_access_key": filesSecretAccessKey,
		})
		toml := "[files]\nenabled = true\npublic_base_url = \"https://files.example.com\"\nsigning_key = \"vault-kv://secret/maeve/files#signing_key\"\n" +
			"[files.s3]\nendpoint = " + strconv.Quote(endpoint) + "\nuse_ssl = false\npublic_endpoint = \"files-s3.example.com\"\nbucket = \"maeve-files\"\n" +
			"access_key_id = \"vault-kv://secret/maeve/files#access_key_id\"\nsecret_access_key = \"vault-kv://secret/maeve/files#secret_access_key\"\n" +
			vaultSection(t, vault)
		settings, err := config.Configure(ctx, newFilesConfig(t, toml))
		require.NoError(t, err)
		objects := filesService(t, settings).Objects.(*files.MinioObjectStore)
		signed, err := objects.PresignGet(ctx, "k", time.Minute)
		require.NoError(t, err)
		assert.Contains(t, signed, "X-Amz-Credential="+filesAccessKeyID)
		assert.Equal(t, 1, vault.Logins())
	})
}
