// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffdisplay"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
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
	// TotalCostFallbackMessage is the text that the TariffCostCtrlr of a charge station
	// shows when it does not get the final cost of a transaction; "" leaves the text that
	// the station has.
	TotalCostFallbackMessage string `mapstructure:"total_cost_fallback_message" toml:"total_cost_fallback_message"`
	// TariffDisplayMessage shows the tariff on a charge station without a TariffCostCtrlr
	// while it is idle, as the display message TariffDisplayMessageId.
	TariffDisplayMessage bool `mapstructure:"tariff_display_message" toml:"tariff_display_message"`
	// TariffDisplayMessageId is the id of that display message.
	TariffDisplayMessageId int `mapstructure:"tariff_display_message_id" toml:"tariff_display_message_id"`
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
	// totalCostFallbackMessage, tariffDisplayMessage and tariffDisplayMessageId are
	// those of [ocpp201]
	totalCostFallbackMessage string
	tariffDisplayMessage     bool
	tariffDisplayMessageId   int
}

// parseOcpp201Config checks [ocpp201]: cost_updated_interval is a duration of zero or
// more, cost_updated_min_delta a number of zero or more, total_cost_fallback_message a
// text of at most tariffdisplay.MaxLength characters and tariff_display_message_id a
// number above zero.
func parseOcpp201Config(cfg *Ocpp201Config) (ocpp201Settings, error) {
	interval, err := parsePositiveDuration("ocpp201.cost_updated_interval", cfg.CostUpdatedInterval, true)
	if err != nil {
		return ocpp201Settings{}, err
	}
	delta := cfg.CostUpdatedMinDelta
	if math.IsNaN(delta) || math.IsInf(delta, 0) || delta < 0 {
		return ocpp201Settings{}, fmt.Errorf("ocpp201.cost_updated_min_delta must be a number of zero or more: %v", delta)
	}
	if n := utf8.RuneCountInString(cfg.TotalCostFallbackMessage); n > tariffdisplay.MaxLength {
		return ocpp201Settings{}, fmt.Errorf("ocpp201.total_cost_fallback_message has %d characters, at most %d are allowed", n, tariffdisplay.MaxLength)
	}
	if cfg.TariffDisplayMessageId <= 0 {
		return ocpp201Settings{}, fmt.Errorf("ocpp201.tariff_display_message_id must be a number above zero: %d", cfg.TariffDisplayMessageId)
	}
	return ocpp201Settings{
		costUpdatedInterval:      interval,
		costUpdatedMinDelta:      delta,
		autoBaseReport:           cfg.AutoBaseReport,
		totalCostFallbackMessage: cfg.TotalCostFallbackMessage,
		tariffDisplayMessage:     cfg.TariffDisplayMessage,
		tariffDisplayMessageId:   cfg.TariffDisplayMessageId,
	}, nil
}

// getCostUpdates creates what sends the cost so far of the OCPP 2.0.1 transactions to
// their charge stations as CostUpdated commands, to the stations whose device model does
// not say that they show no costs. It is nil without a command queue (Firestore storage):
// the stations then get no CostUpdated.
func getCostUpdates(settings ocpp201Settings, queue *commands.Service, deviceModel store.DeviceModelStore) *ocpp201.CostUpdates {
	if queue == nil {
		slog.Warn("no CostUpdated is sent to the OCPP 2.0.1 charge stations: there is no command queue")
		return nil
	}
	return &ocpp201.CostUpdates{
		Commands:    queue,
		Interval:    settings.costUpdatedInterval,
		MinDelta:    settings.costUpdatedMinDelta,
		Clock:       clock.RealClock{},
		DeviceModel: deviceModel,
	}
}

// getTariffDisplay creates what gives the drivers at the OCPP 2.0.1 charge stations the
// texts of their tariffs and costs, and configures the TariffCostCtrlr of the stations.
// Without a command queue (Firestore storage) the texts are given and no station is
// configured.
func getTariffDisplay(settings ocpp201Settings, selector *tariffs.Selector, engine store.Engine, orgs tenancy.StationOrgResolver,
	queue *commands.Service) *tariffdisplay.Service {
	service := &tariffdisplay.Service{
		Store:                    engine,
		Selector:                 selector,
		Orgs:                     orgs,
		Clock:                    clock.RealClock{},
		TotalCostFallbackMessage: settings.totalCostFallbackMessage,
		IdleDisplay:              settings.tariffDisplayMessage,
		IdleDisplayMessageId:     settings.tariffDisplayMessageId,
	}
	if queue != nil {
		service.Commands = queue
	} else {
		slog.Warn("the TariffCostCtrlr of the OCPP 2.0.1 charge stations is not configured: there is no command queue")
	}
	return service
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
