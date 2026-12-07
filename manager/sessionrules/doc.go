// SPDX-License-Identifier: Apache-2.0

// Package sessionrules applies the session rules of the orgs (store.SessionRuleStore) to
// the sessions at their charge stations. The energy limit of a token, or of the tokens of
// a token group, refuses the authorization of a token that has used up the energy of the
// current period (Evaluator.CheckAuthorization) and stops a session that crosses it while
// it charges (Evaluator.OnSessionEnergy). The time limit of a location, or of the org,
// warns a session that charges close to it and stops it when it reaches it
// (Evaluator.EnforceTimeLimits, a periodic job). Every trigger of a rule is recorded once
// and published as session.rule_triggered; the events are deleted after their retention
// (Evaluator.PurgeEvents).
//
// Which energy limit applies to a token (TokenEnergyLimit, ApplicableEnergyLimit) and
// what counts against it in a period (EnergyLimit.Budget) are worked out in one place, for
// the evaluator and for whoever reports the usage of a token, so that the report says
// what the evaluator does.
//
// The org of a session is the org of its transaction, also when its charge station moves
// to another org. The rules only ever refuse or stop what a rule of the org says: the
// state of a tenant (a suspension, its billing) never blocks charging.
package sessionrules
