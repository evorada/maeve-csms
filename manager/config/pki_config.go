// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// maxCAOrganizationLength is the most characters of the organization in the subject of a
// certificate (X.520).
const maxCAOrganizationLength = 64

// maxTenantKeyPrefixLength is the most characters of the prefix of the names of the
// tenant keys: it leaves half of the name of a key (pki.MaxKeyNameLength) to what tells
// the keys of the tenants apart.
const maxTenantKeyPrefixLength = pki.MaxKeyNameLength / 2

// PKIConfig configures the keys of the CAs of the station PKI: where the keys of new
// tenant CAs are created, how they are named, and how long the certificates of the tenant
// CAs are valid.
type PKIConfig struct {
	// KeyBackend says where the keys of new tenant CAs are created: "vault-transit" (in
	// the Transit engine of the Vault of [vault]) or "file" (PEM files in FileKeyDir;
	// refused at startup unless the ENVIRONMENT environment variable is "dev").
	KeyBackend string `mapstructure:"key_backend" toml:"key_backend" validate:"omitempty,oneof=vault-transit file"`
	// TransitMount is where the Transit engine is mounted in Vault, and TransitKeyType
	// the type of the keys that are created in it.
	TransitMount   string `mapstructure:"transit_mount" toml:"transit_mount"`
	TransitKeyType string `mapstructure:"transit_key_type" toml:"transit_key_type" validate:"omitempty,oneof=ecdsa-p256 ecdsa-p384 ecdsa-p521"`
	// FileKeyDir is the directory of the key files of the "file" key backend.
	FileKeyDir string `mapstructure:"file_key_dir" toml:"file_key_dir"`
	// TenantKeyPrefix is what the names of the keys of the tenant CAs start with. The
	// policy of the manager in Vault allows it the keys of this prefix.
	TenantKeyPrefix string `mapstructure:"tenant_key_prefix" toml:"tenant_key_prefix"`
	// IntermediateValidity is how long the certificate of a tenant CA is valid, and
	// RotateBefore how long before its end the tenant CA gets its next certificate.
	IntermediateValidity string `mapstructure:"intermediate_validity" toml:"intermediate_validity"`
	RotateBefore         string `mapstructure:"rotate_before" toml:"rotate_before"`
	// AutoProvision says whether a tenant gets its CA as soon as it needs one, or only
	// when its first certificate is signed.
	AutoProvision bool `mapstructure:"auto_provision" toml:"auto_provision"`
	// CAOrganization is the organization (O) in the subject of the certificates of the
	// tenant CAs. Their subject has no organization when it is empty.
	CAOrganization string `mapstructure:"ca_organization" toml:"ca_organization"`
}

// PKI is the key management of the station PKI with its settings.
type PKI struct {
	// Keys turns the key references of the CAs into signers and creates the keys of new
	// tenant CAs. It always exists: without a key backend its calls fail with
	// pki.ErrKeyBackendUnavailable.
	Keys *pki.MultiKeyManager
	// Vault is the connection to Vault, nil without [vault] address. Whoever starts the
	// manager runs it (Run), which keeps its token renewed; without that it logs in when
	// a key is used.
	Vault *pki.VaultClient
	// TenantKeyPrefix is what the names of the keys of the tenant CAs start with.
	TenantKeyPrefix string
	// IntermediateValidity is how long the certificate of a tenant CA is valid.
	IntermediateValidity time.Duration
	// RotateBefore is how long before the end of its certificate a tenant CA gets its
	// next one.
	RotateBefore time.Duration
	// AutoProvision says whether a tenant gets its CA as soon as it needs one.
	AutoProvision bool
	// CAOrganization is the organization in the subject of the tenant CAs, or empty.
	CAOrganization string

	// Provisioner creates, renews and revokes the CAs of the tenants on the storage of
	// the manager. ConfigurePKI leaves it nil: ConfigureTenantCAs creates it once there
	// is a storage.
	Provisioner *pki.TenantCAProvisioner
	// AutoProvisioner creates the CA of a tenant in the background as soon as the
	// tenant needs one. It is nil, and does nothing, when auto_provision is off or no
	// key backend creates keys. Whoever starts the manager runs it (Run).
	AutoProvisioner *pki.AutoProvisioner
}

// ConfigureTenantCAs creates what creates the CAs of the tenants (Provisioner and
// AutoProvisioner) on a storage. defaultOrgId is the org of a manager that runs for one
// tenant, which needs no tenant record to get its CA; it is empty when every org is a
// tenant. Nothing is read or written here.
func (p *PKI) ConfigureTenantCAs(engine store.Engine, emitter events.Emitter, defaultOrgId string) {
	p.Provisioner = &pki.TenantCAProvisioner{
		Trust:   engine,
		Tenants: engine,
		Keys:    p.Keys,
		Tx:      engine,
		Events:  emitter,
		Clock:   clock.RealClock{},
		Config: pki.CAConfig{
			TenantKeyPrefix:      p.TenantKeyPrefix,
			IntermediateValidity: p.IntermediateValidity,
			RotateBefore:         p.RotateBefore,
			CAOrganization:       p.CAOrganization,
			DefaultOrgId:         defaultOrgId,
		},
	}
	p.AutoProvisioner = nil
	switch {
	case !p.AutoProvision:
	case !p.Keys.CanCreateSigningKeys():
		slog.Debug("tenant CAs are not created automatically: no key backend that creates signing keys is configured")
	default:
		p.AutoProvisioner = pki.NewAutoProvisioner(p.Provisioner)
	}
}

// RotateJob returns the job that renews the CAs of the tenants. There is none (false)
// for a manager that cannot create the key of a tenant CA: the job would have nothing
// that it could do.
func (p *PKI) RotateJob() (jobs.Job, bool) {
	if p == nil || p.Provisioner == nil || !p.Keys.CanCreateSigningKeys() {
		return jobs.Job{}, false
	}
	return p.Provisioner.Job(), true
}

// ConfigurePKI checks [vault] and [pki] and creates the key management of the station
// PKI. It asks nothing of Vault and reads no key: with the defaults of both sections it
// creates a key manager without a key backend, and a Vault that cannot be reached makes
// the calls that use a key in Vault fail, not this one.
func ConfigurePKI(cfg *BaseConfig) (*PKI, error) {
	settings, err := parsePKIConfig(&cfg.PKI)
	if err != nil {
		return nil, err
	}
	settings.Vault, err = getVaultClient(&cfg.Vault)
	if err != nil {
		return nil, err
	}
	settings.Keys, err = getKeyManager(&cfg.PKI, settings.Vault)
	if err != nil {
		return nil, err
	}
	return settings, nil
}

// parsePKIConfig checks the settings of [pki] that do not depend on the key backend and
// returns them.
func parsePKIConfig(cfg *PKIConfig) (*PKI, error) {
	if cfg.TenantKeyPrefix == "" {
		return nil, errors.New("pki tenant_key_prefix must not be empty: the policy of the manager in Vault allows it the keys of a prefix")
	}
	if len(cfg.TenantKeyPrefix) > maxTenantKeyPrefixLength {
		return nil, fmt.Errorf("pki tenant_key_prefix must have %d characters at most", maxTenantKeyPrefixLength)
	}
	// a name that starts with the prefix must be the name of a key
	if err := pki.ValidateKeyName(cfg.TenantKeyPrefix + "0"); err != nil {
		return nil, fmt.Errorf("pki tenant_key_prefix %q cannot start the name of a key: letters, digits, '_', '-' and '.' are allowed, and the first must not be '-' or '.'", cfg.TenantKeyPrefix)
	}
	validity, err := parsePositiveDuration("pki intermediate_validity", cfg.IntermediateValidity, false)
	if err != nil {
		return nil, err
	}
	rotateBefore, err := parsePositiveDuration("pki rotate_before", cfg.RotateBefore, false)
	if err != nil {
		return nil, err
	}
	if rotateBefore >= validity {
		return nil, fmt.Errorf("pki rotate_before (%s) must be shorter than intermediate_validity (%s)", cfg.RotateBefore, cfg.IntermediateValidity)
	}
	if !utf8.ValidString(cfg.CAOrganization) || utf8.RuneCountInString(cfg.CAOrganization) > maxCAOrganizationLength ||
		strings.ContainsFunc(cfg.CAOrganization, unicode.IsControl) || strings.TrimSpace(cfg.CAOrganization) != cfg.CAOrganization {
		return nil, fmt.Errorf("pki ca_organization must be a text of %d characters at most, without control characters and without white space around it", maxCAOrganizationLength)
	}
	return &PKI{
		TenantKeyPrefix:      cfg.TenantKeyPrefix,
		IntermediateValidity: validity,
		RotateBefore:         rotateBefore,
		AutoProvision:        cfg.AutoProvision,
		CAOrganization:       cfg.CAOrganization,
	}, nil
}

// getKeyManager creates what resolves the key references of the CAs and creates the keys
// of new tenant CAs:
//   - gcp-secret:// references are always resolved, from Google Secret Manager;
//   - vault-transit:// references are resolved when [vault] has an address, and with the
//     "vault-transit" key backend the keys are created there;
//   - file:// references are resolved, and the keys created as files, with the "file" key
//     backend only.
//
// With the "vault-transit" key backend and no Vault, no key can be created: a caller is
// told so (pki.ErrKeyBackendUnavailable), the manager starts as before.
func getKeyManager(cfg *PKIConfig, vault *pki.VaultClient) (*pki.MultiKeyManager, error) {
	keys := &pki.MultiKeyManager{
		Resolvers: map[string]pki.KeyResolver{
			pki.SchemeGCPSecret: &pki.SecretKeyResolver{Source: googleSecret},
		},
	}

	var transit *pki.VaultTransitKeyManager
	if vault != nil {
		var err error
		transit, err = pki.NewVaultTransitKeyManager(vault, cfg.TransitMount, cfg.TransitKeyType)
		if err != nil {
			return nil, fmt.Errorf("pki transit_mount and transit_key_type: %w", err)
		}
		keys.Resolvers[pki.SchemeVaultTransit] = transit
	}

	switch cfg.KeyBackend {
	case pki.SchemeVaultTransit:
		if cfg.FileKeyDir != "" {
			slog.Warn(`pki file_key_dir is not used: the key backend is not "file"`)
		}
		if transit != nil {
			keys.Create = transit
		}
	case pki.SchemeFile:
		if !DevEnvironment() {
			return nil, errors.New(`pki key_backend "file" needs the ENVIRONMENT environment variable to be "dev"`)
		}
		if cfg.FileKeyDir == "" {
			return nil, errors.New(`pki key_backend "file" needs file_key_dir, the directory of the key files`)
		}
		dir, err := filepath.Abs(cfg.FileKeyDir)
		if err != nil {
			return nil, fmt.Errorf("pki file_key_dir: %w", err)
		}
		files := &pki.FileKeyManager{Dir: dir}
		keys.Create = files
		keys.Resolvers[pki.SchemeFile] = files
		slog.Warn("the keys of new tenant CAs are created as files (development only)", "file_key_dir", dir)
	default:
		return nil, fmt.Errorf("unknown pki key_backend: %s", cfg.KeyBackend)
	}
	return keys, nil
}

// googleSecret reads a version of a secret of Google Secret Manager, with the application
// default credentials of the manager.
func googleSecret(ctx context.Context, name string) (string, error) {
	return services.GoogleSecretSource{SecretName: name}.GetData(ctx)
}

// PKICommands is what the pki commands of the manager work with: the storage and the
// station PKI on it.
type PKICommands struct {
	Storage store.Engine
	PKI     *PKI
}

// Close gives the connections of the storage back.
func (c *PKICommands) Close() {
	if closer, ok := c.Storage.(interface{ Close() }); ok {
		closer.Close()
	}
}

// ConfigurePKICommands creates what the pki commands of the manager work with, from the
// configuration of the manager: the storage, the key management and what creates the CAs
// of the tenants. Nothing else of the manager is created: no listener, no connection to
// MQTT or NATS, no job.
//
// The commands work on the database of the manager as it is: the migrations are never
// run here, whatever the configuration says. Only the postgres storage keeps a station
// PKI: the others are refused. The events of the commands are stored in the outbox like
// those of the manager, which publishes them.
func ConfigurePKICommands(ctx context.Context, cfg *BaseConfig) (*PKICommands, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Storage.Type != "postgres" {
		return nil, fmt.Errorf("the pki commands need the postgres storage: the %s storage keeps no station PKI between two commands", cfg.Storage.Type)
	}
	settings, err := ConfigurePKI(cfg)
	if err != nil {
		return nil, err
	}
	// the tenant CAs of the commands are created with the validity of the certificates
	// that tenant_local signs with them in the manager
	var leafValidity time.Duration
	if tenantLocal := signingTenantLocal(&cfg.ChargeStationCertProvider); tenantLocal != nil {
		leafValidity, err = tenantLocalValidity(tenantLocal.TenantLocal, settings)
		if err != nil {
			return nil, err
		}
	}
	tenantCacheTTL, err := time.ParseDuration(cfg.Tenancy.CacheTTL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse tenancy cache ttl: %s", err)
	}

	storage := cfg.Storage
	postgresStorage := *cfg.Storage.PostgresStorage
	postgresStorage.RunMigrations = false
	storage.PostgresStorage = &postgresStorage
	engine, err := getStorage(ctx, &storage, &cfg.MessageLog)
	if err != nil {
		return nil, err
	}

	mode := tenancy.Mode(cfg.Tenancy.Mode)
	resolver := &tenancy.Resolver{
		Mode:         mode,
		Tenants:      engine,
		Stations:     engine,
		DefaultOrgId: cfg.Tenancy.DefaultOrgId,
		Clock:        clock.RealClock{},
		CacheTTL:     tenantCacheTTL,
	}
	settings.ConfigureTenantCAs(engine, getEventEmitter(&cfg.Events, cfg.Storage.Type, engine, resolver),
		tenantCADefaultOrg(mode, cfg.Tenancy.DefaultOrgId))
	settings.Provisioner.Config.LeafValidity = leafValidity
	return &PKICommands{Storage: engine, PKI: settings}, nil
}
