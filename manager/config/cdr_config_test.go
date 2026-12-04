// SPDX-License-Identifier: Apache-2.0

package config_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/config"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
)

// [cdr] says when the CDR of an ended transaction is made. The session service of the
// handlers gets the CDR generator, and a job makes the CDRs that are missing.
func TestConfigureCdr(t *testing.T) {
	newConfig := func(t *testing.T, toml string) *config.BaseConfig {
		cfg := newTestConfig(t)
		cfg.ContractCertValidator.Ocsp.RootCertProvider.File.FileNames = []string{"testdata/root_ca.pem"}
		require.NoError(t, cfg.Load(strings.NewReader(toml)))
		return cfg
	}

	t.Run("the defaults", func(t *testing.T) {
		assert.Equal(t, config.CdrConfig{FinalizeDelay: "0s", SweepInterval: "1m0s"}, config.DefaultConfig.Cdr)

		settings, err := config.Configure(context.TODO(), newConfig(t, ""))
		require.NoError(t, err)

		generator := settings.CdrGenerator
		require.NotNil(t, generator)
		assert.Zero(t, generator.FinalizeDelay, "the CDR is made when the transaction ends")
		assert.Equal(t, "EUR", generator.Currency)
		// on the storage, with the session service that the handlers rate with
		assert.Same(t, settings.Sessions, generator.Sessions)
		assert.Same(t, settings.Storage, generator.Cdrs)
		assert.Same(t, settings.Storage, generator.Tokens)
		assert.Same(t, settings.Storage, generator.Groups)
		assert.Same(t, settings.Storage, generator.Assets)
		assert.Same(t, settings.Storage, generator.Registry)
		assert.Same(t, settings.Storage, generator.Commands)
		assert.Same(t, settings.Storage, generator.Tx)
		assert.Equal(t, assets.TenantParties{Tenants: settings.Storage}, generator.Parties)
		assert.Same(t, settings.TenantResolver, generator.Orgs)
		assert.Equal(t, settings.Events, generator.Events)
		// for the corrections: the config of the tenants and the time
		assert.Same(t, settings.TenantConfig, generator.Tenants)
		assert.NotNil(t, generator.Clock)
		// the session service has the CDR made when it has rated the end of a transaction
		assert.Equal(t, sessions.CdrGenerator(generator), settings.Sessions.Cdrs)
		h := ratedHandlersOf(t, settings)
		assert.Same(t, settings.Sessions, h.stop.Sessions)
		assert.Same(t, settings.Sessions, h.events.Sessions)

		sweeper := settings.CdrSweeper
		require.NotNil(t, sweeper)
		assert.Same(t, generator, sweeper.Generator)
		assert.Same(t, settings.Storage, sweeper.Transactions)
		assert.Zero(t, sweeper.FinalizeDelay)
		assert.Equal(t, time.Minute, sweeper.Interval)
		assert.NotNil(t, sweeper.Clock)
		job := sweeper.Job()
		assert.Equal(t, cdrs.SweepJobName, job.Name)
		assert.Equal(t, time.Minute, job.Interval)
	})

	t.Run("overridden", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t,
			"[cdr]\nfinalize_delay = \"15m\"\nsweep_interval = \"30s\"\n[tariff_service]\nfallback_currency = \"SEK\"\n"))
		require.NoError(t, err)

		assert.Equal(t, 15*time.Minute, settings.CdrGenerator.FinalizeDelay)
		assert.Equal(t, 15*time.Minute, settings.CdrSweeper.FinalizeDelay)
		assert.Equal(t, 30*time.Second, settings.CdrSweeper.Interval)
		assert.Equal(t, 30*time.Second, settings.CdrSweeper.Job().Interval)
		assert.Equal(t, "SEK", settings.CdrGenerator.Currency, "the currency of the CDRs of the transactions without a price")
		assert.Nil(t, settings.Sessions.Fallback, "a currency alone is no price")
	})

	t.Run("one key", func(t *testing.T) {
		settings, err := config.Configure(context.TODO(), newConfig(t, "[cdr]\nsweep_interval = \"5m\"\n"))
		require.NoError(t, err)
		assert.Zero(t, settings.CdrGenerator.FinalizeDelay)
		assert.Equal(t, 5*time.Minute, settings.CdrSweeper.Interval)
	})

	// the fallback currency is only checked with a fallback price: without one, a value
	// that is no currency code leaves the default currency to the CDRs
	for name, currency := range map[string]string{"empty": "", "in small letters": "eur", "a name": "euro"} {
		t.Run("a fallback currency that is "+name, func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[tariff_service]\nfallback_currency = \""+currency+"\"\n"))
			require.NoError(t, err)
			assert.Equal(t, cdrs.DefaultCurrency, settings.CdrGenerator.Currency)
			assert.Equal(t, "EUR", cdrs.DefaultCurrency)
		})
	}

	for name, tc := range map[string]struct{ toml, want string }{
		"a negative delay":                {`finalize_delay = "-1s"`, "cdr finalize_delay must not be negative"},
		"a delay that is no duration":     {`finalize_delay = "a while"`, "failed to parse cdr finalize_delay"},
		"a delay without a unit":          {`finalize_delay = "15"`, "failed to parse cdr finalize_delay"},
		"an empty delay":                  {`finalize_delay = ""`, "failed to parse cdr finalize_delay"},
		"an interval of nothing":          {`sweep_interval = "0s"`, "cdr sweep_interval must be positive"},
		"a negative interval":             {`sweep_interval = "-1m"`, "cdr sweep_interval must be positive"},
		"an interval that is no duration": {`sweep_interval = "often"`, "failed to parse cdr sweep_interval"},
		"an empty interval":               {`sweep_interval = ""`, "failed to parse cdr sweep_interval"},
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := config.Configure(context.TODO(), newConfig(t, "[cdr]\n"+tc.toml+"\n"))
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, settings)
		})
	}
}
