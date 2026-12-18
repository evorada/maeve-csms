// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/files/filestest"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/pki/pkitest"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

// test values of secrets, which no error and no log line may show
const (
	legalArchiveAccessKeyID     = "legal-archive-test-access-key-id"
	legalArchiveSecretAccessKey = "legal-archive-test-secret-access-key"
	legalArchiveBucket          = "maeve-legal-archive"
)

// legalArchive returns a [legal_archive] section that is enabled, with its bucket at the
// endpoint over plain HTTP and the access key in files, changed by the lines that a test
// adds: they are keys of [legal_archive.s3] until a line names another table.
func legalArchive(t *testing.T, endpoint string, lines ...string) string {
	t.Helper()
	return tomlTables("[legal_archive]", append([]string{
		`enabled = true`,
		`[legal_archive.s3]`,
		`endpoint = ` + strconv.Quote(endpoint),
		`use_ssl = false`,
		`bucket = ` + strconv.Quote(legalArchiveBucket),
		`access_key_id = ` + strconv.Quote(secretFileRef(t, legalArchiveAccessKeyID)),
		`secret_access_key = ` + strconv.Quote(secretFileRef(t, legalArchiveSecretAccessKey)),
	}, lines...)...)
}

// cancelledTenant makes the tenant of these tests and cancels it: only a cancelled tenant
// is archived.
func cancelledTenant(t *testing.T, settings *config.Config) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, settings.Storage.PutTenant(ctx, &store.Tenant{OrgId: filesTestOrg, Path: store.OrgPathLabel(filesTestOrg), Slug: "acme", OrgKey: "acme"}))
	found, err := settings.Storage.SetTenantStatus(ctx, filesTestOrg, store.TenantStatusCancelled)
	require.NoError(t, err)
	require.True(t, found)
}

// runArchiveProvider runs the provider, with short pauses, until the store of the legal
// archive is made.
func runArchiveProvider(t *testing.T, provider *files.ArchiveProvider) {
	t.Helper()
	provider.RetryPause, provider.RetryMax = 5*time.Millisecond, 20*time.Millisecond
	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		provider.Run(runCtx)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the store of the legal archive was not made")
	}
	require.True(t, provider.Ready())
}

func TestLegalArchiveDefaults(t *testing.T) {
	cfg := newFilesConfig(t, "")
	assert.Equal(t, config.LegalArchiveConfig{
		Enabled:          false,
		Prefix:           "cpms/",
		DefaultRetention: "87600h",
		S3: config.LegalArchiveS3Config{
			Endpoint:        "",
			UseSSL:          true,
			Region:          "us-east-1",
			Bucket:          "",
			PathStyle:       true,
			AccessKeyID:     "file:/vault/secrets/maeve-legal-archive-s3-access-key-id",
			SecretAccessKey: "file:/vault/secrets/maeve-legal-archive-s3-secret-access-key",
		},
	}, cfg.LegalArchive)

	t.Run("the legal archive is off: an archive is refused and nothing is queued", func(t *testing.T) {
		ctx := context.Background()
		settings, err := config.Configure(ctx, cfg)
		require.NoError(t, err)
		assert.Nil(t, settings.LegalArchive)
		require.NotNil(t, settings.TenantData)
		assert.Nil(t, settings.TenantData.Archive)
		// a purge makes this instance forget the tenant, and waits until the caches of the
		// org of a charge station of every instance have run out
		assert.NotNil(t, settings.TenantData.Invalidate)
		assert.Equal(t, settings.TenantResolver.CacheLifetime()+msglog.DefaultOrgCacheTTL+tenantdata.PurgeRefuseMargin,
			settings.TenantData.PurgeWait)
		assert.Equal(t, tenantdata.DefaultPurgeWait, settings.TenantData.PurgeWait)

		cancelledTenant(t, settings)
		_, err = settings.TenantData.RequestArchive(ctx, filesTestOrg, "svc:provisioner", "", "")
		require.ErrorIs(t, err, tenantdata.ErrArchiveNotConfigured)
		_, err = settings.Storage.LatestTenantDataJob(ctx, filesTestOrg, store.TenantDataJobArchive, nil)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

// Off, the section is checked for its form and nothing else happens: no secret is read
// and the object store gets no request.
func TestConfigureLegalArchiveDisabledReadsNothing(t *testing.T) {
	s3 := filestest.NewS3(t, legalArchiveBucket)
	missing := filepath.Join(t.TempDir(), "none")
	settings, err := config.Configure(context.TODO(), newFilesConfig(t, legalArchive(t, s3.Endpoint(),
		`access_key_id = `+strconv.Quote("file:"+missing),
		`secret_access_key = "vault-kv://secret/maeve/legal-archive#secret_access_key"`,
		`[legal_archive]`, `enabled = false`)))
	require.NoError(t, err)
	assert.Nil(t, settings.LegalArchive)
	assert.Nil(t, settings.TenantData.Archive)
	assert.Empty(t, s3.Requests())

	t.Run("a section without a bucket and without references", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newFilesConfig(t,
			"[legal_archive]\nenabled = false\n[legal_archive.s3]\nendpoint = \"\"\nbucket = \"\"\nregion = \"\"\naccess_key_id = \"\"\nsecret_access_key = \"\"\n"))
		require.NoError(t, err)
		assert.Nil(t, settings.LegalArchive)
	})
}

func TestConfigureLegalArchive(t *testing.T) {
	ctx := context.Background()

	t.Run("a bucket that is what a legal archive needs", func(t *testing.T) {
		s3 := filestest.NewS3(t, legalArchiveBucket)
		settings, err := config.Configure(ctx, newFilesConfig(t, legalArchive(t, s3.Endpoint(),
			`[legal_archive]`, `prefix = "prod/cpms/"`, `default_retention = "61320h"`)))
		require.NoError(t, err)
		require.NotNil(t, settings.LegalArchive)
		require.True(t, settings.LegalArchive.Ready())
		archive, err := settings.LegalArchive.Store()
		require.NoError(t, err)
		assert.IsType(t, &files.MinioArchiveStore{}, archive)

		// the service writes to this store and to no other, with the prefix and the
		// retention of the section; the file store is not needed
		service := settings.TenantData
		require.NotNil(t, service)
		assert.Same(t, settings.LegalArchive, service.Archive)
		assert.Nil(t, settings.Files)
		assert.Equal(t, "prod/cpms/", service.Config.ArchivePrefix)
		assert.Equal(t, 61320*time.Hour, service.Config.ArchiveRetention)

		// the bucket was asked how it is set up, and nothing was written or changed
		asked := s3.Requests()
		require.NotEmpty(t, asked)
		for _, request := range asked {
			assert.Contains(t, []string{http.MethodGet, http.MethodHead}, request.Method, request.Path)
		}
		assert.Empty(t, s3.Keys())

		t.Run("it works: the archive of a cancelled tenant, locked until its date", func(t *testing.T) {
			cancelledTenant(t, settings)
			job, err := service.RequestArchive(ctx, filesTestOrg, "svc:provisioner", "2036-12-31", "end of contract")
			require.NoError(t, err)
			ran, err := service.RunOnce(ctx)
			require.NoError(t, err)
			require.True(t, ran)

			done, err := service.GetJob(ctx, filesTestOrg, job.Id)
			require.NoError(t, err)
			require.Equal(t, store.TenantDataJobSucceeded, done.Status, "%v", done.Error)
			prefix := "prod/cpms/" + filesTestOrg + "/" + job.Id + "/attempt-1/"
			require.NotNil(t, done.ObjectKey)
			assert.Equal(t, prefix+"manifest.json", *done.ObjectKey)
			assert.Equal(t, []string{prefix + "cdrs.ndjson.gz", prefix + "manifest.json", prefix + "sessions.ndjson.gz", prefix + "tariff_versions.ndjson.gz"}, s3.Keys())
			for _, key := range s3.Keys() {
				object, found := s3.Object(key)
				require.True(t, found, key)
				assert.Equal(t, "GOVERNANCE", object.LockMode, key)
				assert.Equal(t, "2037-01-01T00:00:00Z", object.RetainUntil, key)
			}
			// with the access key of the legal archive, and no request removes anything
			writes, starts := filestest.AssertOnlyRetainedWrites(t, legalArchiveBucket, s3.Requests(), "2037-01-01T00:00:00Z")
			assert.Equal(t, 4, writes+starts)
			for _, request := range s3.Requests() {
				assert.Contains(t, request.Header.Get("Authorization"), "Credential="+legalArchiveAccessKeyID+"/")
			}
		})
	})

	// Nothing about the bucket stops the manager: the charge stations are served, and an
	// archive fails until the bucket is right.
	for name, tc := range map[string]struct {
		change func(*filestest.S3)
		want   string
	}{
		"a bucket without an object lock":              {func(s *filestest.S3) { s.ObjectLock = false }, "archive_bucket_not_compliant: the bucket of the legal archive has no object lock; nothing was written"},
		"a bucket without a default retention":         {func(s *filestest.S3) { s.DefaultRetentionMode = "" }, "archive_bucket_not_compliant: the bucket of the legal archive has no default retention; nothing was written"},
		"a bucket with a default COMPLIANCE retention": {func(s *filestest.S3) { s.DefaultRetentionMode = "COMPLIANCE" }, "archive_bucket_not_compliant: the bucket of the legal archive has a default retention whose mode is not GOVERNANCE; nothing was written"},
		"a bucket without a default encryption":        {func(s *filestest.S3) { s.Encryption = false }, "archive_bucket_not_compliant: the bucket of the legal archive has no default encryption; nothing was written"},
		"a bucket that does not exist":                 {func(s *filestest.S3) { s.Missing = true }, "archive_bucket_not_compliant: the bucket of the legal archive does not exist; nothing was written"},
		"an access key that may not ask":               {func(s *filestest.S3) { s.RefuseSettings = "AccessDenied" }, "the object store of the legal archive did not say how its bucket is set up; nothing was written"},
	} {
		t.Run(name+" does not stop the manager", func(t *testing.T) {
			s3 := filestest.NewS3(t, legalArchiveBucket)
			s3.Set(tc.change)
			settings, err := config.Configure(ctx, newFilesConfig(t, legalArchive(t, s3.Endpoint())))
			require.NoError(t, err)
			require.NotNil(t, settings.LegalArchive)
			require.True(t, settings.LegalArchive.Ready())

			cancelledTenant(t, settings)
			job, err := settings.TenantData.RequestArchive(ctx, filesTestOrg, "svc:provisioner", "", "")
			require.NoError(t, err)
			ran, err := settings.TenantData.RunOnce(ctx)
			require.NoError(t, err)
			require.True(t, ran)
			failed, err := settings.TenantData.GetJob(ctx, filesTestOrg, job.Id)
			require.NoError(t, err)
			require.Equal(t, store.TenantDataJobFailed, failed.Status)
			require.NotNil(t, failed.Error)
			assert.Equal(t, tc.want, *failed.Error)
			assert.Empty(t, s3.Keys())
			for _, request := range s3.Requests() {
				assert.Contains(t, []string{http.MethodGet, http.MethodHead}, request.Method, "the manager never creates or changes the bucket: %s", request.Path)
			}

			// the bucket is asked again each time: once it is right, the next archive is written
			s3.Set(func(s *filestest.S3) {
				s.Missing, s.ObjectLock, s.DefaultRetentionMode, s.Encryption, s.RefuseSettings = false, true, "GOVERNANCE", true, ""
			})
			job, err = settings.TenantData.RequestArchive(ctx, filesTestOrg, "svc:provisioner", "", "")
			require.NoError(t, err)
			ran, err = settings.TenantData.RunOnce(ctx)
			require.NoError(t, err)
			require.True(t, ran)
			done, err := settings.TenantData.GetJob(ctx, filesTestOrg, job.Id)
			require.NoError(t, err)
			require.Equal(t, store.TenantDataJobSucceeded, done.Status, "%v", done.Error)
		})
	}

	t.Run("an access key that cannot be read does not stop the manager: the archive waits for it", func(t *testing.T) {
		s3 := filestest.NewS3(t, legalArchiveBucket)
		// the file that a Vault agent has not rendered yet
		late := filepath.Join(t.TempDir(), "secret-access-key")
		settings, err := config.Configure(ctx, newFilesConfig(t, legalArchive(t, s3.Endpoint(),
			`secret_access_key = `+strconv.Quote("file:"+late))))
		require.NoError(t, err)
		require.NotNil(t, settings.LegalArchive)
		require.False(t, settings.LegalArchive.Ready())
		_, err = settings.LegalArchive.Store()
		require.ErrorIs(t, err, files.ErrArchiveNotReady)
		assert.ErrorContains(t, err, "legal_archive.s3.secret_access_key")
		assert.Empty(t, s3.Requests())

		// asked for meanwhile, the archive is taken and stays queued
		service := settings.TenantData
		cancelledTenant(t, settings)
		job, err := service.RequestArchive(ctx, filesTestOrg, "svc:provisioner", "", "")
		require.NoError(t, err)
		ran, err := service.RunOnce(ctx)
		require.NoError(t, err)
		assert.False(t, ran)
		queued, err := service.GetJob(ctx, filesTestOrg, job.Id)
		require.NoError(t, err)
		assert.Equal(t, store.TenantDataJobQueued, queued.Status)

		require.NoError(t, os.WriteFile(late, []byte(legalArchiveSecretAccessKey+"\n"), 0o600))
		runArchiveProvider(t, settings.LegalArchive)
		ran, err = service.RunOnce(ctx)
		require.NoError(t, err)
		require.True(t, ran)
		done, err := service.GetJob(ctx, filesTestOrg, job.Id)
		require.NoError(t, err)
		require.Equal(t, store.TenantDataJobSucceeded, done.Status, "%v", done.Error)
		assert.Len(t, s3.Keys(), 4)
	})

	t.Run("a Vault that does not answer does not stop the manager", func(t *testing.T) {
		s3 := filestest.NewS3(t, legalArchiveBucket)
		vault := pkitest.NewVault(t)
		vault.SetSecret("secret", "maeve/legal-archive", map[string]any{
			"access_key_id": legalArchiveAccessKeyID, "secret_access_key": legalArchiveSecretAccessKey,
		})
		var down atomic.Bool
		down.Store(true)
		vault.Intercept(func(w http.ResponseWriter, _ pkitest.VaultRequest) bool {
			if !down.Load() {
				return false
			}
			pkitest.VaultErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
			return true
		})
		settings, err := config.Configure(ctx, newFilesConfig(t, legalArchive(t, s3.Endpoint(),
			`access_key_id = "vault-kv://secret/maeve/legal-archive#access_key_id"`,
			`secret_access_key = "vault-kv://secret/maeve/legal-archive#secret_access_key"`)+vaultSection(t, vault)))
		require.NoError(t, err)
		require.NotNil(t, settings.LegalArchive)
		_, err = settings.LegalArchive.Store()
		require.ErrorIs(t, err, files.ErrArchiveNotReady)
		assert.ErrorContains(t, err, "legal_archive.s3.access_key_id")

		down.Store(false)
		runArchiveProvider(t, settings.LegalArchive)
		archive, err := settings.LegalArchive.Store()
		require.NoError(t, err)
		require.NoError(t, archive.CheckBucket(ctx))
		for _, request := range s3.Requests() {
			assert.Contains(t, request.Header.Get("Authorization"), "Credential="+legalArchiveAccessKeyID+"/")
		}
	})

	t.Run("beside the file store, each with its own bucket", func(t *testing.T) {
		s3 := filestest.NewS3(t, legalArchiveBucket)
		settings, err := config.Configure(ctx, newFilesConfig(t, memoryFiles(t)+legalArchive(t, s3.Endpoint())))
		require.NoError(t, err)
		require.NotNil(t, settings.Files)
		require.NotNil(t, settings.LegalArchive)
		assert.Same(t, settings.Files, settings.TenantData.Files)
		assert.Same(t, settings.LegalArchive, settings.TenantData.Archive)
	})
}

// What is wrong with [legal_archive] is said when the manager starts, with the key. The
// form of the section is checked whether the archive is on or not.
func TestConfigureLegalArchiveNamesTheKeyOfWhatItRefuses(t *testing.T) {
	ctx := context.Background()
	type refusal struct {
		lines []string
		want  []string
	}

	t.Run("on or off", func(t *testing.T) {
		for name, tc := range map[string]refusal{
			"a prefix without a slash at its end": {[]string{`[legal_archive]`, `prefix = "cpms"`}, []string{`legal_archive.prefix must be empty or path segments that each end with "/"`}},
			"a prefix that starts with a slash":   {[]string{`[legal_archive]`, `prefix = "/cpms/"`}, []string{"legal_archive.prefix must be empty or path segments"}},
			"a prefix that climbs":                {[]string{`[legal_archive]`, `prefix = "../cpms/"`}, []string{"legal_archive.prefix must be empty or path segments"}},
			"a retention that is no duration":     {[]string{`[legal_archive]`, `default_retention = "10y"`}, []string{"failed to parse legal_archive.default_retention"}},
			"an empty retention":                  {[]string{`[legal_archive]`, `default_retention = ""`}, []string{"failed to parse legal_archive.default_retention"}},
			"no retention":                        {[]string{`[legal_archive]`, `default_retention = "0s"`}, []string{"legal_archive.default_retention must be positive: 0s"}},
			"a negative retention":                {[]string{`[legal_archive]`, `default_retention = "-87600h"`}, []string{"legal_archive.default_retention must be positive: -87600h"}},
			"a retention of more than 30 years":   {[]string{`[legal_archive]`, `default_retention = "262801h"`}, []string{"legal_archive.default_retention must be 262800h0m0s (30 years) at most: 262801h"}},
			"an endpoint with a scheme":           {[]string{`endpoint = "https://archive.example.com"`}, []string{"legal_archive.s3.endpoint must be a host and a port without a scheme", "legal_archive.s3.use_ssl"}},
			"an endpoint with a path":             {[]string{`endpoint = "minio:9000/archive"`}, []string{"legal_archive.s3.endpoint must be a host and a port"}},
			"an access key id in the file itself": {[]string{`access_key_id = ` + strconv.Quote(legalArchiveAccessKeyID)}, []string{"legal_archive.s3.access_key_id", `"file:", "env:" or "vault-kv://"`}},
			"a secret access key in the file itself": {[]string{`secret_access_key = ` + strconv.Quote(legalArchiveSecretAccessKey)},
				[]string{"legal_archive.s3.secret_access_key", `"file:", "env:" or "vault-kv://"`}},
			"a reference to a file without an absolute path": {[]string{`secret_access_key = "file:secrets/key"`}, []string{"legal_archive.s3.secret_access_key", "absolute path"}},
			"a reference to Vault without a key":             {[]string{`secret_access_key = "vault-kv://secret/maeve/legal-archive"`}, []string{"legal_archive.s3.secret_access_key"}},
		} {
			for _, enabled := range []string{"true", "false"} {
				t.Run(name+" with enabled = "+enabled, func(t *testing.T) {
					s3 := filestest.NewS3(t, legalArchiveBucket)
					lines := append(append([]string{}, tc.lines...), `[legal_archive]`, `enabled = `+enabled)
					settings, err := config.Configure(ctx, newFilesConfig(t, legalArchive(t, s3.Endpoint(), lines...)))
					require.Error(t, err)
					for _, want := range tc.want {
						assert.ErrorContains(t, err, want)
					}
					assert.NotContains(t, err.Error(), legalArchiveAccessKeyID)
					assert.NotContains(t, err.Error(), legalArchiveSecretAccessKey)
					assert.Nil(t, settings)
					assert.Empty(t, s3.Requests(), "nothing connects before the section is checked")
				})
			}
		}
	})

	t.Run("on", func(t *testing.T) {
		for name, tc := range map[string]refusal{
			"no endpoint":          {[]string{`endpoint = ""`}, []string{"legal_archive.s3.endpoint is required with legal_archive.enabled"}},
			"no bucket":            {[]string{`bucket = ""`}, []string{"legal_archive.s3.bucket is required with legal_archive.enabled", "never creates the bucket"}},
			"no region":            {[]string{`region = ""`}, []string{"legal_archive.s3.region is required with legal_archive.enabled"}},
			"no access key id":     {[]string{`access_key_id = ""`}, []string{"legal_archive.s3.access_key_id is required"}},
			"no secret access key": {[]string{`secret_access_key = ""`}, []string{"legal_archive.s3.secret_access_key is required"}},
			"a secret access key in Vault without [vault]": {[]string{`secret_access_key = "vault-kv://secret/maeve/legal-archive#secret"`}, []string{"legal_archive.s3.secret_access_key is a vault-kv:// reference", "vault.address"}},
		} {
			t.Run(name, func(t *testing.T) {
				s3 := filestest.NewS3(t, legalArchiveBucket)
				settings, err := config.Configure(ctx, newFilesConfig(t, legalArchive(t, s3.Endpoint(), tc.lines...)))
				require.Error(t, err)
				for _, want := range tc.want {
					assert.ErrorContains(t, err, want)
				}
				assert.Nil(t, settings)
				assert.Empty(t, s3.Requests())
			})
		}
	})

	// the file store deletes what its retention says, and a bucket with a default
	// retention would lock every file of it
	t.Run("the bucket of the files is not the bucket of the legal archive", func(t *testing.T) {
		for name, tc := range map[string]struct {
			files   []string
			archive []string
			refused bool
		}{
			"the same endpoint and the same bucket":                 {nil, []string{`bucket = "maeve-files"`}, true},
			"the endpoint in other letters":                         {[]string{`endpoint = "s3.example.com:9000"`}, []string{`endpoint = "S3.Example.com:9000"`, `bucket = "maeve-files"`}, true},
			"the public endpoint of the files and the same bucket":  {nil, []string{`endpoint = "files-s3.example.com"`, `bucket = "maeve-files"`}, true},
			"the same bucket, and a file store that is not enabled": {[]string{`[files]`, `enabled = false`}, []string{`bucket = "maeve-files"`}, true},
			"the same endpoint and a bucket of its own":             {[]string{`[files]`, `enabled = false`}, nil, false},
			"the same bucket name at another endpoint": {[]string{`endpoint = "other-s3.example.com:9000"`, `public_endpoint = "other-s3.example.com"`, `[files]`, `enabled = false`},
				[]string{`bucket = "maeve-files"`}, false},
		} {
			t.Run(name, func(t *testing.T) {
				// one object store for both
				s3 := filestest.NewS3(t, legalArchiveBucket)
				toml := s3Files(t, s3.Endpoint(), tc.files...) + legalArchive(t, s3.Endpoint(), tc.archive...)
				settings, err := config.Configure(ctx, newFilesConfig(t, toml))
				if !tc.refused {
					require.NoError(t, err)
					require.NotNil(t, settings.LegalArchive)
					return
				}
				require.Error(t, err)
				assert.ErrorContains(t, err, "legal_archive.s3.bucket must not be the bucket of the files")
				assert.ErrorContains(t, err, "files.s3.bucket")
				assert.Nil(t, settings)
				assert.Empty(t, s3.Requests(), "nothing connects before the sections are checked")
			})
		}
	})
}

// The Firestore storage keeps no jobs: the manager starts as before, without the legal
// archive, and nothing connects.
func TestConfigureLegalArchiveWithFirestore(t *testing.T) {
	t.Setenv("FIRESTORE_EMULATOR_HOST", "localhost:8080")
	s3 := filestest.NewS3(t, legalArchiveBucket)
	cfg := newFilesConfig(t, legalArchive(t, s3.Endpoint()))
	cfg.Storage.Type = "firestore"
	cfg.Storage.FirestoreStorage = &config.FirestoreStorageConfig{ProjectId: "test-project-id"}

	settings, err := config.Configure(context.TODO(), cfg)
	require.NoError(t, err)
	assert.Nil(t, settings.LegalArchive)
	assert.Nil(t, settings.TenantData)
	assert.Empty(t, s3.Requests())
}
