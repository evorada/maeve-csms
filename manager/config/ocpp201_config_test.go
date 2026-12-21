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
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
)

func TestConfigureOcpp201(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}
	transactionEventsOf := func(t *testing.T, settings *config.Config) ocpp201.TransactionEventHandler {
		t.Helper()
		handler, ok := routerOf(t, settings.Ocpp201Handler).CallRoutes["TransactionEvent"].Handler.(ocpp201.TransactionEventHandler)
		require.True(t, ok)
		return handler
	}

	t.Run("defaults", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)
		handler := transactionEventsOf(t, settings)

		// the cost so far goes to the station at most once a minute, on a change of a cent
		require.NotNil(t, handler.CostUpdates)
		assert.Equal(t, time.Minute, handler.CostUpdates.Interval)
		assert.Equal(t, 0.01, handler.CostUpdates.MinDelta)
		assert.Same(t, settings.Commands, handler.CostUpdates.Commands)
		assert.Equal(t, settings.Events, handler.Events)

		// the tokens are authorised as those of OCPP 1.6: any token where the station
		// accepts any, and with the session rules
		authorize, ok := routerOf(t, settings.Ocpp201Handler).CallRoutes["Authorize"].Handler.(ocpp201.AuthorizeHandler)
		require.True(t, ok)
		for _, auth := range []services.TokenAuthService{handler.TokenAuthService, authorize.TokenAuthService} {
			service, ok := auth.(*services.OcppTokenAuthService)
			require.True(t, ok)
			assert.True(t, service.AllowAnyToken)
			require.NotNil(t, settings.SessionRules)
			assert.Same(t, settings.SessionRules, service.SessionRules)
		}
	})

	bootOf := func(t *testing.T, settings *config.Config) ocpp201.BootNotificationHandler {
		t.Helper()
		handler, ok := routerOf(t, settings.Ocpp201Handler).CallRoutes["BootNotification"].Handler.(ocpp201.BootNotificationHandler)
		require.True(t, ok)
		return handler
	}

	t.Run("a booted station is asked for its device model by default", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)
		reports := bootOf(t, settings).BaseReports
		require.NotNil(t, reports)
		assert.Same(t, settings.Commands, reports.Commands)
		assert.Equal(t, settings.Storage, reports.Store)
		assert.Equal(t, settings.TenantResolver, reports.Orgs)
	})

	t.Run("auto_base_report off", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[ocpp201]\nauto_base_report = false\n"))
		require.NoError(t, err)
		assert.Nil(t, bootOf(t, settings).BaseReports)
	})

	t.Run("cost_updated_interval and cost_updated_min_delta", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[ocpp201]\ncost_updated_interval = \"0s\"\ncost_updated_min_delta = 0.0\n"))
		require.NoError(t, err)
		handler := transactionEventsOf(t, settings)
		assert.Zero(t, handler.CostUpdates.Interval)
		assert.Zero(t, handler.CostUpdates.MinDelta)
	})

	t.Run("the tariff display by default", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)
		display := settings.TariffDisplay
		require.NotNil(t, display)
		assert.Equal(t, "Final cost will be shown in your receipt.", display.TotalCostFallbackMessage)
		assert.False(t, display.IdleDisplay)
		assert.Equal(t, 9001, display.IdleDisplayMessageId)
		assert.Same(t, settings.Commands, display.Commands)

		// the handlers give the texts, the boot and the base report configure the station
		router := routerOf(t, settings.Ocpp201Handler)
		authorize, ok := router.CallRoutes["Authorize"].Handler.(ocpp201.AuthorizeHandler)
		require.True(t, ok)
		assert.Same(t, display, authorize.TariffDisplay)
		assert.Same(t, display, transactionEventsOf(t, settings).TariffDisplay)
		assert.Same(t, display, bootOf(t, settings).TariffSync)
		reports, ok := router.CallRoutes["NotifyReport"].Handler.(ocpp201.NotifyReportHandler)
		require.True(t, ok)
		assert.Same(t, display, reports.TariffSync)
		// the CostUpdated goes only to a station that shows the cost
		assert.Equal(t, settings.Storage, transactionEventsOf(t, settings).CostUpdates.DeviceModel)
	})

	t.Run("total_cost_fallback_message, tariff_display_message and tariff_display_message_id", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t,
			"[ocpp201]\ntotal_cost_fallback_message = \"Ask for your receipt.\"\ntariff_display_message = true\ntariff_display_message_id = 42\n"))
		require.NoError(t, err)
		assert.Equal(t, "Ask for your receipt.", settings.TariffDisplay.TotalCostFallbackMessage)
		assert.True(t, settings.TariffDisplay.IdleDisplay)
		assert.Equal(t, 42, settings.TariffDisplay.IdleDisplayMessageId)
	})

	t.Run("an integer for cost_updated_min_delta is an error", func(t *testing.T) {
		cfg := newTestConfig(t)
		err := cfg.Load(strings.NewReader("[ocpp201]\ncost_updated_min_delta = 0\n"))
		require.Error(t, err)
		assert.ErrorContains(t, err, "the configuration could not be read")
		assert.ErrorContains(t, err, "0.0")
	})

	for name, tc := range map[string]struct{ toml, err string }{
		"a display message id of zero":  {"tariff_display_message_id = 0", "ocpp201.tariff_display_message_id must be a number above zero: 0"},
		"a negative display message id": {"tariff_display_message_id = -1", "ocpp201.tariff_display_message_id must be a number above zero: -1"},
		"a fallback message that is too long": {"total_cost_fallback_message = \"" + strings.Repeat("x", 513) + "\"",
			"ocpp201.total_cost_fallback_message has 513 characters, at most 512 are allowed"},
		"an interval that cannot be read": {"cost_updated_interval = \"a minute\"", "failed to parse ocpp201.cost_updated_interval"},
		"a negative interval":             {"cost_updated_interval = \"-1m\"", "ocpp201.cost_updated_interval must be positive: -1m"},
		"a negative smallest change":      {"cost_updated_min_delta = -0.01", "ocpp201.cost_updated_min_delta must be a number of zero or more: -0.01"},
		"a smallest change that is nan":   {"cost_updated_min_delta = nan", "ocpp201.cost_updated_min_delta must be a number of zero or more: NaN"},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[ocpp201]\n"+tc.toml+"\n"))
			assert.ErrorContains(t, err, tc.err)
			assert.Nil(t, settings)
		})
	}
}
