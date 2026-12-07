// SPDX-License-Identifier: Apache-2.0

package sessionrules

import (
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// scopeRank orders the scopes from the narrowest (0) to the widest.
func scopeRank(scope store.SessionRuleScope) int {
	switch scope {
	case store.SessionRuleScopeToken:
		return 0
	case store.SessionRuleScopeTokenGroup:
		return 1
	case store.SessionRuleScopeLocation:
		return 2
	default:
		return 3
	}
}

// Resolve picks the rule that applies out of the rules that match a session: the
// enabled rule of the narrowest scope, token before token group before location before
// org. It returns nil when no rule is enabled, and when the rule that applies is exempt
// (its params say "exempt": true): the scope of an exempt rule has no limit, whatever the
// rules of wider scopes say.
//
// Rules of one kind are expected (store.SessionRuleStore.ApplicableSessionRules). Params
// that cannot be read are not exempt: the caller reads them again and fails on them.
func Resolve(rules []*store.SessionRule) *store.SessionRule {
	var applies *store.SessionRule
	for _, rule := range rules {
		if rule == nil || !rule.Enabled {
			continue
		}
		if applies == nil || scopeRank(rule.Scope) < scopeRank(applies.Scope) {
			applies = rule
		}
	}
	if applies == nil || exempt(applies) {
		return nil
	}
	return applies
}

// exempt reports whether the params of the rule say that its scope has no limit.
func exempt(rule *store.SessionRule) bool {
	switch rule.Kind {
	case store.SessionRuleKindEnergyLimit:
		params, err := rule.EnergyLimit()
		return err == nil && params.Exempt
	case store.SessionRuleKindTimeLimit:
		params, err := rule.TimeLimit()
		return err == nil && params.Exempt
	default:
		return false
	}
}
