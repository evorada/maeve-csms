// SPDX-License-Identifier: Apache-2.0

package ocpp16_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

const (
	rulesOrg      = "0193b2c4-0000-7000-8000-0000000000a1"
	rulesOtherOrg = "0193b2c4-0000-7000-8000-0000000000b2"
	rulesStation  = "k7f2.CP001"
	rulesIdTag    = "TAG1"
	// rulesNow is in the period from 1 December 2026 to 1 January 2027
	rulesNow = "2026-12-10T12:00:00Z"
)

// rulesFixture is an OCPP 1.6 charge station of rulesOrg with the handlers that apply the
// session rules of a real evaluator, on an in-memory store with an outbox and the
// command queue (without a dispatcher). The org has the token rulesIdTag, in the token
// group fleet.
type rulesFixture struct {
	t           *testing.T
	ctx         context.Context
	clock       *clockTest.FakePassiveClock
	engine      *inmemory.Store
	events      *eventstest.Fixture
	evaluator   *sessionrules.Evaluator
	authorize   handlers.AuthorizeHandler
	start       handlers.StartTransactionHandler
	meterValues handlers.MeterValuesHandler
	fleet       string
}

func newRulesFixture(t *testing.T) *rulesFixture {
	t.Helper()
	ctx := context.Background()
	clk := clockAt(t, rulesNow)
	engine := inmemory.NewStore(clk)
	require.NoError(t, engine.SetChargeStationAuth(ctx, rulesStation, &store.ChargeStationAuth{OrgId: rulesOrg}))
	tok := rfidToken(rulesIdTag)
	tok.OrgId = rulesOrg
	require.NoError(t, engine.SetToken(ctx, tok))
	fleet := &store.TokenGroup{OrgId: rulesOrg, Name: "Fleet"}
	require.NoError(t, engine.CreateTokenGroup(ctx, fleet))
	require.NoError(t, engine.SetTokenGroup(ctx, rulesOrg, rulesIdTag, &fleet.Id))

	evs := eventstest.New(engine, rulesOrg, clk)
	queue := &commands.Service{
		Store:          engine,
		Tx:             engine,
		Events:         events.NopEmitter{},
		RuntimeDetails: engine,
		SchemaFS:       schemas.OcppSchemas,
		Clock:          clk,
		Config:         commands.Config{DefaultTTL: 10 * time.Minute, MaxTTL: 168 * time.Hour},
	}
	evaluator := &sessionrules.Evaluator{
		Rules: engine, Groups: engine, Tokens: engine, Tx: evs.Tx, Events: evs.Events, Commands: queue, Clock: clk,
		Config: sessionrules.Config{Enabled: true, StopCommandTTL: time.Hour},
	}
	orgs := &tenancy.Resolver{Stations: engine}
	return &rulesFixture{
		t: t, ctx: ctx, clock: clk, engine: engine, events: evs, evaluator: evaluator, fleet: fleet.Id,
		authorize: handlers.AuthorizeHandler{
			TokenStore: engine, RegistryStore: engine, OrgResolver: orgs, Clock: clk, SessionRules: evaluator,
		},
		start: handlers.StartTransactionHandler{
			Clock: clk, TokenStore: engine, RegistryStore: engine, OrgResolver: orgs, TransactionStore: engine,
			ReservationStore: engine, Tx: evs.Tx, Events: evs.Events, SessionRules: evaluator, TokenGroups: engine,
		},
		meterValues: handlers.MeterValuesHandler{
			TransactionStore: engine, MeterValuesStore: engine, Tx: evs.Tx, Events: evs.Events,
			SessionRules: evaluator, OrgResolver: orgs,
		},
	}
}

// rule creates an enabled energy limit of rulesOrg for rulesIdTag.
func (f *rulesFixture) rule(params string) *store.SessionRule {
	f.t.Helper()
	rule := &store.SessionRule{
		OrgId: rulesOrg, Scope: store.SessionRuleScopeToken, ScopeRef: rulesIdTag, Kind: store.SessionRuleKindEnergyLimit,
		Params: json.RawMessage(params), Enabled: true,
	}
	require.NoError(f.t, f.engine.CreateSessionRule(f.ctx, rule))
	return rule
}

// ended stores a transaction of rulesIdTag at the charge station that started this
// month and ended after delivering wh Wh.
func (f *rulesFixture) ended(transactionId string, wh int64) {
	f.t.Helper()
	require.NoError(f.t, f.engine.CreateTransaction(f.ctx, rulesStation, transactionId, rulesIdTag, "ISO14443", nil, 0, false))
	startedAt := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	require.NoError(f.t, f.engine.UpdateTransactionDetails(f.ctx, rulesStation, transactionId,
		&store.TransactionDetails{StartedAt: &startedAt, EnergyWh: &wh}))
	require.NoError(f.t, f.engine.EndTransaction(f.ctx, rulesStation, transactionId, rulesIdTag, "ISO14443", nil, 1))
}

func (f *rulesFixture) authorizeStatus(idTag string) types.AuthorizeResponseJsonIdTagInfo {
	f.t.Helper()
	resp, err := f.authorize.HandleCall(f.ctx, rulesStation, &types.AuthorizeJson{IdTag: idTag})
	require.NoError(f.t, err)
	return resp.(*types.AuthorizeResponseJson).IdTagInfo
}

func (f *rulesFixture) startTransaction(idTag string, meterStart int) *types.StartTransactionResponseJson {
	f.t.Helper()
	resp, err := f.start.HandleCall(f.ctx, rulesStation, &types.StartTransactionJson{
		ConnectorId: 1, IdTag: idTag, MeterStart: meterStart, Timestamp: "2026-12-10T11:00:00Z",
	})
	require.NoError(f.t, err)
	return resp.(*types.StartTransactionResponseJson)
}

func (f *rulesFixture) sendMeterValue(transactionId int, registerWh int) {
	f.t.Helper()
	_, err := f.meterValues.HandleCall(f.ctx, rulesStation, &types.MeterValuesJson{
		ConnectorId:   1,
		TransactionId: &transactionId,
		MeterValue: []types.MeterValuesJsonMeterValueElem{{
			Timestamp: "2026-12-10T11:30:00Z",
			SampledValue: []types.MeterValuesJsonMeterValueElemSampledValueElem{
				meterValuesSample(strconv.Itoa(registerWh), types.MeterValuesJsonMeterValueElemSampledValueElemMeasurandEnergyActiveImportRegister,
					types.MeterValuesJsonMeterValueElemSampledValueElemUnitWh),
			},
		}},
	})
	require.NoError(f.t, err)
}

func (f *rulesFixture) ruleEvents() []*store.SessionRuleEvent {
	f.t.Helper()
	found, _, err := f.engine.ListSessionRuleEvents(f.ctx, []string{rulesOrg, rulesOtherOrg},
		store.SessionRuleEventFilter{Page: store.PageRequest{Limit: 100}})
	require.NoError(f.t, err)
	return found
}

func (f *rulesFixture) commands() []*store.Command {
	f.t.Helper()
	found, _, err := f.engine.ListCommands(f.ctx, store.CommandFilter{})
	require.NoError(f.t, err)
	return found
}

func (f *rulesFixture) transaction(ocppTransactionId int) *store.Transaction {
	f.t.Helper()
	transaction, err := f.engine.FindTransaction(f.ctx, rulesStation, handlers.ConvertToUUID(ocppTransactionId))
	require.NoError(f.t, err)
	require.NotNil(f.t, transaction)
	return transaction
}

// A session below the limit starts, is recorded under the token group of its token, and
// is stopped once with the meter values that take it over the limit.
func TestSessionRulesStopASessionThatCrossesTheLimit(t *testing.T) {
	f := newRulesFixture(t)
	rule := f.rule(`{"limit_kwh": 10}`)
	f.ended("earlier", 9_000)

	assert.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusAccepted, f.authorizeStatus(rulesIdTag).Status)
	started := f.startTransaction(rulesIdTag, 100)
	assert.Equal(t, types.StartTransactionResponseJsonIdTagInfoStatusAccepted, started.IdTagInfo.Status)
	transaction := f.transaction(started.TransactionId)
	assert.Equal(t, rulesOrg, transaction.OrgId)
	assert.Equal(t, &f.fleet, transaction.TokenGroupId, "the group of the token when the session starts")

	f.sendMeterValue(started.TransactionId, 1_000) // 900 Wh: 9 900 Wh in the period
	assert.Empty(t, f.commands())
	assert.Empty(t, f.ruleEvents())

	f.sendMeterValue(started.TransactionId, 1_100) // 1 000 Wh: the limit
	cmds := f.commands()
	require.Len(t, cmds, 1)
	cmd := cmds[0]
	assert.Equal(t, rulesOrg, cmd.OrgId)
	assert.Equal(t, rulesStation, cmd.StationKey)
	assert.Equal(t, "RemoteStopTransaction", cmd.Action)
	assert.JSONEq(t, `{"transactionId": `+strconv.Itoa(started.TransactionId)+`}`, string(cmd.Payload))
	require.NotNil(t, cmd.Actor)
	assert.Equal(t, sessionrules.Actor, *cmd.Actor)

	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, rule.Id, recorded[0].RuleId)
	assert.Equal(t, store.SessionRuleStageStop, recorded[0].Stage)
	assert.Equal(t, &transaction.TransactionId, recorded[0].TransactionId)
	assert.Equal(t, &cmd.Id, recorded[0].CommandId)

	published := f.events.Take(t)
	var triggered []*store.OutboxEvent
	for _, ev := range published {
		if ev.Type == events.TypeSessionRuleTriggered {
			triggered = append(triggered, ev)
		}
	}
	require.Len(t, triggered, 1)
	data := eventstest.Data[events.SessionRuleTriggeredData](t, triggered[0])
	assert.Equal(t, ptr(int64(10_000)), data.ConsumedWh, "the period and the session so far")
	assert.Equal(t, ptr(int64(10_000)), data.LimitWh)

	// the session is stopped once
	f.sendMeterValue(started.TransactionId, 1_300)
	assert.Len(t, f.commands(), 1)
	assert.Len(t, f.ruleEvents(), 1)
}

// A token that has used up its energy is refused at Authorize and at StartTransaction
// with the status of the rule and an expiry date of now; the transaction is recorded
// all the same.
func TestSessionRulesRefuseATokenAtTheLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		params string
		want   string
	}{
		"blocked": {`{"limit_kwh": 10}`, "Blocked"},
		"invalid": {`{"limit_kwh": 10, "reject_status": "Invalid"}`, "Invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRulesFixture(t)
			f.rule(tc.params)
			f.ended("earlier", 10_000)

			info := f.authorizeStatus(rulesIdTag)
			assert.Equal(t, tc.want, string(info.Status))
			assert.Equal(t, ptr("2026-12-10T12:00:00Z"), info.ExpiryDate, "not kept in the authorization cache")

			started := f.startTransaction(rulesIdTag, 100)
			assert.Equal(t, tc.want, string(started.IdTagInfo.Status))
			assert.Equal(t, ptr("2026-12-10T12:00:00Z"), started.IdTagInfo.ExpiryDate)
			assert.Positive(t, started.TransactionId, "OCPP needs the id of the refused transaction")
			transaction := f.transaction(started.TransactionId)
			assert.Equal(t, &f.fleet, transaction.TokenGroupId)

			recorded := f.ruleEvents()
			require.Len(t, recorded, 1, "the refusal of a token is recorded once in a period")
			assert.Equal(t, store.SessionRuleStageReject, recorded[0].Stage)
			assert.Empty(t, f.commands())
		})
	}
}

// The token group is recorded with a transaction also when no rules apply, and a token
// in no group leaves the transaction without one.
func TestStartTransactionRecordsTheTokenGroupWithoutRules(t *testing.T) {
	f := newRulesFixture(t)
	f.start.SessionRules = nil

	started := f.startTransaction(rulesIdTag, 100)
	assert.Equal(t, &f.fleet, f.transaction(started.TransactionId).TokenGroupId)

	loner := rfidToken("LONER")
	loner.OrgId = rulesOrg
	require.NoError(t, f.engine.SetToken(f.ctx, loner))
	started = f.startTransaction("LONER", 100)
	assert.Nil(t, f.transaction(started.TransactionId).TokenGroupId)

	f.start.TokenGroups = nil
	started = f.startTransaction(rulesIdTag, 100)
	assert.Nil(t, f.transaction(started.TransactionId).TokenGroupId, "nothing finds the group")
}

// fakeRules is a SessionRuleChecker that answers with decision and err, and remembers
// what it was asked.
type fakeRules struct {
	decision sessionrules.AuthDecision
	err      error
	checks   []string // org, station and token of each CheckAuthorization
	sessions []sessionrules.SessionRef
	energy   []int64
}

func (r *fakeRules) CheckAuthorization(_ context.Context, orgId, stationKey string, tok *store.Token, _ sessionrules.Stage, _ *int) (sessionrules.AuthDecision, error) {
	r.checks = append(r.checks, orgId+" "+stationKey+" "+tok.Uid)
	return r.decision, r.err
}

func (r *fakeRules) OnSessionEnergy(_ context.Context, s sessionrules.SessionRef, energyWh int64) error {
	r.sessions = append(r.sessions, s)
	r.energy = append(r.energy, energyWh)
	return r.err
}

func TestAuthorizeWhenTheSessionRulesCannotBeEvaluated(t *testing.T) {
	f := newRulesFixture(t)
	broken := errors.New("the rule store is down")

	f.authorize.SessionRules = &fakeRules{decision: sessionrules.AuthDecision{Allowed: true}, err: broken}
	assert.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusAccepted, f.authorizeStatus(rulesIdTag).Status, "fails open")

	f.authorize.SessionRules = &fakeRules{decision: sessionrules.AuthDecision{Allowed: false, Status: store.RejectStatusInvalid}, err: broken}
	info := f.authorizeStatus(rulesIdTag)
	assert.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusInvalid, info.Status, "fails closed")
	assert.Equal(t, ptr("2026-12-10T12:00:00Z"), info.ExpiryDate)
}

func TestAuthorizeAsksTheSessionRulesOnlyAboutAcceptedTokens(t *testing.T) {
	f := newRulesFixture(t)
	rules := &fakeRules{decision: sessionrules.AuthDecision{Allowed: false, Status: store.RejectStatusBlocked}}
	f.authorize.SessionRules = rules

	blocked := rfidToken("BLOCKED")
	blocked.OrgId = rulesOrg
	blocked.Valid = false
	require.NoError(t, f.engine.SetToken(f.ctx, blocked))

	assert.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusInvalid, f.authorizeStatus("UNKNOWN").Status)
	assert.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusBlocked, f.authorizeStatus("BLOCKED").Status)
	assert.Empty(t, rules.checks)

	assert.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusBlocked, f.authorizeStatus(rulesIdTag).Status)
	assert.Equal(t, []string{rulesOrg + " " + rulesStation + " " + rulesIdTag}, rules.checks, "the org of the charge station")
}

// The session rules get the energy of the session.updated event, in the org of the
// transaction, also when the charge station has moved to another org since it started.
func TestMeterValuesGiveTheSessionRulesTheEnergyOfTheSession(t *testing.T) {
	f := newRulesFixture(t)
	rules := &fakeRules{}
	f.meterValues.SessionRules = rules
	started := f.startTransaction(rulesIdTag, 100)
	transaction := f.transaction(started.TransactionId)

	require.NoError(t, f.engine.SetChargeStationAuth(f.ctx, rulesStation, &store.ChargeStationAuth{OrgId: rulesOtherOrg}))
	f.sendMeterValue(started.TransactionId, 1_600)

	require.Len(t, rules.sessions, 1)
	startedAt := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	assert.Equal(t, sessionrules.SessionRef{
		OrgId:             rulesOrg,
		StationKey:        rulesStation,
		OcppVersion:       transport.OcppVersion16,
		TransactionId:     transaction.TransactionId,
		OcppTransactionId: strconv.Itoa(started.TransactionId),
		TokenUid:          rulesIdTag,
		TokenGroupId:      f.fleet,
		ConnectorId:       ptr(1),
		StartedAt:         startedAt,
	}, rules.sessions[0])
	assert.Equal(t, []int64{1_500}, rules.energy)

	var updated *store.OutboxEvent
	for _, ev := range f.events.Take(t) {
		if ev.Type == events.TypeSessionUpdated {
			updated = ev
		}
	}
	require.NotNil(t, updated)
	assert.Equal(t, ptr(int64(1_500)), eventstest.Data[events.SessionUpdatedData](t, updated).EnergyWh, "one source of truth")
}

func TestMeterValuesDoNotAskTheSessionRules(t *testing.T) {
	t.Run("without an energy reading", func(t *testing.T) {
		f := newRulesFixture(t)
		rules := &fakeRules{}
		f.meterValues.SessionRules = rules
		started := f.startTransaction(rulesIdTag, 100)
		transactionId := started.TransactionId
		_, err := f.meterValues.HandleCall(f.ctx, rulesStation, &types.MeterValuesJson{
			ConnectorId: 1, TransactionId: &transactionId,
			MeterValue: []types.MeterValuesJsonMeterValueElem{{
				Timestamp: "2026-12-10T11:30:00Z",
				SampledValue: []types.MeterValuesJsonMeterValueElemSampledValueElem{
					meterValuesSample("55", types.MeterValuesJsonMeterValueElemSampledValueElemMeasurandSoC, types.MeterValuesJsonMeterValueElemSampledValueElemUnitPercent),
				},
			}},
		})
		require.NoError(t, err)
		assert.Empty(t, rules.sessions)
	})

	t.Run("of a transaction that is not known", func(t *testing.T) {
		f := newRulesFixture(t)
		rules := &fakeRules{}
		f.meterValues.SessionRules = rules
		f.sendMeterValue(99, 1_600)
		assert.Empty(t, rules.sessions)
	})

	t.Run("of a transaction that has ended", func(t *testing.T) {
		f := newRulesFixture(t)
		rules := &fakeRules{}
		f.meterValues.SessionRules = rules
		started := f.startTransaction(rulesIdTag, 100)
		require.NoError(t, f.engine.EndTransaction(f.ctx, rulesStation, handlers.ConvertToUUID(started.TransactionId), rulesIdTag, "ISO14443", nil, 1))
		f.sendMeterValue(started.TransactionId, 1_600)
		assert.Empty(t, rules.sessions)
	})

	t.Run("an error is only logged", func(t *testing.T) {
		f := newRulesFixture(t)
		rules := &fakeRules{err: errors.New("the rule store is down")}
		f.meterValues.SessionRules = rules
		started := f.startTransaction(rulesIdTag, 100)
		f.sendMeterValue(started.TransactionId, 1_600)
		assert.Len(t, rules.sessions, 1)
	})
}

// A transaction of the legacy org (its charge station was not registered when it
// started) has the rules of the org of its charge station.
func TestMeterValuesOfATransactionOfTheLegacyOrg(t *testing.T) {
	f := newRulesFixture(t)
	rules := &fakeRules{}
	f.meterValues.SessionRules = rules
	const legacyStation = "cs-legacy"
	require.NoError(t, f.engine.CreateTransaction(f.ctx, legacyStation, handlers.ConvertToUUID(7), rulesIdTag, "ISO14443", nil, 0, false))
	meterStart := int64(100)
	require.NoError(t, f.engine.UpdateTransactionDetails(f.ctx, legacyStation, handlers.ConvertToUUID(7), &store.TransactionDetails{MeterStartWh: &meterStart}))
	transaction, err := f.engine.FindTransaction(f.ctx, legacyStation, handlers.ConvertToUUID(7))
	require.NoError(t, err)
	require.Equal(t, store.LegacyOrgId, transaction.OrgId)
	require.NoError(t, f.engine.SetChargeStationAuth(f.ctx, legacyStation, &store.ChargeStationAuth{OrgId: rulesOtherOrg}))

	transactionId := 7
	_, err = f.meterValues.HandleCall(f.ctx, legacyStation, &types.MeterValuesJson{
		ConnectorId: 1, TransactionId: &transactionId,
		MeterValue: []types.MeterValuesJsonMeterValueElem{{
			Timestamp: "2026-12-10T11:30:00Z",
			SampledValue: []types.MeterValuesJsonMeterValueElemSampledValueElem{
				meterValuesSample("600", types.MeterValuesJsonMeterValueElemSampledValueElemMeasurandEnergyActiveImportRegister,
					types.MeterValuesJsonMeterValueElemSampledValueElemUnitWh),
			},
		}},
	})
	require.NoError(t, err)
	require.Len(t, rules.sessions, 1)
	assert.Equal(t, rulesOtherOrg, rules.sessions[0].OrgId)
	assert.Equal(t, []int64{500}, rules.energy)
}

// An energy register in kWh is converted to Wh.
func TestMeterValuesInKwhGiveTheSessionRulesWh(t *testing.T) {
	f := newRulesFixture(t)
	rules := &fakeRules{}
	f.meterValues.SessionRules = rules
	started := f.startTransaction(rulesIdTag, 100)
	transactionId := started.TransactionId

	_, err := f.meterValues.HandleCall(f.ctx, rulesStation, &types.MeterValuesJson{
		ConnectorId: 1, TransactionId: &transactionId,
		MeterValue: []types.MeterValuesJsonMeterValueElem{{
			Timestamp: "2026-12-10T11:30:00Z",
			SampledValue: []types.MeterValuesJsonMeterValueElemSampledValueElem{
				meterValuesSample("1.6", types.MeterValuesJsonMeterValueElemSampledValueElemMeasurandEnergyActiveImportRegister,
					types.MeterValuesJsonMeterValueElemSampledValueElemUnitKWh),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{1_500}, rules.energy)
}

// groupFailingTransactions fails the update that records the token group of a
// transaction, and nothing else.
type groupFailingTransactions struct {
	store.TransactionStore
}

func (s groupFailingTransactions) UpdateTransactionDetails(ctx context.Context, chargeStationId, transactionId string, details *store.TransactionDetails) error {
	if details.TokenGroupId != nil {
		return errors.New("the database is gone")
	}
	return s.TransactionStore.UpdateTransactionDetails(ctx, chargeStationId, transactionId, details)
}

func TestStartTransactionWhenTheTokenGroupCannotBeRecorded(t *testing.T) {
	f := newRulesFixture(t)
	f.start.TransactionStore = groupFailingTransactions{TransactionStore: f.engine}

	started := f.startTransaction(rulesIdTag, 100)
	assert.Equal(t, types.StartTransactionResponseJsonIdTagInfoStatusAccepted, started.IdTagInfo.Status)
	transaction := f.transaction(started.TransactionId)
	assert.Nil(t, transaction.TokenGroupId)
	assert.Equal(t, ptr(int64(100)), transaction.MeterStartWh, "the rest of the transaction is stored")
}
