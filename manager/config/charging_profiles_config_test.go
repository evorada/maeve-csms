// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
)

func TestConfigureChargingProfiles(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}

	t.Run("defaults", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)
		assert.Equal(t, 0, settings.SessionLimitStackLevel)

		// the TxProfiles of a transaction that stops are removed from the storage
		handler, ok := routerOf(t, settings.Ocpp16Handler).CallRoutes["StopTransaction"].Handler.(ocpp16.StopTransactionHandler)
		require.True(t, ok)
		assert.Same(t, settings.Storage, handler.ChargingProfiles)
	})

	t.Run("session_limit_stack_level", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[charging_profiles]\nsession_limit_stack_level = 2\n"))
		require.NoError(t, err)
		assert.Equal(t, 2, settings.SessionLimitStackLevel)
	})

	t.Run("a negative session_limit_stack_level", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[charging_profiles]\nsession_limit_stack_level = -1\n"))
		assert.ErrorContains(t, err, "charging_profiles.session_limit_stack_level must not be negative: -1")
		assert.Nil(t, settings)
	})
}
