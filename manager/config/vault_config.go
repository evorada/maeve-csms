// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/pki"
)

// VaultConfig configures the connection to HashiCorp Vault, which holds the keys of the
// CAs of the station PKI. Without an address the manager has no connection to Vault.
type VaultConfig struct {
	// Address is the URL of Vault, e.g. "https://vault.vault.svc:8200". Empty: no Vault.
	Address string `mapstructure:"address" toml:"address" validate:"omitempty,http_url"`
	// CACertFile is a PEM file with the CA certificates that the certificate of Vault
	// may chain to. Empty: the CA certificates of the operating system.
	CACertFile string `mapstructure:"ca_cert_file" toml:"ca_cert_file"`
	// Namespace is the namespace of Vault Enterprise, if any.
	Namespace string `mapstructure:"namespace" toml:"namespace"`
	// AuthMethod is "kubernetes" (the manager logs in with the token of its service
	// account) or "token" (a token from the environment; refused at startup unless the
	// ENVIRONMENT environment variable is "dev").
	AuthMethod string `mapstructure:"auth_method" toml:"auth_method" validate:"omitempty,oneof=kubernetes token"`
	// KubernetesRole is the role of the Kubernetes auth method that the manager logs in
	// as, and KubernetesMount where that auth method is mounted in Vault.
	KubernetesRole  string `mapstructure:"kubernetes_role" toml:"kubernetes_role"`
	KubernetesMount string `mapstructure:"kubernetes_mount" toml:"kubernetes_mount"`
	// ServiceAccountTokenFile is the file with the token of the service account.
	ServiceAccountTokenFile string `mapstructure:"service_account_token_file" toml:"service_account_token_file"`
	// TokenEnv names the environment variable with the token of the "token" auth method.
	TokenEnv string `mapstructure:"token_env" toml:"token_env"`
	// RequestTimeout bounds a request to Vault, and with it a signature.
	RequestTimeout string `mapstructure:"request_timeout" toml:"request_timeout"`
}

// DevEnvironment reports whether the manager runs for development (the ENVIRONMENT
// environment variable is "dev"): only then it accepts the settings, and runs the
// commands, that are not safe elsewhere.
func DevEnvironment() bool {
	return os.Getenv("ENVIRONMENT") == "dev"
}

// getVaultClient checks [vault] and creates the client of Vault that it describes, or
// none when it has no address. Nothing is asked of Vault here: a Vault that cannot be
// reached does not stop the manager, it only leaves the keys in Vault unusable until it
// can be.
func getVaultClient(cfg *VaultConfig) (*pki.VaultClient, error) {
	// the settings are checked whether Vault is used or not
	switch cfg.AuthMethod {
	case pki.VaultAuthKubernetes:
	case pki.VaultAuthToken:
		if !DevEnvironment() {
			return nil, errors.New(`vault auth_method "token" needs the ENVIRONMENT environment variable to be "dev"`)
		}
	default:
		return nil, fmt.Errorf("unknown vault auth_method: %s", cfg.AuthMethod)
	}
	requestTimeout, err := parsePositiveDuration("vault request_timeout", cfg.RequestTimeout, false)
	if err != nil {
		return nil, err
	}
	if cfg.Address == "" {
		return nil, nil
	}

	clientCfg := pki.VaultConfig{
		Address:                 cfg.Address,
		CACertFile:              cfg.CACertFile,
		Namespace:               cfg.Namespace,
		AuthMethod:              cfg.AuthMethod,
		KubernetesRole:          cfg.KubernetesRole,
		KubernetesMount:         cfg.KubernetesMount,
		ServiceAccountTokenFile: cfg.ServiceAccountTokenFile,
		RequestTimeout:          requestTimeout,
	}
	if cfg.AuthMethod == pki.VaultAuthToken {
		if cfg.TokenEnv == "" {
			return nil, errors.New(`vault auth_method "token" needs token_env, the name of the environment variable with the token`)
		}
		clientCfg.Token = os.Getenv(cfg.TokenEnv)
		if clientCfg.Token == "" {
			return nil, fmt.Errorf(`vault auth_method "token": the environment variable %s is not set`, cfg.TokenEnv)
		}
	}
	client, err := pki.NewVaultClient(clientCfg)
	if err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}

	attrs := []any{"address", cfg.Address, "auth_method", cfg.AuthMethod}
	if cfg.AuthMethod == pki.VaultAuthToken {
		slog.Warn("the manager uses Vault with a token from its environment (development only)", attrs...)
	} else {
		slog.Info("the manager uses Vault", append(attrs, "kubernetes_role", cfg.KubernetesRole, "kubernetes_mount", cfg.KubernetesMount)...)
	}
	if !strings.HasPrefix(strings.ToLower(cfg.Address), "https://") {
		slog.Warn("the connection to Vault is not encrypted: its tokens are sent in the clear", "address", cfg.Address)
	}
	return client, nil
}
