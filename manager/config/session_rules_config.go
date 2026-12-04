// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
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
}

// parseSessionRulesConfig checks [session_rules]: stop_command_ttl must be positive and
// not longer than the max_ttl of the command queue, which would refuse the command.
func parseSessionRulesConfig(cfg *SessionRulesConfig, commandSettings commands.Config) (sessionrules.Config, error) {
	ttl, err := parsePositiveDuration("session_rules stop_command_ttl", cfg.StopCommandTTL, false)
	if err != nil {
		return sessionrules.Config{}, err
	}
	if ttl > commandSettings.MaxTTL {
		return sessionrules.Config{}, fmt.Errorf("session_rules stop_command_ttl (%s) must not be longer than commands max_ttl (%s)",
			cfg.StopCommandTTL, commandSettings.MaxTTL)
	}
	return sessionrules.Config{Enabled: cfg.Enabled, FailClosed: cfg.FailClosed, StopCommandTTL: ttl}, nil
}

// getSessionRules creates what applies the session rules of the orgs. It is nil when the
// rules are disabled, and with Firestore storage, which has no session rule store and no
// command queue.
func getSessionRules(settings sessionrules.Config, storageType string, engine store.Engine, domainEvents events.Emitter,
	queue *commands.Service) *sessionrules.Evaluator {
	if !settings.Enabled {
		slog.Info("the session rules are disabled: no energy limit is applied")
		return nil
	}
	if storageType == "firestore" || queue == nil {
		slog.Warn("no session rules are applied: the firestore storage does not implement the session rule store")
		return nil
	}
	return &sessionrules.Evaluator{
		Rules:    engine,
		Groups:   engine,
		Tokens:   engine,
		Tx:       engine,
		Events:   domainEvents,
		Commands: queue,
		Clock:    clock.RealClock{},
		Config:   settings,
	}
}
