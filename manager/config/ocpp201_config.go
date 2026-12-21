// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"math"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// Ocpp201Config configures what the manager does for the OCPP 2.0.1 charge stations.
type Ocpp201Config struct {
	// CostUpdatedInterval is the shortest time between two CostUpdated messages that
	// give a charge station the cost so far of one of its transactions.
	CostUpdatedInterval string `mapstructure:"cost_updated_interval" toml:"cost_updated_interval"`
	// CostUpdatedMinDelta is how much the cost so far must have changed since the last
	// CostUpdated before another one is sent.
	CostUpdatedMinDelta float64 `mapstructure:"cost_updated_min_delta" toml:"cost_updated_min_delta"`
	// AutoBaseReport asks a charge station that booted for the FullInventory report of
	// its device model (GetBaseReport) when the manager has none of it yet.
	AutoBaseReport bool `mapstructure:"auto_base_report" toml:"auto_base_report"`
}

// DefaultCostUpdatedInterval and DefaultCostUpdatedMinDelta are the defaults of
// [ocpp201]: a charge station gets the cost so far of a transaction at most once a
// minute, and only when it changed by a cent or more.
const (
	DefaultCostUpdatedInterval = time.Minute
	DefaultCostUpdatedMinDelta = 0.01
)

// ocpp201Settings is [ocpp201] once it was checked.
type ocpp201Settings struct {
	costUpdatedInterval time.Duration
	costUpdatedMinDelta float64
	autoBaseReport      bool
}

// parseOcpp201Config checks [ocpp201]: cost_updated_interval is a duration of zero or
// more and cost_updated_min_delta a number of zero or more.
func parseOcpp201Config(cfg *Ocpp201Config) (ocpp201Settings, error) {
	interval, err := parsePositiveDuration("ocpp201.cost_updated_interval", cfg.CostUpdatedInterval, true)
	if err != nil {
		return ocpp201Settings{}, err
	}
	delta := cfg.CostUpdatedMinDelta
	if math.IsNaN(delta) || math.IsInf(delta, 0) || delta < 0 {
		return ocpp201Settings{}, fmt.Errorf("ocpp201.cost_updated_min_delta must be a number of zero or more: %v", delta)
	}
	return ocpp201Settings{costUpdatedInterval: interval, costUpdatedMinDelta: delta, autoBaseReport: cfg.AutoBaseReport}, nil
}

// getCostUpdates creates what sends the cost so far of the OCPP 2.0.1 transactions to
// their charge stations as CostUpdated commands. It is nil without a command queue
// (Firestore storage): the stations then get no CostUpdated.
func getCostUpdates(settings ocpp201Settings, queue *commands.Service) *ocpp201.CostUpdates {
	if queue == nil {
		slog.Warn("no CostUpdated is sent to the OCPP 2.0.1 charge stations: there is no command queue")
		return nil
	}
	return &ocpp201.CostUpdates{
		Commands: queue,
		Interval: settings.costUpdatedInterval,
		MinDelta: settings.costUpdatedMinDelta,
		Clock:    clock.RealClock{},
	}
}

// getBaseReports creates what asks the OCPP 2.0.1 charge stations that boot for the report
// of their device model. It is nil when [ocpp201] auto_base_report is off, and without a
// command queue (Firestore storage, which keeps no device model either).
func getBaseReports(settings ocpp201Settings, queue *commands.Service, engine store.Engine, orgs tenancy.StationOrgResolver) *ocpp201.BaseReports {
	if !settings.autoBaseReport {
		return nil
	}
	if queue == nil {
		slog.Warn("the OCPP 2.0.1 charge stations are not asked for their device model: there is no command queue")
		return nil
	}
	return &ocpp201.BaseReports{Store: engine, Commands: queue, Orgs: orgs, Clock: clock.RealClock{}}
}
