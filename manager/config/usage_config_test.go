// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/usage"
)

func TestConfigureUsage(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}

	t.Run("defaults", func(t *testing.T) {
		cfg := newConfig(t, "")
		assert.Equal(t, config.UsageConfig{CompletenessLag: "10m0s"}, cfg.Usage)

		settings, err := config.Configure(context.TODO(), cfg)
		require.NoError(t, err)

		service := settings.Usage
		require.NotNil(t, service)
		assert.Equal(t, 10*time.Minute, service.CompletenessLag)
		// it reads the ledger that the tracker writes, in a transaction of the storage,
		// and answers the days that the prune of the ledger keeps
		assert.Same(t, settings.Storage, service.Presence)
		assert.Same(t, settings.Storage, service.Tx)
		assert.NotNil(t, service.Clock)
		require.NotNil(t, settings.PresenceRetention)
		assert.Equal(t, 400, service.RetentionDays)
		assert.Equal(t, settings.PresenceRetention.RetentionDays, service.RetentionDays)
	})

	t.Run("overridden", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[usage]\ncompleteness_lag = \"30m\"\n[presence]\nretention_days = 30\n"))
		require.NoError(t, err)
		require.NotNil(t, settings.Usage)
		assert.Equal(t, 30*time.Minute, settings.Usage.CompletenessLag)
		assert.Equal(t, 30, settings.Usage.RetentionDays)
	})

	for value, want := range map[string]string{
		"soon":  "failed to parse usage completeness_lag",
		"":      "failed to parse usage completeness_lag",
		"0s":    "usage completeness_lag must be positive: 0s",
		"-10m":  "usage completeness_lag must be positive: -10m",
		"5m":    "usage completeness_lag must be longer than 5m10s, the time that a row of a finished day can still be written to the presence ledger: 5m0s",
		"5m10s": "usage completeness_lag must be longer than 5m10s, the time that a row of a finished day can still be written to the presence ledger: 5m10s",
	} {
		t.Run("completeness_lag "+strconv.Quote(value), func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[usage]\ncompleteness_lag = "+strconv.Quote(value)+"\n"))
			require.Error(t, err)
			assert.ErrorContains(t, err, want)
			assert.Nil(t, settings)
		})
	}

	// what the tracker of the presence ledger writes is what the usage answers
	t.Run("the usage of the org of a station that was sighted", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)
		ctx := context.Background()
		require.NoError(t, settings.Storage.SetChargeStationAuth(ctx, "CP003", &store.ChargeStationAuth{}))
		for _, connectorId := range []int{0, 1, 2} {
			require.NoError(t, settings.Storage.SetConnectorStatus(ctx, "CP003", connectorId, &store.ConnectorStatus{
				ChargeStationId: "CP003", ConnectorId: connectorId, Status: store.ConnectorStatusAvailable,
			}))
		}

		before := time.Now()
		settings.Presence.Sight("CP003")
		require.NoError(t, settings.Presence.Close(ctx))

		// the day of the sighting: the day of before, or the next one when midnight fell in
		// between
		var got []string
		for i, day := range []time.Time{before, before.AddDate(0, 0, 1)} {
			report, err := settings.Usage.Usage(ctx, settings.DefaultOrgId, usage.MeterActiveConnectors, day)
			if i == 1 && err != nil {
				// midnight did not fall in between: the next day is a day to come
				require.ErrorIs(t, err, usage.ErrFutureDate)
				continue
			}
			require.NoError(t, err)
			assert.False(t, report.Complete)
			for _, row := range report.Rows {
				got = append(got, row.SubjectKey)
				assert.Equal(t, settings.DefaultOrgId, row.OrgId)
				assert.EqualValues(t, 1, row.Quantity)
			}
		}
		assert.Equal(t, []string{"CP003#1", "CP003#2"}, got)
	})
}
