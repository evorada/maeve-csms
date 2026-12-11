// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"golang.org/x/exp/slog"
)

// InternalTLSSettings are the checked settings of [api.internal_tls]. The files are read
// when the TLS configuration of the internal listener is created (server.NewInternalTLSConfig),
// before the manager listens.
type InternalTLSSettings struct {
	// CertFile and KeyFile are the PEM files of the server certificate and its key.
	CertFile string
	KeyFile  string
	// ClientCAFiles are the PEM files of the CAs that a client certificate must chain to.
	ClientCAFiles []string
	// GatewayClientNames are the identities that may call the internal API.
	GatewayClientNames []string
}

// parseInternalTLSConfig checks [api.internal_tls]. Without it the internal API answers
// whoever reaches the internal listener, which is refused in multi-tenant mode unless the
// manager runs for development (ENVIRONMENT=dev): the lookups give the password hashes of
// the charge stations of every tenant.
func parseInternalTLSConfig(cfg *InternalTLSConfig, mode tenancy.Mode) (*InternalTLSSettings, error) {
	if cfg == nil {
		if mode == tenancy.ModeMulti {
			if !DevEnvironment() {
				return nil, errors.New(`tenancy mode "multi" needs [api.internal_tls]: the internal API gives the auth details ` +
					`of the charge stations of every tenant and must only answer the gateway (set the ENVIRONMENT environment ` +
					`variable to "dev" to run without it for development)`)
			}
			slog.Warn("internal API is unauthenticated (dev mode)")
		}
		return nil, nil
	}

	if strings.TrimSpace(cfg.CertFile) == "" {
		return nil, errors.New("[api.internal_tls] needs cert_file, the server certificate of the internal listener")
	}
	if strings.TrimSpace(cfg.KeyFile) == "" {
		return nil, errors.New("[api.internal_tls] needs key_file, the key of the server certificate of the internal listener")
	}
	if len(cfg.ClientCAFiles) == 0 {
		return nil, errors.New("[api.internal_tls] needs client_ca_files, the CA certificates that the client certificate of the gateway chains to")
	}
	for _, file := range cfg.ClientCAFiles {
		if strings.TrimSpace(file) == "" {
			return nil, errors.New("[api.internal_tls] client_ca_files has an empty file name")
		}
	}
	if len(cfg.GatewayClientNames) == 0 {
		return nil, errors.New("[api.internal_tls] needs gateway_client_names, the identities of the gateway " +
			`(URI SAN, DNS SAN or common name of its client certificate, e.g. "spiffe://example.org/maeve-gateway"): ` +
			"without them nobody may call the internal API")
	}
	for _, name := range cfg.GatewayClientNames {
		// an identity is compared exactly: one with spaces around it would never match
		if name == "" || strings.TrimSpace(name) != name {
			return nil, fmt.Errorf("[api.internal_tls] gateway_client_names has the name %q: a name must not be empty "+
				"or start or end with a space", name)
		}
	}

	return &InternalTLSSettings{
		CertFile:           cfg.CertFile,
		KeyFile:            cfg.KeyFile,
		ClientCAFiles:      slices.Clone(cfg.ClientCAFiles),
		GatewayClientNames: slices.Clone(cfg.GatewayClientNames),
	}, nil
}
