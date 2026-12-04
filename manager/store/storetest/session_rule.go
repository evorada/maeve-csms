// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The ids that the rules of these tests name: a location and two token groups. A rule
// only names them: they do not have to be stored.
var (
	ruleLocation   = testAssetId(11)
	ruleGroup      = testAssetId(31)
	ruleOtherGroup = testAssetId(32)
)

// The period of the usage tests: a month from the 15th at midnight.
var (
	usageFrom = time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	usageTo   = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
)

// testEnergyRule is an enabled energy limit without an id: the store generates it.
func testEnergyRule(orgId string, scope store.SessionRuleScope, scopeRef, params string) *store.SessionRule {
	return &store.SessionRule{
		OrgId: orgId, Scope: scope, ScopeRef: scopeRef,
		Kind: store.SessionRuleKindEnergyLimit, Params: json.RawMessage(params), Enabled: true,
	}
}

// testTimeRule is an enabled time limit without an id.
func testTimeRule(orgId string, scope store.SessionRuleScope, scopeRef, params string) *store.SessionRule {
	return &store.SessionRule{
		OrgId: orgId, Scope: scope, ScopeRef: scopeRef,
		Kind: store.SessionRuleKindTimeLimit, Params: json.RawMessage(params), Enabled: true,
	}
}

// namedRule gives the rule a name, by which the tests tell the rules of a list apart.
func namedRule(name string, rule *store.SessionRule) *store.SessionRule {
	rule.Name = &name
	return rule
}

func createSessionRule(t *testing.T, s store.Engine, rule *store.SessionRule) *store.SessionRule {
	t.Helper()
	require.NoError(t, s.CreateSessionRule(context.Background(), rule))
	return rule
}

func lookupSessionRule(t *testing.T, s store.Engine, id string) *store.SessionRule {
	t.Helper()
	rule, err := s.LookupSessionRule(context.Background(), id)
	require.NoError(t, err)
	return rule
}

func sessionRuleNames(rules []*store.SessionRule) []string {
	names := make([]string, len(rules))
	for i, rule := range rules {
		if rule.Name != nil {
			names[i] = *rule.Name
		}
	}
	return names
}

// listSessionRuleNames returns the names of the rules of the orgs that the filter
// selects, in one page.
func listSessionRuleNames(t *testing.T, s store.Engine, orgIds []string, filter store.SessionRuleFilter) []string {
	t.Helper()
	filter.Page.Limit = 100
	rules, next, err := s.ListSessionRules(context.Background(), orgIds, filter)
	require.NoError(t, err)
	require.Empty(t, next)
	require.NotNil(t, rules)
	return sessionRuleNames(rules)
}

// TestSessionRuleStore is the contract of the rules of store.SessionRuleStore: create,
// update, lookup, list and delete, and the rules that apply to a session. newStore
// returns an empty store.
func TestSessionRuleStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("rule round trip", func(t *testing.T) {
		s := newStore(t)
		before := time.Now().Add(-time.Minute)

		const params = `{"limit_kwh": 250.5, "anchor_day": 15, "time_zone": "Europe/Madrid", "budget_mode": "shared"}`
		rule := namedRule("Staff budget", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, strings.ToUpper(ruleGroup), params))
		createSessionRule(t, s, rule)

		assertUUIDv7(t, rule.Id)
		assert.Equal(t, orgA, rule.OrgId)
		assert.Equal(t, store.SessionRuleScopeTokenGroup, rule.Scope)
		assert.Equal(t, ruleGroup, rule.ScopeRef, "canonical form")
		assert.Equal(t, store.SessionRuleKindEnergyLimit, rule.Kind)
		assert.Equal(t, ptr("Staff budget"), rule.Name)
		assert.JSONEq(t, params, string(rule.Params))
		assert.True(t, rule.Enabled)
		assert.Equal(t, int64(1), rule.Version)
		assert.True(t, rule.CreatedAt.After(before))
		assert.Equal(t, rule.CreatedAt, rule.UpdatedAt)
		assert.Equal(t, time.UTC, rule.CreatedAt.Location())
		assert.Equal(t, rule, lookupSessionRule(t, s, rule.Id))
		assert.Equal(t, rule, lookupSessionRule(t, s, strings.ToUpper(rule.Id)), "an id is a UUID in any case")

		// the settings are read from what the store gives back
		limit, err := lookupSessionRule(t, s, rule.Id).EnergyLimit()
		require.NoError(t, err)
		assert.Equal(t, 250.5, limit.LimitKwh)
		assert.Equal(t, 15, limit.AnchorDay)
		assert.Equal(t, store.BudgetModeShared, limit.BudgetMode)

		// the store keeps its own copy
		got := lookupSessionRule(t, s, rule.Id)
		*got.Name = "changed"
		got.Params[2] = 'X'
		got.Enabled = false
		assert.Equal(t, rule, lookupSessionRule(t, s, rule.Id))
		given := json.RawMessage(`{"max_duration_s": 7200}`)
		copied := createSessionRule(t, s, &store.SessionRule{OrgId: orgA, Scope: store.SessionRuleScopeOrg, Kind: store.SessionRuleKindTimeLimit, Params: given})
		given[2] = 'X'
		assert.JSONEq(t, `{"max_duration_s": 7200}`, string(lookupSessionRule(t, s, copied.Id).Params))

		// a rule with a given id and nothing else that is not needed
		plain := &store.SessionRule{
			Id: strings.ToUpper(testAssetId(1)), OrgId: strings.ToUpper(orgB), Scope: store.SessionRuleScopeToken, ScopeRef: "04a1B2",
			Kind: store.SessionRuleKindEnergyLimit, Params: json.RawMessage(`{"limit_kwh":10}`), Version: 7,
			CreatedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		createSessionRule(t, s, plain)
		assert.Equal(t, testAssetId(1), plain.Id, "canonical form")
		assert.Equal(t, orgB, plain.OrgId, "canonical form")
		assert.Equal(t, "04a1B2", plain.ScopeRef, "the UID of a token is kept as it is")
		assert.Nil(t, plain.Name)
		assert.False(t, plain.Enabled, "a rule is as enabled as it is given")
		assert.Equal(t, int64(1), plain.Version, "a new rule has version 1, whatever it is given")
		assert.True(t, plain.CreatedAt.After(before), "the store sets the timestamps")
		assert.Equal(t, plain, lookupSessionRule(t, s, testAssetId(1)))

		assert.Nil(t, lookupSessionRule(t, s, testAssetId(99)))
		assert.Nil(t, lookupSessionRule(t, s, "not-a-uuid"))
	})

	t.Run("an org has one rule of a kind for a scope", func(t *testing.T) {
		s := newStore(t)
		const energy, duration = `{"limit_kwh": 10}`, `{"max_duration_s": 7200}`
		createSessionRule(t, s, namedRule("org", testEnergyRule(orgA, store.SessionRuleScopeOrg, "", energy)))
		createSessionRule(t, s, namedRule("group", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleGroup, energy)))
		createSessionRule(t, s, namedRule("token", testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG1", energy)))
		createSessionRule(t, s, namedRule("location", testTimeRule(orgA, store.SessionRuleScopeLocation, ruleLocation, duration)))

		for name, again := range map[string]*store.SessionRule{
			"of the org":                                    testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `{"limit_kwh": 99}`),
			"of the org, written in capitals":               testEnergyRule(strings.ToUpper(orgA), store.SessionRuleScopeOrg, "", energy),
			"of the token group":                            testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleGroup, energy),
			"of the token group, however its id is written": testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, strings.ToUpper(ruleGroup), energy),
			"of the token":                                  testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG1", energy),
			"of the location":                               testTimeRule(orgA, store.SessionRuleScopeLocation, ruleLocation, duration),
		} {
			err := s.CreateSessionRule(ctx, again)
			assert.ErrorIs(t, err, store.ErrAlreadyExists, name)
			assert.Empty(t, again.Id, "a rule that is refused is left as it was given: %s", name)
		}

		// another kind, another scope, another org
		createSessionRule(t, s, namedRule("org duration", testTimeRule(orgA, store.SessionRuleScopeOrg, "", duration)))
		createSessionRule(t, s, namedRule("other group", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleOtherGroup, energy)))
		createSessionRule(t, s, namedRule("other token", testEnergyRule(orgA, store.SessionRuleScopeToken, "tag1", energy)))
		createSessionRule(t, s, namedRule("token named like the group", testEnergyRule(orgA, store.SessionRuleScopeToken, ruleGroup, energy)))
		createSessionRule(t, s, namedRule("org of B", testEnergyRule(orgB, store.SessionRuleScopeOrg, "", energy)))
		createSessionRule(t, s, namedRule("token of B", testEnergyRule(orgB, store.SessionRuleScopeToken, "TAG1", energy)))

		// an id is taken once
		taken := lookupSessionRule(t, s, listSessionRules(t, s, orgB)[0].Id)
		sameId := testEnergyRule(orgB, store.SessionRuleScopeToken, "TAG9", energy)
		sameId.Id = strings.ToUpper(taken.Id)
		assert.ErrorIs(t, s.CreateSessionRule(ctx, sameId), store.ErrAlreadyExists)
		assert.Equal(t, taken, lookupSessionRule(t, s, taken.Id))

		assert.ElementsMatch(t,
			[]string{"org", "group", "token", "location", "org duration", "other group", "other token", "token named like the group"},
			listSessionRuleNames(t, s, []string{orgA}, store.SessionRuleFilter{}))
		assert.ElementsMatch(t, []string{"org of B", "token of B"}, listSessionRuleNames(t, s, []string{orgB}, store.SessionRuleFilter{}))

		// the scope of a rule that was deleted is free again
		group := listSessionRules(t, s, orgA, store.SessionRuleFilter{Scope: ptr(store.SessionRuleScopeTokenGroup), ScopeRef: &ruleGroup})
		require.Len(t, group, 1)
		require.NoError(t, s.DeleteSessionRule(ctx, group[0].Id))
		createSessionRule(t, s, namedRule("group again", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleGroup, energy)))
	})

	t.Run("a rule that is not valid is not stored", func(t *testing.T) {
		s := newStore(t)
		notAnId := testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`)
		notAnId.Id = "rule-1"
		for name, rule := range map[string]*store.SessionRule{
			"an energy limit of a location":   testEnergyRule(orgA, store.SessionRuleScopeLocation, ruleLocation, `{"limit_kwh": 10}`),
			"a time limit of a token":         testTimeRule(orgA, store.SessionRuleScopeToken, "TAG1", `{"max_duration_s": 7200}`),
			"the org with a ref":              testEnergyRule(orgA, store.SessionRuleScopeOrg, "TAG1", `{"limit_kwh": 10}`),
			"a token group that is not an id": testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, "staff", `{"limit_kwh": 10}`),
			"a shared budget of a token":      testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10, "budget_mode": "shared"}`),
			"no limit":                        testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `{}`),
			"params that are no object":       testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `[]`),
			"no params":                       testEnergyRule(orgA, store.SessionRuleScopeOrg, "", ``),
			"an unknown setting":              testTimeRule(orgA, store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "limit_kwh": 10}`),
			"an org that is not a UUID":       testEnergyRule("org-a", store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`),
			"no org":                          testEnergyRule("", store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`),
			"an id that is not a UUID":        notAnId,
		} {
			err := s.CreateSessionRule(ctx, rule)
			assert.Error(t, err, name)
			assert.NotErrorIs(t, err, store.ErrAlreadyExists, name)
		}
		assert.Error(t, s.CreateSessionRule(ctx, nil))

		// what the settings of a rule do not allow is told with the field
		err := s.CreateSessionRule(ctx, testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchor_day": 29}`))
		var refusal *store.SessionRuleError
		require.True(t, errors.As(err, &refusal), "%v", err)
		assert.Equal(t, "params.anchor_day", refusal.Field)

		assert.Empty(t, listSessionRules(t, s, orgA))
		assert.Empty(t, listSessionRules(t, s, orgB))
	})

	t.Run("update writes the name, the params and whether the rule is enabled", func(t *testing.T) {
		s := newStore(t)
		rule := createSessionRule(t, s, namedRule("Fleet", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleGroup, `{"limit_kwh": 10}`)))
		other := createSessionRule(t, s, namedRule("Org", testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `{"limit_kwh": 500}`)))
		created := *rule

		update := &store.SessionRule{
			Id: strings.ToUpper(rule.Id), OrgId: strings.ToUpper(orgA), Scope: store.SessionRuleScopeTokenGroup, ScopeRef: strings.ToUpper(ruleGroup),
			Kind: store.SessionRuleKindEnergyLimit, Params: json.RawMessage(`{"limit_kwh": 25, "budget_mode": "shared", "dry_run": true}`),
			Enabled: false, Version: 1, CreatedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		require.NoError(t, s.UpdateSessionRule(ctx, update))
		assert.Equal(t, created.Id, update.Id, "canonical form")
		assert.Equal(t, orgA, update.OrgId)
		assert.Equal(t, ruleGroup, update.ScopeRef)
		assert.Nil(t, update.Name, "the name is written as it is given")
		assert.JSONEq(t, `{"limit_kwh": 25, "budget_mode": "shared", "dry_run": true}`, string(update.Params))
		assert.False(t, update.Enabled)
		assert.Equal(t, int64(2), update.Version)
		assert.Equal(t, created.CreatedAt, update.CreatedAt, "the creation time stays")
		assert.False(t, update.UpdatedAt.Before(created.UpdatedAt))
		assert.Equal(t, time.UTC, update.UpdatedAt.Location())
		assert.Equal(t, update, lookupSessionRule(t, s, rule.Id))

		// the next update names the next version
		update.Name = ptr("Fleet 2")
		update.Enabled = true
		require.NoError(t, s.UpdateSessionRule(ctx, update))
		assert.Equal(t, int64(3), update.Version)
		stored := lookupSessionRule(t, s, rule.Id)
		assert.Equal(t, update, stored)
		assert.Equal(t, ptr("Fleet 2"), stored.Name)
		assert.True(t, stored.Enabled)

		// a version that is not the stored one writes nothing
		for _, version := range []int64{1, 2, 4, 0, -1} {
			stale := *stored
			stale.Version = version
			stale.Name = ptr("stale")
			assert.ErrorIs(t, s.UpdateSessionRule(ctx, &stale), store.ErrVersionConflict, "version %d", version)
			assert.Equal(t, ptr("stale"), stale.Name, "a rule that is refused is left as it was given")
		}
		assert.Equal(t, stored, lookupSessionRule(t, s, rule.Id))

		// a rule that does not exist
		missing := *stored
		missing.Id = testAssetId(99)
		assert.ErrorIs(t, s.UpdateSessionRule(ctx, &missing), store.ErrNotFound)
		missing.Id = "not-a-uuid"
		assert.ErrorIs(t, s.UpdateSessionRule(ctx, &missing), store.ErrNotFound)

		// the org, the kind and the scope of a rule stay what they are
		for name, change := range map[string]func(*store.SessionRule){
			"another org": func(r *store.SessionRule) { r.OrgId = orgB },
			"another scope": func(r *store.SessionRule) {
				r.Scope, r.ScopeRef, r.Params = store.SessionRuleScopeToken, "TAG1", json.RawMessage(`{"limit_kwh": 25}`)
			},
			"another scope ref": func(r *store.SessionRule) { r.ScopeRef = ruleOtherGroup },
			"another kind": func(r *store.SessionRule) {
				r.Scope, r.ScopeRef, r.Kind, r.Params = store.SessionRuleScopeOrg, "", store.SessionRuleKindTimeLimit, json.RawMessage(`{"max_duration_s": 60}`)
			},
			"the scope of another rule": func(r *store.SessionRule) {
				r.Scope, r.ScopeRef, r.Params = store.SessionRuleScopeOrg, "", json.RawMessage(`{"limit_kwh": 1}`)
			},
		} {
			changed := *stored
			change(&changed)
			assert.ErrorIs(t, s.UpdateSessionRule(ctx, &changed), store.ErrInvalidState, name)
		}
		// a version that is stale is told first
		both := *stored
		both.Version, both.ScopeRef = 1, ruleOtherGroup
		assert.ErrorIs(t, s.UpdateSessionRule(ctx, &both), store.ErrVersionConflict)

		// settings that are not valid, for the scope that the rule has
		invalid := *stored
		invalid.Params = json.RawMessage(`{"limit_kwh": 0}`)
		err := s.UpdateSessionRule(ctx, &invalid)
		var refusal *store.SessionRuleError
		require.True(t, errors.As(err, &refusal), "%v", err)
		assert.Equal(t, "params.limit_kwh", refusal.Field)
		shared := *other
		shared.Params = json.RawMessage(`{"limit_kwh": 500, "budget_mode": "shared"}`)
		assert.Error(t, s.UpdateSessionRule(ctx, &shared), "a shared budget is for a token group")
		noOrg := *stored
		noOrg.OrgId = "org-a"
		assert.Error(t, s.UpdateSessionRule(ctx, &noOrg))
		assert.Error(t, s.UpdateSessionRule(ctx, nil))

		assert.Equal(t, stored, lookupSessionRule(t, s, rule.Id), "nothing of this was written")
		assert.Equal(t, other, lookupSessionRule(t, s, other.Id), "the other rule is as it was")
	})

	t.Run("the rules of the orgs are listed by id, filtered, in pages", func(t *testing.T) {
		s := newStore(t)
		const energy, duration = `{"limit_kwh": 10}`, `{"max_duration_s": 7200}`
		create := func(n int, name string, rule *store.SessionRule) {
			t.Helper()
			rule.Id = testAssetId(n)
			createSessionRule(t, s, namedRule(name, rule))
		}
		// created in another order than their ids
		create(4, "org duration", testTimeRule(orgA, store.SessionRuleScopeOrg, "", duration))
		create(1, "org", testEnergyRule(orgA, store.SessionRuleScopeOrg, "", energy))
		create(6, "org of B", testEnergyRule(orgB, store.SessionRuleScopeOrg, "", energy))
		create(2, "group", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleGroup, energy))
		disabled := testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG1", energy)
		disabled.Enabled = false
		create(3, "token", disabled)
		create(5, "location", testTimeRule(orgA, store.SessionRuleScopeLocation, ruleLocation, duration))
		create(7, "other token", testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG2", energy))

		ofA := []string{"org", "group", "token", "org duration", "location", "other token"}
		assert.Equal(t, ofA, listSessionRuleNames(t, s, []string{orgA}, store.SessionRuleFilter{}))
		assert.Equal(t, []string{"org of B"}, listSessionRuleNames(t, s, []string{orgB}, store.SessionRuleFilter{}))
		assert.Equal(t, []string{"org", "group", "token", "org duration", "location", "org of B", "other token"},
			listSessionRuleNames(t, s, []string{strings.ToUpper(orgB), orgA}, store.SessionRuleFilter{}))
		assert.Empty(t, listSessionRuleNames(t, s, []string{orgC}, store.SessionRuleFilter{}))
		assert.Empty(t, listSessionRuleNames(t, s, nil, store.SessionRuleFilter{}), "no org lists nothing")
		_, _, err := s.ListSessionRules(ctx, []string{"org-a"}, store.SessionRuleFilter{})
		assert.Error(t, err, "an org id that is not a UUID")

		energyLimit, timeLimit := store.SessionRuleKindEnergyLimit, store.SessionRuleKindTimeLimit
		for name, tc := range map[string]struct {
			filter store.SessionRuleFilter
			want   []string
		}{
			"of a kind":                       {store.SessionRuleFilter{Kind: &energyLimit}, []string{"org", "group", "token", "other token"}},
			"of the other kind":               {store.SessionRuleFilter{Kind: &timeLimit}, []string{"org duration", "location"}},
			"of a kind that is none":          {store.SessionRuleFilter{Kind: ptr(store.SessionRuleKind("power_limit"))}, []string{}},
			"of a scope":                      {store.SessionRuleFilter{Scope: ptr(store.SessionRuleScopeToken)}, []string{"token", "other token"}},
			"of the org itself":               {store.SessionRuleFilter{Scope: ptr(store.SessionRuleScopeOrg)}, []string{"org", "org duration"}},
			"for what a scope names":          {store.SessionRuleFilter{Scope: ptr(store.SessionRuleScopeToken), ScopeRef: ptr("TAG2")}, []string{"other token"}},
			"for a ref":                       {store.SessionRuleFilter{ScopeRef: &ruleGroup}, []string{"group"}},
			"for no ref":                      {store.SessionRuleFilter{ScopeRef: ptr("")}, []string{"org", "org duration"}},
			"for a ref that no rule has":      {store.SessionRuleFilter{ScopeRef: ptr("tag2")}, []string{}},
			"that are enabled":                {store.SessionRuleFilter{Enabled: ptr(true)}, []string{"org", "group", "org duration", "location", "other token"}},
			"that are switched off":           {store.SessionRuleFilter{Enabled: ptr(false)}, []string{"token"}},
			"every filter together":           {store.SessionRuleFilter{Kind: &energyLimit, Scope: ptr(store.SessionRuleScopeToken), ScopeRef: ptr("TAG1"), Enabled: ptr(false)}, []string{"token"}},
			"filters that exclude each other": {store.SessionRuleFilter{Kind: &timeLimit, Scope: ptr(store.SessionRuleScopeToken)}, []string{}},
		} {
			assert.Equal(t, tc.want, listSessionRuleNames(t, s, []string{orgA}, tc.filter), name)
		}

		// pages
		var names []string
		filter := store.SessionRuleFilter{Page: store.PageRequest{Limit: 4}}
		for range 3 {
			rules, next, err := s.ListSessionRules(ctx, []string{orgA}, filter)
			require.NoError(t, err)
			names = append(names, sessionRuleNames(rules)...)
			if filter.Page.Cursor = next; next == "" {
				break
			}
			require.Len(t, rules, 4)
		}
		assert.Equal(t, ofA, names)
		// a page that ends with the last rule has no next page
		rules, next, err := s.ListSessionRules(ctx, []string{orgA}, store.SessionRuleFilter{Page: store.PageRequest{Limit: 6}})
		require.NoError(t, err)
		assert.Len(t, rules, 6)
		assert.Empty(t, next)
		// a filtered list in pages
		rules, next, err = s.ListSessionRules(ctx, []string{orgA}, store.SessionRuleFilter{Kind: &energyLimit, Page: store.PageRequest{Limit: 3}})
		require.NoError(t, err)
		assert.Equal(t, []string{"org", "group", "token"}, sessionRuleNames(rules))
		rules, next, err = s.ListSessionRules(ctx, []string{orgA}, store.SessionRuleFilter{Kind: &energyLimit, Page: store.PageRequest{Limit: 3, Cursor: next}})
		require.NoError(t, err)
		assert.Equal(t, []string{"other token"}, sessionRuleNames(rules))
		assert.Empty(t, next)

		_, _, err = s.ListSessionRules(ctx, []string{orgA}, store.SessionRuleFilter{Page: store.PageRequest{Cursor: "not a cursor"}})
		assert.ErrorIs(t, err, store.ErrInvalidCursor)
	})

	t.Run("delete", func(t *testing.T) {
		s := newStore(t)
		rule := createSessionRule(t, s, namedRule("org", testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`)))
		kept := createSessionRule(t, s, namedRule("token", testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10}`)))

		require.NoError(t, s.DeleteSessionRule(ctx, strings.ToUpper(rule.Id)))
		assert.Nil(t, lookupSessionRule(t, s, rule.Id))
		assert.Equal(t, []string{"token"}, listSessionRuleNames(t, s, []string{orgA}, store.SessionRuleFilter{}))
		assert.Equal(t, kept, lookupSessionRule(t, s, kept.Id))

		// deleting what is not there does nothing
		require.NoError(t, s.DeleteSessionRule(ctx, rule.Id))
		require.NoError(t, s.DeleteSessionRule(ctx, testAssetId(99)))
		require.NoError(t, s.DeleteSessionRule(ctx, "not-a-uuid"))
		assert.ErrorIs(t, s.UpdateSessionRule(ctx, rule), store.ErrNotFound)
		assert.Equal(t, []string{"token"}, listSessionRuleNames(t, s, []string{orgA}, store.SessionRuleFilter{}))
	})

	t.Run("the rules that apply to a session", func(t *testing.T) {
		s := newStore(t)
		const energy, duration = `{"limit_kwh": 10}`, `{"max_duration_s": 7200}`
		orgRule := createSessionRule(t, s, namedRule("org", testEnergyRule(orgA, store.SessionRuleScopeOrg, "", energy)))
		createSessionRule(t, s, namedRule("group", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleGroup, energy)))
		createSessionRule(t, s, namedRule("other group", testEnergyRule(orgA, store.SessionRuleScopeTokenGroup, ruleOtherGroup, energy)))
		createSessionRule(t, s, namedRule("token", testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG1", energy)))
		createSessionRule(t, s, namedRule("other token", testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG2", energy)))
		switchedOff := testEnergyRule(orgA, store.SessionRuleScopeToken, "TAG3", energy)
		switchedOff.Enabled = false
		createSessionRule(t, s, namedRule("switched off", switchedOff))
		createSessionRule(t, s, namedRule("org duration", testTimeRule(orgA, store.SessionRuleScopeOrg, "", duration)))
		createSessionRule(t, s, namedRule("location", testTimeRule(orgA, store.SessionRuleScopeLocation, ruleLocation, duration)))
		createSessionRule(t, s, namedRule("org of B", testEnergyRule(orgB, store.SessionRuleScopeOrg, "", energy)))
		createSessionRule(t, s, namedRule("token of B", testEnergyRule(orgB, store.SessionRuleScopeToken, "TAG1", energy)))

		applicable := func(orgId string, kind store.SessionRuleKind, refs store.SessionRuleRefs) []string {
			t.Helper()
			rules, err := s.ApplicableSessionRules(ctx, orgId, kind, refs)
			require.NoError(t, err)
			return sessionRuleNames(rules)
		}
		energyLimit, timeLimit := store.SessionRuleKindEnergyLimit, store.SessionRuleKindTimeLimit
		for name, tc := range map[string]struct {
			orgId string
			kind  store.SessionRuleKind
			refs  store.SessionRuleRefs
			want  []string
		}{
			"the rule of the org alone":             {orgA, energyLimit, store.SessionRuleRefs{}, []string{"org"}},
			"a token":                               {orgA, energyLimit, store.SessionRuleRefs{TokenUid: "TAG1"}, []string{"token", "org"}},
			"a token in a group":                    {orgA, energyLimit, store.SessionRuleRefs{TokenUid: "TAG1", TokenGroupId: ruleGroup}, []string{"token", "group", "org"}},
			"a token without a rule in a group":     {orgA, energyLimit, store.SessionRuleRefs{TokenUid: "TAG9", TokenGroupId: ruleOtherGroup}, []string{"other group", "org"}},
			"a group, however its id is written":    {orgA, energyLimit, store.SessionRuleRefs{TokenGroupId: strings.ToUpper(ruleGroup)}, []string{"group", "org"}},
			"a group without a rule":                {orgA, energyLimit, store.SessionRuleRefs{TokenGroupId: testAssetId(39)}, []string{"org"}},
			"a group id that is none":               {orgA, energyLimit, store.SessionRuleRefs{TokenGroupId: "staff"}, []string{"org"}},
			"a token UID is matched as it is":       {orgA, energyLimit, store.SessionRuleRefs{TokenUid: "tag1"}, []string{"org"}},
			"a rule that is switched off":           {orgA, energyLimit, store.SessionRuleRefs{TokenUid: "TAG3"}, []string{"org"}},
			"a token with the UID of a group id":    {orgA, energyLimit, store.SessionRuleRefs{TokenUid: ruleGroup}, []string{"org"}},
			"a group with the id of a token UID":    {orgA, energyLimit, store.SessionRuleRefs{TokenGroupId: "TAG1"}, []string{"org"}},
			"a location has no energy limit":        {orgA, energyLimit, store.SessionRuleRefs{LocationId: ruleLocation, TokenUid: "TAG2"}, []string{"other token", "org"}},
			"the time limit of a location":          {orgA, timeLimit, store.SessionRuleRefs{LocationId: ruleLocation}, []string{"location", "org duration"}},
			"a location, however its id is written": {orgA, timeLimit, store.SessionRuleRefs{LocationId: strings.ToUpper(ruleLocation)}, []string{"location", "org duration"}},
			"a location without a rule":             {orgA, timeLimit, store.SessionRuleRefs{LocationId: testAssetId(19)}, []string{"org duration"}},
			"a token has no time limit":             {orgA, timeLimit, store.SessionRuleRefs{TokenUid: "TAG1", TokenGroupId: ruleGroup}, []string{"org duration"}},
			"the rules of another org":              {orgB, energyLimit, store.SessionRuleRefs{TokenUid: "TAG1", TokenGroupId: ruleGroup}, []string{"token of B", "org of B"}},
			"an org, however its id is written":     {strings.ToUpper(orgB), energyLimit, store.SessionRuleRefs{}, []string{"org of B"}},
			"an org without rules of the kind":      {orgB, timeLimit, store.SessionRuleRefs{LocationId: ruleLocation}, []string{}},
			"an org without rules":                  {orgC, energyLimit, store.SessionRuleRefs{TokenUid: "TAG1"}, []string{}},
			"a kind that is none":                   {orgA, "power_limit", store.SessionRuleRefs{TokenUid: "TAG1"}, []string{}},
		} {
			assert.Equal(t, tc.want, applicable(tc.orgId, tc.kind, tc.refs), name)
		}
		_, err := s.ApplicableSessionRules(ctx, "org-a", energyLimit, store.SessionRuleRefs{})
		assert.Error(t, err, "an org id that is not a UUID")

		// what is returned is a copy
		rules, err := s.ApplicableSessionRules(ctx, orgA, energyLimit, store.SessionRuleRefs{})
		require.NoError(t, err)
		require.Len(t, rules, 1)
		assert.Equal(t, orgRule, rules[0])
		rules[0].Enabled = false
		assert.Equal(t, []string{"org"}, applicable(orgA, energyLimit, store.SessionRuleRefs{}))

		// the rule of the org is switched off, and deleted
		orgRule.Enabled = false
		require.NoError(t, s.UpdateSessionRule(ctx, orgRule))
		assert.Equal(t, []string{"token"}, applicable(orgA, energyLimit, store.SessionRuleRefs{TokenUid: "TAG1"}))
		assert.Empty(t, applicable(orgA, energyLimit, store.SessionRuleRefs{}))
		orgRule.Enabled = true
		require.NoError(t, s.UpdateSessionRule(ctx, orgRule))
		assert.Equal(t, []string{"org"}, applicable(orgA, energyLimit, store.SessionRuleRefs{}))
		require.NoError(t, s.DeleteSessionRule(ctx, orgRule.Id))
		assert.Empty(t, applicable(orgA, energyLimit, store.SessionRuleRefs{}))
	})
}

// listSessionRules returns the rules of the org that the filter selects, in one page.
func listSessionRules(t *testing.T, s store.Engine, orgId string, filters ...store.SessionRuleFilter) []*store.SessionRule {
	t.Helper()
	filter := store.SessionRuleFilter{}
	if len(filters) > 0 {
		filter = filters[0]
	}
	filter.Page.Limit = 100
	rules, next, err := s.ListSessionRules(context.Background(), []string{orgId}, filter)
	require.NoError(t, err)
	require.Empty(t, next)
	return rules
}

// The times of the events of these tests, in whole seconds.
var ruleEventT0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// testRuleEvent is an event of a rule of orgA at assetStationA, so many minutes after
// ruleEventT0, without an id: the store generates it.
func testRuleEvent(ruleId, dedupeKey string, minutes int) *store.SessionRuleEvent {
	return &store.SessionRuleEvent{
		OrgId:      orgA,
		RuleId:     ruleId,
		Kind:       store.SessionRuleKindEnergyLimit,
		Stage:      store.SessionRuleStageStop,
		DedupeKey:  dedupeKey,
		StationKey: assetStationA,
		CreatedAt:  ruleEventT0.Add(time.Duration(minutes) * time.Minute),
	}
}

// testRuleOutboxEvent is the outbox event that tells of a rule that was triggered.
func testRuleOutboxEvent(ruleId string) *store.OutboxEvent {
	ev := testOutboxEvent(orgA, "session.rule_triggered", ruleId)
	ev.Subject = "urn:cpms:" + orgA + ":session-rule/" + ruleId
	return ev
}

func recordRuleEvent(t *testing.T, s store.Engine, evt *store.SessionRuleEvent) *store.SessionRuleEvent {
	t.Helper()
	recorded, err := s.RecordSessionRuleEvent(context.Background(), evt, nil)
	require.NoError(t, err)
	require.True(t, recorded, "the rule has an event with the dedupe key %q", evt.DedupeKey)
	return evt
}

func ruleEventKeys(events []*store.SessionRuleEvent) []string {
	keys := make([]string, len(events))
	for i, evt := range events {
		keys[i] = evt.DedupeKey
	}
	return keys
}

// listRuleEventKeys returns the dedupe keys of the events of the orgs that the filter
// selects, in one page.
func listRuleEventKeys(t *testing.T, s store.Engine, orgIds []string, filter store.SessionRuleEventFilter) []string {
	t.Helper()
	filter.Page.Limit = 100
	events, next, err := s.ListSessionRuleEvents(context.Background(), orgIds, filter)
	require.NoError(t, err)
	require.Empty(t, next)
	require.NotNil(t, events)
	return ruleEventKeys(events)
}

// TestSessionRuleEvents is the contract of the record of the triggered rules of
// store.SessionRuleStore. newStore returns an empty store.
func TestSessionRuleEvents(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	ruleId, otherRuleId := testAssetId(71), testAssetId(72)

	t.Run("event round trip", func(t *testing.T) {
		s := newStore(t)
		before := time.Now().Add(-time.Minute)

		const details = `{"consumed_wh": 10250, "limit_wh": 10000, "period_start": "2026-11-15T00:00:00Z"}`
		commandId := testCommandId(1)
		evt := &store.SessionRuleEvent{
			OrgId: strings.ToUpper(orgA), RuleId: strings.ToUpper(ruleId),
			Kind: store.SessionRuleKindTimeLimit, Stage: store.SessionRuleStageWarn, DryRun: true,
			DedupeKey: "warn:tx-1:dry", StationKey: assetStationA,
			ConnectorId: ptr(2), TransactionId: ptr("tx-1"), TokenUid: ptr("TAG1"),
			Details: json.RawMessage(details), CommandId: ptr(strings.ToUpper(commandId)),
			CreatedAt: time.Date(2026, 12, 3, 13, 0, 0, 123456789, time.FixedZone("CET", 3600)),
		}
		recorded, err := s.RecordSessionRuleEvent(ctx, evt, nil)
		require.NoError(t, err)
		require.True(t, recorded)

		assertUUIDv7(t, evt.Id)
		assert.Equal(t, orgA, evt.OrgId, "canonical form")
		assert.Equal(t, ruleId, evt.RuleId, "canonical form")
		assert.Equal(t, store.SessionRuleKindTimeLimit, evt.Kind)
		assert.Equal(t, store.SessionRuleStageWarn, evt.Stage)
		assert.True(t, evt.DryRun)
		assert.Equal(t, "warn:tx-1:dry", evt.DedupeKey)
		assert.Equal(t, assetStationA, evt.StationKey)
		assert.Equal(t, ptr(2), evt.ConnectorId)
		assert.Equal(t, ptr("tx-1"), evt.TransactionId)
		assert.Equal(t, ptr("TAG1"), evt.TokenUid)
		assert.JSONEq(t, details, string(evt.Details))
		assert.Equal(t, &commandId, evt.CommandId, "canonical form")
		assert.Equal(t, time.Date(2026, 12, 3, 12, 0, 0, 123456000, time.UTC), evt.CreatedAt, "the instant, in UTC, to the microsecond")
		assert.Equal(t, time.UTC, evt.CreatedAt.Location())

		events, next, err := s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{})
		require.NoError(t, err)
		assert.Empty(t, next)
		require.Len(t, events, 1)
		assert.Equal(t, evt, events[0])

		// the store keeps its own copy
		events[0].Details[2] = 'X'
		*events[0].TokenUid = "changed"
		*events[0].ConnectorId = 9
		again, _, err := s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{})
		require.NoError(t, err)
		assert.Equal(t, evt, again[0])

		// an event with a given id and nothing else that is not needed
		plain := &store.SessionRuleEvent{
			Id: strings.ToUpper(testAssetId(81)), OrgId: orgB, RuleId: otherRuleId,
			Kind: store.SessionRuleKindEnergyLimit, Stage: store.SessionRuleStageReject, DedupeKey: "reject:TAG1:2026-11-15T00:00:00Z:live",
		}
		recorded, err = s.RecordSessionRuleEvent(ctx, plain, nil)
		require.NoError(t, err)
		require.True(t, recorded)
		assert.Equal(t, testAssetId(81), plain.Id, "canonical form")
		assert.False(t, plain.DryRun)
		assert.Empty(t, plain.StationKey)
		assert.Nil(t, plain.ConnectorId)
		assert.Nil(t, plain.TransactionId)
		assert.Nil(t, plain.TokenUid)
		assert.Nil(t, plain.CommandId)
		assert.JSONEq(t, `{}`, string(plain.Details), "an event without details has an empty object")
		assert.True(t, plain.CreatedAt.After(before), "without a time the event has the time of the store")
		assert.Equal(t, time.UTC, plain.CreatedAt.Location())
		ofB, _, err := s.ListSessionRuleEvents(ctx, []string{orgB}, store.SessionRuleEventFilter{})
		require.NoError(t, err)
		require.Len(t, ofB, 1)
		assert.Equal(t, plain, ofB[0])
	})

	t.Run("a rule has one event for a dedupe key", func(t *testing.T) {
		s := newStore(t)
		first := testRuleEvent(ruleId, "stop:tx-1:live", 0)
		firstOutbox := testRuleOutboxEvent(ruleId)
		recorded, err := s.RecordSessionRuleEvent(ctx, first, firstOutbox)
		require.NoError(t, err)
		require.True(t, recorded)
		assert.Positive(t, firstOutbox.Seq, "the outbox event was appended")

		// the same trigger again: nothing is stored, and nothing is told
		again := testRuleEvent(ruleId, "stop:tx-1:live", 5)
		again.Stage, again.DryRun, again.TokenUid = store.SessionRuleStageWarn, true, ptr("TAG9")
		given := *again
		againOutbox := testRuleOutboxEvent(ruleId)
		recorded, err = s.RecordSessionRuleEvent(ctx, again, againOutbox)
		require.NoError(t, err)
		assert.False(t, recorded)
		assert.Equal(t, &given, again, "an event that is not stored is left as it was given")
		assert.Zero(t, againOutbox.Seq)
		// also when the rule id is written another way
		upper := testRuleEvent(strings.ToUpper(ruleId), "stop:tx-1:live", 6)
		recorded, err = s.RecordSessionRuleEvent(ctx, upper, testRuleOutboxEvent(ruleId))
		require.NoError(t, err)
		assert.False(t, recorded)

		// another key of the rule, and the key of another rule, are other triggers
		otherKey := testRuleEvent(ruleId, "stop:tx-1:dry", 1)
		otherKeyOutbox := testRuleOutboxEvent(ruleId)
		recorded, err = s.RecordSessionRuleEvent(ctx, otherKey, otherKeyOutbox)
		require.NoError(t, err)
		assert.True(t, recorded)
		otherRule := testRuleEvent(otherRuleId, "stop:tx-1:live", 2)
		recorded, err = s.RecordSessionRuleEvent(ctx, otherRule, nil)
		require.NoError(t, err)
		assert.True(t, recorded, "the same key of another rule")
		// a key is matched as it is written
		caseKey := testRuleEvent(ruleId, "STOP:tx-1:live", 3)
		recorded, err = s.RecordSessionRuleEvent(ctx, caseKey, nil)
		require.NoError(t, err)
		assert.True(t, recorded)

		assert.Equal(t, []string{"STOP:tx-1:live", "stop:tx-1:live", "stop:tx-1:dry", "stop:tx-1:live"},
			listRuleEventKeys(t, s, []string{orgA}, store.SessionRuleEventFilter{}))
		events, _, err := s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{RuleId: &ruleId, Stage: ptr(store.SessionRuleStageStop)})
		require.NoError(t, err)
		require.Len(t, events, 3)
		assert.Equal(t, first, events[2], "the event of the first call is the one that is stored")

		// the outbox has what was appended with the events that were stored, in their order
		assert.Equal(t, []string{firstOutbox.Id, otherKeyOutbox.Id}, outboxIds(relayAll(t, s)))
	})

	t.Run("the outbox event is stored with the event", func(t *testing.T) {
		s := newStore(t)
		inside := testRuleEvent(ruleId, "stop:tx-1:live", 0)
		insideOutbox := testRuleOutboxEvent(ruleId)
		duplicateOutbox := testRuleOutboxEvent(ruleId)
		require.NoError(t, s.RunInTx(ctx, func(ctx context.Context) error {
			recorded, err := s.RecordSessionRuleEvent(ctx, inside, insideOutbox)
			require.NoError(t, err)
			require.True(t, recorded)
			// the transaction reads what it wrote
			events, _, err := s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{})
			require.NoError(t, err)
			assert.Equal(t, []string{"stop:tx-1:live"}, ruleEventKeys(events))
			recorded, err = s.RecordSessionRuleEvent(ctx, testRuleEvent(ruleId, "stop:tx-1:live", 1), duplicateOutbox)
			require.NoError(t, err)
			assert.False(t, recorded)
			return nil
		}))
		assert.Equal(t, []string{"stop:tx-1:live"}, listRuleEventKeys(t, s, []string{orgA}, store.SessionRuleEventFilter{}))
		assert.Equal(t, []string{insideOutbox.Id}, outboxIds(relayAll(t, s)))
	})

	t.Run("the command of an event is recorded", func(t *testing.T) {
		s := newStore(t)
		stop := recordRuleEvent(t, s, testRuleEvent(ruleId, "stop:tx-1:live", 0))
		other := recordRuleEvent(t, s, testRuleEvent(ruleId, "stop:tx-2:live", 1))
		require.Nil(t, stop.CommandId)

		commandId := testCommandId(7)
		require.NoError(t, s.SetSessionRuleEventCommand(ctx, strings.ToUpper(stop.Id), strings.ToUpper(commandId)))
		want := *stop
		want.CommandId = &commandId
		events, _, err := s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{})
		require.NoError(t, err)
		require.Len(t, events, 2)
		assert.Equal(t, other, events[0], "another event keeps its command")
		assert.Equal(t, &want, events[1], "the command in its canonical form, and nothing else changed")

		// a command that the event has is replaced, also inside a transaction
		replacement := testCommandId(8)
		require.NoError(t, s.RunInTx(ctx, func(ctx context.Context) error {
			return s.SetSessionRuleEventCommand(ctx, stop.Id, replacement)
		}))
		events, _, err = s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{RuleId: &ruleId})
		require.NoError(t, err)
		require.Len(t, events, 2)
		assert.Equal(t, &replacement, events[1].CommandId)
		assert.Nil(t, events[0].CommandId)

		// an event that does not exist, and an id that names none
		err = s.SetSessionRuleEventCommand(ctx, testAssetId(99), commandId)
		assert.ErrorIs(t, err, store.ErrNotFound)
		err = s.SetSessionRuleEventCommand(ctx, "event-1", commandId)
		assert.ErrorIs(t, err, store.ErrNotFound)
		// a command that is not a UUID changes nothing
		err = s.SetSessionRuleEventCommand(ctx, stop.Id, "command-1")
		require.Error(t, err)
		assert.NotErrorIs(t, err, store.ErrNotFound)
		events, _, err = s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{RuleId: &ruleId})
		require.NoError(t, err)
		assert.Equal(t, &replacement, events[1].CommandId)
	})

	t.Run("an event that the store cannot hold is not stored", func(t *testing.T) {
		s := newStore(t)
		for name, change := range map[string]func(*store.SessionRuleEvent){
			"no org":                    func(evt *store.SessionRuleEvent) { evt.OrgId = "" },
			"a rule that is not a UUID": func(evt *store.SessionRuleEvent) { evt.RuleId = "rule-1" },
			"an id that is not a UUID":  func(evt *store.SessionRuleEvent) { evt.Id = "event-1" },
			"an unknown kind":           func(evt *store.SessionRuleEvent) { evt.Kind = "power_limit" },
			"an unknown stage":          func(evt *store.SessionRuleEvent) { evt.Stage = "notify" },
			"no dedupe key":             func(evt *store.SessionRuleEvent) { evt.DedupeKey = "" },
			"a command that is no UUID": func(evt *store.SessionRuleEvent) { evt.CommandId = ptr("command-1") },
			"details that are a list":   func(evt *store.SessionRuleEvent) { evt.Details = json.RawMessage(`[]`) },
			"a station key too long":    func(evt *store.SessionRuleEvent) { evt.StationKey = strings.Repeat("s", 81) },
			"a transaction id too long": func(evt *store.SessionRuleEvent) { evt.TransactionId = ptr(strings.Repeat("t", 37)) },
		} {
			evt := testRuleEvent(ruleId, "stop:tx-1:live", 0)
			change(evt)
			outbox := testRuleOutboxEvent(ruleId)
			recorded, err := s.RecordSessionRuleEvent(ctx, evt, outbox)
			assert.Error(t, err, name)
			assert.False(t, recorded, name)
			assert.Zero(t, outbox.Seq, name)
		}
		recorded, err := s.RecordSessionRuleEvent(ctx, nil, nil)
		assert.Error(t, err)
		assert.False(t, recorded)

		// the id of an event is taken once
		taken := recordRuleEvent(t, s, testRuleEvent(ruleId, "stop:tx-1:live", 0))
		sameId := testRuleEvent(ruleId, "stop:tx-2:live", 1)
		sameId.Id = strings.ToUpper(taken.Id)
		outbox := testRuleOutboxEvent(ruleId)
		recorded, err = s.RecordSessionRuleEvent(ctx, sameId, outbox)
		assert.ErrorIs(t, err, store.ErrAlreadyExists)
		assert.False(t, recorded)
		assert.Zero(t, outbox.Seq)

		assert.Equal(t, []string{"stop:tx-1:live"}, listRuleEventKeys(t, s, []string{orgA}, store.SessionRuleEventFilter{}))
		assert.Empty(t, relayAll(t, s), "nothing was appended to the outbox")
	})

	t.Run("the events of a rule stay when the rule is deleted", func(t *testing.T) {
		s := newStore(t)
		rule := createSessionRule(t, s, testEnergyRule(orgA, store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`))
		recordRuleEvent(t, s, testRuleEvent(rule.Id, "stop:tx-1:live", 0))
		require.NoError(t, s.DeleteSessionRule(ctx, rule.Id))

		assert.Equal(t, []string{"stop:tx-1:live"}, listRuleEventKeys(t, s, []string{orgA}, store.SessionRuleEventFilter{RuleId: &rule.Id}))
		// and what was recorded for it stays recorded
		recorded, err := s.RecordSessionRuleEvent(ctx, testRuleEvent(rule.Id, "stop:tx-1:live", 1), nil)
		require.NoError(t, err)
		assert.False(t, recorded)
		// a rule does not have to exist for its event to be recorded
		recordRuleEvent(t, s, testRuleEvent(testAssetId(79), "stop:tx-1:live", 2))
	})

	t.Run("the events of the orgs are listed, the newest first, filtered", func(t *testing.T) {
		s := newStore(t)
		record := func(n int, evt *store.SessionRuleEvent, changes ...func(*store.SessionRuleEvent)) {
			t.Helper()
			evt.Id = testAssetId(n)
			for _, change := range changes {
				change(evt)
			}
			recordRuleEvent(t, s, evt)
		}
		stage := func(stage store.SessionRuleStage) func(*store.SessionRuleEvent) {
			return func(evt *store.SessionRuleEvent) { evt.Stage = stage }
		}
		token := func(uid string) func(*store.SessionRuleEvent) {
			return func(evt *store.SessionRuleEvent) { evt.TokenUid = &uid }
		}
		station := func(stationKey string) func(*store.SessionRuleEvent) {
			return func(evt *store.SessionRuleEvent) { evt.StationKey = stationKey }
		}
		org := func(orgId string) func(*store.SessionRuleEvent) {
			return func(evt *store.SessionRuleEvent) { evt.OrgId = orgId }
		}
		record(1, testRuleEvent(ruleId, "e1", 0), token("TAG1"), stage(store.SessionRuleStageReject))
		record(2, testRuleEvent(ruleId, "e2", 10), token("TAG1"))
		record(3, testRuleEvent(otherRuleId, "e3", 20), token("TAG2"), station(assetStationB), stage(store.SessionRuleStageWarn))
		record(4, testRuleEvent(otherRuleId, "e4", 30), station(assetStationB))
		// two events of the same time: the id decides, the last first
		record(6, testRuleEvent(ruleId, "e6", 40), token("tag1"))
		record(5, testRuleEvent(ruleId, "e5", 40), token("TAG1"))
		record(7, testRuleEvent(ruleId, "b1", 15), org(orgB), token("TAG1"), station(sessionStation))

		at := func(minutes int) *time.Time { return ptr(ruleEventT0.Add(time.Duration(minutes) * time.Minute)) }
		all := []string{"e6", "e5", "e4", "e3", "e2", "e1"}
		assert.Equal(t, all, listRuleEventKeys(t, s, []string{orgA}, store.SessionRuleEventFilter{}))
		assert.Equal(t, []string{"b1"}, listRuleEventKeys(t, s, []string{orgB}, store.SessionRuleEventFilter{}))
		assert.Equal(t, []string{"e6", "e5", "e4", "e3", "b1", "e2", "e1"},
			listRuleEventKeys(t, s, []string{strings.ToUpper(orgB), orgA}, store.SessionRuleEventFilter{}))
		assert.Empty(t, listRuleEventKeys(t, s, []string{orgC}, store.SessionRuleEventFilter{}))
		assert.Empty(t, listRuleEventKeys(t, s, nil, store.SessionRuleEventFilter{}), "no org lists nothing")
		_, _, err := s.ListSessionRuleEvents(ctx, []string{"org-a"}, store.SessionRuleEventFilter{})
		assert.Error(t, err, "an org id that is not a UUID")

		for name, tc := range map[string]struct {
			filter store.SessionRuleEventFilter
			want   []string
		}{
			"of a rule":                            {store.SessionRuleEventFilter{RuleId: &ruleId}, []string{"e6", "e5", "e2", "e1"}},
			"of a rule, however its id is written": {store.SessionRuleEventFilter{RuleId: ptr(strings.ToUpper(otherRuleId))}, []string{"e4", "e3"}},
			"of a rule without events":             {store.SessionRuleEventFilter{RuleId: ptr(testAssetId(79))}, []string{}},
			"of a rule that is none":               {store.SessionRuleEventFilter{RuleId: ptr("not-a-uuid")}, []string{}},
			"of a charge station":                  {store.SessionRuleEventFilter{StationKey: ptr(assetStationB)}, []string{"e4", "e3"}},
			"of a charge station of another org":   {store.SessionRuleEventFilter{StationKey: ptr(sessionStation)}, []string{}},
			"of a token":                           {store.SessionRuleEventFilter{TokenUid: ptr("TAG1")}, []string{"e5", "e2", "e1"}},
			"of a token, as it is written":         {store.SessionRuleEventFilter{TokenUid: ptr("tag1")}, []string{"e6"}},
			"of a token without events":            {store.SessionRuleEventFilter{TokenUid: ptr("TAG9")}, []string{}},
			"of a stage":                           {store.SessionRuleEventFilter{Stage: ptr(store.SessionRuleStageStop)}, []string{"e6", "e5", "e4", "e2"}},
			"of another stage":                     {store.SessionRuleEventFilter{Stage: ptr(store.SessionRuleStageReject)}, []string{"e1"}},
			"of a stage that is none":              {store.SessionRuleEventFilter{Stage: ptr(store.SessionRuleStage("notify"))}, []string{}},
			"from a time, which is in":             {store.SessionRuleEventFilter{From: at(30)}, []string{"e6", "e5", "e4"}},
			"to a time, which is out":              {store.SessionRuleEventFilter{To: at(20)}, []string{"e2", "e1"}},
			"in a period":                          {store.SessionRuleEventFilter{From: at(10), To: at(40)}, []string{"e4", "e3", "e2"}},
			"in a period of another time zone": {store.SessionRuleEventFilter{
				From: ptr(at(10).In(time.FixedZone("CEST", 7200))), To: ptr(at(40).In(time.FixedZone("EST", -5*3600))),
			}, []string{"e4", "e3", "e2"}},
			"in an empty period": {store.SessionRuleEventFilter{From: at(10), To: at(10)}, []string{}},
			"every filter together": {store.SessionRuleEventFilter{
				RuleId: &ruleId, StationKey: ptr(assetStationA), TokenUid: ptr("TAG1"), Stage: ptr(store.SessionRuleStageStop), From: at(5), To: at(40),
			}, []string{"e2"}},
		} {
			assert.Equal(t, tc.want, listRuleEventKeys(t, s, []string{orgA}, tc.filter), name)
		}

		// pages, of every size, also where a page ends between two events of the same time
		for limit := 1; limit <= 7; limit++ {
			var keys []string
			filter := store.SessionRuleEventFilter{Page: store.PageRequest{Limit: limit}}
			for range 10 {
				events, next, err := s.ListSessionRuleEvents(ctx, []string{orgA}, filter)
				require.NoError(t, err)
				require.LessOrEqual(t, len(events), limit)
				keys = append(keys, ruleEventKeys(events)...)
				if filter.Page.Cursor = next; next == "" {
					break
				}
			}
			assert.Equal(t, all, keys, "pages of %d", limit)
		}
		// a filtered list in pages
		events, next, err := s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{RuleId: &ruleId, Page: store.PageRequest{Limit: 3}})
		require.NoError(t, err)
		assert.Equal(t, []string{"e6", "e5", "e2"}, ruleEventKeys(events))
		require.NotEmpty(t, next)
		events, next, err = s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{RuleId: &ruleId, Page: store.PageRequest{Limit: 3, Cursor: next}})
		require.NoError(t, err)
		assert.Equal(t, []string{"e1"}, ruleEventKeys(events))
		assert.Empty(t, next)

		for _, cursor := range []string{"not a cursor", store.EncodeCursor(testAssetId(1))} {
			_, _, err = s.ListSessionRuleEvents(ctx, []string{orgA}, store.SessionRuleEventFilter{Page: store.PageRequest{Cursor: cursor}})
			assert.ErrorIs(t, err, store.ErrInvalidCursor, cursor)
		}
	})

	t.Run("old events are deleted, the oldest first", func(t *testing.T) {
		s := newStore(t)
		for i := range 6 {
			evt := testRuleEvent(ruleId, fmt.Sprintf("e%d", i+1), i*10)
			if i == 5 {
				evt.OrgId = orgB
			}
			recordRuleEvent(t, s, evt)
		}
		at := func(minutes int) time.Time { return ruleEventT0.Add(time.Duration(minutes) * time.Minute) }
		both := []string{orgA, orgB}

		deleted, err := s.DeleteSessionRuleEventsBefore(ctx, at(0), 10)
		require.NoError(t, err)
		assert.Zero(t, deleted, "an event of exactly the time is not before it")

		deleted, err = s.DeleteSessionRuleEventsBefore(ctx, at(35), 2)
		require.NoError(t, err)
		assert.Equal(t, 2, deleted, "up to the limit")
		assert.Equal(t, []string{"e6", "e5", "e4", "e3"}, listRuleEventKeys(t, s, both, store.SessionRuleEventFilter{}))

		deleted, err = s.DeleteSessionRuleEventsBefore(ctx, at(35), 2)
		require.NoError(t, err)
		assert.Equal(t, 2, deleted)
		assert.Equal(t, []string{"e6", "e5"}, listRuleEventKeys(t, s, both, store.SessionRuleEventFilter{}))

		deleted, err = s.DeleteSessionRuleEventsBefore(ctx, at(35), 2)
		require.NoError(t, err)
		assert.Zero(t, deleted)

		for _, limit := range []int{0, -1} {
			_, err = s.DeleteSessionRuleEventsBefore(ctx, at(1000), limit)
			assert.Error(t, err, "limit %d", limit)
		}
		assert.Equal(t, []string{"e6", "e5"}, listRuleEventKeys(t, s, both, store.SessionRuleEventFilter{}))

		// what was deleted can be recorded again
		recorded, err := s.RecordSessionRuleEvent(ctx, testRuleEvent(ruleId, "e1", 100), nil)
		require.NoError(t, err)
		assert.True(t, recorded)
		recorded, err = s.RecordSessionRuleEvent(ctx, testRuleEvent(ruleId, "e5", 100), nil)
		require.NoError(t, err)
		assert.False(t, recorded, "and what is still there cannot")

		// the events of every org go
		deleted, err = s.DeleteSessionRuleEventsBefore(ctx, at(1000), 100)
		require.NoError(t, err)
		assert.Equal(t, 3, deleted)
		assert.Empty(t, listRuleEventKeys(t, s, both, store.SessionRuleEventFilter{}))
	})
}

// usageSession stores a transaction of the charge station for the token that started at
// start, with the energy register at 100 kWh. With wh of 0 or more it ended half an hour
// later, after wh Wh; with less it still runs.
func usageSession(t *testing.T, s store.Engine, stationKey, transactionId, tokenUid string, start time.Time, wh int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.CreateTransaction(ctx, stationKey, transactionId, tokenUid, "ISO14443",
		[]store.MeterValue{analysisMeterValue(start, 100_000)}, 0, false))
	require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		StartedAt: &start, ConnectorId: ptr(1), MeterStartWh: ptr(int64(100_000)),
	}))
	if wh < 0 {
		return
	}
	stop := start.Add(30 * time.Minute)
	require.NoError(t, s.EndTransaction(ctx, stationKey, transactionId, tokenUid, "ISO14443",
		[]store.MeterValue{analysisMeterValue(stop, float64(100_000+wh))}, 1))
	require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		StoppedAt: &stop, MeterStopWh: ptr(100_000 + wh), EnergyWh: &wh,
	}))
}

// groupSession is usageSession for a token of orgA, with what the manager does when a
// transaction starts: the token group that the token is in at that moment is recorded
// with the transaction.
func groupSession(t *testing.T, s store.Engine, stationKey, transactionId, tokenUid string, start time.Time, wh int64) {
	t.Helper()
	ctx := context.Background()
	usageSession(t, s, stationKey, transactionId, tokenUid, start, wh)
	token, err := s.LookupTokenForOrg(ctx, orgA, tokenUid)
	require.NoError(t, err)
	require.NotNil(t, token, tokenUid)
	if token.TokenGroupId != nil {
		require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{TokenGroupId: token.TokenGroupId}))
	}
}

func tokenUsage(t *testing.T, s store.Engine, orgId, tokenUid string, from, to time.Time) (energyWh int64, sessions int) {
	t.Helper()
	usage, err := s.TokenEnergyUsage(context.Background(), orgId, tokenUid, from, to)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, tokenUid, usage.TokenUid)
	assert.Empty(t, usage.TokenGroupId)
	assert.True(t, usage.From.Equal(from) && usage.To.Equal(to), "the period of the usage")
	return usage.EnergyWh, usage.Sessions
}

func tokenGroupUsage(t *testing.T, s store.Engine, orgId, groupId string, from, to time.Time) (energyWh int64, sessions int) {
	t.Helper()
	usage, err := s.TokenGroupEnergyUsage(context.Background(), orgId, groupId, from, to)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Empty(t, usage.TokenUid)
	assert.True(t, usage.From.Equal(from) && usage.To.Equal(to), "the period of the usage")
	return usage.EnergyWh, usage.Sessions
}

// usage is the energy in Wh and the number of sessions of a usage, for comparing both
// at once.
type usage struct {
	energyWh int64
	sessions int
}

func usageOf(energyWh int64, sessions int) usage {
	return usage{energyWh: energyWh, sessions: sessions}
}

// TestSessionRuleEnergyUsage is the contract of the usage of store.SessionRuleStore: the
// energy of a token, and of the tokens of a token group, in a period, summed over the
// transactions of the store. newStore returns an empty store.
func TestSessionRuleEnergyUsage(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	day := 24 * time.Hour

	t.Run("the usage of a token is that of its ended transactions that started in the period", func(t *testing.T) {
		s := newStore(t)
		registerAssetStations(t, s)
		registerStation(t, s, sessionStation, orgB)

		usageSession(t, s, assetStationA, "tx-1", "TAG1", usageFrom, 5000)                   // starts with the period
		usageSession(t, s, assetStationA, "tx-2", "TAG1", usageFrom.Add(10*day), 3000)       // in the period
		usageSession(t, s, assetStationB, "tx-1", "TAG1", usageTo.Add(-time.Second), 2000)   // starts in it, ends after it
		usageSession(t, s, assetStationA, "tx-3", "TAG1", usageFrom.Add(-time.Second), 7000) // started before it, ended in it
		usageSession(t, s, assetStationA, "tx-4", "TAG1", usageTo, 1100)                     // starts with the next period
		usageSession(t, s, assetStationA, "tx-5", "TAG1", usageFrom.Add(day), -1)            // still runs
		usageSession(t, s, assetStationA, "tx-6", "TAG2", usageFrom.Add(2*day), 400)         // another token
		usageSession(t, s, assetStationA, "tx-7", "tag1", usageFrom.Add(2*day), 600)         // another token: a UID is as it is written
		usageSession(t, s, sessionStation, "tx-1", "TAG1", usageFrom.Add(3*day), 900)        // the token of another org
		usageSession(t, s, assetStationA, "tx-8", "", usageFrom.Add(4*day), 250)             // no token at all

		assert.Equal(t, usageOf(10_000, 3), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageTo)))
		assert.Equal(t, usageOf(400, 1), usageOf(tokenUsage(t, s, orgA, "TAG2", usageFrom, usageTo)))
		assert.Equal(t, usageOf(600, 1), usageOf(tokenUsage(t, s, orgA, "tag1", usageFrom, usageTo)))
		assert.Equal(t, usageOf(900, 1), usageOf(tokenUsage(t, s, orgB, "TAG1", usageFrom, usageTo)))
		assert.Equal(t, usageOf(10_000, 3), usageOf(tokenUsage(t, s, strings.ToUpper(orgA), "TAG1", usageFrom, usageTo)), "an org id is a UUID in any case")

		// nothing to sum
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgC, "TAG1", usageFrom, usageTo)), "an org without transactions")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgB, "TAG2", usageFrom, usageTo)), "a token of another org")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgA, "TAG9", usageFrom, usageTo)), "a token without transactions")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgA, "TAG", usageFrom, usageTo)), "the start of a UID is not the UID")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgA, "", usageFrom, usageTo)), "no token: the transactions without one are nobody's")

		// other periods
		assert.Equal(t, usageOf(7000, 1), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom.Add(-30*day), usageFrom)), "the period before")
		assert.Equal(t, usageOf(1100, 1), usageOf(tokenUsage(t, s, orgA, "TAG1", usageTo, usageTo.Add(30*day))), "the period after")
		assert.Equal(t, usageOf(5000, 1), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageFrom.Add(time.Second))), "a second")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageFrom)), "an empty period")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgA, "TAG1", usageTo, usageFrom)), "a period that ends before it starts")
		madrid := time.FixedZone("CET", 3600)
		assert.Equal(t, usageOf(10_000, 3), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom.In(madrid), usageTo.In(time.FixedZone("EST", -5*3600)))),
			"the same instants in other time zones")
		// midnight of the 15th in another time zone is an hour earlier: the transaction
		// that started a second before midnight UTC is in that period, and the one that
		// started a second before the next midnight UTC is not
		localFrom := time.Date(2026, 11, 15, 0, 0, 0, 0, madrid)
		localTo := time.Date(2026, 12, 15, 0, 0, 0, 0, madrid)
		assert.Equal(t, usageOf(15_000, 3), usageOf(tokenUsage(t, s, orgA, "TAG1", localFrom, localTo)))

		// the transaction that ran has ended: it counts for the period in which it started
		stop := usageTo.Add(day)
		require.NoError(t, s.EndTransaction(ctx, assetStationA, "tx-5", "TAG1", "ISO14443",
			[]store.MeterValue{analysisMeterValue(stop, 142_000)}, 1))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "tx-5", &store.TransactionDetails{
			StoppedAt: &stop, MeterStopWh: ptr(int64(142_000)), EnergyWh: ptr(int64(42_000)),
		}))
		assert.Equal(t, usageOf(52_000, 4), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageTo)))
		assert.Equal(t, usageOf(1100, 1), usageOf(tokenUsage(t, s, orgA, "TAG1", usageTo, usageTo.Add(30*day))), "not for the one in which it ended")

		_, err := s.TokenEnergyUsage(ctx, "org-a", "TAG1", usageFrom, usageTo)
		assert.Error(t, err, "an org id that is not a UUID")
	})

	t.Run("the energy of a transaction is what its record says", func(t *testing.T) {
		s := newStore(t)
		registerAssetStations(t, s)
		start, stop := usageFrom.Add(day), usageFrom.Add(day+time.Hour)
		at := func(n int) *time.Time { return ptr(start.Add(time.Duration(n) * time.Minute)) }

		// the stored energy counts, whatever the meter readings say
		require.NoError(t, s.CreateTransaction(ctx, assetStationA, "stored", "TAG1", "ISO14443", nil, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "stored", &store.TransactionDetails{
			StartedAt: at(0), StoppedAt: &stop, MeterStartWh: ptr(int64(0)), MeterStopWh: ptr(int64(9000)), EnergyWh: ptr(int64(8000)),
		}))
		assert.Equal(t, usageOf(8000, 1), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageTo)))

		// without it, the meter stop less the meter start
		require.NoError(t, s.CreateTransaction(ctx, assetStationA, "meter", "TAG2", "ISO14443", nil, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "meter", &store.TransactionDetails{
			StartedAt: at(1), StoppedAt: &stop, MeterStartWh: ptr(int64(120_000)), MeterStopWh: ptr(int64(126_500)),
		}))
		assert.Equal(t, usageOf(6500, 1), usageOf(tokenUsage(t, s, orgA, "TAG2", usageFrom, usageTo)))

		// a transaction that was created and ended with meter values and nothing else (as
		// for OCPP 2.0.1), with a register in kWh: its first and its last reading, in Wh
		require.NoError(t, s.CreateTransaction(ctx, assetStationA, "readings", "TAG3", "ISO14443",
			[]store.MeterValue{{Timestamp: at(2).Format(time.RFC3339), SampledValues: []store.SampledValue{registerSample(100, "kWh", 0)}}}, 0, false))
		require.NoError(t, s.UpdateTransaction(ctx, assetStationA, "readings",
			[]store.MeterValue{{Timestamp: at(20).Format(time.RFC3339), SampledValues: []store.SampledValue{registerSample(101.2, "kWh", 0)}}}))
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgA, "TAG3", usageFrom, usageTo)), "it runs")
		require.NoError(t, s.EndTransaction(ctx, assetStationA, "readings", "TAG3", "ISO14443",
			[]store.MeterValue{{Timestamp: at(40).Format(time.RFC3339), SampledValues: []store.SampledValue{registerSample(102.5, "kWh", 0)}}}, 2))
		assert.Equal(t, usageOf(2500, 1), usageOf(tokenUsage(t, s, orgA, "TAG3", usageFrom, usageTo)))
		assert.Equal(t, usageOf(0, 0), usageOf(tokenUsage(t, s, orgA, "TAG3", usageFrom, *at(2))), "its first meter value is its start")
		assert.Equal(t, usageOf(2500, 1), usageOf(tokenUsage(t, s, orgA, "TAG3", *at(2), *at(3))))

		// a transaction whose energy is not known is a session without energy: a meter
		// stop below the meter start, a stored energy below zero, no reading at all
		require.NoError(t, s.CreateTransaction(ctx, assetStationA, "meter-reset", "TAG4", "ISO14443", nil, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "meter-reset", &store.TransactionDetails{
			StartedAt: at(3), StoppedAt: &stop, MeterStartWh: ptr(int64(5000)), MeterStopWh: ptr(int64(4000)),
		}))
		require.NoError(t, s.CreateTransaction(ctx, assetStationA, "no-reading", "TAG4", "ISO14443", nil, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "no-reading", &store.TransactionDetails{StartedAt: at(4), StoppedAt: &stop}))
		require.NoError(t, s.CreateTransaction(ctx, assetStationA, "no-meter-start", "TAG4", "ISO14443", nil, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "no-meter-start", &store.TransactionDetails{
			StartedAt: at(5), StoppedAt: &stop, MeterStopWh: ptr(int64(4000)),
		}))
		assert.Equal(t, usageOf(0, 3), usageOf(tokenUsage(t, s, orgA, "TAG4", usageFrom, usageTo)))
		// a stored energy below zero is no energy: the meter readings count then
		require.NoError(t, s.CreateTransaction(ctx, assetStationA, "negative", "TAG5", "ISO14443", nil, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "negative", &store.TransactionDetails{
			StartedAt: at(6), StoppedAt: &stop, MeterStartWh: ptr(int64(1000)), MeterStopWh: ptr(int64(1700)), EnergyWh: ptr(int64(-5)),
		}))
		assert.Equal(t, usageOf(700, 1), usageOf(tokenUsage(t, s, orgA, "TAG5", usageFrom, usageTo)))
		// and it takes nothing off the energy of the other transactions of the token
		usageSession(t, s, assetStationA, "more", "TAG4", start.Add(10*time.Minute), 1500)
		assert.Equal(t, usageOf(1500, 4), usageOf(tokenUsage(t, s, orgA, "TAG4", usageFrom, usageTo)))
	})

	t.Run("a transaction counts for the org that it belongs to", func(t *testing.T) {
		s := newStore(t)
		registerAssetStations(t, s)
		usageSession(t, s, assetStationA, "tx-1", "TAG1", usageFrom.Add(day), 5000)
		// a transaction of a charge station that no org has registered belongs to the
		// legacy org
		usageSession(t, s, "k7f2.UNKNOWN", "tx-1", "TAG1", usageFrom.Add(day), 800)

		// the charge station moves to another org: its transaction stays where it was,
		// and what it charges from now on counts for the other org
		_, err := s.TransferChargeStation(ctx, store.TransferParams{StationKey: assetStationA, FromOrgId: orgA, ToOrgId: orgB})
		require.NoError(t, err)
		usageSession(t, s, assetStationA, "tx-2", "TAG1", usageFrom.Add(2*day), 3000)

		assert.Equal(t, usageOf(5000, 1), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageTo)))
		assert.Equal(t, usageOf(3000, 1), usageOf(tokenUsage(t, s, orgB, "TAG1", usageFrom, usageTo)))
		assert.Equal(t, usageOf(800, 1), usageOf(tokenUsage(t, s, store.LegacyOrgId, "TAG1", usageFrom, usageTo)))
	})

	// setup stores two token groups of orgA and one of orgB with their tokens: TAG1 and
	// TAG2 in Staff, TAG3 in Fleet, TAG4 in no group.
	setup := func(t *testing.T) (s store.Engine, staff, fleet, ofB *store.TokenGroup) {
		t.Helper()
		s = newStore(t)
		registerAssetStations(t, s)
		registerStation(t, s, sessionStation, orgB)
		staff = createTokenGroup(t, s, testTokenGroup("Staff"))
		fleet = createTokenGroup(t, s, testTokenGroup("Fleet"))
		ofB = createTokenGroup(t, s, &store.TokenGroup{OrgId: orgB, Name: "Staff"})
		addGroupToken(t, s, staff, "TAG1")
		addGroupToken(t, s, staff, "TAG2")
		addGroupToken(t, s, fleet, "TAG3")
		require.NoError(t, s.SetToken(ctx, testToken(orgA, "TWK", "TAG4")))
		addGroupToken(t, s, ofB, "TAG1")
		return s, staff, fleet, ofB
	}

	t.Run("the usage of a token group is that of the transactions that were recorded under it", func(t *testing.T) {
		s, staff, fleet, ofB := setup(t)

		groupSession(t, s, assetStationA, "tx-1", "TAG1", usageFrom, 5000)
		groupSession(t, s, assetStationA, "tx-2", "TAG2", usageFrom.Add(day), 3000)
		groupSession(t, s, assetStationB, "tx-1", "TAG1", usageTo.Add(-time.Second), 2000)
		groupSession(t, s, assetStationA, "tx-3", "TAG3", usageFrom.Add(day), 700)           // recorded under another group
		groupSession(t, s, assetStationA, "tx-4", "TAG4", usageFrom.Add(day), 600)           // recorded under no group
		groupSession(t, s, assetStationA, "tx-5", "TAG2", usageFrom.Add(2*day), -1)          // still runs
		groupSession(t, s, assetStationA, "tx-6", "TAG1", usageFrom.Add(-time.Second), 1300) // started before the period
		groupSession(t, s, assetStationA, "tx-7", "TAG2", usageTo, 1100)                     // started after it
		// the transaction of a token of another org, recorded under the group of that org
		usageSession(t, s, sessionStation, "tx-1", "TAG1", usageFrom.Add(day), 900)
		require.NoError(t, s.UpdateTransactionDetails(ctx, sessionStation, "tx-1", &store.TransactionDetails{TokenGroupId: &ofB.Id}))
		// a transaction of another org that was recorded under the group of this org is
		// not one of this org
		usageSession(t, s, sessionStation, "tx-2", "TAG9", usageFrom.Add(day), 450)
		require.NoError(t, s.UpdateTransactionDetails(ctx, sessionStation, "tx-2", &store.TransactionDetails{TokenGroupId: &staff.Id}))

		assert.Equal(t, usageOf(10_000, 3), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom, usageTo)), "two tokens, three sessions")
		assert.Equal(t, usageOf(700, 1), usageOf(tokenGroupUsage(t, s, orgA, fleet.Id, usageFrom, usageTo)))
		assert.Equal(t, usageOf(900, 1), usageOf(tokenGroupUsage(t, s, orgB, ofB.Id, usageFrom, usageTo)))
		assert.Equal(t, usageOf(450, 1), usageOf(tokenGroupUsage(t, s, orgB, staff.Id, usageFrom, usageTo)), "what the other org has under that id is its own")
		assert.Equal(t, usageOf(10_000, 3), usageOf(tokenGroupUsage(t, s, strings.ToUpper(orgA), strings.ToUpper(staff.Id), usageFrom, usageTo)),
			"ids are UUIDs in any case")
		got, err := s.TokenGroupEnergyUsage(ctx, orgA, strings.ToUpper(staff.Id), usageFrom, usageTo)
		require.NoError(t, err)
		assert.Equal(t, staff.Id, got.TokenGroupId, "canonical form")

		// the usage of the tokens themselves is not changed by their groups
		assert.Equal(t, usageOf(7000, 2), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageTo)))
		assert.Equal(t, usageOf(3000, 1), usageOf(tokenUsage(t, s, orgA, "TAG2", usageFrom, usageTo)))
		assert.Equal(t, usageOf(600, 1), usageOf(tokenUsage(t, s, orgA, "TAG4", usageFrom, usageTo)))

		// nothing to sum
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgA, ofB.Id, usageFrom, usageTo)), "the group of another org")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgC, staff.Id, usageFrom, usageTo)), "an org without transactions")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgA, testAssetId(39), usageFrom, usageTo)), "a group without transactions")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgA, "staff", usageFrom, usageTo)), "an id that is none")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgA, "", usageFrom, usageTo)), "no group")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom, usageFrom)), "an empty period")

		// other periods
		assert.Equal(t, usageOf(1300, 1), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom.Add(-30*day), usageFrom)))
		assert.Equal(t, usageOf(1100, 1), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageTo, usageTo.Add(30*day))))

		_, err = s.TokenGroupEnergyUsage(ctx, "org-a", staff.Id, usageFrom, usageTo)
		assert.Error(t, err, "an org id that is not a UUID")
	})

	t.Run("a token that moves to another group leaves its transactions with the group of their start", func(t *testing.T) {
		s, staff, fleet, _ := setup(t)

		// TAG1 charges 5 kWh while it is in Staff
		groupSession(t, s, assetStationA, "tx-1", "TAG1", usageFrom.Add(day), 5000)
		assert.Equal(t, usageOf(5000, 1), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom, usageTo)))
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgA, fleet.Id, usageFrom, usageTo)))

		// it moves to Fleet and charges 3 kWh
		require.NoError(t, s.SetTokenGroup(ctx, orgA, "TAG1", &fleet.Id))
		assert.Equal(t, usageOf(5000, 1), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom, usageTo)), "moving the token moves no transaction")
		assert.Equal(t, usageOf(0, 0), usageOf(tokenGroupUsage(t, s, orgA, fleet.Id, usageFrom, usageTo)))
		groupSession(t, s, assetStationA, "tx-2", "TAG1", usageFrom.Add(2*day), 3000)

		assert.Equal(t, usageOf(5000, 1), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom, usageTo)))
		assert.Equal(t, usageOf(3000, 1), usageOf(tokenGroupUsage(t, s, orgA, fleet.Id, usageFrom, usageTo)))
		assert.Equal(t, usageOf(8000, 2), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageTo)), "the token itself used both")

		// it leaves every group: what it charges then counts for no group
		require.NoError(t, s.SetTokenGroup(ctx, orgA, "TAG1", nil))
		groupSession(t, s, assetStationA, "tx-3", "TAG1", usageFrom.Add(3*day), 1000)
		assert.Equal(t, usageOf(5000, 1), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom, usageTo)))
		assert.Equal(t, usageOf(3000, 1), usageOf(tokenGroupUsage(t, s, orgA, fleet.Id, usageFrom, usageTo)))
		assert.Equal(t, usageOf(9000, 3), usageOf(tokenUsage(t, s, orgA, "TAG1", usageFrom, usageTo)))

		// a group that is deleted leaves the usage that was recorded under it
		require.NoError(t, s.DeleteTokenGroup(ctx, staff.Id))
		assert.Equal(t, usageOf(5000, 1), usageOf(tokenGroupUsage(t, s, orgA, staff.Id, usageFrom, usageTo)))
		tx, err := s.FindTransaction(ctx, assetStationA, "tx-1")
		require.NoError(t, err)
		assert.Equal(t, &staff.Id, tx.TokenGroupId)
	})
}

// TestTransactionTokenGroup is the contract of the token group that is recorded with a
// transaction (store.Transaction.TokenGroupId), written with
// TransactionStore.UpdateTransactionDetails. newStore returns an empty store.
func TestTransactionTokenGroup(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	find := func(t *testing.T, s store.Engine, transactionId string) *store.Transaction {
		t.Helper()
		tx, err := s.FindTransaction(ctx, assetStationA, transactionId)
		require.NoError(t, err)
		require.NotNil(t, tx)
		return tx
	}

	t.Run("the token group is kept with the transaction", func(t *testing.T) {
		s := newStore(t)
		registerAssetStations(t, s)
		usageSession(t, s, assetStationA, "tx-1", "TAG1", usageFrom, -1)
		assert.Nil(t, find(t, s, "tx-1").TokenGroupId, "a new transaction has none")

		// the id does not have to be that of a stored group
		given := strings.ToUpper(ruleGroup)
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "tx-1", &store.TransactionDetails{TokenGroupId: &given}))
		assert.Equal(t, &ruleGroup, find(t, s, "tx-1").TokenGroupId, "canonical form")
		given = "changed"
		assert.Equal(t, &ruleGroup, find(t, s, "tx-1").TokenGroupId, "the store keeps its own copy")

		// a later update without it keeps it, and it keeps what the transaction has
		stop := usageFrom.Add(time.Hour)
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "tx-1", &store.TransactionDetails{
			StoppedAt: &stop, MeterStopWh: ptr(int64(104_000)), EnergyWh: ptr(int64(4000)), StopReason: ptr("Local"),
		}))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "tx-1", &store.TransactionDetails{}))
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "tx-1", nil))
		tx := find(t, s, "tx-1")
		assert.Equal(t, &ruleGroup, tx.TokenGroupId)
		assert.Equal(t, ptr(int64(4000)), tx.EnergyWh)
		assert.Equal(t, ptr("Local"), tx.StopReason)
		assert.Equal(t, ptr(1), tx.ConnectorId)
		assert.Nil(t, tx.IdTokenGroup, "it is not the group that the issuer of the token gave it")

		// it is in every read of the transaction
		summary, err := s.FindTransactionSummary(ctx, assetStationA, "tx-1")
		require.NoError(t, err)
		assert.Equal(t, &ruleGroup, summary.TokenGroupId)
		records, _, err := s.QueryTransactions(ctx, store.TransactionQuery{OrgIds: []string{orgA}})
		require.NoError(t, err)
		require.Len(t, records, 1)
		assert.Equal(t, &ruleGroup, records[0].Transaction.TokenGroupId)
		listed, _, err := s.ListTransactionsForChargeStation(ctx, assetStationA, "", nil, nil, 10, 0, nil)
		require.NoError(t, err)
		require.Len(t, listed, 1)
		assert.Equal(t, &ruleGroup, listed[0].TokenGroupId)

		// the group that the issuer gave is another field
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "tx-1", &store.TransactionDetails{IdTokenGroup: ptr("PARENT1")}))
		tx = find(t, s, "tx-1")
		assert.Equal(t, ptr("PARENT1"), tx.IdTokenGroup)
		assert.Equal(t, &ruleGroup, tx.TokenGroupId)
	})

	t.Run("an id that is not a UUID is refused, and nothing of the update is written", func(t *testing.T) {
		s := newStore(t)
		registerAssetStations(t, s)
		usageSession(t, s, assetStationA, "tx-1", "TAG1", usageFrom, -1)
		require.NoError(t, s.UpdateTransactionDetails(ctx, assetStationA, "tx-1", &store.TransactionDetails{TokenGroupId: &ruleGroup}))

		for _, id := range []string{"staff", ""} {
			err := s.UpdateTransactionDetails(ctx, assetStationA, "tx-1", &store.TransactionDetails{TokenGroupId: &id, StopReason: ptr("Local")})
			assert.Error(t, err, "%q", id)
			assert.NotErrorIs(t, err, store.ErrNotFound)
		}
		tx := find(t, s, "tx-1")
		assert.Equal(t, &ruleGroup, tx.TokenGroupId)
		assert.Nil(t, tx.StopReason)

		err := s.UpdateTransactionDetails(ctx, assetStationA, "tx-unknown", &store.TransactionDetails{TokenGroupId: &ruleGroup})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}
