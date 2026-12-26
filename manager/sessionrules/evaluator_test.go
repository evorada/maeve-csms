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
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

const (
	testOrg      = "0193b2c4-0000-7000-8000-0000000000a1"
	otherOrg     = "0193b2c4-0000-7000-8000-0000000000b2"
	testStation  = "k7f2.CP001"
	otherStation = "k8a1.CP002" // a charge station of otherOrg
)

// testNow is in the period from 1 December 2026 to 1 January 2027 (anchor day 1, UTC).
var (
	testNow     = utc(2026, 12, 10, 12, 0)
	periodStart = utc(2026, 12, 1, 0, 0)
	periodEnd   = utc(2027, 1, 1, 0, 0)
)

func ptr[T any](v T) *T {
	return &v
}

// failingEnqueuer fails every command.
type failingEnqueuer struct{}

func (failingEnqueuer) Enqueue(context.Context, *store.Command) (*store.Command, error) {
	return nil, errors.New("the queue is down")
}

// failingRules is a store whose session rules cannot be read.
type failingRules struct {
	*inmemory.Store
	err error
}

func (f failingRules) ApplicableSessionRules(context.Context, string, store.SessionRuleKind, store.SessionRuleRefs) ([]*store.SessionRule, error) {
	return nil, f.err
}

type fixture struct {
	t         *testing.T
	ctx       context.Context
	store     *inmemory.Store
	events    *eventstest.Fixture
	evaluator *sessionrules.Evaluator
}

// newFixture returns an evaluator with an in-memory store, the command queue of the
// manager (without a dispatcher) and an outbox; testStation belongs to testOrg and
// otherStation to otherOrg.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clocktest.NewFakePassiveClock(testNow)
	mem := inmemory.NewStore(clk)
	require.NoError(t, mem.SetChargeStationAuth(ctx, testStation, &store.ChargeStationAuth{OrgId: testOrg}))
	require.NoError(t, mem.SetChargeStationAuth(ctx, otherStation, &store.ChargeStationAuth{OrgId: otherOrg}))
	evs := eventstest.New(mem, testOrg, clk)
	queue := &commands.Service{
		Store:          mem,
		Tx:             mem,
		Events:         events.NopEmitter{},
		RuntimeDetails: mem,
		SchemaFS:       schemas.OcppSchemas,
		Clock:          clk,
		Config:         commands.Config{DefaultTTL: 10 * time.Minute, MaxTTL: 168 * time.Hour},
	}
	return &fixture{
		t:      t,
		ctx:    ctx,
		store:  mem,
		events: evs,
		evaluator: &sessionrules.Evaluator{
			Rules:    mem,
			Groups:   mem,
			Tokens:   mem,
			Tx:       evs.Tx,
			Events:   evs.Events,
			Commands: queue,
			Clock:    clk,
			Config:   sessionrules.Config{Enabled: true, StopCommandTTL: time.Hour},
		},
	}
}

// token stores a valid token of the org.
func (f *fixture) token(orgId, uid string) *store.Token {
	f.t.Helper()
	require.NoError(f.t, f.store.SetToken(f.ctx, &store.Token{
		OrgId: orgId, CountryCode: "ES", PartyId: "ABC", Type: "RFID", Uid: uid, ContractId: "ES-ABC-" + uid,
		Issuer: "ABC", Valid: true, CacheMode: store.CacheModeAllowed,
	}))
	tok, err := f.store.LookupTokenForOrg(f.ctx, orgId, uid)
	require.NoError(f.t, err)
	require.NotNil(f.t, tok)
	return tok
}

// group creates a token group of testOrg with the tokens.
func (f *fixture) group(name string, uids ...string) string {
	f.t.Helper()
	g := &store.TokenGroup{OrgId: testOrg, Name: name}
	require.NoError(f.t, f.store.CreateTokenGroup(f.ctx, g))
	for _, uid := range uids {
		f.join(uid, g.Id)
	}
	return g.Id
}

func (f *fixture) join(uid, groupId string) {
	f.t.Helper()
	require.NoError(f.t, f.store.SetTokenGroup(f.ctx, testOrg, uid, &groupId))
}

// rule creates an enabled energy limit of testOrg.
func (f *fixture) rule(scope store.SessionRuleScope, scopeRef, params string) *store.SessionRule {
	f.t.Helper()
	rule := &store.SessionRule{
		OrgId: testOrg, Scope: scope, ScopeRef: scopeRef, Kind: store.SessionRuleKindEnergyLimit,
		Params: json.RawMessage(params), Enabled: true,
	}
	require.NoError(f.t, f.store.CreateSessionRule(f.ctx, rule))
	return rule
}

// ended stores a transaction of the token at the charge station that started at start
// and ended after delivering wh Wh, recorded under the token group (none for "").
func (f *fixture) ended(stationKey, transactionId, uid, groupId string, start time.Time, wh int64) {
	f.t.Helper()
	f.running(stationKey, transactionId, uid, groupId, start)
	require.NoError(f.t, f.store.UpdateTransactionDetails(f.ctx, stationKey, transactionId, &store.TransactionDetails{EnergyWh: &wh}))
	require.NoError(f.t, f.store.EndTransaction(f.ctx, stationKey, transactionId, uid, "ISO14443", nil, 1))
}

// running stores a transaction that runs.
func (f *fixture) running(stationKey, transactionId, uid, groupId string, start time.Time) {
	f.t.Helper()
	require.NoError(f.t, f.store.CreateTransaction(f.ctx, stationKey, transactionId, uid, "ISO14443", nil, 0, false))
	details := &store.TransactionDetails{StartedAt: &start}
	if groupId != "" {
		details.TokenGroupId = &groupId
	}
	require.NoError(f.t, f.store.UpdateTransactionDetails(f.ctx, stationKey, transactionId, details))
}

func (f *fixture) check(tok *store.Token, stage sessionrules.Stage) sessionrules.AuthDecision {
	f.t.Helper()
	decision, err := f.evaluator.CheckAuthorization(f.ctx, testOrg, testStation, tok, stage, ptr(2))
	require.NoError(f.t, err)
	return decision
}

func (f *fixture) ruleEvents() []*store.SessionRuleEvent {
	f.t.Helper()
	found, _, err := f.store.ListSessionRuleEvents(f.ctx, []string{testOrg, otherOrg}, store.SessionRuleEventFilter{Page: store.PageRequest{Limit: 100}})
	require.NoError(f.t, err)
	return found
}

func (f *fixture) commands() []*store.Command {
	f.t.Helper()
	found, _, err := f.store.ListCommands(f.ctx, store.CommandFilter{})
	require.NoError(f.t, err)
	return found
}

// session is the 1.6 session 17 of token at testStation, which started in the period.
func session(uid, groupId string) sessionrules.SessionRef {
	return sessionrules.SessionRef{
		OrgId:             testOrg,
		StationKey:        testStation,
		OcppVersion:       transport.OcppVersion16,
		TransactionId:     "0193b2c4-0000-7000-8000-0000000000a7",
		OcppTransactionId: "17",
		TokenUid:          uid,
		TokenGroupId:      groupId,
		ConnectorId:       ptr(1),
		StartedAt:         utc(2026, 12, 10, 11, 0),
	}
}

func details(t *testing.T, evt *store.SessionRuleEvent) map[string]any {
	t.Helper()
	var got map[string]any
	require.NoError(t, json.Unmarshal(evt.Details, &got))
	return got
}

func TestCheckAuthorizationWithoutARule(t *testing.T) {
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 50_000)
	// a rule of another token and one of another org
	f.rule(store.SessionRuleScopeToken, "TAG2", `{"limit_kwh": 1}`)
	require.NoError(t, f.store.CreateSessionRule(f.ctx, &store.SessionRule{OrgId: otherOrg, Scope: store.SessionRuleScopeOrg,
		Kind: store.SessionRuleKindEnergyLimit, Params: json.RawMessage(`{"limit_kwh": 1}`), Enabled: true}))

	decision := f.check(tok, sessionrules.StageAuthorize)
	assert.Equal(t, sessionrules.AuthDecision{Allowed: true}, decision)

	// an unknown token is for the caller
	decision, err := f.evaluator.CheckAuthorization(f.ctx, testOrg, testStation, nil, sessionrules.StageAuthorize, nil)
	require.NoError(t, err)
	assert.True(t, decision.Allowed)

	assert.Empty(t, f.ruleEvents())
	assert.Empty(t, f.events.Take(t))
}

func TestCheckAuthorizationBelowTheLimit(t *testing.T) {
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	rule := f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10}`)
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 6_000)
	f.ended(testStation, "t2", "TAG1", "", utc(2026, 12, 3, 8, 0), 3_999)

	decision := f.check(tok, sessionrules.StageAuthorize)
	assert.True(t, decision.Allowed)
	assert.Equal(t, rule.Id, decision.Rule.Id)
	assert.Equal(t, int64(9_999), decision.ConsumedWh)
	assert.Equal(t, int64(10_000), decision.LimitWh)
	assert.Equal(t, periodStart, decision.PeriodStart.UTC())
	assert.Equal(t, periodEnd, decision.PeriodEnd.UTC())
	assert.Equal(t, store.BudgetModePerToken, decision.BudgetMode)
	assert.False(t, decision.DryRun)
	assert.Empty(t, f.ruleEvents())
	assert.Empty(t, f.events.Take(t))
}

func TestCheckAuthorizationAtTheLimitIsRefusedOnce(t *testing.T) {
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	rule := f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10}`)
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 6_000)
	f.ended(testStation, "t2", "TAG1", "", utc(2026, 12, 3, 8, 0), 4_000)

	decision := f.check(tok, sessionrules.StageAuthorize)
	assert.False(t, decision.Allowed)
	assert.Equal(t, store.RejectStatusBlocked, decision.Status)
	assert.Equal(t, int64(10_000), decision.ConsumedWh)
	assert.Equal(t, int64(10_000), decision.LimitWh)
	assert.False(t, decision.DryRun)

	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	evt := recorded[0]
	assert.Equal(t, testOrg, evt.OrgId)
	assert.Equal(t, rule.Id, evt.RuleId)
	assert.Equal(t, store.SessionRuleKindEnergyLimit, evt.Kind)
	assert.Equal(t, store.SessionRuleStageReject, evt.Stage)
	assert.False(t, evt.DryRun)
	assert.Equal(t, "reject:TAG1:2026-12-01T00:00:00Z:live", evt.DedupeKey)
	assert.Equal(t, testStation, evt.StationKey)
	assert.Equal(t, ptr(2), evt.ConnectorId)
	assert.Nil(t, evt.TransactionId)
	assert.Equal(t, ptr("TAG1"), evt.TokenUid)
	assert.Nil(t, evt.CommandId)
	assert.Equal(t, testNow, evt.CreatedAt)
	assert.Equal(t, map[string]any{
		"stage": "authorize", "budget_mode": "per_token", "consumed_wh": 10_000.0, "limit_wh": 10_000.0,
		"period_start": "2026-12-01T00:00:00Z", "period_end": "2027-01-01T00:00:00Z",
	}, details(t, evt))

	published := f.events.Take(t)
	require.Len(t, published, 1)
	ev := published[0]
	assert.Equal(t, "session.rule_triggered", ev.Type)
	assert.Equal(t, testOrg, ev.OrgId)
	assert.Equal(t, "urn:cpms:"+testOrg+":session_rule/"+rule.Id, ev.Subject)
	assert.Equal(t, "station:"+testStation, ev.Actor)
	assert.Equal(t, testNow, ev.Time)
	assert.Equal(t, events.SessionRuleTriggeredData{
		RuleId: rule.Id, OrgId: testOrg, Kind: "energy_limit", Stage: "reject", DryRun: false,
		StationKey: testStation, StationId: "CP001", ConnectorId: ptr(2), TokenUid: ptr("TAG1"),
		ConsumedWh: ptr(int64(10_000)), LimitWh: ptr(int64(10_000)), PeriodStart: &periodStart, PeriodEnd: &periodEnd,
		BudgetMode: ptr("per_token"), OccurredAt: testNow,
	}, eventstest.Data[events.SessionRuleTriggeredData](t, ev))

	// the next attempt is refused too, but was recorded already
	decision = f.check(tok, sessionrules.StageStartTransaction)
	assert.False(t, decision.Allowed)
	assert.Equal(t, store.RejectStatusBlocked, decision.Status)
	assert.Len(t, f.ruleEvents(), 1)
	assert.Empty(t, f.events.Take(t))
	assert.Empty(t, f.commands(), "a refusal sends no command")

	// in the next period the token starts again
	f.evaluator.Clock = clocktest.NewFakePassiveClock(utc(2027, 1, 1, 0, 0))
	assert.True(t, f.check(tok, sessionrules.StageAuthorize).Allowed)
}

func TestCheckAuthorizationWithTheRejectStatusInvalid(t *testing.T) {
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	f.rule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 5, "reject_status": "Invalid"}`)
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 5_000)

	decision := f.check(tok, sessionrules.StageAuthorize)
	assert.False(t, decision.Allowed)
	assert.Equal(t, store.RejectStatusInvalid, decision.Status)
}

func TestCheckAuthorizationInDryRun(t *testing.T) {
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	rule := f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10, "dry_run": true}`)
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 12_000)

	decision := f.check(tok, sessionrules.StageAuthorize)
	assert.True(t, decision.Allowed, "a rule in dry run refuses nothing")
	assert.True(t, decision.DryRun)
	assert.Empty(t, decision.Status)
	assert.Equal(t, int64(12_000), decision.ConsumedWh)

	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.True(t, recorded[0].DryRun)
	assert.Equal(t, "reject:TAG1:2026-12-01T00:00:00Z:dry", recorded[0].DedupeKey)
	published := f.events.Take(t)
	require.Len(t, published, 1)
	assert.True(t, eventstest.Data[events.SessionRuleTriggeredData](t, published[0]).DryRun)
	assert.Empty(t, f.commands())

	// a rule that is switched to enforcement refuses, and records that once more
	rule.Params = json.RawMessage(`{"limit_kwh": 10}`)
	require.NoError(t, f.store.UpdateSessionRule(f.ctx, rule))
	decision = f.check(tok, sessionrules.StageAuthorize)
	assert.False(t, decision.Allowed)
	assert.False(t, decision.DryRun)
	recorded = f.ruleEvents()
	require.Len(t, recorded, 2)
	assert.Equal(t, "reject:TAG1:2026-12-01T00:00:00Z:live", recorded[0].DedupeKey)
	assert.False(t, recorded[0].DryRun)
	assert.Len(t, f.events.Take(t), 1)
}

func TestCheckAuthorizationCountsTheEndedSessionsOfThePeriod(t *testing.T) {
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10}`)
	f.ended(testStation, "in-period", "TAG1", "", utc(2026, 12, 1, 0, 0), 5_000)
	f.ended(testStation, "period-before", "TAG1", "", utc(2026, 11, 30, 23, 59), 8_000)
	f.running(testStation, "running", "TAG1", "", utc(2026, 12, 9, 8, 0))
	f.ended(testStation, "other-token", "TAG2", "", utc(2026, 12, 2, 8, 0), 9_000)
	// a session of the UID in another org: not a session of the token of this org
	f.ended(otherStation, "other-org", "TAG1", "", utc(2026, 12, 2, 8, 0), 9_000)

	decision := f.check(tok, sessionrules.StageAuthorize)
	assert.True(t, decision.Allowed)
	assert.Equal(t, int64(5_000), decision.ConsumedWh)
}

// The setting of the shared budget tests: tokens A and B in the group G, which has a
// limit of 10 kWh, and C outside it.
func sharedBudget(t *testing.T, budgetMode string) (f *fixture, group string, rule *store.SessionRule, a, b, c *store.Token) {
	f = newFixture(t)
	a, b, c = f.token(testOrg, "TAG-A"), f.token(testOrg, "TAG-B"), f.token(testOrg, "TAG-C")
	group = f.group("fleet", "TAG-A", "TAG-B")
	rule = f.rule(store.SessionRuleScopeTokenGroup, group, `{"limit_kwh": 10, "budget_mode": "`+budgetMode+`"}`)
	f.ended(testStation, "a1", "TAG-A", group, utc(2026, 12, 2, 8, 0), 6_000)
	f.ended(testStation, "b1", "TAG-B", group, utc(2026, 12, 3, 8, 0), 4_000)
	f.ended(testStation, "c1", "TAG-C", "", utc(2026, 12, 3, 8, 0), 20_000)
	return f, group, rule, a, b, c
}

func TestCheckAuthorizationWithASharedBudget(t *testing.T) {
	f, group, rule, a, b, c := sharedBudget(t, store.BudgetModeShared)

	for _, tok := range []*store.Token{a, b} {
		decision := f.check(tok, sessionrules.StageAuthorize)
		assert.False(t, decision.Allowed, tok.Uid)
		assert.Equal(t, store.RejectStatusBlocked, decision.Status, tok.Uid)
		assert.Equal(t, int64(10_000), decision.ConsumedWh, "the energy of the group: %s", tok.Uid)
		assert.Equal(t, store.BudgetModeShared, decision.BudgetMode)
	}
	decision := f.check(c, sessionrules.StageAuthorize)
	assert.Equal(t, sessionrules.AuthDecision{Allowed: true}, decision, "a token outside the group has no limit")

	recorded := f.ruleEvents()
	require.Len(t, recorded, 2, "one refusal for each token")
	assert.Equal(t, []string{"reject:TAG-B:2026-12-01T00:00:00Z:live", "reject:TAG-A:2026-12-01T00:00:00Z:live"},
		[]string{recorded[0].DedupeKey, recorded[1].DedupeKey})
	assert.Equal(t, "shared", details(t, recorded[0])["budget_mode"])
	assert.Equal(t, group, details(t, recorded[0])["token_group_id"])
	published := f.events.Take(t)
	require.Len(t, published, 2)
	data := eventstest.Data[events.SessionRuleTriggeredData](t, published[0])
	assert.Equal(t, rule.Id, data.RuleId)
	assert.Equal(t, ptr("shared"), data.BudgetMode)
	assert.Equal(t, &group, data.TokenGroupId)
	assert.Equal(t, ptr("TAG-A"), data.TokenUid)
}

func TestCheckAuthorizationWithABudgetPerTokenOfAGroup(t *testing.T) {
	f, _, _, a, b, _ := sharedBudget(t, store.BudgetModePerToken)

	decisionA := f.check(a, sessionrules.StageAuthorize)
	assert.True(t, decisionA.Allowed)
	assert.Equal(t, int64(6_000), decisionA.ConsumedWh)
	decisionB := f.check(b, sessionrules.StageAuthorize)
	assert.True(t, decisionB.Allowed)
	assert.Equal(t, int64(4_000), decisionB.ConsumedWh)
	assert.Empty(t, f.ruleEvents())
}

func TestCheckAuthorizationOfATokenThatMovedToAnotherGroup(t *testing.T) {
	f := newFixture(t)
	a := f.token(testOrg, "TAG-A")
	f.token(testOrg, "TAG-D")
	g1 := f.group("g1", "TAG-A")
	g2 := f.group("g2", "TAG-D")
	f.rule(store.SessionRuleScopeTokenGroup, g1, `{"limit_kwh": 7, "budget_mode": "shared"}`)
	f.rule(store.SessionRuleScopeTokenGroup, g2, `{"limit_kwh": 10, "budget_mode": "shared"}`)
	f.ended(testStation, "a1", "TAG-A", g1, utc(2026, 12, 2, 8, 0), 6_000)
	f.ended(testStation, "d1", "TAG-D", g2, utc(2026, 12, 2, 8, 0), 2_000)

	f.join("TAG-A", g2)
	decision := f.check(a, sessionrules.StageAuthorize)
	assert.True(t, decision.Allowed)
	assert.Equal(t, int64(2_000), decision.ConsumedWh, "A's sessions stay with the group that they started in")
	usage, err := f.store.TokenGroupEnergyUsage(f.ctx, testOrg, g1, periodStart, periodEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(6_000), usage.EnergyWh)

	// a session that A started while it was in g1 is held to the budget of g1
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("TAG-A", g1), 1_500))
	found := f.commands()
	require.Len(t, found, 1, "6 kWh of g1 and 1.5 kWh of the session are over the 7 kWh of g1")
	assert.JSONEq(t, `{"transactionId": 17}`, string(found[0].Payload))
}

func TestOnSessionEnergyStopsASessionThatCrossesTheLimit(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG1")
	rule := f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10}`)
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 8_000)
	s := session("TAG1", "")

	// below the limit: nothing
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 1_999))
	assert.Empty(t, f.ruleEvents())
	assert.Empty(t, f.commands())
	assert.Empty(t, f.events.Take(t))

	// at the limit: one stop
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 2_000))
	found := f.commands()
	require.Len(t, found, 1)
	cmd := found[0]
	assert.Equal(t, testOrg, cmd.OrgId)
	assert.Equal(t, testStation, cmd.StationKey)
	assert.Equal(t, "ocpp1.6", cmd.OcppVersion)
	assert.Equal(t, "RemoteStopTransaction", cmd.Action)
	assert.JSONEq(t, `{"transactionId": 17}`, string(cmd.Payload))
	require.NotNil(t, cmd.Actor)
	assert.Equal(t, "svc:session-rules", *cmd.Actor)
	assert.Equal(t, testNow.Add(time.Hour), cmd.ExpiresAt, "Config.StopCommandTTL")
	assert.Equal(t, store.CommandStatusQueued, cmd.Status)

	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	evt := recorded[0]
	assert.Equal(t, rule.Id, evt.RuleId)
	assert.Equal(t, store.SessionRuleStageStop, evt.Stage)
	assert.Equal(t, "stop:"+testStation+":0193b2c4-0000-7000-8000-0000000000a7:live", evt.DedupeKey)
	assert.Equal(t, ptr("0193b2c4-0000-7000-8000-0000000000a7"), evt.TransactionId)
	assert.Equal(t, ptr("TAG1"), evt.TokenUid)
	assert.Equal(t, ptr(1), evt.ConnectorId)
	assert.Equal(t, &cmd.Id, evt.CommandId, "the event records the command")
	assert.Equal(t, map[string]any{
		"budget_mode": "per_token", "consumed_wh": 10_000.0, "limit_wh": 10_000.0,
		"period_start": "2026-12-01T00:00:00Z", "period_end": "2027-01-01T00:00:00Z",
	}, details(t, evt))

	published := f.events.Take(t)
	require.Len(t, published, 1)
	assert.Equal(t, events.SessionRuleTriggeredData{
		RuleId: rule.Id, OrgId: testOrg, Kind: "energy_limit", Stage: "stop", StationKey: testStation, StationId: "CP001",
		ConnectorId: ptr(1), TransactionId: ptr("0193b2c4-0000-7000-8000-0000000000a7"), TokenUid: ptr("TAG1"),
		ConsumedWh: ptr(int64(10_000)), LimitWh: ptr(int64(10_000)), PeriodStart: &periodStart, PeriodEnd: &periodEnd,
		BudgetMode: ptr("per_token"), OccurredAt: testNow,
	}, eventstest.Data[events.SessionRuleTriggeredData](t, published[0]))

	// the next meter values of the session send nothing
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 2_500))
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 3_000))
	assert.Len(t, f.commands(), 1)
	assert.Len(t, f.ruleEvents(), 1)
	assert.Empty(t, f.events.Take(t))
}

func TestOnSessionEnergyWithASharedBudget(t *testing.T) {
	f, group, _, _, _, _ := sharedBudget(t, store.BudgetModeShared)
	// the group is at 9.5 kWh: 5.5 kWh of A and 4 kWh of B
	require.NoError(t, f.store.UpdateTransactionDetails(f.ctx, testStation, "a1", &store.TransactionDetails{EnergyWh: ptr(int64(5_500))}))

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("TAG-B", group), 1_000))
	found := f.commands()
	require.Len(t, found, 1, "9.5 kWh of the group and 1 kWh of B's session")
	assert.JSONEq(t, `{"transactionId": 17}`, string(found[0].Payload))
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, group, details(t, recorded[0])["token_group_id"])
	assert.Equal(t, 10_500.0, details(t, recorded[0])["consumed_wh"])

	// a session recorded under no group is not held to the budget of the group
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, sessionWithId(session("TAG-B", ""), "18"), 1_000))
	assert.Len(t, f.commands(), 1)
}

func TestOnSessionEnergyWithABudgetPerTokenOfAGroup(t *testing.T) {
	f, group, _, _, _, _ := sharedBudget(t, store.BudgetModePerToken)
	require.NoError(t, f.store.UpdateTransactionDetails(f.ctx, testStation, "a1", &store.TransactionDetails{EnergyWh: ptr(int64(5_500))}))

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("TAG-B", group), 1_000))
	assert.Empty(t, f.commands(), "B used 4 kWh and its session 1 kWh")
	assert.Empty(t, f.ruleEvents())
}

func TestOnSessionEnergyCountsThePeriodInWhichTheSessionStarted(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG1")
	f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10}`)
	f.ended(testStation, "november", "TAG1", "", utc(2026, 11, 20, 8, 0), 8_000)
	f.ended(testStation, "december", "TAG1", "", utc(2026, 12, 2, 8, 0), 1_000)

	s := session("TAG1", "")
	s.StartedAt = utc(2026, 11, 30, 23, 0)
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 2_500))
	require.Len(t, f.commands(), 1, "8 kWh of November and 2.5 kWh of the session that started in November")
	assert.Equal(t, "2026-11-01T00:00:00Z", details(t, f.ruleEvents()[0])["period_start"])
}

func TestOnSessionEnergyDoesNotStop(t *testing.T) {
	for name, params := range map[string]string{
		"a rule that does not stop running sessions": `{"limit_kwh": 10, "stop_running": false}`,
		"an exempt token": `{"limit_kwh": 10, "exempt": true}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.token(testOrg, "TAG1")
			f.rule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 1}`)
			f.rule(store.SessionRuleScopeToken, "TAG1", params)
			f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 20_000)

			require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("TAG1", ""), 5_000))
			assert.Empty(t, f.commands())
			assert.Empty(t, f.ruleEvents())
			assert.Empty(t, f.events.Take(t))
		})
	}

	t.Run("a session without a token or an org", func(t *testing.T) {
		f := newFixture(t)
		f.rule(store.SessionRuleScopeOrg, "", `{"limit_kwh": 1}`)
		require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("", ""), 5_000))
		noOrg := session("TAG1", "")
		noOrg.OrgId = ""
		require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, noOrg, 5_000))
		assert.Empty(t, f.commands())
		assert.Empty(t, f.ruleEvents())
	})
}

func TestOnSessionEnergyInDryRun(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG1")
	rule := f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10, "dry_run": true}`)
	s := session("TAG1", "")

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 10_000))
	assert.Empty(t, f.commands(), "a rule in dry run stops nothing")
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.True(t, recorded[0].DryRun)
	assert.Equal(t, "stop:"+testStation+":0193b2c4-0000-7000-8000-0000000000a7:dry", recorded[0].DedupeKey)
	assert.Nil(t, recorded[0].CommandId)
	published := f.events.Take(t)
	require.Len(t, published, 1)
	assert.True(t, eventstest.Data[events.SessionRuleTriggeredData](t, published[0]).DryRun)

	// switched to enforcement, the session is stopped once
	rule.Params = json.RawMessage(`{"limit_kwh": 10}`)
	require.NoError(t, f.store.UpdateSessionRule(f.ctx, rule))
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 10_100))
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 10_200))
	assert.Len(t, f.commands(), 1)
	assert.Len(t, f.ruleEvents(), 2)
}

// A session stays with its org: when its charge station moved to another org, the rules
// of the org of the session still apply to it, and the stop is a command of that org.
func TestOnSessionEnergyOfASessionWhoseStationMovedToAnotherOrg(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG1")
	f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 1}`)
	s := session("TAG1", "")
	s.StationKey = otherStation

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 1_000))
	found := f.commands()
	require.Len(t, found, 1)
	assert.Equal(t, testOrg, found[0].OrgId)
	assert.Equal(t, otherStation, found[0].StationKey)
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, testOrg, recorded[0].OrgId)
	published := f.events.Take(t)
	require.Len(t, published, 1)
	assert.Equal(t, testOrg, published[0].OrgId)
}

// An OCPP 2.0.1 session over its energy limit is stopped with a RequestStopTransaction
// of the id that the charge station gave the transaction.
func TestOnSessionEnergyStopsAnOcpp201Session(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG1")
	f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 1}`)
	s := session("TAG1", "")
	s.OcppVersion, s.TransactionId, s.OcppTransactionId = transport.OcppVersion201, "tx-201", "tx-201"

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 999))
	assert.Empty(t, f.commands(), "below the limit")

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 1_000))
	found := f.commands()
	require.Len(t, found, 1)
	assert.Equal(t, "RequestStopTransaction", found[0].Action)
	assert.Equal(t, "ocpp2.0.1", found[0].OcppVersion)
	assert.JSONEq(t, `{"transactionId":"tx-201"}`, string(found[0].Payload))
	assert.Equal(t, testOrg, found[0].OrgId)
	assert.Equal(t, testStation, found[0].StationKey)
	require.NotNil(t, found[0].Actor)
	assert.Equal(t, sessionrules.Actor, *found[0].Actor)
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, &found[0].Id, recorded[0].CommandId)

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 1_100))
	assert.Len(t, f.commands(), 1, "stopped once")

	// the ids of 2.0.1 transactions are unique per station only
	other := s
	other.StationKey = "k7f2.CP002"
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, other, 1_000))
	found = f.commands()
	require.Len(t, found, 2, "a session with the same id at another station is stopped too")
	assert.ElementsMatch(t, []string{testStation, other.StationKey}, []string{found[0].StationKey, found[1].StationKey})
}

func TestOnSessionEnergyOfASessionThatCannotBeStopped(t *testing.T) {
	t.Run("a session of another OCPP version is recorded, not stopped", func(t *testing.T) {
		f := newFixture(t)
		f.token(testOrg, "TAG1")
		f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 1}`)
		s := session("TAG1", "")
		s.OcppVersion, s.OcppTransactionId = "ocpp2.1", "tx-21"

		err := f.evaluator.OnSessionEnergy(f.ctx, s, 1_000)
		assert.ErrorContains(t, err, "cannot be stopped")
		assert.Empty(t, f.commands())
		recorded := f.ruleEvents()
		require.Len(t, recorded, 1)
		assert.Nil(t, recorded[0].CommandId)
	})

	t.Run("an OCPP 2.0.1 session without a transaction id is recorded, not stopped", func(t *testing.T) {
		f := newFixture(t)
		f.token(testOrg, "TAG1")
		f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 1}`)
		s := session("TAG1", "")
		s.OcppVersion, s.OcppTransactionId = transport.OcppVersion201, ""

		err := f.evaluator.OnSessionEnergy(f.ctx, s, 1_000)
		assert.ErrorContains(t, err, "cannot be stopped")
		assert.Empty(t, f.commands())
		require.Len(t, f.ruleEvents(), 1)
	})

	t.Run("a stop that cannot be queued is not sent again", func(t *testing.T) {
		f := newFixture(t)
		f.evaluator.Commands = failingEnqueuer{}
		f.token(testOrg, "TAG1")
		f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 1}`)
		s := session("TAG1", "")

		err := f.evaluator.OnSessionEnergy(f.ctx, s, 1_000)
		assert.ErrorContains(t, err, "the queue is down")
		require.Len(t, f.ruleEvents(), 1)
		assert.Nil(t, f.ruleEvents()[0].CommandId)
		assert.Len(t, f.events.Take(t), 1)

		// the trigger is recorded: the next meter value does not try again
		require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, s, 1_100))
	})
}

func TestCheckAuthorizationWhenTheRulesCannotBeRead(t *testing.T) {
	for name, tc := range map[string]struct {
		failClosed bool
		want       sessionrules.AuthDecision
	}{
		"fail open":   {false, sessionrules.AuthDecision{Allowed: true}},
		"fail closed": {true, sessionrules.AuthDecision{Allowed: false, Status: store.RejectStatusInvalid}},
	} {
		f := newFixture(t)
		tok := f.token(testOrg, "TAG1")
		f.evaluator.Rules = failingRules{Store: f.store, err: errors.New("the database is down")}
		f.evaluator.Config.FailClosed = tc.failClosed

		decision, err := f.evaluator.CheckAuthorization(f.ctx, testOrg, testStation, tok, sessionrules.StageAuthorize, nil)
		assert.ErrorContains(t, err, "the database is down", name)
		assert.Equal(t, tc.want, decision, name)
	}

	// a store without session rules has none
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	f.evaluator.Rules = failingRules{Store: f.store, err: store.ErrNotImplemented}
	f.evaluator.Config.FailClosed = true
	decision, err := f.evaluator.CheckAuthorization(f.ctx, testOrg, testStation, tok, sessionrules.StageAuthorize, nil)
	require.NoError(t, err)
	assert.Equal(t, sessionrules.AuthDecision{Allowed: true}, decision)
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("TAG1", ""), 1_000))
}

func TestCheckAuthorizationRefusesWhenTheRefusalCannotBeRecorded(t *testing.T) {
	f := newFixture(t)
	tok := f.token(testOrg, "TAG1")
	f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 1}`)
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 1_000)
	f.events.Events.Err = errors.New("the outbox is full")

	decision, err := f.evaluator.CheckAuthorization(f.ctx, testOrg, testStation, tok, sessionrules.StageAuthorize, nil)
	require.NoError(t, err, "the rules were evaluated")
	assert.False(t, decision.Allowed)
	assert.Equal(t, store.RejectStatusBlocked, decision.Status)
	f.events.Events.Err = nil
	assert.Empty(t, f.events.Take(t))
}

func TestRecordTokenGroup(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG-A")
	f.token(testOrg, "TAG-B")
	group := f.group("fleet", "TAG-A")
	prefixes := &store.TokenGroup{OrgId: testOrg, Name: "prefixes", PrefixMatch: true}
	require.NoError(t, f.store.CreateTokenGroup(f.ctx, prefixes))
	f.token(testOrg, "04A1")
	f.join("04A1", prefixes.Id)
	for _, id := range []string{"a", "b", "p", "none"} {
		f.running(testStation, id, "", "", testNow)
	}

	for transactionId, tc := range map[string]struct{ uid, want string }{
		"a":    {"TAG-A", group},
		"b":    {"TAG-B", ""},
		"p":    {"04A1B2C3", prefixes.Id},
		"none": {"", ""},
	} {
		got, err := sessionrules.RecordTokenGroup(f.ctx, f.store, f.store, testOrg, testStation, transactionId, tc.uid)
		require.NoError(t, err, transactionId)
		assert.Equal(t, tc.want, got, transactionId)
		stored, err := f.store.FindTransactionSummary(f.ctx, testStation, transactionId)
		require.NoError(t, err)
		if tc.want == "" {
			assert.Nil(t, stored.TokenGroupId, transactionId)
		} else {
			assert.Equal(t, &tc.want, stored.TokenGroupId, transactionId)
		}
	}

	// the group of another org is not looked up
	got, err := sessionrules.RecordTokenGroup(f.ctx, f.store, f.store, otherOrg, testStation, "b", "TAG-A")
	require.NoError(t, err)
	assert.Empty(t, got)
	// a store without token groups has none
	got, err = sessionrules.TokenGroupOf(f.ctx, failingGroups{err: store.ErrNotImplemented}, testOrg, "TAG-A")
	require.NoError(t, err)
	assert.Empty(t, got)
	_, err = sessionrules.TokenGroupOf(f.ctx, failingGroups{err: errors.New("the database is down")}, testOrg, "TAG-A")
	assert.ErrorContains(t, err, "the database is down")
}

type failingGroups struct {
	err error
}

func (f failingGroups) FindTokenGroupForUid(context.Context, string, string) (*store.TokenGroup, error) {
	return nil, f.err
}

func sessionWithId(s sessionrules.SessionRef, ocppTransactionId string) sessionrules.SessionRef {
	s.OcppTransactionId = ocppTransactionId
	s.TransactionId = "0193b2c4-0000-7000-8000-0000000000" + ocppTransactionId
	return s
}

type failingTokens struct{}

func (failingTokens) LookupTokenForOrg(context.Context, string, string) (*store.Token, error) {
	return nil, errors.New("the token store is down")
}

func TestCheckRemoteStart(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "TAG1")
	rule := f.rule(store.SessionRuleScopeToken, "TAG1", `{"limit_kwh": 10}`)
	f.ended(testStation, "t1", "TAG1", "", utc(2026, 12, 2, 8, 0), 9_000)

	decision, err := f.evaluator.CheckRemoteStart(f.ctx, testOrg, testStation, "TAG1", ptr(1))
	require.NoError(t, err)
	assert.True(t, decision.Allowed, "below the limit")

	f.ended(testStation, "t2", "TAG1", "", utc(2026, 12, 3, 8, 0), 1_000)
	decision, err = f.evaluator.CheckRemoteStart(f.ctx, testOrg, testStation, "TAG1", ptr(1))
	require.NoError(t, err)
	assert.False(t, decision.Allowed)
	assert.Equal(t, store.RejectStatusBlocked, decision.Status)
	require.NotNil(t, decision.Rule)
	assert.Equal(t, rule.Id, decision.Rule.Id)
	assert.Equal(t, "energy limit reached (10000 of 10000 Wh in the period from 2026-12-01T00:00:00Z to 2027-01-01T00:00:00Z)",
		decision.Refusal())

	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, store.SessionRuleStageReject, recorded[0].Stage)
	assert.Equal(t, "remote_start", details(t, recorded[0])["stage"])
	assert.Equal(t, ptr(1), recorded[0].ConnectorId)
	assert.Len(t, f.events.Take(t), 1)

	// a token that the org does not have is left to the charge station
	decision, err = f.evaluator.CheckRemoteStart(f.ctx, testOrg, testStation, "UNKNOWN", nil)
	require.NoError(t, err)
	assert.True(t, decision.Allowed)
	// so is the same uid in another org
	decision, err = f.evaluator.CheckRemoteStart(f.ctx, otherOrg, otherStation, "TAG1", nil)
	require.NoError(t, err)
	assert.True(t, decision.Allowed)
	assert.Len(t, f.ruleEvents(), 1)
}

func TestCheckRemoteStartWhenTheTokenCannotBeRead(t *testing.T) {
	f := newFixture(t)
	f.evaluator.Tokens = failingTokens{}

	decision, err := f.evaluator.CheckRemoteStart(f.ctx, testOrg, testStation, "TAG1", nil)
	require.Error(t, err)
	assert.True(t, decision.Allowed, "fails open by default")

	f.evaluator.Config.FailClosed = true
	decision, err = f.evaluator.CheckRemoteStart(f.ctx, testOrg, testStation, "TAG1", nil)
	require.Error(t, err)
	assert.False(t, decision.Allowed)
	assert.Equal(t, store.RejectStatusInvalid, decision.Status)
	assert.Equal(t, "the session rules could not be evaluated", decision.Refusal())
	assert.Empty(t, f.ruleEvents())
}

// roamingTokens are the uids of the tokens of the eMSPs.
type roamingTokens map[string]bool

func (r roamingTokens) FindRoamingToken(_ context.Context, q store.RoamingTokenQuery) *store.RoamingToken {
	if !r[q.Uid] {
		return nil
	}
	return &store.RoamingToken{Uid: q.Uid}
}

func TestNoEnergyLimitStopsTheSessionOfAnEmsp(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "04A1")
	group := &store.TokenGroup{OrgId: testOrg, Name: "prefixes", PrefixMatch: true}
	require.NoError(t, f.store.CreateTokenGroup(f.ctx, group))
	f.join("04A1", group.Id)
	f.rule(store.SessionRuleScopeTokenGroup, group.Id, `{"limit_kwh": 10}`)
	f.evaluator.Roaming = roamingTokens{"04A1B2C3": true}

	// a session that was recorded in the group before its eMSP sent the token
	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("04A1B2C3", group.Id), 20_000))
	assert.Empty(t, f.commands())
	assert.Empty(t, f.ruleEvents())

	require.NoError(t, f.evaluator.OnSessionEnergy(f.ctx, session("04A1FFFF", group.Id), 20_000))
	assert.Len(t, f.commands(), 1, "a session of the org is stopped as before")
}

func TestATokenOfAnEmspIsInNoTokenGroup(t *testing.T) {
	f := newFixture(t)
	f.token(testOrg, "04A1")
	group := &store.TokenGroup{OrgId: testOrg, Name: "prefixes", PrefixMatch: true}
	require.NoError(t, f.store.CreateTokenGroup(f.ctx, group))
	f.join("04A1", group.Id)
	groups := sessionrules.LocalTokenGroups(f.store, roamingTokens{"04A1B2C3": true}, testStation, "a")

	for uid, want := range map[string]string{"04A1B2C3": "", "04A1FFFF": group.Id} {
		got, err := sessionrules.TokenGroupOf(f.ctx, groups, testOrg, uid)
		require.NoError(t, err)
		assert.Equal(t, want, got, uid)
	}
}
