// SPDX-License-Identifier: Apache-2.0

package sessionrules

import "time"

// DefaultStopCommandTTL is how long the command that stops a session over its limit may
// wait in the queue unless the config says otherwise.
const DefaultStopCommandTTL = time.Hour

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
}
