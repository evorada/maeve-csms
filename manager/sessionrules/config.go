// SPDX-License-Identifier: Apache-2.0

package sessionrules

import "time"

const (
	// DefaultStopCommandTTL is how long the command that stops a session over its limit
	// may wait in the queue unless the config says otherwise.
	DefaultStopCommandTTL = time.Hour
	// DefaultTimeLimitInterval is how often the time limits are applied unless the config
	// says otherwise.
	DefaultTimeLimitInterval = time.Minute
	// DefaultEventRetention is how long the events of the rules are kept unless the
	// config says otherwise: a year.
	DefaultEventRetention = 365 * 24 * time.Hour
)

// Config is how the session rules are applied ([session_rules] of the manager).
type Config struct {
	// Enabled says that the rules are applied at all. Without it the manager builds no
	// Evaluator.
	Enabled bool
	// FailClosed says what an authorization gets when the rules cannot be evaluated (the
	// store fails): false allows it, true refuses it with the status Invalid. A refusal
	// only ever comes from a rule of the org: the state of the tenant is never read.
	FailClosed bool
	// StopCommandTTL is how long the command that stops a session over its limit may
	// wait in the queue for the charge station.
	StopCommandTTL time.Duration
	// TimeLimitInterval is the pause between two passes of the time limits over the
	// sessions that run (EnforceTimeLimits); 0 is DefaultTimeLimitInterval.
	TimeLimitInterval time.Duration
	// EventRetention is how long the events of the rules are kept (PurgeEvents); 0 is
	// DefaultEventRetention.
	EventRetention time.Duration
}

func (c Config) timeLimitInterval() time.Duration {
	if c.TimeLimitInterval > 0 {
		return c.TimeLimitInterval
	}
	return DefaultTimeLimitInterval
}

func (c Config) eventRetention() time.Duration {
	if c.EventRetention > 0 {
		return c.EventRetention
	}
	return DefaultEventRetention
}
