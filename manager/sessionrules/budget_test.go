// SPDX-License-Identifier: Apache-2.0

package sessionrules_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// failingUsage is a store whose energy usage cannot be read.
type failingUsage struct {
	*inmemory.Store
}

func (failingUsage) TokenEnergyUsage(context.Context, string, string, time.Time, time.Time) (*store.EnergyUsage, error) {
	return nil, errors.New("the usage cannot be read")
}

func (failingUsage) TokenGroupEnergyUsage(context.Context, string, string, time.Time, time.Time) (*store.EnergyUsage, error) {
	return nil, errors.New("the usage cannot be read")
}

// ruleOf creates an energy limit of the org.
func (f *fixture) ruleOf(orgId string, scope store.SessionRuleScope, scopeRef, params string, enabled bool) *store.SessionRule {
	f.t.Helper()
	rule := &store.SessionRule{
		OrgId: orgId, Scope: scope, ScopeRef: scopeRef, Kind: store.SessionRuleKindEnergyLimit,
		Params: json.RawMessage(params), Enabled: enabled,
	}
	require.NoError(f.t, f.store.CreateSessionRule(f.ctx, rule))
	return rule
}

// limitOf returns the id of the rule of the energy limit, "" for none.
func limitOf(limit *sessionrules.EnergyLimit) string {
	if limit == nil {
		return ""
	}
	return limit.Rule.Id
}

// The energy limit of a token is the one that the authorization of the token is checked
// against: the rule of the narrowest scope that matches the token or the token group that
// it is in now.
func TestTokenEnergyLimit(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG-A")
	f.token(testOrg, "TAG-B")
	f.token(testOrg, "TAG-C")
	fleet := f.group("fleet", "TAG-A", "TAG-B")
	prefixes := &store.TokenGroup{OrgId: testOrg, Name: "prefixes", PrefixMatch: true}
	require.NoError(t, f.store.CreateTokenGroup(f.ctx, prefixes))
	f.token(testOrg, "04A1")
	f.join("04A1", prefixes.Id)

	limit, groupId, err := sessionrules.TokenEnergyLimit(f.ctx, f.store, f.store, testOrg, "TAG-A")
	require.NoError(t, err)
	assert.Nil(t, limit, "no rule")
	assert.Equal(t, fleet, groupId, "the group is told without a rule too")

	org := f.ruleOf(testOrg, store.SessionRuleScopeOrg, "", `{"limit_kwh": 100}`, true)
	group := f.ruleOf(testOrg, store.SessionRuleScopeTokenGroup, fleet, `{"limit_kwh": 50, "budget_mode": "shared"}`, true)
	token := f.ruleOf(testOrg, store.SessionRuleScopeToken, "TAG-B", `{"limit_kwh": 5, "anchor_day": 15}`, true)
	prefixGroup := f.ruleOf(testOrg, store.SessionRuleScopeTokenGroup, prefixes.Id, `{"limit_kwh": 20}`, true)
	f.ruleOf(testOrg, store.SessionRuleScopeToken, "TAG-C", `{"limit_kwh": 1}`, false)
	f.ruleOf(otherOrg, store.SessionRuleScopeOrg, "", `{"limit_kwh": 1}`, true)

	for uid, want := range map[string]struct{ rule, group string }{
		"TAG-A":    {group.Id, fleet},             // the rule of its group before the rule of the org
		"TAG-B":    {token.Id, fleet},             // its own rule before the rule of its group
		"TAG-C":    {org.Id, ""},                  // its own rule is switched off
		"04A1B2C3": {prefixGroup.Id, prefixes.Id}, // a UID of a prefix group that is no stored token
		"UNKNOWN":  {org.Id, ""},
	} {
		limit, groupId, err := sessionrules.TokenEnergyLimit(f.ctx, f.store, f.store, testOrg, uid)
		require.NoError(t, err, uid)
		assert.Equal(t, want.rule, limitOf(limit), uid)
		assert.Equal(t, want.group, groupId, uid)
	}

	t.Run("the settings with their defaults", func(t *testing.T) {
		limit, _, err := sessionrules.TokenEnergyLimit(f.ctx, f.store, f.store, testOrg, "TAG-B")
		require.NoError(t, err)
		require.NotNil(t, limit)
		assert.Equal(t, int64(5000), limit.LimitWh())
		assert.Equal(t, 15, limit.Params.AnchorDay)
		assert.Equal(t, store.BudgetModePerToken, limit.Params.BudgetMode)
		assert.Equal(t, "UTC", limit.Params.TimeZone)
	})

	t.Run("an exempt rule lifts the rules of wider scopes", func(t *testing.T) {
		f.ruleOf(testOrg, store.SessionRuleScopeToken, "TAG-A", `{"limit_kwh": 1, "exempt": true}`, true)
		limit, groupId, err := sessionrules.TokenEnergyLimit(f.ctx, f.store, f.store, testOrg, "TAG-A")
		require.NoError(t, err)
		assert.Nil(t, limit)
		assert.Equal(t, fleet, groupId)
	})

	t.Run("the rules of another org", func(t *testing.T) {
		limit, _, err := sessionrules.TokenEnergyLimit(f.ctx, f.store, f.store, otherOrg, "TAG-B")
		require.NoError(t, err)
		require.NotNil(t, limit)
		assert.NotEqual(t, token.Id, limit.Rule.Id, "the rule of the org of the token, not of another org")
		assert.Equal(t, otherOrg, limit.Rule.OrgId)
	})

	t.Run("a store without session rules has none", func(t *testing.T) {
		limit, _, err := sessionrules.TokenEnergyLimit(f.ctx, failingRules{Store: f.store, err: store.ErrNotImplemented}, f.store, testOrg, "TAG-B")
		require.NoError(t, err)
		assert.Nil(t, limit)
	})

	t.Run("a store that fails", func(t *testing.T) {
		_, _, err := sessionrules.TokenEnergyLimit(f.ctx, failingRules{Store: f.store, err: errors.New("the database is down")}, f.store, testOrg, "TAG-B")
		assert.ErrorContains(t, err, "the database is down")
		_, _, err = sessionrules.TokenEnergyLimit(f.ctx, f.store, failingGroups{err: errors.New("the groups are down")}, testOrg, "TAG-B")
		assert.ErrorContains(t, err, "the groups are down")
	})
}

// The budget of a limit is what counts against it in the period that contains a time.
func TestEnergyLimitBudget(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG-A")
	f.token(testOrg, "TAG-B")
	fleet := f.group("fleet", "TAG-A", "TAG-B")

	// anchor day 15: testNow (10 December) is in the period from 15 November to 15 December
	perToken := f.ruleOf(testOrg, store.SessionRuleScopeToken, "TAG-A", `{"limit_kwh": 10, "anchor_day": 15}`, true)
	f.ended(testStation, "before", "TAG-A", fleet, utc(2026, 11, 14, 23, 59), 12000)
	f.ended(testStation, "first", "TAG-A", fleet, utc(2026, 11, 15, 0, 0), 4000)
	f.ended(testStation, "second", "TAG-A", fleet, utc(2026, 12, 1, 8, 0), 3000)
	f.ended(testStation, "of B", "TAG-B", fleet, utc(2026, 12, 2, 8, 0), 2500)
	f.ended(testStation, "after", "TAG-A", fleet, utc(2026, 12, 15, 0, 0), 9000)
	f.running(testStation, "running", "TAG-A", fleet, utc(2026, 12, 10, 11, 0))
	f.ended(otherStation, "other org", "TAG-A", "", utc(2026, 12, 1, 8, 0), 9000)

	limit, _, err := sessionrules.TokenEnergyLimit(f.ctx, f.store, f.store, testOrg, "TAG-A")
	require.NoError(t, err)
	require.Equal(t, perToken.Id, limitOf(limit))

	budget, err := limit.Budget(f.ctx, f.store, testOrg, "TAG-A", testNow)
	require.NoError(t, err)
	assert.Equal(t, utc(2026, 11, 15, 0, 0), budget.PeriodStart)
	assert.Equal(t, utc(2026, 12, 15, 0, 0), budget.PeriodEnd)
	assert.Equal(t, int64(7000), budget.UsedWh(), "the ended sessions of the token that started in the period")
	assert.Equal(t, 2, budget.Usage.Sessions)
	assert.Equal(t, "TAG-A", budget.Usage.TokenUid)
	assert.Equal(t, int64(10000), budget.LimitWh())
	assert.Equal(t, int64(3000), budget.RemainingWh())
	assert.False(t, budget.Reached(0))
	assert.False(t, budget.Reached(2999))
	assert.True(t, budget.Reached(3000), "with a session that runs")
	assert.False(t, budget.Reached(-5000), "the energy of a session is never below 0")
	assert.False(t, budget.Blocks())

	t.Run("the period that contains another time", func(t *testing.T) {
		budget, err := limit.Budget(f.ctx, f.store, testOrg, "TAG-A", utc(2026, 11, 15, 0, 0).Add(-time.Second))
		require.NoError(t, err)
		assert.Equal(t, utc(2026, 10, 15, 0, 0), budget.PeriodStart)
		assert.Equal(t, utc(2026, 11, 15, 0, 0), budget.PeriodEnd)
		assert.Equal(t, int64(12000), budget.UsedWh())
		assert.Zero(t, budget.RemainingWh(), "a budget beyond its limit has nothing left")
		assert.True(t, budget.Blocks())
	})

	t.Run("a shared budget counts the sessions of the token group", func(t *testing.T) {
		shared := &sessionrules.EnergyLimit{
			Rule:   &store.SessionRule{Id: "shared", Scope: store.SessionRuleScopeTokenGroup, ScopeRef: fleet},
			Params: &store.EnergyLimitParams{LimitKwh: 9.5, AnchorDay: 15, TimeZone: "UTC", BudgetMode: store.BudgetModeShared},
		}
		budget, err := shared.Budget(f.ctx, f.store, testOrg, "TAG-B", testNow)
		require.NoError(t, err)
		assert.Equal(t, int64(9500), budget.UsedWh(), "4000 + 3000 of A and 2500 of B")
		assert.Equal(t, 3, budget.Usage.Sessions)
		assert.Equal(t, fleet, budget.Usage.TokenGroupId)
		assert.True(t, budget.Reached(0))
		assert.True(t, budget.Blocks())

		shared.Params.DryRun = true
		assert.True(t, budget.Reached(0))
		assert.False(t, budget.Blocks(), "a rule in dry run refuses nothing")
	})

	t.Run("a period in a time zone", func(t *testing.T) {
		madrid := &sessionrules.EnergyLimit{
			Rule:   perToken,
			Params: &store.EnergyLimitParams{LimitKwh: 10, AnchorDay: 1, TimeZone: "Europe/Madrid", BudgetMode: store.BudgetModePerToken},
		}
		budget, err := madrid.Budget(f.ctx, f.store, testOrg, "TAG-A", testNow)
		require.NoError(t, err)
		assert.Equal(t, utc(2026, 11, 30, 23, 0), budget.PeriodStart.UTC())
		assert.Equal(t, utc(2026, 12, 31, 23, 0), budget.PeriodEnd.UTC())
		assert.Equal(t, int64(12000), budget.UsedWh(), "the sessions of 1 and 15 December")
	})

	t.Run("a usage that cannot be read", func(t *testing.T) {
		_, err := limit.Budget(f.ctx, failingUsage{Store: f.store}, testOrg, "TAG-A", testNow)
		assert.ErrorContains(t, err, "the usage cannot be read")
		assert.ErrorContains(t, err, perToken.Id)
	})

	t.Run("a time zone that is not known", func(t *testing.T) {
		broken := &sessionrules.EnergyLimit{Rule: perToken, Params: &store.EnergyLimitParams{LimitKwh: 1, TimeZone: "Mars/Olympus"}}
		_, err := broken.Budget(f.ctx, f.store, testOrg, "TAG-A", testNow)
		assert.ErrorContains(t, err, "Mars/Olympus")
	})
}
