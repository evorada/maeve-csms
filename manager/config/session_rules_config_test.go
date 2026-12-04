// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
)

// ruleHandlers returns the handlers of the OCPP 1.6 router that apply the session rules.
func ruleHandlers(t *testing.T, settings *config.Config) (ocpp16.AuthorizeHandler, ocpp16.StartTransactionHandler, ocpp16.MeterValuesHandler) {
	t.Helper()
	router, ok := settings.Ocpp16Handler.(*handlers.Router)
	require.True(t, ok)
	authorize, ok := router.CallRoutes["Authorize"].Handler.(ocpp16.AuthorizeHandler)
	require.True(t, ok)
	start, ok := router.CallRoutes["StartTransaction"].Handler.(ocpp16.StartTransactionHandler)
	require.True(t, ok)
	meterValues, ok := router.CallRoutes["MeterValues"].Handler.(ocpp16.MeterValuesHandler)
	require.True(t, ok)
	return authorize, start, meterValues
}

func TestConfigureSessionRules(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}

	t.Run("defaults", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)

		rules := settings.SessionRules
		require.NotNil(t, rules)
		assert.Equal(t, sessionrules.Config{Enabled: true, FailClosed: false, StopCommandTTL: time.Hour,
			TimeLimitInterval: time.Minute, EventRetention: 8760 * time.Hour}, rules.Config)
		assert.Same(t, settings.Storage, rules.Rules)
		assert.Same(t, settings.Storage, rules.Groups)
		assert.Same(t, settings.Storage, rules.Tokens)
		assert.Same(t, settings.Storage, rules.Tx)
		assert.Same(t, settings.Events, rules.Events)
		require.NotNil(t, settings.Commands)
		assert.Same(t, settings.Commands, rules.Commands, "a session is stopped through the command queue")
		assert.NotNil(t, rules.Clock)
		// what the time limits read
		assert.Same(t, settings.Storage, rules.Transactions)
		assert.Equal(t, sessionrules.AssetStationLocator{Registry: settings.Storage, Assets: settings.Storage}, rules.Locations)
		assert.Equal(t, sessionrules.StatusStoreConnectors{Store: settings.Storage}, rules.Connectors)
		require.NotNil(t, rules.Idle)
		require.NotNil(t, settings.Sessions)
		assert.Same(t, settings.Sessions.Analyzer, rules.Idle, "the analyzer of the sessions")
		assert.Same(t, settings.Storage, rules.RuntimeDetails)

		authorize, start, meterValues := ruleHandlers(t, settings)
		assert.Same(t, rules, authorize.SessionRules)
		assert.Same(t, rules, start.SessionRules)
		assert.Same(t, settings.Storage, start.TokenGroups)
		assert.Same(t, rules, meterValues.SessionRules)
		assert.Same(t, settings.TenantResolver, meterValues.OrgResolver)
	})

	t.Run("overridden", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[session_rules]\nfail_closed = true\nstop_command_ttl = \"30m\"\n"+
			"time_limit_interval = \"30s\"\nevent_retention = \"720h\"\n"))
		require.NoError(t, err)

		require.NotNil(t, settings.SessionRules)
		assert.Equal(t, sessionrules.Config{Enabled: true, FailClosed: true, StopCommandTTL: 30 * time.Minute,
			TimeLimitInterval: 30 * time.Second, EventRetention: 720 * time.Hour}, settings.SessionRules.Config)
	})

	t.Run("disabled", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[session_rules]\nenabled = false\n"))
		require.NoError(t, err)

		assert.Nil(t, settings.SessionRules)
		// no checker at all (a nil interface, not a nil pointer); the token group of a
		// transaction is recorded all the same
		authorize, start, meterValues := ruleHandlers(t, settings)
		assert.True(t, authorize.SessionRules == nil)
		assert.True(t, start.SessionRules == nil)
		assert.True(t, meterValues.SessionRules == nil)
		assert.Same(t, settings.Storage, start.TokenGroups)
	})

	for name, value := range map[string]string{
		"not a duration": "every hour",
		"no unit":        "60",
		"negative":       "-1h",
		"zero":           "0s",
		"empty":          "",
	} {
		for _, key := range []string{"stop_command_ttl", "time_limit_interval", "event_retention"} {
			t.Run(key+" "+name, func(t *testing.T) {
				settings, err := config.Configure(context.TODO(), newConfig(t, "[session_rules]\n"+key+" = \""+value+"\"\n"))
				require.Error(t, err)
				assert.ErrorContains(t, err, "session_rules "+key)
				assert.Nil(t, settings)
			})
		}
	}

	t.Run("stop_command_ttl beyond max_ttl", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[session_rules]\nstop_command_ttl = \"200h\"\n"))
		require.Error(t, err)
		assert.ErrorContains(t, err, "session_rules stop_command_ttl (200h) must not be longer than commands max_ttl (168h0m0s)")
		assert.Nil(t, settings)
	})
}
