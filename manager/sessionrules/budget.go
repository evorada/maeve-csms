// SPDX-License-Identifier: Apache-2.0

package sessionrules

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// EnergyLimit is an energy limit that applies, with its settings (the defaults filled in).
type EnergyLimit struct {
	Rule   *store.SessionRule
	Params *store.EnergyLimitParams
}

// LimitWh returns the energy of a period of the limit, in Wh.
func (l *EnergyLimit) LimitWh() int64 {
	return limitWh(l.Params)
}

// Period returns the period of the limit that contains t: it starts on the anchor day of
// the rule at midnight in its time zone (PeriodBounds), and ends one month later.
func (l *EnergyLimit) Period(t time.Time) (start, end time.Time, err error) {
	start, end, err = period(t, l.Params)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("session rule %s: %w", l.Rule.Id, err)
	}
	return start, end, nil
}

// ApplicableEnergyLimit returns the energy limit that applies to the refs in the org: of
// the enabled energy limits that the org has for itself and for each ref that is not
// empty, the one of the narrowest scope (Resolve). It returns nil when none applies, when
// that one is exempt, and for a store without session rules.
func ApplicableEnergyLimit(ctx context.Context, rules store.SessionRuleStore, orgId string, refs store.SessionRuleRefs) (*EnergyLimit, error) {
	found, err := rules.ApplicableSessionRules(ctx, orgId, store.SessionRuleKindEnergyLimit, refs)
	if errors.Is(err, store.ErrNotImplemented) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("energy limits of org %s: %w", orgId, err)
	}
	rule := Resolve(found)
	if rule == nil {
		return nil, nil
	}
	params, err := rule.EnergyLimit()
	if err != nil {
		return nil, err
	}
	return &EnergyLimit{Rule: rule, Params: params}, nil
}

// TokenEnergyLimit returns the energy limit that applies to the token with the UID in the
// org now, as the authorization of the token is checked (Evaluator.CheckAuthorization):
// the rule of the token, else the rule of the token group that the UID belongs to now
// (TokenGroupOf), else the rule of the org. It also returns the id of that token group,
// "" when the UID is in none.
func TokenEnergyLimit(ctx context.Context, rules store.SessionRuleStore, groups TokenGroupFinder, orgId, tokenUid string) (*EnergyLimit, string, error) {
	groupId, err := TokenGroupOf(ctx, groups, orgId, tokenUid)
	if err != nil {
		return nil, "", err
	}
	limit, err := ApplicableEnergyLimit(ctx, rules, orgId, store.SessionRuleRefs{TokenUid: tokenUid, TokenGroupId: groupId})
	if err != nil {
		return nil, "", err
	}
	return limit, groupId, nil
}

// Budget is the energy that counts against an energy limit in one of its periods.
type Budget struct {
	Limit *EnergyLimit
	// PeriodStart and PeriodEnd are the period of the limit: from PeriodStart, before
	// PeriodEnd.
	PeriodStart, PeriodEnd time.Time
	// Usage is the energy of the ended sessions that started in the period and count
	// against the limit: those of the token or, for a shared budget, those that were
	// recorded under the token group of the rule when they started.
	Usage store.EnergyUsage
}

// UsedWh returns the energy that counts against the limit, in Wh.
func (b *Budget) UsedWh() int64 {
	return b.Usage.EnergyWh
}

// LimitWh returns the limit, in Wh.
func (b *Budget) LimitWh() int64 {
	return b.Limit.LimitWh()
}

// RemainingWh returns the energy that is left before the limit is reached, in Wh: 0 when
// it has been reached.
func (b *Budget) RemainingWh() int64 {
	return max(b.LimitWh()-b.UsedWh(), 0)
}

// Reached reports whether the energy that counts against the limit, with extraWh more
// (the energy of a session that runs), has reached the limit.
func (b *Budget) Reached(extraWh int64) bool {
	return b.UsedWh()+max(extraWh, 0) >= b.LimitWh()
}

// Blocks reports whether the limit refuses the authorization of a token: the energy that
// counts against it has reached it, and the rule is not in dry run.
func (b *Budget) Blocks() bool {
	return b.Reached(0) && !b.Limit.Params.DryRun
}

// Budget returns the budget of the limit for the token with the UID in the org, in the
// period of the limit that contains at: the ended sessions of the token or, for a shared
// budget, those of the token group of the rule (store.SessionRuleStore.TokenEnergyUsage,
// TokenGroupEnergyUsage).
func (l *EnergyLimit) Budget(ctx context.Context, rules store.SessionRuleStore, orgId, tokenUid string, at time.Time) (*Budget, error) {
	start, end, err := l.Period(at)
	if err != nil {
		return nil, err
	}
	var usage *store.EnergyUsage
	if l.Params.BudgetMode == store.BudgetModeShared {
		usage, err = rules.TokenGroupEnergyUsage(ctx, orgId, l.Rule.ScopeRef, start, end)
	} else {
		usage, err = rules.TokenEnergyUsage(ctx, orgId, tokenUid, start, end)
	}
	if err != nil {
		return nil, fmt.Errorf("energy used under session rule %s: %w", l.Rule.Id, err)
	}
	budget := &Budget{Limit: l, PeriodStart: start, PeriodEnd: end}
	if usage != nil {
		budget.Usage = *usage
	}
	return budget, nil
}
