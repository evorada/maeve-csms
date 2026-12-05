// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/services"
)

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
	return &PKI{
		TenantKeyPrefix:      cfg.TenantKeyPrefix,
		IntermediateValidity: validity,
		RotateBefore:         rotateBefore,
		AutoProvision:        cfg.AutoProvision,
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
		if !devEnvironment() {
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
