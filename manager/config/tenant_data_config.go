// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

// TenantDataConfig configures the exports of the data of a tenant that the control plane
// asks for. An export is a file of the file store: without [files] there are none. The
// legal archive of a tenant has a section of its own ([legal_archive]).
type TenantDataConfig struct {
	// ExportURLTTL is how long the URL to an export works.
	ExportURLTTL string `mapstructure:"export_url_ttl" toml:"export_url_ttl"`
	// ExportRetention is how long the file of an export is kept after it was written.
	ExportRetention string `mapstructure:"export_retention" toml:"export_retention"`
}

// tenantDataSettings is [tenant_data] as it was read.
type tenantDataSettings struct {
	exportURLTTL    time.Duration
	exportRetention time.Duration
}

// parseTenantDataConfig checks [tenant_data]. It is checked whether the file store is on
// or not, so that what is wrong with it is said when the manager starts. An error names
// the key in the TOML file.
func parseTenantDataConfig(cfg *TenantDataConfig) (tenantDataSettings, error) {
	var parsed tenantDataSettings
	var err error
	if parsed.exportURLTTL, err = parsePositiveDuration("tenant_data.export_url_ttl", cfg.ExportURLTTL, false); err != nil {
		return parsed, err
	}
	if parsed.exportURLTTL > files.MaxURLLifetime {
		return parsed, fmt.Errorf("tenant_data.export_url_ttl must be %s at most: %s", files.MaxURLLifetime, cfg.ExportURLTTL)
	}
	// an export that is kept for ever would never be cleaned up: it holds the data of a
	// tenant
	if parsed.exportRetention, err = parsePositiveDuration("tenant_data.export_retention", cfg.ExportRetention, false); err != nil {
		return parsed, err
	}
	return parsed, nil
}

// getTenantDataService creates what asks for and runs the exports, the legal archives
// and the purges of the data of the tenants. It is nil with Firestore storage, which
// keeps no jobs. provider is nil when [files] is not enabled: the service refuses every
// export then. archive is nil when [legal_archive] is not enabled: the service refuses
// every archive then. A purge needs neither. resolver is the tenant resolver of this
// manager: a purge makes it forget the tenant at once, and waits until the resolvers of
// the other instances have forgotten it too.
func getTenantDataService(settings tenantDataSettings, legalArchive legalArchiveSettings, storageType string, engine store.Engine,
	provider *files.Provider, archive *files.ArchiveProvider, emitter events.Emitter, resolver *tenancy.Resolver) (*tenantdata.Service, error) {
	if storageType == "firestore" {
		slog.Warn("the data of a tenant cannot be exported or archived: the firestore storage keeps no jobs for it")
		return nil, nil
	}
	if emitter == nil {
		emitter = events.NopEmitter{}
	}
	service, err := tenantdata.NewService(engine, provider, emitter, clock.RealClock{}, tenantdata.Config{
		ExportURLTTL:     settings.exportURLTTL,
		ArchivePrefix:    legalArchive.prefix,
		ArchiveRetention: legalArchive.defaultRetention,
	})
	if err != nil {
		return nil, err
	}
	service.Archive = archive
	if resolver != nil {
		service.Invalidate = resolver.Invalidate
		// the resolvers of the other instances forget the tenant after their TTL; what
		// records about the charge stations keeps the org that it read until then for its
		// own TTL
		service.PurgeWait = resolver.CacheLifetime() + msglog.DefaultOrgCacheTTL + tenantdata.PurgeRefuseMargin
	}
	return service, nil
}
