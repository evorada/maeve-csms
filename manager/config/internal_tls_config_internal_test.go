// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"golang.org/x/exp/slog"
)

// captureWarnings sends the log to a buffer until the test ends.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logged
}

func validInternalTLSConfig() *InternalTLSConfig {
	return &InternalTLSConfig{
		CertFile:           "/certificates/manager-internal.pem",
		KeyFile:            "/certificates/manager-internal.key",
		ClientCAFiles:      []string{"/certificates/internal-ca.pem"},
		GatewayClientNames: []string{"spiffe://example.org/maeve-gateway"},
	}
}

func TestParseInternalTLSConfig(t *testing.T) {
	t.Run("multi-tenant mode needs internal TLS outside development", func(t *testing.T) {
		for _, environment := range []string{"", "prod", "Dev", "development"} {
			t.Setenv("ENVIRONMENT", environment)
			settings, err := parseInternalTLSConfig(nil, tenancy.ModeMulti)
			require.Error(t, err, environment)
			assert.ErrorContains(t, err, `tenancy mode "multi" needs [api.internal_tls]`)
			assert.Nil(t, settings)
		}
	})

	t.Run("multi-tenant mode without internal TLS warns in development", func(t *testing.T) {
		t.Setenv("ENVIRONMENT", "dev")
		logged := captureWarnings(t)
		settings, err := parseInternalTLSConfig(nil, tenancy.ModeMulti)
		require.NoError(t, err)
		assert.Nil(t, settings)
		assert.Equal(t, 1, strings.Count(logged.String(), "level=WARN"))
		assert.Contains(t, logged.String(), `msg="internal API is unauthenticated (dev mode)"`)
	})

	t.Run("single-tenant mode works without internal TLS, and without a warning", func(t *testing.T) {
		for _, environment := range []string{"", "dev"} {
			t.Setenv("ENVIRONMENT", environment)
			logged := captureWarnings(t)
			settings, err := parseInternalTLSConfig(nil, tenancy.ModeSingle)
			require.NoError(t, err)
			assert.Nil(t, settings)
			assert.Empty(t, logged.String())
		}
	})

	t.Run("internal TLS in either mode, also outside development", func(t *testing.T) {
		t.Setenv("ENVIRONMENT", "")
		for _, mode := range []tenancy.Mode{tenancy.ModeSingle, tenancy.ModeMulti} {
			cfg := validInternalTLSConfig()
			cfg.ClientCAFiles = append(cfg.ClientCAFiles, "/certificates/next-internal-ca.pem")
			cfg.GatewayClientNames = append(cfg.GatewayClientNames, "gateway.internal.example")
			settings, err := parseInternalTLSConfig(cfg, mode)
			require.NoError(t, err)
			assert.Equal(t, &InternalTLSSettings{
				CertFile:           "/certificates/manager-internal.pem",
				KeyFile:            "/certificates/manager-internal.key",
				ClientCAFiles:      []string{"/certificates/internal-ca.pem", "/certificates/next-internal-ca.pem"},
				GatewayClientNames: []string{"spiffe://example.org/maeve-gateway", "gateway.internal.example"},
			}, settings)

			// the settings do not share the lists of the configuration
			cfg.GatewayClientNames[0] = "changed"
			assert.Equal(t, "spiffe://example.org/maeve-gateway", settings.GatewayClientNames[0])
		}
	})

	for name, test := range map[string]struct {
		change  func(cfg *InternalTLSConfig)
		wantErr string
	}{
		"no gateway client names":      {func(cfg *InternalTLSConfig) { cfg.GatewayClientNames = nil }, "needs gateway_client_names"},
		"an empty list of names":       {func(cfg *InternalTLSConfig) { cfg.GatewayClientNames = []string{} }, "needs gateway_client_names"},
		"an empty name":                {func(cfg *InternalTLSConfig) { cfg.GatewayClientNames = append(cfg.GatewayClientNames, "") }, `gateway_client_names has the name ""`},
		"a name with a space":          {func(cfg *InternalTLSConfig) { cfg.GatewayClientNames = []string{" maeve-gateway"} }, `gateway_client_names has the name " maeve-gateway"`},
		"no certificate file":          {func(cfg *InternalTLSConfig) { cfg.CertFile = "" }, "needs cert_file"},
		"no key file":                  {func(cfg *InternalTLSConfig) { cfg.KeyFile = " " }, "needs key_file"},
		"no client CA file":            {func(cfg *InternalTLSConfig) { cfg.ClientCAFiles = nil }, "needs client_ca_files"},
		"an empty client CA file name": {func(cfg *InternalTLSConfig) { cfg.ClientCAFiles = append(cfg.ClientCAFiles, "") }, "client_ca_files has an empty file name"},
	} {
		t.Run(name, func(t *testing.T) {
			// development does not make a broken section acceptable
			t.Setenv("ENVIRONMENT", "dev")
			for _, mode := range []tenancy.Mode{tenancy.ModeSingle, tenancy.ModeMulti} {
				cfg := validInternalTLSConfig()
				test.change(cfg)
				settings, err := parseInternalTLSConfig(cfg, mode)
				require.Error(t, err)
				assert.ErrorContains(t, err, "[api.internal_tls]")
				assert.ErrorContains(t, err, test.wantErr)
				assert.Nil(t, settings)
			}
		})
	}
}
