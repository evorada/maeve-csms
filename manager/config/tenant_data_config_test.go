// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

func tenantDataSection(lines ...string) string {
	return "[tenant_data]\n" + strings.Join(lines, "\n") + "\n"
}

func TestTenantDataDefaults(t *testing.T) {
	cfg := newFilesConfig(t, "")
	assert.Equal(t, config.TenantDataConfig{ExportURLTTL: "24h", ExportRetention: "720h"}, cfg.TenantData)

	t.Run("without a file store the service is there and refuses every export", func(t *testing.T) {
		ctx := context.Background()
		settings, err := config.Configure(ctx, cfg)
		require.NoError(t, err)
		require.Nil(t, settings.Files)

		service := settings.TenantData
		require.NotNil(t, service)
		assert.Nil(t, service.Files)
		assert.Equal(t, tenantdata.Config{ExportURLTTL: 24 * time.Hour, ArchivePrefix: "cpms/", ArchiveRetention: 87600 * time.Hour}, service.Config)

		require.NoError(t, settings.Storage.PutTenant(ctx, &store.Tenant{OrgId: filesTestOrg, Path: store.OrgPathLabel(filesTestOrg), Slug: "acme", OrgKey: "acme"}))
		_, err = service.RequestExport(ctx, filesTestOrg, "svc:provisioner", false)
		require.ErrorIs(t, err, tenantdata.ErrNotConfigured)
		ran, err := service.RunOnce(ctx)
		require.NoError(t, err)
		assert.False(t, ran)
	})
}

func TestConfigureTenantDataWithAFileStore(t *testing.T) {
	ctx := context.Background()

	t.Run("defaults", func(t *testing.T) {
		settings, err := config.Configure(ctx, newFilesConfig(t, memoryFiles(t)))
		require.NoError(t, err)
		service := settings.TenantData
		require.NotNil(t, service)

		// it writes to the file store of the manager, which keeps an export for 30 days
		assert.Same(t, settings.Files, service.Files)
		assert.Equal(t, 720*time.Hour, filesService(t, settings).Config.Retention.Export)
		assert.Equal(t, 24*time.Hour, service.Config.ExportURLTTL)
		// the jobs, the data and the tenants are those of the storage, and the end of a job
		// and its event are one transaction of it
		assert.Same(t, settings.Storage, service.Jobs)
		assert.Same(t, settings.Storage, service.Data)
		assert.Same(t, settings.Storage, service.Tenants)
		assert.Same(t, settings.Storage, service.Tx)
		assert.NotNil(t, service.Events)
		assert.NotNil(t, service.Clock)
	})

	t.Run("overridden", func(t *testing.T) {
		settings, err := config.Configure(ctx, newFilesConfig(t,
			memoryFiles(t)+tenantDataSection(`export_url_ttl = "2h"`, `export_retention = "48h"`)))
		require.NoError(t, err)
		require.NotNil(t, settings.TenantData)
		assert.Equal(t, 2*time.Hour, settings.TenantData.Config.ExportURLTTL)
		assert.Equal(t, files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Export: 48 * time.Hour, Pending: 48 * time.Hour},
			filesService(t, settings).Config.Retention)
	})

	t.Run("a URL to an export may work for a week", func(t *testing.T) {
		settings, err := config.Configure(ctx, newFilesConfig(t, memoryFiles(t)+tenantDataSection(`export_url_ttl = "168h"`)))
		require.NoError(t, err)
		assert.Equal(t, files.MaxURLLifetime, settings.TenantData.Config.ExportURLTTL)
	})

	t.Run("it works: an export of a tenant, and the URL to it", func(t *testing.T) {
		settings, err := config.Configure(ctx, newFilesConfig(t,
			memoryFiles(t, `download_mode = "endpoint"`)+tenantDataSection(`export_url_ttl = "2h"`, `export_retention = "48h"`)))
		require.NoError(t, err)
		service := settings.TenantData
		require.NoError(t, settings.Storage.PutTenant(ctx, &store.Tenant{OrgId: filesTestOrg, Path: store.OrgPathLabel(filesTestOrg), Slug: "acme", OrgKey: "acme"}))

		job, err := service.RequestExport(ctx, filesTestOrg, "svc:provisioner", false)
		require.NoError(t, err)
		ran, err := service.RunOnce(ctx)
		require.NoError(t, err)
		require.True(t, ran)

		done, err := service.GetJob(ctx, filesTestOrg, job.Id)
		require.NoError(t, err)
		require.Equal(t, store.TenantDataJobSucceeded, done.Status)
		assert.Equal(t, int64(1), done.Counts["tenant"])

		record, err := settings.Storage.GetFile(ctx, *done.FileId)
		require.NoError(t, err)
		assert.Equal(t, store.FileKindExport, record.Kind)
		require.NotNil(t, record.ExpiresAt)
		assert.WithinDuration(t, time.Now().Add(48*time.Hour), *record.ExpiresAt, time.Minute)

		downloadURL, expires, err := service.DownloadURL(ctx, done)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(downloadURL, "https://files.example.com/"), "the endpoint of the manager")
		assert.WithinDuration(t, time.Now().Add(2*time.Hour), expires, time.Minute)
	})
}

// What is wrong with [tenant_data] is said when the manager starts, with the key, whether
// the file store is on or not.
func TestConfigureTenantDataNamesTheKeyOfWhatItRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		line string
		want string
	}{
		"a lifetime that is no duration":  {`export_url_ttl = "soon"`, "failed to parse tenant_data.export_url_ttl"},
		"an empty lifetime":               {`export_url_ttl = ""`, "failed to parse tenant_data.export_url_ttl"},
		"no lifetime":                     {`export_url_ttl = "0s"`, "tenant_data.export_url_ttl must be positive: 0s"},
		"a negative lifetime":             {`export_url_ttl = "-1h"`, "tenant_data.export_url_ttl must be positive: -1h"},
		"a lifetime of more than a week":  {`export_url_ttl = "169h"`, "tenant_data.export_url_ttl must be 168h0m0s at most: 169h"},
		"a retention that is no duration": {`export_retention = "a month"`, "failed to parse tenant_data.export_retention"},
		"an empty retention":              {`export_retention = ""`, "failed to parse tenant_data.export_retention"},
		"exports kept for ever":           {`export_retention = "0s"`, "tenant_data.export_retention must be positive: 0s"},
		"a negative retention":            {`export_retention = "-720h"`, "tenant_data.export_retention must be positive: -720h"},
	} {
		for with, section := range map[string]func(t *testing.T) string{
			"without a file store": func(*testing.T) string { return "" },
			"with a file store":    func(t *testing.T) string { return memoryFiles(t) },
		} {
			t.Run(name+" "+with+" "+strconv.Quote(tc.line), func(t *testing.T) {
				settings, err := config.Configure(context.TODO(), newFilesConfig(t, section(t)+tenantDataSection(tc.line)))
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.want)
				assert.Nil(t, settings)
				assert.NotContains(t, err.Error(), filesSigningKey)
			})
		}
	}
}

// The Firestore storage keeps no jobs: the manager starts as before, without the service.
func TestConfigureTenantDataWithFirestore(t *testing.T) {
	t.Setenv("FIRESTORE_EMULATOR_HOST", "localhost:8080")
	cfg := newFilesConfig(t, "")
	cfg.Storage.Type = "firestore"
	cfg.Storage.FirestoreStorage = &config.FirestoreStorageConfig{ProjectId: "test-project-id"}

	settings, err := config.Configure(context.TODO(), cfg)
	require.NoError(t, err)
	assert.Nil(t, settings.TenantData)

	// and what is wrong with the section is still said
	cfg.TenantData.ExportRetention = "never"
	_, err = config.Configure(context.TODO(), cfg)
	require.ErrorContains(t, err, "tenant_data.export_retention")
}
