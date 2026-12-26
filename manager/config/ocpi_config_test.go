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

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	ocpicommands "github.com/thoughtworks/maeve-csms/manager/ocpi/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	ocpisessions "github.com/thoughtworks/maeve-csms/manager/ocpi/sessions"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/services"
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
		for action, roaming := range roamingOf(t, settings) {
			assert.True(t, roaming == nil, action)
		}
		assert.True(t, settings.TariffDisplay.Selector.Roaming == nil)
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

		require.NotNil(t, settings.OcpiCommands)
		assert.Equal(t, ocpicommands.Config{ResultTimeout: time.Minute, AuthorizationTTL: 10 * time.Minute, ResponseTimeout: 30 * time.Second},
			settings.OcpiCommands.Config)
		assert.Same(t, settings.Commands, settings.OcpiCommands.Queue)
		require.NotNil(t, settings.OcpiHubs)
		assert.Same(t, settings.OcpiHubs, settings.OcpiCommands.Hubs)
		assert.Contains(t, settings.CommandDispatcher.AfterCompletion, commands.CompletionHook(settings.OcpiCommands))
		assert.Contains(t, settings.CommandDispatcher.AfterSweep, commands.Sweeper(settings.OcpiCommands))
		results, ok := settings.OcpiPushWorker.Renderers[v221.ModuleCommands].(*push.CommandsRenderer)
		require.True(t, ok)
		assert.Equal(t, push.RetryPolicy{MaxAge: 15 * time.Minute, SyncFailedAfter: 10, Answer: true}, results.Retry)

		require.NotNil(t, settings.OcpiPushWorker, "pushes are on by default")
		assert.Equal(t, push.Config{
			Workers: 16, BatchSize: 50, PerConnectionInFlight: 4,
			PollInterval: time.Second, Lease: 2 * time.Minute,
			InitialBackoff: 10 * time.Second, MaxBackoff: time.Hour,
			DeferWhileHeld: 5 * time.Minute, FailedRetention: 720 * time.Hour,
		}, settings.OcpiPushWorker.Config)
		assert.Same(t, settings.OcpiPeer, settings.OcpiPushWorker.Client)
		locations, ok := settings.OcpiPushWorker.Renderers[v221.ModuleLocations].(*push.LocationsRenderer)
		require.True(t, ok)
		assert.Equal(t, push.RetryPolicy{MaxAge: 24 * time.Hour, SyncFailedAfter: 10}, locations.Retry)
		assert.Same(t, settings.OcpiLocations, locations.Locations)
		assert.NotNil(t, settings.OcpiPushEnqueuer)
		assert.Equal(t, push.DefaultConsumer, settings.OcpiPushConsumer)
		require.Len(t, settings.OcpiSyncers, 5)
		assert.Equal(t, v221.ModuleLocations, settings.OcpiSyncers[0].Module())
		assert.Equal(t, v221.ModuleCdrs, settings.OcpiSyncers[1].Module())
		assert.Equal(t, v221.ModuleTariffs, settings.OcpiSyncers[2].Module())
		assert.Same(t, settings.OcpiTokenPuller, settings.OcpiSyncers[3])
		assert.Equal(t, 24*time.Hour, settings.OcpiTokenPuller.Interval)
		assert.Same(t, settings.OcpiHubs, settings.OcpiSyncers[4])
		require.Len(t, settings.OcpiConnections.OnConnected, 2, "a registration pulls the parties of a hub and the tokens")
		tariffPushes, ok := settings.OcpiPushWorker.Renderers[v221.ModuleTariffs].(*push.TariffsRenderer)
		require.True(t, ok)
		assert.Equal(t, push.RetryPolicy{MaxAge: 24 * time.Hour, SyncFailedAfter: 10}, tariffPushes.Retry)
		require.NotNil(t, settings.OcpiLocations.Tariffs)
		assert.Same(t, settings.OcpiLocations.Tariffs, settings.OcpiPushEnqueuer.Tariffs)
		assert.NotNil(t, settings.OcpiPushEnqueuer.Events)

		sessions, ok := settings.OcpiPushWorker.Renderers[v221.ModuleSessions].(*push.SessionsRenderer)
		require.True(t, ok)
		assert.Equal(t, push.RetryPolicy{MaxAge: 24 * time.Hour, SyncFailedAfter: 10}, sessions.Retry)
		cdrs, ok := settings.OcpiPushWorker.Renderers[v221.ModuleCdrs].(*push.CdrsRenderer)
		require.True(t, ok)
		assert.Equal(t, push.RetryPolicy{SyncFailedAfter: 10}, cdrs.Retry, "a CDR is never given up")
		projector, ok := settings.OcpiPushEnqueuer.Sessions.(*ocpisessions.Projector)
		require.True(t, ok)
		assert.Equal(t, ocpisessions.Config{PushMinInterval: time.Minute, DefaultCurrency: "EUR"}, projector.Config)
		authorizer := settings.OcpiTokenAuthorizer
		require.NotNil(t, authorizer)
		assert.Same(t, authorizer, projector.Attributor.Tokens)
		assert.Same(t, settings.OcpiPeer, authorizer.Client)
		assert.Equal(t, 10*time.Minute, authorizer.TTL)
		assert.Equal(t, 5*time.Second, authorizer.RealtimeTimeout)
		assert.True(t, authorizer.HubFallback)
		assert.Same(t, authorizer, settings.SessionRules.Roaming)
		assert.Same(t, authorizer, settings.CdrGenerator.Roaming)
		assert.Same(t, authorizer, settings.TariffDisplay.Roaming)
		assert.Same(t, authorizer, settings.TariffDisplay.Selector.Roaming)
		for action, roaming := range roamingOf(t, settings) {
			assert.Same(t, authorizer, roaming, action)
		}
		assert.NotNil(t, settings.OcpiPushWorker.Authorizations)
	})

	t.Run("multi_party without pushes", func(t *testing.T) {
		t.Setenv("OCPI_TOKEN_KEYS", "k1:"+key1)
		settings, err := configure(t, multiPartyOcpi+"\n[ocpi.push]\nenabled = false\n")
		require.NoError(t, err)
		assert.NotNil(t, settings.OcpiConnections)
		assert.Nil(t, settings.OcpiPushWorker)
		assert.Nil(t, settings.OcpiPushEnqueuer)
		require.Len(t, settings.OcpiSyncers, 2, "the tokens and the parties of a hub are pulled, the sync of the other modules answers 409")
		assert.Equal(t, v221.ModuleTokens, settings.OcpiSyncers[0].Module())
		assert.NotNil(t, settings.OcpiTokenAuthorizer, "the tokens are authorized without pushes too")
		assert.Contains(t, settings.CommandDispatcher.AfterCompletion, commands.CompletionHook(settings.OcpiCommands), "another replica sends the results")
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

[ocpi.push]
enabled = true
workers = 2
batch_size = 10
per_connection_in_flight = 1
poll_interval = "500ms"
lease = "1m"
initial_backoff = "1s"
max_backoff = "10m"
defer_while_held = "1m"
max_age = "0s"
sync_failed_after = 0
failed_retention = "0s"
consumer_durable = "ocpi-push-2"

[ocpi.sessions]
push_min_interval = "0s"
default_currency = "CHF"

[ocpi.authorization]
ttl = "15m"
realtime_timeout = "2s"
hub_fallback = false
token_pull_interval = "0s"

[ocpi.commands]
result_timeout = "90s"
callback_max_age = "5m"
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
		assert.Equal(t, push.Config{
			Workers: 2, BatchSize: 10, PerConnectionInFlight: 1,
			PollInterval: 500 * time.Millisecond, Lease: time.Minute,
			InitialBackoff: time.Second, MaxBackoff: 10 * time.Minute,
			DeferWhileHeld: time.Minute,
		}, settings.OcpiPushWorker.Config, "failed_retention 0s keeps the failed pushes")
		locations := settings.OcpiPushWorker.Renderers[v221.ModuleLocations].(*push.LocationsRenderer)
		assert.Equal(t, push.RetryPolicy{SyncFailedAfter: 10}, locations.Retry,
			"max_age 0s never gives up; sync_failed_after 0 is not set, so the default stays")
		assert.Equal(t, "ocpi-push-2", settings.OcpiPushConsumer)
		assert.Equal(t, ocpisessions.Config{DefaultCurrency: "CHF"}, settings.OcpiPushEnqueuer.Sessions.(*ocpisessions.Projector).Config,
			"push_min_interval 0s pushes every change")
		assert.Zero(t, settings.OcpiTokenPuller.Interval, "no periodic pull")
		assert.Equal(t, 15*time.Minute, settings.OcpiTokenAuthorizer.TTL)
		assert.Equal(t, 2*time.Second, settings.OcpiTokenAuthorizer.RealtimeTimeout)
		assert.False(t, settings.OcpiTokenAuthorizer.HubFallback)
		assert.Equal(t, 90*time.Second, settings.OcpiCommands.Config.ResultTimeout)
		assert.Equal(t, 15*time.Minute, settings.OcpiCommands.Config.AuthorizationTTL)
		assert.Equal(t, 5*time.Minute, settings.OcpiPushWorker.Renderers[v221.ModuleCommands].Policy().MaxAge)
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
			"no push workers": {
				from: "[ocpi.tokens]", to: "[ocpi.push]\nworkers = -1\n\n[ocpi.tokens]",
				want: "ocpi.push: workers (-1)",
			},
			"a push backoff that shrinks": {
				from: "[ocpi.tokens]", to: "[ocpi.push]\ninitial_backoff = \"2h\"\n\n[ocpi.tokens]",
				want: "ocpi.push: max_backoff (1h) must not be less than initial_backoff (2h)",
			},
			"a push lease that ends before the call of a peer": {
				from: "[ocpi.tokens]", to: "[ocpi.push]\nlease = \"30s\"\n\n[ocpi.tokens]",
				want: "ocpi.push.lease (30s) must be longer than ocpi.peer.timeout (30s)",
			},
			"a push lease that is not a duration": {
				from: "[ocpi.tokens]", to: "[ocpi.push]\nlease = \"soon\"\n\n[ocpi.tokens]",
				want: "ocpi.push.lease",
			},
			"a default currency that is not a code": {
				from: "[ocpi.tokens]", to: "[ocpi.sessions]\ndefault_currency = \"eur\"\n\n[ocpi.tokens]",
				want: "ocpi.sessions.default_currency",
			},
			"a push interval of the sessions that is negative": {
				from: "[ocpi.tokens]", to: "[ocpi.sessions]\npush_min_interval = \"-1s\"\n\n[ocpi.tokens]",
				want: "ocpi.sessions.push_min_interval",
			},
			"a pull interval of the tokens that is negative": {
				from: "[ocpi.tokens]", to: "[ocpi.authorization]\ntoken_pull_interval = \"-1s\"\n\n[ocpi.tokens]",
				want: "ocpi.authorization.token_pull_interval",
			},
			"an authorization that expires at once": {
				from: "[ocpi.tokens]", to: "[ocpi.authorization]\nttl = \"0s\"\n\n[ocpi.tokens]",
				want: "ocpi.authorization.ttl",
			},
			"a real-time authorization without time": {
				from: "[ocpi.tokens]", to: "[ocpi.authorization]\nrealtime_timeout = \"0s\"\n\n[ocpi.tokens]",
				want: "ocpi.authorization.realtime_timeout",
			},
			"commands without time for a result": {
				from: "[ocpi.tokens]", to: "[ocpi.commands]\nresult_timeout = \"500ms\"\n\n[ocpi.tokens]",
				want: "ocpi.commands.result_timeout",
			},
			"results that are never sent again": {
				from: "[ocpi.tokens]", to: "[ocpi.commands]\ncallback_max_age = \"0s\"\n\n[ocpi.tokens]",
				want: "ocpi.commands.callback_max_age",
			},
			"commands that the queue does not hold as long": {
				from: "[ocpi.tokens]", to: "[ocpi.commands]\nresult_timeout = \"10000h\"\n\n[ocpi.tokens]",
				want: "must not be longer than commands.max_ttl",
			},
			"a push consumer name with a dot": {
				from: "[ocpi.tokens]", to: "[ocpi.push]\nconsumer_durable = \"ocpi.push\"\n\n[ocpi.tokens]",
				want: "ocpi.push.consumer_durable",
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

// roamingOf is what authorizes the tokens of the eMSPs in the handlers that get a token.
func roamingOf(t *testing.T, settings *config.Config) map[string]services.RoamingAuthorizer {
	t.Helper()
	routes16, routes201 := routerOf(t, settings.Ocpp16Handler).CallRoutes, routerOf(t, settings.Ocpp201Handler).CallRoutes
	return map[string]services.RoamingAuthorizer{
		"1.6 Authorize":          routes16["Authorize"].Handler.(ocpp16.AuthorizeHandler).Roaming,
		"1.6 StartTransaction":   routes16["StartTransaction"].Handler.(ocpp16.StartTransactionHandler).Roaming,
		"1.6 StopTransaction":    routes16["StopTransaction"].Handler.(ocpp16.StopTransactionHandler).Roaming,
		"2.0.1 Authorize":        routes201["Authorize"].Handler.(ocpp201.AuthorizeHandler).TokenAuthService.(*services.OcppTokenAuthService).Roaming,
		"2.0.1 TransactionEvent": routes201["TransactionEvent"].Handler.(ocpp201.TransactionEventHandler).TokenAuthService.(*services.OcppTokenAuthService).Roaming,
	}
}
