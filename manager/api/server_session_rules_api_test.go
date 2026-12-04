// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// unknownRuleId is a UUID that no session rule of the tests has.
const unknownRuleId = "0193b2c9-ffff-7000-8000-000000000000"

// rulesFixture is the multi-tenant manager with what the session rules of the tests are
// for: a location of A, the tokens TAG-A, TAG-B and TAG-C of A, the token group fleet of A
// with TAG-A and TAG-B, and the token TAG-B1 and a token group of B. Its clock stands at
// 2026-01-02T03:04:05Z.
type rulesFixture struct {
	*multiTenant
	t        *testing.T
	ctx      context.Context
	router   http.Handler
	location string
	fleet    string
	groupOfB string
}

func newRulesFixture(t *testing.T) *rulesFixture {
	t.Helper()
	m := newMultiTenant(t)
	f := &rulesFixture{multiTenant: m, t: t, ctx: context.Background(), router: m.router(t)}
	f.location = createLocation(t, f.router, callerOf(orgA, tenancy.OrgScopeSelf), partyOfA).Id
	for _, uid := range []string{"TAG-A", "TAG-B", "TAG-C"} {
		require.NoError(t, m.engine.SetToken(f.ctx, storedToken(orgA, uid, uid)))
	}
	require.NoError(t, m.engine.SetToken(f.ctx, storedToken(orgB, "TAG-B1", "TAG-B1")))
	fleet := &store.TokenGroup{OrgId: orgA, Name: "Fleet"}
	require.NoError(t, m.engine.CreateTokenGroup(f.ctx, fleet))
	f.fleet = fleet.Id
	for _, uid := range []string{"TAG-A", "TAG-B"} {
		require.NoError(t, m.engine.SetTokenGroup(f.ctx, orgA, uid, &f.fleet))
	}
	groupOfB := &store.TokenGroup{OrgId: orgB, Name: "Fleet"}
	require.NoError(t, m.engine.CreateTokenGroup(f.ctx, groupOfB))
	f.groupOfB = groupOfB.Id
	return f
}

// call serves the request of the caller and checks the answer against the API
// specification.
func (f *rulesFixture) call(p *tenancy.Principal, method, target, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := as(p, method, target, body)
	rr := serve(f.router, req)
	answerInSpec(f.t, req, rr)
	return rr
}

// answerInSpec checks that the answer to the request is one of the API specification: its
// status is one that the operation lists (an unexpected error aside), and its body has the
// schema of that status.
func answerInSpec(t *testing.T, req *http.Request, rr *httptest.ResponseRecorder) {
	t.Helper()
	route, params := specRoute(t, req)
	if rr.Code != http.StatusInternalServerError {
		require.NotNil(t, route.Operation.Responses.Value(strconv.Itoa(rr.Code)),
			"%s %s answered %d, which the specification does not list: %s", req.Method, req.URL.Path, rr.Code, rr.Body.String())
	}
	checked := req.Clone(req.Context())
	checked.Body = http.NoBody
	err := openapi3filter.ValidateResponse(req.Context(), &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request:    checked,
			PathParams: params,
			Route:      route,
			Options:    &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
		},
		Status:  rr.Code,
		Header:  rr.Header(),
		Body:    io.NopCloser(bytes.NewReader(rr.Body.Bytes())),
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	})
	require.NoError(t, err, "the answer %d %s is not one of the specification", rr.Code, rr.Body.String())
}

func callerOfA() *tenancy.Principal { return callerOf(orgA, tenancy.OrgScopeSelf) }
func callerOfB() *tenancy.Principal { return callerOf(orgB, tenancy.OrgScopeSelf) }

// partner reaches A and B.
func partner() *tenancy.Principal { return callerOf(orgPartner, tenancy.OrgScopeSubtree) }

// create creates the session rule through the API.
func (f *rulesFixture) create(p *tenancy.Principal, body map[string]any) api.SessionRule {
	f.t.Helper()
	rr := f.call(p, http.MethodPost, "/session-rules", jsonBody(f.t, body))
	require.Equal(f.t, http.StatusCreated, rr.Code, rr.Body.String())
	return decode[api.SessionRule](f.t, rr)
}

// refused sends a request that the specification allows and returns the fields of its
// answer, which must be 422.
func (f *rulesFixture) refused(p *tenancy.Principal, method, target, body string) map[string]string {
	f.t.Helper()
	require.NoError(f.t, specProblem(f.t, as(p, method, target, body)), "a request that the specification allows")
	rr := f.call(p, method, target, body)
	require.Equal(f.t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	answer := decode[api.ValidationErrors](f.t, rr)
	fields := map[string]string{}
	for _, e := range answer.Errors {
		fields[e.Field] = e.Reason
	}
	return fields
}

// stored returns the session rules that the store has, of every org.
func (f *rulesFixture) stored() []*store.SessionRule {
	f.t.Helper()
	rules, _, err := f.engine.ListSessionRules(f.ctx, []string{orgA, orgB, orgC}, store.SessionRuleFilter{Page: store.PageRequest{Limit: 100}})
	require.NoError(f.t, err)
	return rules
}

// params returns the params of the rule as a map.
func params(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got), string(raw))
	return got
}

// fieldsOf returns the fields of a JSON answer as they are written.
func fieldsOf(t *testing.T, rr *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got), rr.Body.String())
	return got
}

func timeOf(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return at
}

// ended stores a session of the token at the charge station that started at start and
// ended after delivering wh Wh, recorded under the token group (none for "").
func (f *rulesFixture) ended(stationKey, transactionId, uid, groupId, start string, wh int64) {
	f.t.Helper()
	f.running(stationKey, transactionId, uid, groupId, start)
	require.NoError(f.t, f.engine.UpdateTransactionDetails(f.ctx, stationKey, transactionId, &store.TransactionDetails{EnergyWh: &wh}))
	require.NoError(f.t, f.engine.EndTransaction(f.ctx, stationKey, transactionId, uid, "ISO14443", nil, 1))
}

// running stores a session that runs.
func (f *rulesFixture) running(stationKey, transactionId, uid, groupId, start string) {
	f.t.Helper()
	startedAt := timeOf(f.t, start)
	require.NoError(f.t, f.engine.CreateTransaction(f.ctx, stationKey, transactionId, uid, "ISO14443", nil, 0, false))
	details := &store.TransactionDetails{StartedAt: &startedAt}
	if groupId != "" {
		details.TokenGroupId = &groupId
	}
	require.NoError(f.t, f.engine.UpdateTransactionDetails(f.ctx, stationKey, transactionId, details))
}

func energyRule(scope, scopeRef string, params map[string]any) map[string]any {
	body := map[string]any{"scope": scope, "kind": "energy_limit", "params": params}
	if scopeRef != "" {
		body["scopeRef"] = scopeRef
	}
	return body
}

func timeRule(scope, scopeRef string, params map[string]any) map[string]any {
	body := energyRule(scope, scopeRef, params)
	body["kind"] = "time_limit"
	return body
}

func TestCreateSessionRule(t *testing.T) {
	f := newRulesFixture(t)

	rr := f.call(callerOfA(), http.MethodPost, "/session-rules", jsonBody(t, map[string]any{
		"name": "Staff card", "scope": "token", "scopeRef": "TAG-A", "kind": "energy_limit",
		"params": map[string]any{"limit_kwh": 10, "anchor_day": 15},
	}))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	created := decode[api.SessionRule](t, rr)
	assert.Equal(t, api.BasePath+"/session-rules/"+created.Id, rr.Header().Get("Location"))
	assert.Equal(t, orgA, created.OrgId)
	assert.Equal(t, "Staff card", *created.Name)
	assert.Equal(t, api.SessionRuleScopeToken, created.Scope)
	assert.Equal(t, "TAG-A", *created.ScopeRef)
	assert.Equal(t, api.SessionRuleKindEnergyLimit, created.Kind)
	assert.True(t, created.Enabled, "enabled by default")
	assert.Equal(t, int64(1), created.Version)
	assert.Equal(t, map[string]any{"limit_kwh": 10.0, "anchor_day": 15.0, "budget_mode": "per_token"}, params(t, created.Params),
		"budget_mode is written")

	stored := f.stored()
	require.Len(t, stored, 1)
	assert.Equal(t, created.Id, stored[0].Id)
	assert.Equal(t, "per_token", params(t, stored[0].Params)["budget_mode"])

	t.Run("the same scope and kind again", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodPost, "/session-rules", jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": 5})))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "already_exists")
		assert.Len(t, f.stored(), 1)
	})

	t.Run("an energy limit for a location", func(t *testing.T) {
		fields := f.refused(callerOfA(), http.MethodPost, "/session-rules", jsonBody(t, energyRule("location", f.location, map[string]any{"limit_kwh": 5})))
		assert.Contains(t, fields["scope"], "cannot be location")
	})

	t.Run("a shared budget for a token", func(t *testing.T) {
		fields := f.refused(callerOfA(), http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-B", map[string]any{"limit_kwh": 5, "budget_mode": "shared"})))
		assert.Contains(t, fields["params.budget_mode"], "token_group")
	})

	t.Run("a shared budget for a token group", func(t *testing.T) {
		rule := f.create(callerOfA(), energyRule("token_group", strings.ToUpper(f.fleet), map[string]any{"limit_kwh": 5, "budget_mode": "shared"}))
		assert.Equal(t, f.fleet, *rule.ScopeRef, "the id in its canonical form")
		assert.Equal(t, "shared", params(t, rule.Params)["budget_mode"])
	})

	t.Run("a scope ref that the org does not have", func(t *testing.T) {
		for name, body := range map[string]map[string]any{
			"an unknown token":         energyRule("token", "NOBODY", map[string]any{"limit_kwh": 5}),
			"a token of B":             energyRule("token", "TAG-B1", map[string]any{"limit_kwh": 5}),
			"an unknown token group":   energyRule("token_group", unknownGroupId, map[string]any{"limit_kwh": 5}),
			"a token group of B":       energyRule("token_group", f.groupOfB, map[string]any{"limit_kwh": 5}),
			"an unknown location":      timeRule("location", unknownAssetId, map[string]any{"max_duration_s": 3600}),
			"a location of B":          timeRule("location", createLocation(t, f.router, callerOfB(), partyOfB).Id, map[string]any{"max_duration_s": 3600}),
			"a location that is no id": timeRule("location", "not-a-uuid", map[string]any{"max_duration_s": 3600}),
		} {
			t.Run(name, func(t *testing.T) {
				fields := f.refused(callerOfA(), http.MethodPost, "/session-rules", jsonBody(t, body))
				require.Contains(t, fields, "scopeRef")
				if name != "a location that is no id" {
					assert.True(t, strings.HasPrefix(fields["scopeRef"], "unknown_scope_ref: "), fields["scopeRef"])
				}
			})
		}
	})

	t.Run("a scope ref for the org", func(t *testing.T) {
		fields := f.refused(callerOfA(), http.MethodPost, "/session-rules", jsonBody(t, energyRule("org", "TAG-A", map[string]any{"limit_kwh": 5})))
		assert.Contains(t, fields["scopeRef"], "must be empty")
	})

	t.Run("a warning that is not before the limit", func(t *testing.T) {
		fields := f.refused(callerOfA(), http.MethodPost, "/session-rules",
			jsonBody(t, timeRule("org", "", map[string]any{"max_duration_s": 3600, "warn_before_s": 3600})))
		assert.Contains(t, fields, "params.warn_before_s")
	})

	t.Run("an org outside the scope of the caller", func(t *testing.T) {
		body := energyRule("org", "", map[string]any{"limit_kwh": 5})
		body["orgId"] = orgB
		rr := f.call(callerOfA(), http.MethodPost, "/session-rules", jsonBody(t, body))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	t.Run("a rule of another org in the scope of the caller", func(t *testing.T) {
		body := energyRule("token", "TAG-B1", map[string]any{"limit_kwh": 5})
		body["orgId"] = orgB
		rule := f.create(partner(), body)
		assert.Equal(t, orgB, rule.OrgId)
		assert.Equal(t, "TAG-B1", *rule.ScopeRef, "a token of B")
	})

	assert.Len(t, f.stored(), 3, "the refused rules are not stored")
}

func TestCreateTimeLimitStartsInDryRun(t *testing.T) {
	f := newRulesFixture(t)

	t.Run("dry_run false", func(t *testing.T) {
		fields := f.refused(callerOfA(), http.MethodPost, "/session-rules",
			jsonBody(t, timeRule("location", f.location, map[string]any{"max_duration_s": 3600, "dry_run": false})))
		assert.True(t, strings.HasPrefix(fields["params.dry_run"], "time_limit_starts_in_dry_run: "), fields["params.dry_run"])
		assert.Empty(t, f.stored())
	})

	t.Run("dry_run false for a location of another org", func(t *testing.T) {
		fields := f.refused(callerOfA(), http.MethodPost, "/session-rules",
			jsonBody(t, timeRule("location", unknownAssetId, map[string]any{"max_duration_s": 3600, "dry_run": false})))
		assert.Contains(t, fields, "params.dry_run")
		assert.Contains(t, fields, "scopeRef", "every field that breaks a rule")
	})

	rule := f.create(callerOfA(), timeRule("location", strings.ToUpper(f.location), map[string]any{"max_duration_s": 3600, "warn_before_s": 600}))
	assert.Equal(t, f.location, *rule.ScopeRef)
	assert.Equal(t, map[string]any{"max_duration_s": 3600.0, "warn_before_s": 600.0, "dry_run": true}, params(t, rule.Params),
		"dry_run is written")
	stored, err := f.engine.LookupSessionRule(f.ctx, rule.Id)
	require.NoError(t, err)
	limit, err := stored.TimeLimit()
	require.NoError(t, err)
	assert.True(t, *limit.DryRun)

	// enforcement is a change of the rule
	rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id, jsonBody(t, map[string]any{
		"scope": "location", "scopeRef": f.location, "kind": "time_limit", "version": 1,
		"params": map[string]any{"max_duration_s": 3600, "warn_before_s": 600, "dry_run": false},
	}))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	changed := decode[api.SessionRule](t, rr)
	assert.Equal(t, int64(2), changed.Version)
	assert.Equal(t, false, params(t, changed.Params)["dry_run"])
	stored, err = f.engine.LookupSessionRule(f.ctx, rule.Id)
	require.NoError(t, err)
	limit, err = stored.TimeLimit()
	require.NoError(t, err)
	assert.False(t, *limit.DryRun, "the rule stops sessions now")

	t.Run("a time limit of the org", func(t *testing.T) {
		rule := f.create(callerOfA(), timeRule("org", "", map[string]any{"max_duration_s": 7200, "dry_run": true, "count_idle": false}))
		assert.Nil(t, rule.ScopeRef)
		assert.Equal(t, map[string]any{"max_duration_s": 7200.0, "dry_run": true, "count_idle": false}, params(t, rule.Params))
	})
}

// The params of a rule are the params of one kind: the schema tells them apart, and a
// rule whose params are those of the other kind is refused by the operation.
func TestSessionRuleParamsOfTheOtherKind(t *testing.T) {
	f := newRulesFixture(t)

	for name, body := range map[string]map[string]any{
		"time limit params for an energy limit": energyRule("org", "", map[string]any{"max_duration_s": 3600}),
		"energy limit params for a time limit":  timeRule("org", "", map[string]any{"limit_kwh": 10}),
		"time limit params with the keys of both for an energy limit": energyRule("org", "",
			map[string]any{"max_duration_s": 3600, "dry_run": true, "exempt": false}),
	} {
		t.Run(name, func(t *testing.T) {
			fields := f.refused(callerOfA(), http.MethodPost, "/session-rules", jsonBody(t, body))
			assert.Contains(t, fields["params"], "are not the settings of")
		})
	}

	t.Run("the keys that both kinds have", func(t *testing.T) {
		energy := f.create(callerOfA(), energyRule("org", "", map[string]any{"limit_kwh": 10, "dry_run": true, "exempt": false}))
		assert.Equal(t, true, params(t, energy.Params)["dry_run"])
		timed := f.create(callerOfA(), timeRule("org", "", map[string]any{"max_duration_s": 3600, "dry_run": true, "exempt": false}))
		assert.Equal(t, 3600.0, params(t, timed.Params)["max_duration_s"])
	})
	assert.Len(t, f.stored(), 2)
}

// A request that breaks the specification is refused before its operation runs.
func TestSessionRuleRequestsThatBreakTheSpecification(t *testing.T) {
	f := newRulesFixture(t)
	rule := f.create(callerOfA(), energyRule("org", "", map[string]any{"limit_kwh": 10}))

	for name, req := range map[string]struct{ method, target, body string }{
		"an unknown key in the params": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10, "limit_wh": 5}))},
		"a limit that is not a number": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": "ten"}))},
		"a limit of 0": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": 0}))},
		"an anchor day that not every month has": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10, "anchor_day": 29}))},
		"a budget mode that is not known": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10, "budget_mode": "pooled"}))},
		"a null budget mode": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10, "budget_mode": nil}))},
		"params of both kinds": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10, "max_duration_s": 3600}))},
		"params of neither kind": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", map[string]any{"dry_run": true}))},
		"params that are no object": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("token", "TAG-A", nil))},
		"a time limit below a minute": {http.MethodPost, "/session-rules",
			jsonBody(t, timeRule("org", "", map[string]any{"max_duration_s": 59}))},
		"a duration that is not a whole number": {http.MethodPost, "/session-rules",
			jsonBody(t, timeRule("org", "", map[string]any{"max_duration_s": 3600.5}))},
		"a scope that is not known": {http.MethodPost, "/session-rules",
			jsonBody(t, energyRule("station", "TAG-A", map[string]any{"limit_kwh": 10}))},
		"a name that is too long": {http.MethodPost, "/session-rules",
			jsonBody(t, map[string]any{"name": strings.Repeat("n", 121), "scope": "org", "kind": "energy_limit", "params": map[string]any{"limit_kwh": 10}})},
		"no params": {http.MethodPost, "/session-rules", `{"scope":"org","kind":"energy_limit"}`},
		"a change without a version": {http.MethodPut, "/session-rules/" + rule.Id,
			jsonBody(t, energyRule("org", "", map[string]any{"limit_kwh": 20}))},
		"a change with version 0": {http.MethodPut, "/session-rules/" + rule.Id,
			`{"scope":"org","kind":"energy_limit","version":0,"params":{"limit_kwh":20}}`},
		"a kind that is not known":     {http.MethodGet, "/session-rules?kind=power_limit", ""},
		"a limit that is out of range": {http.MethodGet, "/session-rules?limit=201", ""},
		"a stage that is not known":    {http.MethodGet, "/session-rule-events?stage=pause", ""},
		"a token UID that is too long": {http.MethodGet, "/session-rule-events?tokenUid=" + strings.Repeat("U", 37), ""},
	} {
		t.Run(name, func(t *testing.T) {
			require.True(t, breaksSpec(t, as(callerOfA(), req.method, req.target, req.body)), "a request that breaks the specification")
			rr := f.call(callerOfA(), req.method, req.target, req.body)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		})
	}

	// a UUID, a time or a boolean that cannot be read is refused by the generated code that reads the
	// parameters of an operation, before the request is checked against the specification,
	// as for every operation
	for name, target := range map[string]string{
		"a rule id that is no UUID":   "/session-rules/not-a-uuid",
		"a filter of another type":    "/session-rules?enabled=perhaps",
		"a rule filter that is no id": "/session-rule-events?ruleId=R1",
		"a time that is no time":      "/token/TAG-A/usage?at=yesterday",
		"an org that is no UUID":      "/token/TAG-A/usage?orgId=A",
		"a group id that is no UUID":  "/token-groups/fleet/usage",
	} {
		rr := serve(f.router, as(callerOfA(), http.MethodGet, target, ""))
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
	}

	stored := f.stored()
	require.Len(t, stored, 1, "nothing else is stored")
	assert.Equal(t, int64(1), stored[0].Version, "and nothing is changed")
}

func TestReadAndListSessionRules(t *testing.T) {
	f := newRulesFixture(t)
	orgRule := f.create(callerOfA(), energyRule("org", "", map[string]any{"limit_kwh": 100}))
	tokenRule := f.create(callerOfA(), energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10}))
	groupRule := f.create(callerOfA(), energyRule("token_group", f.fleet, map[string]any{"limit_kwh": 50, "budget_mode": "shared"}))
	timeRuleOfA := f.create(callerOfA(), timeRule("location", f.location, map[string]any{"max_duration_s": 3600}))
	disabled := energyRule("token", "TAG-B", map[string]any{"limit_kwh": 1})
	disabled["enabled"] = false
	disabledRule := f.create(callerOfA(), disabled)
	ruleOfB := f.create(callerOfB(), energyRule("org", "", map[string]any{"limit_kwh": 100}))

	rr := f.call(callerOfA(), http.MethodGet, "/session-rules/"+tokenRule.Id, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, tokenRule, decode[api.SessionRule](t, rr))
	assert.NotContains(t, fieldsOf(t, f.call(callerOfA(), http.MethodGet, "/session-rules/"+orgRule.Id, "")), "scopeRef",
		"a rule of the org has no scope ref")

	list := func(p *tenancy.Principal, query string) []string {
		t.Helper()
		rr := f.call(p, http.MethodGet, "/session-rules"+query, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		page := decode[api.SessionRulePage](t, rr)
		assert.Nil(t, page.NextCursor)
		ids := make([]string, len(page.Items))
		for i, item := range page.Items {
			ids[i] = item.Id
		}
		return ids
	}

	all := []string{orgRule.Id, tokenRule.Id, groupRule.Id, timeRuleOfA.Id, disabledRule.Id}
	assert.ElementsMatch(t, all, list(callerOfA(), ""))
	assert.ElementsMatch(t, append(all, ruleOfB.Id), list(partner(), ""))
	for query, want := range map[string][]string{
		"?kind=time_limit":                {timeRuleOfA.Id},
		"?kind=energy_limit&enabled=true": {orgRule.Id, tokenRule.Id, groupRule.Id},
		"?enabled=false":                  {disabledRule.Id},
		"?scope=token":                    {tokenRule.Id, disabledRule.Id},
		"?scope=token&scopeRef=TAG-A":     {tokenRule.Id},
		"?scope=token&scopeRef=tag-a":     {},
		"?scope=token_group&scopeRef=" + strings.ToUpper(f.fleet): {groupRule.Id},
		"?scopeRef=" + f.location:                                 {timeRuleOfA.Id},
		"?scope=org&kind=time_limit":                              {},
	} {
		assert.ElementsMatch(t, want, list(callerOfA(), query), query)
	}

	t.Run("pages", func(t *testing.T) {
		var seen []string
		cursor := ""
		for pages := 0; ; pages++ {
			require.Less(t, pages, 3)
			target := "/session-rules?limit=2"
			if cursor != "" {
				target += "&cursor=" + url.QueryEscape(cursor)
			}
			rr := f.call(callerOfA(), http.MethodGet, target, "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			page := decode[api.SessionRulePage](t, rr)
			for _, item := range page.Items {
				seen = append(seen, item.Id)
			}
			if page.NextCursor == nil {
				assert.Len(t, page.Items, 1)
				break
			}
			assert.Len(t, page.Items, 2)
			cursor = *page.NextCursor
		}
		assert.ElementsMatch(t, all, seen)

		rr := f.call(callerOfA(), http.MethodGet, "/session-rules?cursor=not-a-cursor", "")
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "cursor is not the nextCursor of a page")
	})

	t.Run("an unknown rule", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodGet, "/session-rules/"+unknownRuleId, "")
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})
}

// An org cannot see, change or list the session rules of another org.
func TestSessionRulesOfAnotherOrg(t *testing.T) {
	f := newRulesFixture(t)
	ruleOfA := f.create(callerOfA(), energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10}))
	change := jsonBody(t, map[string]any{"scope": "token", "scopeRef": "TAG-A", "kind": "energy_limit", "version": 1,
		"params": map[string]any{"limit_kwh": 1}})

	for _, req := range []struct{ method, body string }{{http.MethodGet, ""}, {http.MethodPut, change}, {http.MethodDelete, ""}} {
		rr := f.call(callerOfB(), req.method, "/session-rules/"+ruleOfA.Id, req.body)
		require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", req.method, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
	}
	rr := f.call(callerOfB(), http.MethodGet, "/session-rules?scope=token&scopeRef=TAG-A", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Empty(t, decode[api.SessionRulePage](t, rr).Items)

	stored, err := f.engine.LookupSessionRule(f.ctx, ruleOfA.Id)
	require.NoError(t, err)
	require.NotNil(t, stored, "not deleted")
	assert.Equal(t, int64(1), stored.Version, "not changed")
}

func TestUpdateSessionRule(t *testing.T) {
	f := newRulesFixture(t)
	rule := f.create(callerOfA(), energyRule("token_group", f.fleet, map[string]any{"limit_kwh": 10, "budget_mode": "shared"}))
	update := func(version int64, changes map[string]any) string {
		body := map[string]any{"name": "Fleet budget", "scope": "token_group", "scopeRef": f.fleet, "kind": "energy_limit",
			"enabled": false, "version": version, "params": map[string]any{"limit_kwh": 20, "budget_mode": "shared"}}
		for key, value := range changes {
			if value == nil {
				delete(body, key)
				continue
			}
			body[key] = value
		}
		return jsonBody(t, body)
	}

	rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id, update(1, nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	changed := decode[api.SessionRule](t, rr)
	assert.Equal(t, int64(2), changed.Version)
	assert.Equal(t, "Fleet budget", *changed.Name)
	assert.False(t, changed.Enabled)
	assert.Equal(t, 20.0, params(t, changed.Params)["limit_kwh"])
	assert.Equal(t, rule.CreatedAt, changed.CreatedAt)
	stored, err := f.engine.LookupSessionRule(f.ctx, rule.Id)
	require.NoError(t, err)
	assert.Equal(t, int64(2), stored.Version)
	assert.False(t, stored.Enabled)

	t.Run("a stale version", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id, update(1, map[string]any{"name": "Stale"}))
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.Equal(t, changed, decode[api.SessionRule](t, rr), "the rule as it is now")
	})

	t.Run("what cannot be changed", func(t *testing.T) {
		for field, changes := range map[string]map[string]any{
			"scope":    {"scope": "token", "scopeRef": "TAG-A"},
			"scopeRef": {"scopeRef": f.groupOfB},
			"kind":     {"kind": "time_limit", "params": map[string]any{"max_duration_s": 3600}},
			"orgId":    {"orgId": orgB},
		} {
			t.Run(field, func(t *testing.T) {
				fields := f.refused(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id, update(2, changes))
				assert.Contains(t, fields, field)
			})
		}
		fields := f.refused(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id, update(2, map[string]any{"scopeRef": nil}))
		assert.Contains(t, fields, "scopeRef", "left out")
	})

	t.Run("the scope ref in another case and the org of the rule", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id,
			update(2, map[string]any{"scopeRef": strings.ToUpper(f.fleet), "orgId": orgA}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, int64(3), decode[api.SessionRule](t, rr).Version)
	})

	t.Run("params that break a rule", func(t *testing.T) {
		fields := f.refused(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id,
			update(3, map[string]any{"params": map[string]any{"limit_kwh": 20, "time_zone": "Mars/Olympus"}}))
		assert.Contains(t, fields, "params.time_zone")
	})

	t.Run("the defaults are written", func(t *testing.T) {
		tokenRule := f.create(callerOfA(), energyRule("token", "TAG-C", map[string]any{"limit_kwh": 10, "budget_mode": "per_token"}))
		rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+tokenRule.Id, jsonBody(t, map[string]any{
			"scope": "token", "scopeRef": "TAG-C", "kind": "energy_limit", "version": 1, "params": map[string]any{"limit_kwh": 12},
		}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		changed := decode[api.SessionRule](t, rr)
		assert.Equal(t, map[string]any{"limit_kwh": 12.0, "budget_mode": "per_token"}, params(t, changed.Params))
		assert.Nil(t, changed.Name, "a change without a name takes it away")
		assert.True(t, changed.Enabled, "enabled by default")
	})

	t.Run("an unknown rule", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+unknownRuleId, update(1, nil))
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	stored, err = f.engine.LookupSessionRule(f.ctx, rule.Id)
	require.NoError(t, err)
	assert.Equal(t, int64(3), stored.Version, "the refused changes changed nothing")
}

// recordEvent stores an event of the rule.
func (f *rulesFixture) recordEvent(evt *store.SessionRuleEvent) *store.SessionRuleEvent {
	f.t.Helper()
	recorded, err := f.engine.RecordSessionRuleEvent(f.ctx, evt, nil)
	require.NoError(f.t, err)
	require.True(f.t, recorded)
	return evt
}

func TestListSessionRuleEvents(t *testing.T) {
	f := newRulesFixture(t)
	energyOfA := f.create(callerOfA(), energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10}))
	timeOfA := f.create(callerOfA(), timeRule("location", f.location, map[string]any{"max_duration_s": 3600, "warn_before_s": 600}))
	ruleOfB := f.create(callerOfB(), energyRule("org", "", map[string]any{"limit_kwh": 10}))

	tokenA, tokenB, tokenB1 := "TAG-A", "TAG-B", "TAG-B1"
	tx1, tx2, connector := "tx-1", "tx-2", 2
	commandId := "0193b2ca-0000-7000-8000-0000000000d1"
	rejected := f.recordEvent(&store.SessionRuleEvent{
		OrgId: orgA, RuleId: energyOfA.Id, Kind: store.SessionRuleKindEnergyLimit, Stage: store.SessionRuleStageReject,
		DedupeKey: "reject:TAG-A", StationKey: stationOfA, TokenUid: &tokenA, CreatedAt: timeOf(t, "2026-01-01T10:00:00Z"),
		Details: json.RawMessage(`{"stage":"authorize","consumed_wh":10000,"limit_wh":10000,"budget_mode":"per_token"}`),
	})
	warned := f.recordEvent(&store.SessionRuleEvent{
		OrgId: orgA, RuleId: timeOfA.Id, Kind: store.SessionRuleKindTimeLimit, Stage: store.SessionRuleStageWarn, DryRun: true,
		DedupeKey: "warn:tx-1", StationKey: stationOfA, ConnectorId: &connector, TransactionId: &tx1, TokenUid: &tokenB,
		CreatedAt: timeOf(t, "2026-01-01T11:00:00Z"),
		Details:   json.RawMessage(`{"elapsed_s":3000,"limit_s":3600,"count_idle":true,"location_id":"` + f.location + `"}`),
	})
	stopped := f.recordEvent(&store.SessionRuleEvent{
		OrgId: orgA, RuleId: timeOfA.Id, Kind: store.SessionRuleKindTimeLimit, Stage: store.SessionRuleStageStop,
		DedupeKey: "stop:tx-2", StationKey: "aaaa.CP002", TransactionId: &tx2, TokenUid: &tokenB, CommandId: &commandId,
		CreatedAt: timeOf(t, "2026-01-01T12:00:00Z"),
		Details:   json.RawMessage(`{"elapsed_s":3600,"limit_s":3600,"count_idle":true,"location_id":"` + f.location + `"}`),
	})
	ofB := f.recordEvent(&store.SessionRuleEvent{
		OrgId: orgB, RuleId: ruleOfB.Id, Kind: store.SessionRuleKindEnergyLimit, Stage: store.SessionRuleStageReject,
		DedupeKey: "reject:TAG-B1", StationKey: stationOfB, TokenUid: &tokenB1, CreatedAt: timeOf(t, "2026-01-01T13:00:00Z"),
	})

	list := func(p *tenancy.Principal, query string) []api.SessionRuleEvent {
		t.Helper()
		rr := f.call(p, http.MethodGet, "/session-rule-events"+query, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		page := decode[api.SessionRuleEventPage](t, rr)
		assert.Nil(t, page.NextCursor)
		return page.Items
	}
	ids := func(events []api.SessionRuleEvent) []string {
		got := make([]string, len(events))
		for i, evt := range events {
			got[i] = evt.Id
		}
		return got
	}

	all := list(callerOfA(), "")
	assert.Equal(t, []string{stopped.Id, warned.Id, rejected.Id}, ids(all), "the newest first, of A only")
	assert.Equal(t, []string{ofB.Id, stopped.Id, warned.Id, rejected.Id}, ids(list(partner(), "")))

	t.Run("as recorded", func(t *testing.T) {
		assert.Equal(t, api.SessionRuleEvent{
			Id: stopped.Id, RuleId: timeOfA.Id, OrgId: orgA, Kind: api.SessionRuleKindTimeLimit, Stage: api.SessionRuleStageStop,
			ChargeStationId: "aaaa.CP002", TransactionId: &tx2, TokenUid: &tokenB, CommandId: &commandId,
			Details:   json.RawMessage(`{"count_idle":true,"elapsed_s":3600,"limit_s":3600,"location_id":"` + f.location + `"}`),
			CreatedAt: timeOf(t, "2026-01-01T12:00:00Z"),
		}, normalized(t, all[0]))
		assert.Equal(t, &connector, all[1].ConnectorId)
		assert.True(t, all[1].DryRun)
		assert.Nil(t, all[2].TransactionId, "a refused authorization has no transaction")
		assert.Nil(t, all[2].CommandId)
		assert.JSONEq(t, `{"stage":"authorize","consumed_wh":10000,"limit_wh":10000,"budget_mode":"per_token"}`, string(all[2].Details))

		rr := f.call(partner(), http.MethodGet, "/session-rule-events?ruleId="+ruleOfB.Id, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), `"details":{}`, "an event without details has an empty object")
		assert.NotContains(t, rr.Body.String(), `"connectorId"`)
	})

	for query, want := range map[string][]string{
		"?ruleId=" + timeOfA.Id:                                {stopped.Id, warned.Id},
		"?ruleId=" + strings.ToUpper(energyOfA.Id):             {rejected.Id},
		"?ruleId=" + ruleOfB.Id:                                {},
		"?chargeStationId=aaaa.CP002":                          {stopped.Id},
		"?chargeStationId=" + stationOfA:                       {warned.Id, rejected.Id},
		"?chargeStationId=" + stationOfB:                       {},
		"?tokenUid=TAG-A":                                      {rejected.Id},
		"?tokenUid=TAG-B":                                      {stopped.Id, warned.Id},
		"?stage=warn":                                          {warned.Id},
		"?stage=reject":                                        {rejected.Id},
		"?from=2026-01-01T11:00:00Z":                           {stopped.Id, warned.Id},
		"?to=2026-01-01T11:00:00Z":                             {rejected.Id},
		"?from=2026-01-01T11:00:00Z&to=2026-01-01T12:00:00Z":   {warned.Id},
		"?ruleId=" + timeOfA.Id + "&stage=stop&tokenUid=TAG-B": {stopped.Id},
	} {
		assert.Equal(t, want, ids(list(callerOfA(), query)), query)
	}

	t.Run("pages", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodGet, "/session-rule-events?limit=2", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		first := decode[api.SessionRuleEventPage](t, rr)
		require.NotNil(t, first.NextCursor)
		assert.Equal(t, []string{stopped.Id, warned.Id}, ids(first.Items))
		rr = f.call(callerOfA(), http.MethodGet, "/session-rule-events?limit=2&cursor="+url.QueryEscape(*first.NextCursor), "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		second := decode[api.SessionRuleEventPage](t, rr)
		assert.Nil(t, second.NextCursor)
		assert.Equal(t, []string{rejected.Id}, ids(second.Items))

		rr = f.call(callerOfA(), http.MethodGet, "/session-rule-events?cursor=not-a-cursor", "")
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	})

	t.Run("the events of a deleted rule stay", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodDelete, "/session-rules/"+timeOfA.Id, "")
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
		assert.Empty(t, rr.Body.String())
		rr = f.call(callerOfA(), http.MethodGet, "/session-rules/"+timeOfA.Id, "")
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		rr = f.call(callerOfA(), http.MethodDelete, "/session-rules/"+timeOfA.Id, "")
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

		assert.Equal(t, []string{stopped.Id, warned.Id}, ids(list(callerOfA(), "?ruleId="+timeOfA.Id)))
		assert.ElementsMatch(t, []string{energyOfA.Id}, ruleIds(f.stored(), orgA))
	})
}

// normalized returns the event with its details in a canonical layout.
func normalized(t *testing.T, evt api.SessionRuleEvent) api.SessionRuleEvent {
	t.Helper()
	var details map[string]any
	require.NoError(t, json.Unmarshal(evt.Details, &details))
	canonical, err := json.Marshal(details)
	require.NoError(t, err)
	evt.Details = canonical
	return evt
}

// ruleIds returns the ids of the rules of the org.
func ruleIds(rules []*store.SessionRule, orgId string) []string {
	var ids []string
	for _, rule := range rules {
		if rule.OrgId == orgId {
			ids = append(ids, rule.Id)
		}
	}
	return ids
}

// usageOf reads the usage of the token through the API.
func (f *rulesFixture) usageOf(p *tenancy.Principal, uid, query string) (api.TokenUsage, map[string]json.RawMessage) {
	f.t.Helper()
	rr := f.call(p, http.MethodGet, "/token/"+uid+"/usage"+query, "")
	require.Equal(f.t, http.StatusOK, rr.Code, rr.Body.String())
	return decode[api.TokenUsage](f.t, rr), fieldsOf(f.t, rr)
}

// groupUsageOf reads the usage of the token group through the API.
func (f *rulesFixture) groupUsageOf(p *tenancy.Principal, groupId, query string) (api.TokenGroupUsage, map[string]json.RawMessage) {
	f.t.Helper()
	rr := f.call(p, http.MethodGet, "/token-groups/"+groupId+"/usage"+query, "")
	require.Equal(f.t, http.StatusOK, rr.Code, rr.Body.String())
	return decode[api.TokenGroupUsage](f.t, rr), fieldsOf(f.t, rr)
}

func TestTokenUsage(t *testing.T) {
	f := newRulesFixture(t)
	// the period of an anchor day 15 that contains the time of the clock
	// (2026-01-02T03:04:05Z) is from 2025-12-15 to 2026-01-15
	f.ended(stationOfA, "before", "TAG-A", f.fleet, "2025-12-14T23:00:00Z", 5000)
	f.ended(stationOfA, "first", "TAG-A", f.fleet, "2025-12-20T10:00:00Z", 3000)
	f.ended(stationOfA, "second", "TAG-A", "", "2026-01-01T08:00:00Z", 4000)
	f.running(stationOfA, "running", "TAG-A", f.fleet, "2026-01-02T02:00:00Z")
	f.ended(stationOfA, "of TAG-C", "TAG-C", "", "2025-12-21T10:00:00Z", 1000)
	f.ended(stationOfB, "of B", "TAG-A", "", "2025-12-22T10:00:00Z", 9000)

	t.Run("without a rule", func(t *testing.T) {
		usage, fields := f.usageOf(callerOfA(), "TAG-A", "")
		assert.Equal(t, api.TokenUsage{
			TokenUid: "TAG-A", PeriodStart: timeOf(t, "2026-01-01T00:00:00Z"), PeriodEnd: timeOf(t, "2026-02-01T00:00:00Z"),
			EnergyWh: 4000, Sessions: 1,
		}, usage, "the calendar month in UTC")
		assert.Equal(t, "null", string(fields["ruleId"]))
		assert.NotContains(t, fields, "limitWh")
		assert.NotContains(t, fields, "budgetMode")
	})

	rule := f.create(callerOfA(), energyRule("org", "", map[string]any{"limit_kwh": 10, "anchor_day": 15}))

	t.Run("with the rule of the org", func(t *testing.T) {
		usage, _ := f.usageOf(callerOfA(), "TAG-A", "")
		perToken := api.SessionRuleBudgetModePerToken
		assert.Equal(t, api.TokenUsage{
			TokenUid: "TAG-A", RuleId: &rule.Id,
			PeriodStart: timeOf(t, "2025-12-15T00:00:00Z"), PeriodEnd: timeOf(t, "2026-01-15T00:00:00Z"),
			EnergyWh: 7000, Sessions: 2, BudgetMode: &perToken, BudgetUsedWh: ptr(int64(7000)),
			LimitWh: ptr(int64(10000)), RemainingWh: ptr(int64(3000)), Blocked: false,
		}, usage)
	})

	t.Run("in the period that contains another time", func(t *testing.T) {
		usage, _ := f.usageOf(callerOfA(), "TAG-A", "?at=2025-12-14T12:00:00Z")
		assert.Equal(t, timeOf(t, "2025-11-15T00:00:00Z"), usage.PeriodStart)
		assert.Equal(t, timeOf(t, "2025-12-15T00:00:00Z"), usage.PeriodEnd)
		assert.Equal(t, int64(5000), usage.EnergyWh)
		assert.Equal(t, 1, usage.Sessions)
		assert.Equal(t, int64(5000), *usage.RemainingWh)
	})

	t.Run("in a period that is given", func(t *testing.T) {
		usage, fields := f.usageOf(callerOfA(), "TAG-A", "?from=2025-12-01T00:00:00Z&to=2026-01-01T00:00:00Z")
		assert.Equal(t, api.TokenUsage{
			TokenUid: "TAG-A", PeriodStart: timeOf(t, "2025-12-01T00:00:00Z"), PeriodEnd: timeOf(t, "2026-01-01T00:00:00Z"),
			EnergyWh: 8000, Sessions: 2,
		}, usage, "without the limit")
		assert.Equal(t, "null", string(fields["ruleId"]))
	})

	t.Run("at the limit", func(t *testing.T) {
		f.ended(stationOfA, "third", "TAG-A", "", "2026-01-01T09:00:00Z", 3000)
		usage, _ := f.usageOf(callerOfA(), "TAG-A", "")
		assert.Equal(t, int64(10000), usage.EnergyWh)
		assert.Equal(t, int64(0), *usage.RemainingWh)
		assert.True(t, usage.Blocked)
	})

	t.Run("in the org of the token only", func(t *testing.T) {
		require.NoError(t, f.engine.SetToken(f.ctx, storedToken(orgB, "TAG-A", "TAG-A of B")))
		usage, _ := f.usageOf(partner(), "TAG-A", "?orgId="+orgB+"&from=2025-12-01T00:00:00Z&to=2026-01-01T00:00:00Z")
		assert.Equal(t, int64(9000), usage.EnergyWh, "the session of the UID at the charge station of B")
		assert.Equal(t, 1, usage.Sessions)
		usage, _ = f.usageOf(callerOfB(), "TAG-A", "?from=2025-12-01T00:00:00Z&to=2026-01-01T00:00:00Z")
		assert.Equal(t, int64(9000), usage.EnergyWh, "in the org of the caller")
	})

	t.Run("a token that is not there", func(t *testing.T) {
		for name, query := range map[string]string{
			"an unknown token":                 "/token/NOBODY/usage",
			"a token of an org out of scope":   "/token/TAG-B1/usage?orgId=" + orgB,
			"a token of B in the org of A":     "/token/TAG-B1/usage",
			"a token of A for another org":     "/token/TAG-A/usage?orgId=" + orgC,
			"a token of A for the caller of B": "/token/TAG-A/usage?orgId=" + orgA,
		} {
			p := callerOfA()
			if name == "a token of A for the caller of B" {
				p = callerOfB()
			}
			rr := f.call(p, http.MethodGet, query, "")
			require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
		}
	})

	t.Run("a period that is not one", func(t *testing.T) {
		for _, query := range []string{
			"?from=2025-12-01T00:00:00Z",
			"?to=2025-12-01T00:00:00Z",
			"?at=2025-12-01T00:00:00Z&from=2025-12-01T00:00:00Z&to=2026-01-01T00:00:00Z",
			"?from=2026-01-01T00:00:00Z&to=2026-01-01T00:00:00Z",
			"?from=2026-01-01T00:00:00Z&to=2025-12-01T00:00:00Z",
		} {
			rr := f.call(callerOfA(), http.MethodGet, "/token/TAG-A/usage"+query, "")
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
			rr = f.call(callerOfA(), http.MethodGet, "/token-groups/"+f.fleet+"/usage"+query, "")
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
		}
	})
}

// sharedBudget is a fleet whose rule gives it 10 kWh in a month with the budget mode: TAG-A
// used 6 kWh, TAG-B 4 kWh, both under the fleet.
func sharedBudget(t *testing.T, budgetMode string) (*rulesFixture, api.SessionRule) {
	t.Helper()
	f := newRulesFixture(t)
	rule := f.create(callerOfA(), energyRule("token_group", f.fleet, map[string]any{"limit_kwh": 10, "budget_mode": budgetMode}))
	f.ended(stationOfA, "of A", "TAG-A", f.fleet, "2026-01-01T10:00:00Z", 6000)
	f.ended(stationOfA, "of B", "TAG-B", f.fleet, "2026-01-01T12:00:00Z", 4000)
	// a session of TAG-A before it joined the fleet
	f.ended(stationOfA, "earlier", "TAG-A", "", "2026-01-01T08:00:00Z", 500)
	return f, rule
}

func TestTokenUsageWithASharedBudget(t *testing.T) {
	f, rule := sharedBudget(t, "shared")

	usage, _ := f.usageOf(callerOfA(), "TAG-A", "")
	shared := api.SessionRuleBudgetModeShared
	assert.Equal(t, api.TokenUsage{
		TokenUid: "TAG-A", RuleId: &rule.Id,
		PeriodStart: timeOf(t, "2026-01-01T00:00:00Z"), PeriodEnd: timeOf(t, "2026-02-01T00:00:00Z"),
		EnergyWh: 6500, Sessions: 2, BudgetMode: &shared, TokenGroupId: &f.fleet, BudgetUsedWh: ptr(int64(10000)),
		LimitWh: ptr(int64(10000)), RemainingWh: ptr(int64(0)), Blocked: true,
	}, usage, "the own usage of the token, and the budget of the fleet")

	usage, _ = f.usageOf(callerOfA(), "TAG-B", "")
	assert.Equal(t, int64(4000), usage.EnergyWh)
	assert.Equal(t, int64(10000), *usage.BudgetUsedWh)
	assert.True(t, usage.Blocked)

	usage, fields := f.usageOf(callerOfA(), "TAG-C", "")
	assert.Nil(t, usage.RuleId, "a token that is not in the fleet")
	assert.False(t, usage.Blocked)
	assert.NotContains(t, fields, "tokenGroupId")

	groupUsage, _ := f.groupUsageOf(callerOfA(), f.fleet, "")
	assert.Equal(t, api.TokenGroupUsage{
		TokenGroupId: f.fleet, RuleId: &rule.Id,
		PeriodStart: timeOf(t, "2026-01-01T00:00:00Z"), PeriodEnd: timeOf(t, "2026-02-01T00:00:00Z"),
		EnergyWh: 10000, Sessions: 2, BudgetMode: &shared, LimitWh: ptr(int64(10000)), RemainingWh: ptr(int64(0)), Blocked: true,
	}, groupUsage)

	t.Run("in dry run", func(t *testing.T) {
		rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id, jsonBody(t, map[string]any{
			"scope": "token_group", "scopeRef": f.fleet, "kind": "energy_limit", "version": 1,
			"params": map[string]any{"limit_kwh": 10, "budget_mode": "shared", "dry_run": true},
		}))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		usage, _ := f.usageOf(callerOfA(), "TAG-A", "")
		assert.Equal(t, int64(0), *usage.RemainingWh)
		assert.False(t, usage.Blocked, "a rule in dry run refuses nothing")
		groupUsage, _ := f.groupUsageOf(callerOfA(), f.fleet, "")
		assert.False(t, groupUsage.Blocked)
	})
}

func TestTokenUsageWithABudgetPerToken(t *testing.T) {
	f, rule := sharedBudget(t, "per_token")

	usage, fields := f.usageOf(callerOfA(), "TAG-A", "")
	perToken := api.SessionRuleBudgetModePerToken
	assert.Equal(t, api.TokenUsage{
		TokenUid: "TAG-A", RuleId: &rule.Id,
		PeriodStart: timeOf(t, "2026-01-01T00:00:00Z"), PeriodEnd: timeOf(t, "2026-02-01T00:00:00Z"),
		EnergyWh: 6500, Sessions: 2, BudgetMode: &perToken, BudgetUsedWh: ptr(int64(6500)),
		LimitWh: ptr(int64(10000)), RemainingWh: ptr(int64(3500)), Blocked: false,
	}, usage)
	assert.NotContains(t, fields, "tokenGroupId")

	groupUsage, fields := f.groupUsageOf(callerOfA(), f.fleet, "")
	assert.Equal(t, api.TokenGroupUsage{
		TokenGroupId: f.fleet, RuleId: &rule.Id,
		PeriodStart: timeOf(t, "2026-01-01T00:00:00Z"), PeriodEnd: timeOf(t, "2026-02-01T00:00:00Z"),
		EnergyWh: 10000, Sessions: 2, BudgetMode: &perToken, Blocked: false,
	}, groupUsage, "a limit per token is no limit of the group")
	assert.NotContains(t, fields, "limitWh")
	assert.NotContains(t, fields, "remainingWh")
}

func TestTokenGroupUsage(t *testing.T) {
	f := newRulesFixture(t)
	f.ended(stationOfA, "of A", "TAG-A", f.fleet, "2026-01-01T10:00:00Z", 6000)
	f.ended(stationOfA, "last month", "TAG-A", f.fleet, "2025-12-31T23:00:00Z", 2000)

	usage, fields := f.groupUsageOf(callerOfA(), f.fleet, "")
	assert.Equal(t, api.TokenGroupUsage{
		TokenGroupId: f.fleet, PeriodStart: timeOf(t, "2026-01-01T00:00:00Z"), PeriodEnd: timeOf(t, "2026-02-01T00:00:00Z"),
		EnergyWh: 6000, Sessions: 1,
	}, usage, "without a rule: the calendar month in UTC")
	assert.Equal(t, "null", string(fields["ruleId"]))

	orgRule := f.create(callerOfA(), energyRule("org", "", map[string]any{"limit_kwh": 1, "anchor_day": 20, "time_zone": "Europe/Madrid"}))
	usage, _ = f.groupUsageOf(callerOfA(), f.fleet, "")
	assert.Equal(t, &orgRule.Id, usage.RuleId, "the rule of the org")
	assert.Equal(t, timeOf(t, "2025-12-19T23:00:00Z"), usage.PeriodStart)
	assert.Equal(t, timeOf(t, "2026-01-19T23:00:00Z"), usage.PeriodEnd)
	assert.Equal(t, int64(8000), usage.EnergyWh)
	assert.Nil(t, usage.LimitWh)
	assert.False(t, usage.Blocked, "the limit of the org is per token")

	usage, _ = f.groupUsageOf(callerOfA(), f.fleet, "?from=2025-12-31T00:00:00Z&to=2026-01-01T00:00:00Z")
	assert.Nil(t, usage.RuleId)
	assert.Equal(t, int64(2000), usage.EnergyWh)

	for name, target := range map[string]string{
		"a token group of B":     "/token-groups/" + f.groupOfB + "/usage",
		"an unknown token group": "/token-groups/" + unknownGroupId + "/usage",
	} {
		rr := f.call(callerOfA(), http.MethodGet, target, "")
		require.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
	}
	_, _ = f.groupUsageOf(partner(), f.groupOfB, "")
}

// The usage that the API reports says what the evaluator does: a token is blocked exactly
// when its authorization is refused, with the same rule and figures.
func TestTokenUsageAgreesWithTheEvaluator(t *testing.T) {
	for _, c := range []struct {
		name    string
		rules   []map[string]any
		used    map[string]int64 // energy of TAG-A and TAG-B under the fleet this month
		token   string
		blocked bool
	}{
		{name: "no rule", used: map[string]int64{"TAG-A": 50_000}, token: "TAG-A"},
		{name: "below the limit", rules: []map[string]any{energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10})},
			used: map[string]int64{"TAG-A": 9_999}, token: "TAG-A"},
		{name: "at the limit", rules: []map[string]any{energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10})},
			used: map[string]int64{"TAG-A": 10_000}, token: "TAG-A", blocked: true},
		{name: "at the limit in dry run", rules: []map[string]any{energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10, "dry_run": true})},
			used: map[string]int64{"TAG-A": 10_000}, token: "TAG-A"},
		{name: "the limit of the period before", rules: []map[string]any{energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10, "anchor_day": 2})},
			used: map[string]int64{"TAG-A": 10_000}, token: "TAG-A"},
		{name: "a shared budget used up by the others", rules: []map[string]any{
			energyRule("token_group", "fleet", map[string]any{"limit_kwh": 10, "budget_mode": "shared"})},
			used: map[string]int64{"TAG-A": 10_000}, token: "TAG-B", blocked: true},
		{name: "a budget per token of the group", rules: []map[string]any{
			energyRule("token_group", "fleet", map[string]any{"limit_kwh": 10})},
			used: map[string]int64{"TAG-A": 10_000}, token: "TAG-B"},
		{name: "a token exempt from the budget of its group", rules: []map[string]any{
			energyRule("token_group", "fleet", map[string]any{"limit_kwh": 10, "budget_mode": "shared"}),
			energyRule("token", "TAG-B", map[string]any{"limit_kwh": 1, "exempt": true})},
			used: map[string]int64{"TAG-A": 10_000}, token: "TAG-B"},
		{name: "the rule of the token before the rule of the org", rules: []map[string]any{
			energyRule("org", "", map[string]any{"limit_kwh": 100}),
			energyRule("token", "TAG-A", map[string]any{"limit_kwh": 5})},
			used: map[string]int64{"TAG-A": 6_000}, token: "TAG-A", blocked: true},
		{name: "a rule that is switched off", rules: []map[string]any{
			{"scope": "token", "scopeRef": "TAG-A", "kind": "energy_limit", "enabled": false, "params": map[string]any{"limit_kwh": 1}}},
			used: map[string]int64{"TAG-A": 6_000}, token: "TAG-A"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRulesFixture(t)
			for _, body := range c.rules {
				if body["scopeRef"] == "fleet" {
					body["scopeRef"] = f.fleet
				}
				f.create(callerOfA(), body)
			}
			for uid, wh := range c.used {
				// on the day of the clock, which an anchor day 2 puts in the next period
				f.ended(stationOfA, "of "+uid, uid, f.fleet, "2026-01-01T10:00:00Z", wh)
			}
			evaluator := &sessionrules.Evaluator{
				Rules: f.engine, Groups: f.engine, Tokens: f.engine, Tx: f.engine, Events: events.NopEmitter{}, Clock: f.clock,
				Config: sessionrules.Config{Enabled: true},
			}
			tok, err := f.engine.LookupTokenForOrg(f.ctx, orgA, c.token)
			require.NoError(t, err)
			decision, err := evaluator.CheckAuthorization(f.ctx, orgA, stationOfA, tok, sessionrules.StageAuthorize, nil)
			require.NoError(t, err)

			usage, _ := f.usageOf(callerOfA(), c.token, "")
			assert.Equal(t, c.blocked, usage.Blocked)
			assert.Equal(t, !decision.Allowed, usage.Blocked, "blocked exactly when the authorization is refused")
			if decision.Rule == nil {
				assert.Nil(t, usage.RuleId)
				return
			}
			require.NotNil(t, usage.RuleId)
			assert.Equal(t, decision.Rule.Id, *usage.RuleId)
			assert.Equal(t, decision.ConsumedWh, *usage.BudgetUsedWh)
			assert.Equal(t, decision.LimitWh, *usage.LimitWh)
			assert.Equal(t, decision.BudgetMode, string(*usage.BudgetMode))
			assert.True(t, decision.PeriodStart.Equal(usage.PeriodStart))
			assert.True(t, decision.PeriodEnd.Equal(usage.PeriodEnd))
		})
	}
}

func TestSessionRulePermissions(t *testing.T) {
	f := newRulesFixture(t)
	rule := f.create(callerOfA(), energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10}))
	reader := func() *tenancy.Principal { return withPerms(callerOfA(), tenancy.PermSessionRead) }
	writer := func() *tenancy.Principal { return withPerms(callerOfA(), tenancy.PermStationWrite) }

	writes := []struct{ method, target, body string }{
		{http.MethodPost, "/session-rules", jsonBody(t, energyRule("token", "TAG-B", map[string]any{"limit_kwh": 10}))},
		{http.MethodPut, "/session-rules/" + rule.Id, jsonBody(t, map[string]any{"scope": "token", "scopeRef": "TAG-A",
			"kind": "energy_limit", "version": 1, "params": map[string]any{"limit_kwh": 20}})},
		{http.MethodDelete, "/session-rules/" + rule.Id, ""},
	}
	reads := []struct{ method, target, body string }{
		{http.MethodGet, "/session-rules", ""},
		{http.MethodGet, "/session-rules/" + rule.Id, ""},
		{http.MethodGet, "/session-rule-events", ""},
		{http.MethodGet, "/token/TAG-A/usage", ""},
		{http.MethodGet, "/token-groups/" + f.fleet + "/usage", ""},
	}
	for _, req := range writes {
		rr := f.call(reader(), req.method, req.target, req.body)
		require.Equal(t, http.StatusForbidden, rr.Code, "%s %s: %s", req.method, req.target, rr.Body.String())
	}
	for _, req := range reads {
		rr := f.call(writer(), req.method, req.target, req.body)
		require.Equal(t, http.StatusForbidden, rr.Code, "%s %s: %s", req.method, req.target, rr.Body.String())
		rr = f.call(reader(), req.method, req.target, req.body)
		require.Equal(t, http.StatusOK, rr.Code, "%s %s: %s", req.method, req.target, rr.Body.String())
	}
	stored, err := f.engine.LookupSessionRule(f.ctx, rule.Id)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stored.Version, "the refused writes changed nothing")
	assert.Len(t, f.stored(), 1)

	for i, want := range []int{http.StatusCreated, http.StatusOK, http.StatusNoContent} {
		rr := f.call(writer(), writes[i].method, writes[i].target, writes[i].body)
		require.Equal(t, want, rr.Code, "%s %s: %s", writes[i].method, writes[i].target, rr.Body.String())
	}
}

// A suspended tenant keeps managing its session rules: they are its own rules for the
// sessions at its charge stations, and never block charging because of its status.
func TestSuspendedTenantManagesItsSessionRules(t *testing.T) {
	f := newRulesFixture(t)
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	rule := f.create(callerOfA(), energyRule("token", "TAG-A", map[string]any{"limit_kwh": 10}))
	rr := f.call(callerOfA(), http.MethodPut, "/session-rules/"+rule.Id, jsonBody(t, map[string]any{
		"scope": "token", "scopeRef": "TAG-A", "kind": "energy_limit", "version": 1, "params": map[string]any{"limit_kwh": 20},
	}))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = f.call(callerOfA(), http.MethodDelete, "/session-rules/"+rule.Id, "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())

	// while the writes of what else the tenant owns are refused
	rr = f.call(callerOfA(), http.MethodPost, "/token-groups", `{"name":"Another"}`)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
}

// noSessionRules is a storage engine that does not keep session rules.
type noSessionRules struct {
	*inmemory.Store
}

func (noSessionRules) CreateSessionRule(context.Context, *store.SessionRule) error {
	return store.ErrNotImplemented
}

func (noSessionRules) LookupSessionRule(context.Context, string) (*store.SessionRule, error) {
	return nil, store.ErrNotImplemented
}

func (noSessionRules) ListSessionRules(context.Context, []string, store.SessionRuleFilter) ([]*store.SessionRule, string, error) {
	return nil, "", store.ErrNotImplemented
}

func (noSessionRules) ListSessionRuleEvents(context.Context, []string, store.SessionRuleEventFilter) ([]*store.SessionRuleEvent, string, error) {
	return nil, "", store.ErrNotImplemented
}

func (noSessionRules) ApplicableSessionRules(context.Context, string, store.SessionRuleKind, store.SessionRuleRefs) ([]*store.SessionRule, error) {
	return nil, store.ErrNotImplemented
}

func (noSessionRules) TokenEnergyUsage(context.Context, string, string, time.Time, time.Time) (*store.EnergyUsage, error) {
	return nil, store.ErrNotImplemented
}

func (noSessionRules) TokenGroupEnergyUsage(context.Context, string, string, time.Time, time.Time) (*store.EnergyUsage, error) {
	return nil, store.ErrNotImplemented
}

func TestSessionRulesOfAStoreWithoutThem(t *testing.T) {
	f := newRulesFixture(t)
	f.router = newRouter(t, noSessionRules{f.engine}, f.clock, nil, f.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})

	for _, req := range []struct{ method, target, body string }{
		{http.MethodGet, "/session-rules", ""},
		{http.MethodPost, "/session-rules", jsonBody(t, energyRule("org", "", map[string]any{"limit_kwh": 10}))},
		{http.MethodGet, "/session-rules/" + unknownRuleId, ""},
		{http.MethodPut, "/session-rules/" + unknownRuleId, `{"scope":"org","kind":"energy_limit","version":1,"params":{"limit_kwh":1}}`},
		{http.MethodDelete, "/session-rules/" + unknownRuleId, ""},
		{http.MethodGet, "/session-rule-events", ""},
		{http.MethodGet, "/token/TAG-A/usage", ""},
		{http.MethodGet, "/token-groups/" + f.fleet + "/usage", ""},
	} {
		rr := f.call(callerOfA(), req.method, req.target, req.body)
		require.Equal(t, http.StatusNotImplemented, rr.Code, "%s %s: %s", req.method, req.target, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "does not keep session rules")
	}
}
