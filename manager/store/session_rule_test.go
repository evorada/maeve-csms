// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	ruleOrgId      = "0193b2c4-0000-7000-8000-0000000000a1"
	ruleLocationId = "0193b2c5-0000-7000-8000-000000000011"
	ruleGroupId    = "0193b2c5-0000-7000-8000-000000000031"
)

func ptr[T any](v T) *T {
	return &v
}

func energyRule(scope store.SessionRuleScope, scopeRef, params string) *store.SessionRule {
	return &store.SessionRule{
		OrgId: ruleOrgId, Scope: scope, ScopeRef: scopeRef,
		Kind: store.SessionRuleKindEnergyLimit, Params: json.RawMessage(params), Enabled: true,
	}
}

func timeRule(scope store.SessionRuleScope, scopeRef, params string) *store.SessionRule {
	return &store.SessionRule{
		OrgId: ruleOrgId, Scope: scope, ScopeRef: scopeRef,
		Kind: store.SessionRuleKindTimeLimit, Params: json.RawMessage(params), Enabled: true,
	}
}

func TestValidateSessionRuleAccepts(t *testing.T) {
	longName := strings.Repeat("é", store.MaxSessionRuleNameLength)
	named := energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`)
	named.Name = &longName
	unnamed := energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`)
	unnamed.Name = new(string)
	disabled := timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200}`)
	disabled.Enabled = false

	for name, rule := range map[string]*store.SessionRule{
		"an energy limit of the org":          energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`),
		"an energy limit of a token group":    energyRule(store.SessionRuleScopeTokenGroup, ruleGroupId, `{"limit_kwh": 250.5}`),
		"a token group id in capital letters": energyRule(store.SessionRuleScopeTokenGroup, strings.ToUpper(ruleGroupId), `{"limit_kwh": 1}`),
		"an energy limit of a token":          energyRule(store.SessionRuleScopeToken, "04A1B2C3D4", `{"limit_kwh": 0.001}`),
		"a token UID of 36 characters":        energyRule(store.SessionRuleScopeToken, strings.Repeat("A", 36), `{"limit_kwh": 1}`),
		"the highest energy limit":            energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 1000000000}`),
		"every setting of an energy limit":    energyRule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10, "anchor_day": 28, "time_zone": "Europe/Madrid", "reject_status": "Invalid", "budget_mode": "per_token", "stop_running": false, "dry_run": true, "exempt": true}`),
		"the first anchor day":                energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchor_day": 1}`),
		"a shared budget of a token group":    energyRule(store.SessionRuleScopeTokenGroup, ruleGroupId, `{"limit_kwh": 10, "budget_mode": "shared"}`),
		"a setting that is null is left out":  energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchor_day": null, "time_zone": null, "budget_mode": null}`),
		"an empty time zone is the default":   energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "time_zone": ""}`),
		"a name of the most characters":       named,
		"an empty name":                       unnamed,
		"a time limit of the org":             timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200}`),
		"a time limit of a location":          timeRule(store.SessionRuleScopeLocation, ruleLocationId, `{"max_duration_s": 7200, "warn_before_s": 900}`),
		"every setting of a time limit":       timeRule(store.SessionRuleScopeLocation, ruleLocationId, `{"max_duration_s": 7200, "warn_before_s": 7199, "count_idle": false, "dry_run": false, "exempt": true}`),
		"the shortest duration":               timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 1}`),
		"the longest duration":                timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 31536000}`),
		"a rule that is switched off":         disabled,
		"params with white space around them": energyRule(store.SessionRuleScopeOrg, "", " \n{\"limit_kwh\": 10}\n "),
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, store.ValidateSessionRule(rule))
		})
	}
}

func TestValidateSessionRuleRefuses(t *testing.T) {
	tooLong := strings.Repeat("x", store.MaxSessionRuleNameLength+1)
	withName := energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`)
	withName.Name = &tooLong
	unknownKind := energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`)
	unknownKind.Kind = "power_limit"

	for name, tc := range map[string]struct {
		rule      *store.SessionRule
		wantField string
	}{
		"no rule":          {nil, "rule"},
		"an unknown kind":  {unknownKind, "kind"},
		"no kind":          {&store.SessionRule{Scope: store.SessionRuleScopeOrg, Params: json.RawMessage(`{"limit_kwh": 10}`)}, "kind"},
		"an unknown scope": {energyRule("evse", ruleGroupId, `{"limit_kwh": 10}`), "scope"},
		"no scope":         {energyRule("", "", `{"limit_kwh": 10}`), "scope"},

		// the scopes of the kinds
		"an energy limit of a location": {energyRule(store.SessionRuleScopeLocation, ruleLocationId, `{"limit_kwh": 10}`), "scope"},
		"a time limit of a token group": {timeRule(store.SessionRuleScopeTokenGroup, ruleGroupId, `{"max_duration_s": 7200}`), "scope"},
		"a time limit of a token":       {timeRule(store.SessionRuleScopeToken, "TAG1", `{"max_duration_s": 7200}`), "scope"},

		// what the scope names
		"the org with a ref":                 {energyRule(store.SessionRuleScopeOrg, ruleOrgId, `{"limit_kwh": 10}`), "scopeRef"},
		"a location without a ref":           {timeRule(store.SessionRuleScopeLocation, "", `{"max_duration_s": 7200}`), "scopeRef"},
		"a location that is not a UUID":      {timeRule(store.SessionRuleScopeLocation, "plaza", `{"max_duration_s": 7200}`), "scopeRef"},
		"a token group without a ref":        {energyRule(store.SessionRuleScopeTokenGroup, "", `{"limit_kwh": 10}`), "scopeRef"},
		"a token group that is not a UUID":   {energyRule(store.SessionRuleScopeTokenGroup, "staff", `{"limit_kwh": 10}`), "scopeRef"},
		"a token without a ref":              {energyRule(store.SessionRuleScopeToken, "", `{"limit_kwh": 10}`), "scopeRef"},
		"a token UID of 37 characters":       {energyRule(store.SessionRuleScopeToken, strings.Repeat("A", 37), `{"limit_kwh": 10}`), "scopeRef"},
		"a name of more than 120 characters": {withName, "name"},

		// the params as a document
		"no params":                        {energyRule(store.SessionRuleScopeOrg, "", ``), "params"},
		"params that are null":             {energyRule(store.SessionRuleScopeOrg, "", `null`), "params"},
		"params that are a list":           {energyRule(store.SessionRuleScopeOrg, "", `[{"limit_kwh": 10}]`), "params"},
		"params that are not JSON":         {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10`), "params"},
		"two documents":                    {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10} {"limit_kwh": 20}`), "params"},
		"a setting that it does not have":  {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchorDay": 15}`), "params"},
		"the settings of a time limit":     {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "max_duration_s": 7200}`), "params"},
		"the settings of an energy limit":  {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "limit_kwh": 10}`), "params"},
		"a limit that is text":             {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": "10"}`), "params"},
		"an anchor day that is no integer": {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchor_day": 1.5}`), "params"},
		"a duration that is no integer":    {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200.5}`), "params"},

		// the settings of an energy limit
		"no energy limit":                  {energyRule(store.SessionRuleScopeOrg, "", `{}`), "params.limit_kwh"},
		"an energy limit that is null":     {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": null}`), "params.limit_kwh"},
		"an energy limit of 0":             {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 0}`), "params.limit_kwh"},
		"a negative energy limit":          {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": -1}`), "params.limit_kwh"},
		"an energy limit above the most":   {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 1000000000.5}`), "params.limit_kwh"},
		"an exempt rule without a limit":   {energyRule(store.SessionRuleScopeToken, "TAG1", `{"exempt": true}`), "params.limit_kwh"},
		"anchor day 0":                     {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchor_day": 0}`), "params.anchor_day"},
		"anchor day 29":                    {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchor_day": 29}`), "params.anchor_day"},
		"a negative anchor day":            {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "anchor_day": -1}`), "params.anchor_day"},
		"an unknown time zone":             {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "time_zone": "Europe/Atlantis"}`), "params.time_zone"},
		"the time zone of the server":      {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "time_zone": "Local"}`), "params.time_zone"},
		"an unknown reject status":         {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "reject_status": "Expired"}`), "params.reject_status"},
		"a reject status in small letters": {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "reject_status": "blocked"}`), "params.reject_status"},
		"an unknown budget mode":           {energyRule(store.SessionRuleScopeTokenGroup, ruleGroupId, `{"limit_kwh": 10, "budget_mode": "pooled"}`), "params.budget_mode"},
		"a shared budget of a token":       {energyRule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10, "budget_mode": "shared"}`), "params.budget_mode"},
		"a shared budget of the org":       {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "budget_mode": "shared"}`), "params.budget_mode"},

		// the settings of a time limit
		"no duration":                         {timeRule(store.SessionRuleScopeOrg, "", `{}`), "params.max_duration_s"},
		"a duration of 0":                     {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 0}`), "params.max_duration_s"},
		"a negative duration":                 {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": -60}`), "params.max_duration_s"},
		"a duration above the longest":        {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 31536001}`), "params.max_duration_s"},
		"a warning at the start":              {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "warn_before_s": 7200}`), "params.warn_before_s"},
		"a warning before the start":          {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "warn_before_s": 9000}`), "params.warn_before_s"},
		"a warning after the limit":           {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "warn_before_s": -1}`), "params.warn_before_s"},
		"a time limit with a budget mode":     {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "budget_mode": "shared"}`), "params"},
		"an energy limit that counts idle":    {energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10, "count_idle": true}`), "params"},
		"a time limit with a setting in caps": {timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "dryRun": false}`), "params"},
	} {
		t.Run(name, func(t *testing.T) {
			err := store.ValidateSessionRule(tc.rule)
			require.Error(t, err)
			var refusal *store.SessionRuleError
			require.True(t, errors.As(err, &refusal), "the refusal names a field: %v", err)
			assert.Equal(t, tc.wantField, refusal.Field, err.Error())
			assert.NotEmpty(t, refusal.Reason)
			assert.Equal(t, refusal.Field+" "+refusal.Reason, err.Error())
		})
	}
}

// A setting that a rule must have and does not have is told as missing, not as out of
// range.
func TestValidateSessionRuleNamesWhatIsMissing(t *testing.T) {
	assert.EqualError(t, store.ValidateSessionRule(energyRule(store.SessionRuleScopeOrg, "", `{"anchor_day": 15}`)), "params.limit_kwh is required")
	assert.EqualError(t, store.ValidateSessionRule(timeRule(store.SessionRuleScopeOrg, "", `{"warn_before_s": 0}`)), "params.max_duration_s is required")
}

func TestEnergyLimitDefaults(t *testing.T) {
	rule := energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 12.5}`)
	p, err := rule.EnergyLimit()
	require.NoError(t, err)
	enabled := true
	assert.Equal(t, &store.EnergyLimitParams{
		LimitKwh:     12.5,
		AnchorDay:    1,
		TimeZone:     "UTC",
		RejectStatus: store.RejectStatusBlocked,
		BudgetMode:   store.BudgetModePerToken,
		StopRunning:  &enabled,
	}, p)

	// what the params say stays
	rule = energyRule(store.SessionRuleScopeTokenGroup, ruleGroupId, `{"limit_kwh": 250, "anchor_day": 15, "time_zone": "Europe/Madrid",
		"reject_status": "Invalid", "budget_mode": "shared", "stop_running": false, "dry_run": true, "exempt": true}`)
	p, err = rule.EnergyLimit()
	require.NoError(t, err)
	disabled := false
	assert.Equal(t, &store.EnergyLimitParams{
		LimitKwh:     250,
		AnchorDay:    15,
		TimeZone:     "Europe/Madrid",
		RejectStatus: store.RejectStatusInvalid,
		BudgetMode:   store.BudgetModeShared,
		StopRunning:  &disabled,
		DryRun:       true,
		Exempt:       true,
	}, p)

	// a setting that is null or empty is one that is left out
	rule = energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 5, "anchor_day": null, "time_zone": "", "reject_status": "", "budget_mode": null, "stop_running": null}`)
	p, err = rule.EnergyLimit()
	require.NoError(t, err)
	assert.Equal(t, &store.EnergyLimitParams{
		LimitKwh: 5, AnchorDay: 1, TimeZone: "UTC", RejectStatus: store.RejectStatusBlocked,
		BudgetMode: store.BudgetModePerToken, StopRunning: &enabled,
	}, p)

	// a stored rule is read also when its params have a setting that this version does
	// not know
	rule = energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 5, "carry_over": true}`)
	p, err = rule.EnergyLimit()
	require.NoError(t, err)
	assert.Equal(t, 5.0, p.LimitKwh)

	// the settings are those of the kind of the rule
	_, err = timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200}`).EnergyLimit()
	assert.ErrorContains(t, err, "not an energy limit")
	for _, params := range []string{``, `null`, `[]`, `{"limit_kwh": "ten"}`, `{"limit_kwh": 10`} {
		_, err = energyRule(store.SessionRuleScopeOrg, "", params).EnergyLimit()
		assert.Error(t, err, params)
	}
}

func TestTimeLimitDefaults(t *testing.T) {
	rule := timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200}`)
	p, err := rule.TimeLimit()
	require.NoError(t, err)
	enabled := true
	assert.Equal(t, &store.TimeLimitParams{MaxDurationS: 7200, CountIdle: &enabled, DryRun: &enabled}, p)
	// the two defaults are not the same variable
	*p.CountIdle = false
	assert.True(t, *p.DryRun)

	rule = timeRule(store.SessionRuleScopeLocation, ruleLocationId, `{"max_duration_s": 3600, "warn_before_s": 600, "count_idle": false, "dry_run": false, "exempt": true}`)
	p, err = rule.TimeLimit()
	require.NoError(t, err)
	disabled := false
	assert.Equal(t, &store.TimeLimitParams{MaxDurationS: 3600, WarnBeforeS: 600, CountIdle: &disabled, DryRun: &disabled, Exempt: true}, p)

	rule = timeRule(store.SessionRuleScopeOrg, "", `{"max_duration_s": 60, "warn_before_s": null, "count_idle": null, "dry_run": null}`)
	p, err = rule.TimeLimit()
	require.NoError(t, err)
	assert.Equal(t, &store.TimeLimitParams{MaxDurationS: 60, CountIdle: &enabled, DryRun: &enabled}, p)

	_, err = energyRule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 10}`).TimeLimit()
	assert.ErrorContains(t, err, "not a time limit")
	for _, params := range []string{``, `null`, `"7200"`, `{"max_duration_s": "long"}`} {
		_, err = timeRule(store.SessionRuleScopeOrg, "", params).TimeLimit()
		assert.Error(t, err, params)
	}
}

// The params of a rule are written with the names that the settings are read with.
func TestSessionRuleParamsRoundTrip(t *testing.T) {
	stopRunning := false
	energy, err := json.Marshal(store.EnergyLimitParams{
		LimitKwh: 10, AnchorDay: 15, TimeZone: "Europe/Madrid", RejectStatus: store.RejectStatusInvalid,
		BudgetMode: store.BudgetModeShared, StopRunning: &stopRunning, DryRun: true, Exempt: true,
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"limit_kwh": 10, "anchor_day": 15, "time_zone": "Europe/Madrid", "reject_status": "Invalid",
		"budget_mode": "shared", "stop_running": false, "dry_run": true, "exempt": true}`, string(energy))
	rule := energyRule(store.SessionRuleScopeTokenGroup, ruleGroupId, string(energy))
	require.NoError(t, store.ValidateSessionRule(rule))
	read, err := rule.EnergyLimit()
	require.NoError(t, err)
	assert.Equal(t, 15, read.AnchorDay)
	assert.Equal(t, store.BudgetModeShared, read.BudgetMode)

	dryRun := false
	countIdle := false
	duration, err := json.Marshal(store.TimeLimitParams{MaxDurationS: 7200, WarnBeforeS: 900, CountIdle: &countIdle, DryRun: &dryRun, Exempt: true})
	require.NoError(t, err)
	assert.JSONEq(t, `{"max_duration_s": 7200, "warn_before_s": 900, "count_idle": false, "dry_run": false, "exempt": true}`, string(duration))
	require.NoError(t, store.ValidateSessionRule(timeRule(store.SessionRuleScopeOrg, "", string(duration))))
}

func TestCanonicalSessionRuleRef(t *testing.T) {
	upper := strings.ToUpper(ruleGroupId)
	assert.Equal(t, ruleGroupId, store.CanonicalSessionRuleRef(store.SessionRuleScopeTokenGroup, upper))
	assert.Equal(t, ruleLocationId, store.CanonicalSessionRuleRef(store.SessionRuleScopeLocation, strings.ToUpper(ruleLocationId)))
	assert.Equal(t, "plaza", store.CanonicalSessionRuleRef(store.SessionRuleScopeLocation, "plaza"), "not an id: as it is")
	assert.Equal(t, upper, store.CanonicalSessionRuleRef(store.SessionRuleScopeToken, upper), "the case of a token UID matters")
	assert.Equal(t, "", store.CanonicalSessionRuleRef(store.SessionRuleScopeOrg, ""))
}

func TestCheckSessionRuleEvent(t *testing.T) {
	valid := func() *store.SessionRuleEvent {
		return &store.SessionRuleEvent{
			OrgId:      ruleOrgId,
			RuleId:     "0193b2c7-0000-7000-8000-000000000001",
			Kind:       store.SessionRuleKindEnergyLimit,
			Stage:      store.SessionRuleStageStop,
			DedupeKey:  "stop:tx-1:live",
			StationKey: "k7f2.CP001",
		}
	}
	require.NoError(t, store.CheckSessionRuleEvent(valid()))

	full := valid()
	full.Id = "0193b2c8-0000-7000-8000-000000000001"
	full.Kind, full.Stage, full.DryRun = store.SessionRuleKindTimeLimit, store.SessionRuleStageWarn, true
	full.ConnectorId, full.TransactionId, full.TokenUid = ptr(2), ptr(strings.Repeat("t", 36)), ptr("TAG1")
	full.Details = json.RawMessage(`{"elapsed_s": 6300, "limit_s": 7200}`)
	full.CommandId = ptr("0193b2c9-0000-7000-8000-000000000001")
	full.CreatedAt = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	full.DedupeKey = strings.Repeat("k", store.MaxSessionRuleDedupeKeyLength)
	full.StationKey = strings.Repeat("s", 80)
	require.NoError(t, store.CheckSessionRuleEvent(full))
	reject := valid()
	reject.Stage, reject.StationKey = store.SessionRuleStageReject, ""
	require.NoError(t, store.CheckSessionRuleEvent(reject))

	assert.Error(t, store.CheckSessionRuleEvent(nil))
	for name, change := range map[string]func(*store.SessionRuleEvent){
		"no org":                    func(evt *store.SessionRuleEvent) { evt.OrgId = "" },
		"an org that is not a UUID": func(evt *store.SessionRuleEvent) { evt.OrgId = "org-a" },
		"no rule":                   func(evt *store.SessionRuleEvent) { evt.RuleId = "" },
		"a rule that is not a UUID": func(evt *store.SessionRuleEvent) { evt.RuleId = "rule-1" },
		"an id that is not a UUID":  func(evt *store.SessionRuleEvent) { evt.Id = "event-1" },
		"a command that is no UUID": func(evt *store.SessionRuleEvent) { evt.CommandId = ptr("command-1") },
		"no kind":                   func(evt *store.SessionRuleEvent) { evt.Kind = "" },
		"an unknown kind":           func(evt *store.SessionRuleEvent) { evt.Kind = "power_limit" },
		"no stage":                  func(evt *store.SessionRuleEvent) { evt.Stage = "" },
		"an unknown stage":          func(evt *store.SessionRuleEvent) { evt.Stage = "notify" },
		"no dedupe key":             func(evt *store.SessionRuleEvent) { evt.DedupeKey = "" },
		"a dedupe key that is long": func(evt *store.SessionRuleEvent) {
			evt.DedupeKey = strings.Repeat("k", store.MaxSessionRuleDedupeKeyLength+1)
		},
		"a station key that is long": func(evt *store.SessionRuleEvent) { evt.StationKey = strings.Repeat("s", 81) },
		"a transaction id too long":  func(evt *store.SessionRuleEvent) { evt.TransactionId = ptr(strings.Repeat("t", 37)) },
		"a connector id too large":   func(evt *store.SessionRuleEvent) { evt.ConnectorId = ptr(1 << 31) },
		"a connector id too small":   func(evt *store.SessionRuleEvent) { evt.ConnectorId = ptr(-(1 << 31) - 1) },
		"details that are a list":    func(evt *store.SessionRuleEvent) { evt.Details = json.RawMessage(`[1]`) },
		"details that are null":      func(evt *store.SessionRuleEvent) { evt.Details = json.RawMessage(`null`) },
		"details that are not JSON":  func(evt *store.SessionRuleEvent) { evt.Details = json.RawMessage(`{"consumed_wh":`) },
	} {
		t.Run(name, func(t *testing.T) {
			evt := valid()
			change(evt)
			assert.Error(t, store.CheckSessionRuleEvent(evt))
		})
	}
}

func TestSessionRuleEventCursor(t *testing.T) {
	const id = "0193b2c8-0000-7000-8000-000000000001"
	createdAt := time.Date(2026, 12, 3, 12, 0, 0, 123456000, time.FixedZone("CET", 3600))

	gotCreatedAt, gotId, first, err := store.DecodeSessionRuleEventCursor(store.EncodeSessionRuleEventCursor(createdAt, id))
	require.NoError(t, err)
	assert.False(t, first)
	assert.Equal(t, time.Date(2026, 12, 3, 11, 0, 0, 123456000, time.UTC), gotCreatedAt, "the instant, in UTC")
	assert.Equal(t, id, gotId)

	_, _, first, err = store.DecodeSessionRuleEventCursor("")
	require.NoError(t, err)
	assert.True(t, first)

	for _, cursor := range []string{"not a cursor", store.EncodeCursor(id), store.EncodeKeyCursor("2026-12-03T11:00:00Z|event-1")} {
		_, _, _, err := store.DecodeSessionRuleEventCursor(cursor)
		assert.ErrorIs(t, err, store.ErrInvalidCursor, cursor)
	}
}
