// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// CdrConfig configures when the manager makes the CDR of an ended transaction.
type CdrConfig struct {
	// FinalizeDelay is how long after its end a transaction gets its CDR. "0s" makes the
	// CDR when the transaction ends. With a delay the CDR is made by a background job
	// once the delay has passed, with the meter values that came in until then (a charge
	// station that was offline sends them late).
	FinalizeDelay string `mapstructure:"finalize_delay" toml:"finalize_delay"`
	// SweepInterval is the pause between two runs of the background job that makes the
	// CDRs of the ended transactions that have none.
	SweepInterval string `mapstructure:"sweep_interval" toml:"sweep_interval"`
}

// cdrSettings are the settings of [cdr], with the currency of the CDRs of the
// transactions without a price, which is that of [tariff_service].
type cdrSettings struct {
	finalizeDelay time.Duration
	sweepInterval time.Duration
	currency      string
}

// parseCdrConfig checks [cdr]: the delay must not be negative and the interval must be
// positive. The currency of a CDR of a transaction without a price is the fallback
// currency of [tariff_service]. That setting is only checked when there is a fallback
// price: when it is not a currency code here, the CDRs of the transactions without a
// price get the default currency of the CDR generator, and a warning says so.
func parseCdrConfig(cfg *CdrConfig, tariffService *TariffServiceConfig) (cdrSettings, error) {
	var settings cdrSettings

	delay, err := time.ParseDuration(cfg.FinalizeDelay)
	if err != nil {
		return settings, fmt.Errorf("failed to parse cdr finalize_delay: %s", err)
	}
	if delay < 0 {
		return settings, fmt.Errorf("cdr finalize_delay must not be negative: %s", cfg.FinalizeDelay)
	}
	settings.finalizeDelay = delay

	interval, err := time.ParseDuration(cfg.SweepInterval)
	if err != nil {
		return settings, fmt.Errorf("failed to parse cdr sweep_interval: %s", err)
	}
	if interval <= 0 {
		return settings, fmt.Errorf("cdr sweep_interval must be positive: %s", cfg.SweepInterval)
	}
	settings.sweepInterval = interval

	settings.currency = tariffService.FallbackCurrency
	if !tariffServiceCurrency.MatchString(settings.currency) {
		slog.Warn("tariff_service fallback_currency is not an ISO 4217 currency code of 3 capital letters: "+
			"the CDRs of the transactions without a price get the default currency",
			"fallback_currency", settings.currency, "currency", cdrs.DefaultCurrency)
		settings.currency = cdrs.DefaultCurrency
	}
	return settings, nil
}

// getCdrGenerator creates what makes the CDRs of the ended transactions and corrects them,
// and the job that makes those that are missing. Both are nil with Firestore storage,
// which has no CDR store. tenants gives the config of the tenant of a CDR that is
// corrected.
func getCdrGenerator(settings cdrSettings, storageType string, engine store.Engine, sessionService *sessions.Service,
	domainEvents events.Emitter, orgs tenancy.StationOrgResolver, tenants *tenancy.ConfigProvider) (*cdrs.Generator, *cdrs.Sweeper) {
	if storageType == "firestore" {
		slog.Warn("no CDRs are generated: the firestore storage does not implement the CDR store")
		return nil, nil
	}
	generator := &cdrs.Generator{
		Sessions:      sessionService,
		Cdrs:          engine,
		Tokens:        engine,
		Groups:        engine,
		Assets:        engine,
		Registry:      engine,
		Commands:      engine,
		Parties:       assets.TenantParties{Tenants: engine},
		Orgs:          orgs,
		Tx:            engine,
		Events:        domainEvents,
		Currency:      settings.currency,
		FinalizeDelay: settings.finalizeDelay,
		Tenants:       tenants,
		Clock:         clock.RealClock{},
	}
	// the resolver of the orgs also knows which tenants are being purged
	if gate, ok := orgs.(cdrs.TenantGate); ok {
		generator.Purges = gate
	}
	sweeper := &cdrs.Sweeper{
		Generator:     generator,
		Transactions:  engine,
		Clock:         clock.RealClock{},
		FinalizeDelay: settings.finalizeDelay,
		Interval:      settings.sweepInterval,
	}
	return generator, sweeper
}
