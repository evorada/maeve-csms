// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
)

const legacyOcpi = `
[ocpi]
addr = ":9411"
external_url = "http://localhost:9411"
country_code = "GB"
party_id = "TWK"
`

const multiPartyOcpi = `
[ocpi]
mode = "multi_party"
addr = ":9411"
public_url_template = "https://{slug}.ocpi.example.com"

[ocpi.peer]
egress_proxy_url = "http://egress-proxy.example.com:3128"

[ocpi.tokens]
active_key = "k1"
`

func TestConfigureOcpi(t *testing.T) {
	key1 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	key2 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		t.Helper()
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}
	configure := func(t *testing.T, toml string) (*config.Config, error) {
		t.Helper()
		return config.Configure(context.TODO(), newConfig(t, toml))
	}

	t.Run("no [ocpi]: OCPI is off", func(t *testing.T) {
		settings, err := configure(t, "")
		require.NoError(t, err)
		assert.Empty(t, settings.OcpiMode)
		assert.Nil(t, settings.OcpiApi)
		assert.Nil(t, settings.OcpiPeer)
	})

	t.Run("no mode is legacy, as before", func(t *testing.T) {
		cfg := newConfig(t, legacyOcpi)
		assert.Equal(t, config.OcpiModeLegacy, cfg.Ocpi.Mode)
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		assert.Equal(t, config.OcpiModeLegacy, settings.OcpiMode)
		assert.NotNil(t, settings.OcpiApi)
		assert.Nil(t, settings.OcpiPeer)
		assert.Nil(t, settings.OcpiTokenSealer)
		assert.Nil(t, settings.OcpiConnections, "no connection operations: they answer 404")
	})

	t.Run("legacy needs its keys", func(t *testing.T) {
		for _, key := range []string{"external_url", "country_code", "party_id"} {
			toml := strings.Replace(legacyOcpi, key+" =", "# "+key+" =", 1)
			_, err := configure(t, toml)
			assert.ErrorContains(t, err, "required_if", key)
		}
	})

	t.Run("a config built in code gets the mode and the defaults", func(t *testing.T) {
		cfg := newTestConfig(t)
		cfg.Ocpi = &config.OcpiConfig{Addr: ":9411", ExternalURL: "http://localhost:9411", CountryCode: "GB", PartyId: "TWK"}
		require.NoError(t, cfg.Validate())
		assert.Equal(t, config.OcpiModeLegacy, cfg.Ocpi.Mode)
		assert.Equal(t, int64(1<<20), cfg.Ocpi.MaxRequestBytes)
	})

	t.Run("unknown mode", func(t *testing.T) {
		_, err := configure(t, strings.Replace(legacyOcpi, "[ocpi]", "[ocpi]\nmode = \"both\"", 1))
		assert.ErrorContains(t, err, "oneof")
	})

	t.Run("multi_party with the defaults", func(t *testing.T) {
		t.Setenv("OCPI_TOKEN_KEYS", "k1:"+key1)
		cfg := newConfig(t, multiPartyOcpi)
		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)
		assert.Equal(t, config.OcpiModeMultiParty, settings.OcpiMode)
		assert.Nil(t, settings.OcpiApi, "the legacy server is off")
		assert.Equal(t, cpo.Config{
			PublicURLTemplate: "https://{slug}.ocpi.example.com",
			MaxRequestBytes:   1 << 20,
			DefaultLimit:      100,
			MaxLimit:          100,
			TokenALifetime:    720 * time.Hour,
		}, settings.OcpiCpo)
		assert.Equal(t, "30s", cfg.Ocpi.Peer.Timeout)
		assert.Equal(t, int64(16<<20), cfg.Ocpi.Peer.MaxResponseBytes)
		assert.Equal(t, "env:OCPI_TOKEN_KEYS", cfg.Ocpi.Tokens.Keys)
		require.NotNil(t, settings.OcpiPeer)
		require.NotNil(t, settings.OcpiTokenSealer)
		sealed, err := settings.OcpiTokenSealer.Seal("a token")
		require.NoError(t, err)
		assert.Equal(t, "k1", sealed.KeyId)
		require.NotNil(t, settings.OcpiConnections)
		assert.Equal(t, connections.Config{PublicURLTemplate: "https://{slug}.ocpi.example.com"}, settings.OcpiConnections.Config,
			"no internal_host_suffix: the internal kind is refused")
		assert.Same(t, settings.OcpiPeer, settings.OcpiConnections.Peer)
	})

	t.Run("multi_party with every setting", func(t *testing.T) {
		t.Setenv("MY_OCPI_KEYS", "k1:"+key1+",k2:"+key2)
		settings, err := configure(t, `
[ocpi]
mode = "multi_party"
addr = ":9411"
public_url_template = "http://{slug}.ocpi.localhost:9411/"
max_request_bytes = 2048

[ocpi.peer]
allow_direct = true
allow_http = true
timeout = "5s"
max_response_bytes = 4096
internal_host_suffix = ".ocpi.example.com"

[ocpi.tokens]
keys = "env:MY_OCPI_KEYS"
active_key = "k2"
token_a_lifetime = "24h"

[ocpi.pagination]
default_limit = 20
max_limit = 50
`)
		require.NoError(t, err)
		assert.Equal(t, cpo.Config{
			PublicURLTemplate: "http://{slug}.ocpi.localhost:9411",
			MaxRequestBytes:   2048,
			DefaultLimit:      20,
			MaxLimit:          50,
			TokenALifetime:    24 * time.Hour,
		}, settings.OcpiCpo)
		sealed, err := settings.OcpiTokenSealer.Seal("a token")
		require.NoError(t, err)
		assert.Equal(t, "k2", sealed.KeyId, "the active key seals")
		assert.Equal(t, connections.Config{PublicURLTemplate: "http://{slug}.ocpi.localhost:9411", InternalHostSuffix: ".ocpi.example.com"},
			settings.OcpiConnections.Config)
	})

	t.Run("multi_party refuses", func(t *testing.T) {
		for name, tc := range map[string]struct {
			keys, from, to, want string
		}{
			"without a template": {
				from: `public_url_template = "https://{slug}.ocpi.example.com"`, to: "",
				want: "PublicURLTemplate",
			},
			"a template without the slug in the host": {
				from: `"https://{slug}.ocpi.example.com"`, to: `"https://ocpi.example.com/{slug}"`,
				want: "ocpi.public_url_template must have {slug} once, in its host",
			},
			"a template with a path": {
				from: `"https://{slug}.ocpi.example.com"`, to: `"https://{slug}.ocpi.example.com/ocpi"`,
				want: "ocpi.public_url_template must not have",
			},
			"a template that is not http": {
				from: `"https://{slug}.ocpi.example.com"`, to: `"ftp://{slug}.ocpi.example.com"`,
				want: "ocpi.public_url_template must be an http or https URL",
			},
			"no egress proxy without allow_direct": {
				from: `egress_proxy_url = "http://egress-proxy.example.com:3128"`, to: "",
				want: "ocpi.peer.egress_proxy_url is required",
			},
			"an egress proxy that is not a URL": {
				from: `"http://egress-proxy.example.com:3128"`, to: `"egress-proxy.example.com:3128"`,
				want: "egress_proxy_url",
			},
			"no active key": {
				from: `active_key = "k1"`, to: "",
				want: "ocpi.tokens.active_key is required",
			},
			"an empty key set": {
				keys: "",
				want: "ocpi.tokens.keys",
			},
			"a key set that is not one": {
				keys: "k1=" + key1,
				want: "ocpi.tokens.keys",
			},
			"a key that is too short": {
				keys: "k1:" + base64.StdEncoding.EncodeToString([]byte("short")),
				want: "ocpi.tokens.keys",
			},
			"an active key that is not in the set": {
				keys: "k2:" + key2,
				want: `the active key "k1" is not in the key set`,
			},
			"a token A lifetime that is not positive": {
				from: `active_key = "k1"`, to: "active_key = \"k1\"\ntoken_a_lifetime = \"-1h\"",
				want: "ocpi.tokens.token_a_lifetime",
			},
			"a page limit above the largest": {
				from: "[ocpi.tokens]", to: "[ocpi.pagination]\ndefault_limit = 200\n\n[ocpi.tokens]",
				want: "ocpi.pagination",
			},
			"an internal host suffix without a dot": {
				from: `egress_proxy_url = "http://egress-proxy.example.com:3128"`,
				to:   "egress_proxy_url = \"http://egress-proxy.example.com:3128\"\ninternal_host_suffix = \"ocpi.example.com\"",
				want: "ocpi.peer.internal_host_suffix must start with a dot",
			},
		} {
			t.Run(name, func(t *testing.T) {
				keys := "k1:" + key1
				if tc.from == "" {
					keys = tc.keys
				}
				t.Setenv("OCPI_TOKEN_KEYS", keys)
				toml := multiPartyOcpi
				if tc.from != "" {
					require.Contains(t, toml, tc.from)
					toml = strings.Replace(toml, tc.from, tc.to, 1)
				}
				_, err := configure(t, toml)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
				assert.NotContains(t, err.Error(), key1, "an error never shows a key")
				assert.NotContains(t, err.Error(), key2)
			})
		}
	})

	t.Run("multi_party refuses the firestore storage", func(t *testing.T) {
		t.Setenv("OCPI_TOKEN_KEYS", "k1:"+key1)
		cfg := newConfig(t, multiPartyOcpi)
		cfg.Storage.Type = "firestore"
		cfg.Storage.FirestoreStorage = &config.FirestoreStorageConfig{ProjectId: "test-project-id"}
		_, err := config.Configure(context.TODO(), cfg)
		assert.ErrorContains(t, err, "the firestore storage keeps none")
	})
}
