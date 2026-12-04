// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// SessionRulesConfig configures how the session rules of the orgs are applied.
type SessionRulesConfig struct {
	// Enabled says whether the rules are applied at all.
	Enabled bool `mapstructure:"enabled" toml:"enabled"`
	// FailClosed says what an authorization gets when the rules cannot be evaluated:
	// false allows it, true refuses it with the status Invalid.
	FailClosed bool `mapstructure:"fail_closed" toml:"fail_closed"`
	// StopCommandTTL is how long the command that stops a session over its limit may
	// wait in the queue for the charge station.
	StopCommandTTL string `mapstructure:"stop_command_ttl" toml:"stop_command_ttl"`
	// TimeLimitInterval is the pause between two passes of the time limits over the
	// sessions that run.
	TimeLimitInterval string `mapstructure:"time_limit_interval" toml:"time_limit_interval"`
	// EventRetention is how long the events of the rules are kept.
	EventRetention string `mapstructure:"event_retention" toml:"event_retention"`
}

// parseSessionRulesConfig checks [session_rules]: stop_command_ttl must be positive and
// not longer than the max_ttl of the command queue, which would refuse the command, and
// time_limit_interval and event_retention must be positive.
func parseSessionRulesConfig(cfg *SessionRulesConfig, commandSettings commands.Config) (sessionrules.Config, error) {
	ttl, err := parsePositiveDuration("session_rules stop_command_ttl", cfg.StopCommandTTL, false)
	if err != nil {
		return sessionrules.Config{}, err
	}
	if ttl > commandSettings.MaxTTL {
		return sessionrules.Config{}, fmt.Errorf("session_rules stop_command_ttl (%s) must not be longer than commands max_ttl (%s)",
			cfg.StopCommandTTL, commandSettings.MaxTTL)
	}
	interval, err := parsePositiveDuration("session_rules time_limit_interval", cfg.TimeLimitInterval, false)
	if err != nil {
		return sessionrules.Config{}, err
	}
	retention, err := parsePositiveDuration("session_rules event_retention", cfg.EventRetention, false)
	if err != nil {
		return sessionrules.Config{}, err
	}
	return sessionrules.Config{Enabled: cfg.Enabled, FailClosed: cfg.FailClosed, StopCommandTTL: ttl,
		TimeLimitInterval: interval, EventRetention: retention}, nil
}

// getSessionRules creates what applies the session rules of the orgs. It is nil when the
// rules are disabled, and with Firestore storage, which has no session rule store and no
// command queue. The time limits do not count the idle time of a session with the
// analyzer of the sessions.
func getSessionRules(settings sessionrules.Config, storageType string, engine store.Engine, domainEvents events.Emitter,
	queue *commands.Service, analyzer *rating.Analyzer) *sessionrules.Evaluator {
	if !settings.Enabled {
		slog.Info("the session rules are disabled: no energy or time limit is applied")
		return nil
	}
	if storageType == "firestore" || queue == nil {
		slog.Warn("no session rules are applied: the firestore storage does not implement the session rule store")
		return nil
	}
	return &sessionrules.Evaluator{
		Rules:          engine,
		Groups:         engine,
		Tokens:         engine,
		Tx:             engine,
		Events:         domainEvents,
		Commands:       queue,
		Clock:          clock.RealClock{},
		Config:         settings,
		Transactions:   engine,
		Locations:      sessionrules.AssetStationLocator{Registry: engine, Assets: engine},
		Connectors:     sessionrules.StatusStoreConnectors{Store: engine},
		Idle:           analyzer,
		RuntimeDetails: engine,
	}
}
