// SPDX-License-Identifier: Apache-2.0

package sessionrules_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func energyRule(id string, scope store.SessionRuleScope, params string) *store.SessionRule {
	return &store.SessionRule{
		Id: id, Scope: scope, Kind: store.SessionRuleKindEnergyLimit,
		Params: json.RawMessage(params), Enabled: true,
	}
}

func TestResolve(t *testing.T) {
	org := energyRule("org", store.SessionRuleScopeOrg, `{"limit_kwh": 100}`)
	group := energyRule("group", store.SessionRuleScopeTokenGroup, `{"limit_kwh": 50}`)
	token := energyRule("token", store.SessionRuleScopeToken, `{"limit_kwh": 10}`)
	location := &store.SessionRule{Id: "location", Scope: store.SessionRuleScopeLocation,
		Kind: store.SessionRuleKindTimeLimit, Params: json.RawMessage(`{"max_duration_s": 3600}`), Enabled: true}

	// whatever the order of the rules
	assert.Same(t, token, sessionrules.Resolve([]*store.SessionRule{org, group, token}), "token beats group beats org")
	assert.Same(t, token, sessionrules.Resolve([]*store.SessionRule{token, group, org}))
	assert.Same(t, group, sessionrules.Resolve([]*store.SessionRule{org, group}), "group beats org")
	assert.Same(t, org, sessionrules.Resolve([]*store.SessionRule{org}))
	assert.Same(t, location, sessionrules.Resolve([]*store.SessionRule{org, location}), "location beats org")

	assert.Nil(t, sessionrules.Resolve(nil))
	assert.Nil(t, sessionrules.Resolve([]*store.SessionRule{}))

	disabled := energyRule("disabled", store.SessionRuleScopeToken, `{"limit_kwh": 1}`)
	disabled.Enabled = false
	assert.Same(t, org, sessionrules.Resolve([]*store.SessionRule{org, disabled}), "a disabled rule applies to nothing")
}

func TestResolveExempt(t *testing.T) {
	org := energyRule("org", store.SessionRuleScopeOrg, `{"limit_kwh": 100}`)
	group := energyRule("group", store.SessionRuleScopeTokenGroup, `{"limit_kwh": 50}`)
	exemptToken := energyRule("token", store.SessionRuleScopeToken, `{"limit_kwh": 10, "exempt": true}`)
	exemptGroup := energyRule("group", store.SessionRuleScopeTokenGroup, `{"limit_kwh": 50, "exempt": true}`)
	token := energyRule("token", store.SessionRuleScopeToken, `{"limit_kwh": 10}`)

	assert.Nil(t, sessionrules.Resolve([]*store.SessionRule{org, exemptToken}), "an exempt token has no limit")
	assert.Nil(t, sessionrules.Resolve([]*store.SessionRule{org, group, exemptToken}))
	assert.Nil(t, sessionrules.Resolve([]*store.SessionRule{org, exemptGroup}), "nor has a token of an exempt group")
	assert.Same(t, token, sessionrules.Resolve([]*store.SessionRule{org, exemptGroup, token}),
		"a rule of the token beats the exemption of its group")

	exemptTime := &store.SessionRule{Id: "org", Scope: store.SessionRuleScopeOrg, Kind: store.SessionRuleKindTimeLimit,
		Params: json.RawMessage(`{"max_duration_s": 3600, "exempt": true}`), Enabled: true}
	assert.Nil(t, sessionrules.Resolve([]*store.SessionRule{exemptTime}), "a time limit can be exempt too")

	unreadable := energyRule("token", store.SessionRuleScopeToken, `[]`)
	assert.Same(t, unreadable, sessionrules.Resolve([]*store.SessionRule{org, unreadable}),
		"params that cannot be read are not exempt: reading them fails later")
}
