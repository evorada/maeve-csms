// SPDX-License-Identifier: Apache-2.0

package sessionrules_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	ocpp16types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// sessionStart is when the sessions of the time limit tests start: two hours before
// testNow.
var sessionStart = utc(2026, 12, 10, 10, 0)

// fakeIdle is an idle source with the idle seconds of each transaction id; it counts the
// times it is asked.
type fakeIdle struct {
	seconds map[string]int64
	calls   int
}

func (f *fakeIdle) IdleSeconds(_ context.Context, _, transactionId string, _ time.Time) (int64, error) {
	f.calls++
	return f.seconds[transactionId], nil
}

// failingLocator cannot locate the charge station failing; it locates the others.
type failingLocator struct {
	sessionrules.StationLocator
	failing string
}

func (l failingLocator) LocateStation(ctx context.Context, stationKey string) (sessionrules.StationLocation, error) {
	if stationKey == l.failing {
		return sessionrules.StationLocation{}, errors.New("the registry is down")
	}
	return l.StationLocator.LocateStation(ctx, stationKey)
}

// countingPurge counts the deletes of the events.
type countingPurge struct {
	store.SessionRuleStore
	deletes int
}

func (c *countingPurge) DeleteSessionRuleEventsBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	c.deletes++
	return c.SessionRuleStore.DeleteSessionRuleEventsBefore(ctx, before, limit)
}

// failingLister cannot list the open transactions.
type failingLister struct {
	err error
}

func (f failingLister) ListOpenTransactions(context.Context, string, string, int) ([]*store.Transaction, error) {
	return nil, f.err
}

// newTimeFixture is newFixture with what the time limits read: the transactions, the
// charge stations, the locations and the connector statuses of the store, and an idle
// source of the test. The charge stations speak OCPP 1.6.
func newTimeFixture(t *testing.T) (*fixture, *fakeIdle) {
	t.Helper()
	f := newFixture(t)
	idle := &fakeIdle{seconds: map[string]int64{}}
	f.evaluator.Transactions = f.store
	f.evaluator.Locations = sessionrules.AssetStationLocator{Registry: f.store, Assets: f.store}
	f.evaluator.Connectors = sessionrules.StatusStoreConnectors{Store: f.store}
	f.evaluator.Idle = idle
	f.evaluator.RuntimeDetails = f.store
	f.ocppVersion(testStation, "1.6")
	f.ocppVersion(otherStation, "1.6")
	return f, idle
}

// at sets the clock of the evaluator and of the store.
func (f *fixture) at(now time.Time) {
	f.evaluator.Clock.(*clocktest.FakePassiveClock).SetTime(now)
}

// station registers a charge station of the org that speaks OCPP 1.6.
func (f *fixture) station(stationKey, orgId string) {
	f.t.Helper()
	require.NoError(f.t, f.store.SetChargeStationAuth(f.ctx, stationKey, &store.ChargeStationAuth{OrgId: orgId}))
	f.ocppVersion(stationKey, "1.6")
}

func (f *fixture) ocppVersion(stationKey, version string) {
	f.t.Helper()
	require.NoError(f.t, f.store.SetChargeStationRuntimeDetails(f.ctx, stationKey, &store.ChargeStationRuntimeDetails{OcppVersion: version}))
}

// location creates a location of the org with the charge stations.
func (f *fixture) location(orgId string, stationKeys ...string) string {
	f.t.Helper()
	loc := &store.AssetLocation{OrgId: orgId, PartyRef: "party-a", Address: "1 Main Street", City: "Madrid", Country: "ESP"}
	require.NoError(f.t, f.store.CreateAssetLocation(f.ctx, loc))
	for _, stationKey := range stationKeys {
		cs, err := f.store.LookupChargeStation(f.ctx, stationKey)
		require.NoError(f.t, err)
		require.NotNil(f.t, cs)
		cs.LocationId = &loc.Id
		require.NoError(f.t, f.store.UpdateChargeStation(f.ctx, cs))
	}
	return loc.Id
}

// timeRule creates an enabled time limit.
func (f *fixture) timeRule(orgId string, scope store.SessionRuleScope, scopeRef, params string) *store.SessionRule {
	f.t.Helper()
	rule := &store.SessionRule{
		OrgId: orgId, Scope: scope, ScopeRef: scopeRef, Kind: store.SessionRuleKindTimeLimit,
		Params: json.RawMessage(params), Enabled: true,
	}
	require.NoError(f.t, f.store.CreateSessionRule(f.ctx, rule))
	return rule
}

// charging stores the OCPP 1.6 transaction n of TAG1 that started at sessionStart at the
// connector, which reports Charging, and returns its stored id.
func (f *fixture) charging(stationKey string, n, connectorId int) string {
	f.t.Helper()
	id := f.started(stationKey, n, &connectorId)
	f.connector(stationKey, connectorId, store.ConnectorStatusCharging)
	return id
}

// started stores the OCPP 1.6 transaction n of TAG1 that started at sessionStart at the
// connector (nil when it is not known).
func (f *fixture) started(stationKey string, n int, connectorId *int) string {
	f.t.Helper()
	id := ocpp16types.ConvertToUUID(n)
	require.NoError(f.t, f.store.CreateTransaction(f.ctx, stationKey, id, "TAG1", "ISO14443", nil, 0, false))
	start := sessionStart
	require.NoError(f.t, f.store.UpdateTransactionDetails(f.ctx, stationKey, id,
		&store.TransactionDetails{StartedAt: &start, ConnectorId: connectorId}))
	return id
}

func (f *fixture) connector(stationKey string, connectorId int, status store.ConnectorStatusType) {
	f.t.Helper()
	require.NoError(f.t, f.store.SetConnectorStatus(f.ctx, stationKey, connectorId, &store.ConnectorStatus{
		ChargeStationId: stationKey, ConnectorId: connectorId, Status: status, ErrorCode: store.ConnectorErrorCodeNoError,
	}))
}

// enforce runs one pass of the time limits at the time.
func (f *fixture) enforce(now time.Time) {
	f.t.Helper()
	f.at(now)
	require.NoError(f.t, f.evaluator.EnforceTimeLimits(f.ctx))
}

func withStage(recorded []*store.SessionRuleEvent, stage store.SessionRuleStage) []*store.SessionRuleEvent {
	var found []*store.SessionRuleEvent
	for _, evt := range recorded {
		if evt.Stage == stage {
			found = append(found, evt)
		}
	}
	return found
}

// commandStations returns the charge station of each command, and its payload.
func commandStations(found []*store.Command) map[string]string {
	stations := map[string]string{}
	for _, cmd := range found {
		stations[cmd.StationKey] = string(cmd.Payload)
	}
	return stations
}

func TestEnforceTimeLimitsWarnsAndThenStopsOnce(t *testing.T) {
	f, _ := newTimeFixture(t)
	locationId := f.location(testOrg, testStation)
	rule := f.timeRule(testOrg, store.SessionRuleScopeLocation, locationId,
		`{"max_duration_s": 7200, "warn_before_s": 900, "dry_run": false}`)
	id := f.charging(testStation, 17, 1)

	// before the warning: nothing
	f.enforce(utc(2026, 12, 10, 11, 44))
	assert.Empty(t, f.ruleEvents())
	assert.Empty(t, f.events.Take(t))

	// 15 minutes before the limit: one warning, and no command
	warnedAt := utc(2026, 12, 10, 11, 50)
	f.enforce(warnedAt)
	assert.Empty(t, f.commands())
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	warn := recorded[0]
	assert.Equal(t, testOrg, warn.OrgId)
	assert.Equal(t, rule.Id, warn.RuleId)
	assert.Equal(t, store.SessionRuleKindTimeLimit, warn.Kind)
	assert.Equal(t, store.SessionRuleStageWarn, warn.Stage)
	assert.False(t, warn.DryRun)
	assert.Equal(t, "warn:"+testStation+":"+id+":live", warn.DedupeKey)
	assert.Equal(t, testStation, warn.StationKey)
	assert.Equal(t, ptr(1), warn.ConnectorId)
	assert.Equal(t, &id, warn.TransactionId)
	assert.Equal(t, ptr("TAG1"), warn.TokenUid)
	assert.Nil(t, warn.CommandId)
	assert.Equal(t, warnedAt, warn.CreatedAt)
	assert.Equal(t, map[string]any{"elapsed_s": 6600.0, "limit_s": 7200.0, "count_idle": true, "location_id": locationId},
		details(t, warn))
	published := f.events.Take(t)
	require.Len(t, published, 1)
	assert.Equal(t, "session.rule_triggered", published[0].Type)
	assert.Equal(t, testOrg, published[0].OrgId)
	assert.Equal(t, "urn:cpms:"+testOrg+":session_rule/"+rule.Id, published[0].Subject)
	assert.Equal(t, events.SessionRuleTriggeredData{
		RuleId: rule.Id, OrgId: testOrg, Kind: "time_limit", Stage: "warn", StationKey: testStation, StationId: "CP001",
		ConnectorId: ptr(1), TransactionId: &id, TokenUid: ptr("TAG1"), LocationId: &locationId,
		ElapsedS: ptr(int64(6600)), LimitS: ptr(int64(7200)), OccurredAt: warnedAt,
	}, eventstest.Data[events.SessionRuleTriggeredData](t, published[0]))

	// the next pass warns no more
	f.enforce(utc(2026, 12, 10, 11, 55))
	assert.Len(t, f.ruleEvents(), 1)
	assert.Empty(t, f.events.Take(t))

	// at the limit: one stop and one RemoteStopTransaction with the OCPP id
	stoppedAt := utc(2026, 12, 10, 12, 0).Add(30 * time.Second)
	f.enforce(stoppedAt)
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
	assert.Equal(t, stoppedAt.Add(time.Hour), cmd.ExpiresAt, "Config.StopCommandTTL")
	assert.Equal(t, store.CommandStatusQueued, cmd.Status)

	stops := withStage(f.ruleEvents(), store.SessionRuleStageStop)
	require.Len(t, stops, 1)
	stop := stops[0]
	assert.Equal(t, "stop:"+testStation+":"+id+":live", stop.DedupeKey)
	assert.Equal(t, &cmd.Id, stop.CommandId, "the event records the command")
	assert.Equal(t, map[string]any{"elapsed_s": 7230.0, "limit_s": 7200.0, "count_idle": true, "location_id": locationId},
		details(t, stop))
	published = f.events.Take(t)
	require.Len(t, published, 1)
	assert.Equal(t, events.SessionRuleTriggeredData{
		RuleId: rule.Id, OrgId: testOrg, Kind: "time_limit", Stage: "stop", StationKey: testStation, StationId: "CP001",
		ConnectorId: ptr(1), TransactionId: &id, TokenUid: ptr("TAG1"), LocationId: &locationId,
		ElapsedS: ptr(int64(7230)), LimitS: ptr(int64(7200)), OccurredAt: stoppedAt,
	}, eventstest.Data[events.SessionRuleTriggeredData](t, published[0]))

	// the next passes send nothing more
	f.enforce(utc(2026, 12, 10, 12, 1))
	f.enforce(utc(2026, 12, 10, 13, 0))
	assert.Len(t, f.commands(), 1)
	assert.Len(t, f.ruleEvents(), 2)
	assert.Empty(t, f.events.Take(t))

	// a session that is first seen over its limit gets its warning with its stop
	late := f.charging(testStation, 18, 2)
	f.enforce(utc(2026, 12, 10, 13, 1))
	assert.Len(t, f.commands(), 2)
	assert.Len(t, withStage(f.ruleEvents(), store.SessionRuleStageWarn), 2)
	assert.Len(t, withStage(f.ruleEvents(), store.SessionRuleStageStop), 2)
	assert.Len(t, f.events.Take(t), 2)
	assert.NotEqual(t, id, late)
}

// Only a session whose connector reports Charging is warned or stopped.
func TestEnforceTimeLimitsOnlyWhileTheConnectorCharges(t *testing.T) {
	f, _ := newTimeFixture(t)
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "warn_before_s": 600, "dry_run": false}`)
	suspended := f.started(testStation, 21, ptr(1))
	f.connector(testStation, 1, store.ConnectorStatusSuspendedEV)
	f.started(testStation, 22, ptr(2))
	f.connector(testStation, 2, store.ConnectorStatusFinishing)
	f.started(testStation, 23, ptr(3)) // its connector has reported no status
	f.started(testStation, 24, nil)    // its connector is not known
	// another connector of the charge station charges
	f.connector(testStation, 4, store.ConnectorStatusCharging)

	f.enforce(utc(2026, 12, 10, 12, 10))
	assert.Empty(t, f.ruleEvents())
	assert.Empty(t, f.commands())
	assert.Empty(t, f.events.Take(t))

	// the car of the suspended session charges again: it is warned and stopped on the
	// next pass
	f.connector(testStation, 1, store.ConnectorStatusCharging)
	f.enforce(utc(2026, 12, 10, 12, 11))
	found := f.commands()
	require.Len(t, found, 1)
	assert.JSONEq(t, `{"transactionId": 21}`, string(found[0].Payload))
	recorded := f.ruleEvents()
	require.Len(t, recorded, 2)
	for _, evt := range recorded {
		assert.Equal(t, &suspended, evt.TransactionId)
	}
	assert.Len(t, f.events.Take(t), 2)
}

// A new time limit is in dry run: it records what it would do and stops nothing, until
// it is updated to enforce. A session that it reported in dry run is then stopped once.
func TestEnforceTimeLimitsInDryRun(t *testing.T) {
	f, _ := newTimeFixture(t)
	locationId := f.location(testOrg, testStation)
	rule := f.timeRule(testOrg, store.SessionRuleScopeLocation, locationId, `{"max_duration_s": 7200, "warn_before_s": 600}`)
	id := f.charging(testStation, 17, 1)

	f.enforce(utc(2026, 12, 10, 11, 55))
	f.enforce(utc(2026, 12, 10, 12, 5))
	f.enforce(utc(2026, 12, 10, 12, 6))
	assert.Empty(t, f.commands(), "a rule in dry run stops nothing")
	recorded := f.ruleEvents()
	require.Len(t, recorded, 2)
	warns, stops := withStage(recorded, store.SessionRuleStageWarn), withStage(recorded, store.SessionRuleStageStop)
	require.Len(t, warns, 1)
	require.Len(t, stops, 1)
	assert.True(t, warns[0].DryRun)
	assert.Equal(t, "warn:"+testStation+":"+id+":dry", warns[0].DedupeKey)
	assert.True(t, stops[0].DryRun)
	assert.Equal(t, "stop:"+testStation+":"+id+":dry", stops[0].DedupeKey)
	assert.Nil(t, stops[0].CommandId)
	published := f.events.Take(t)
	require.Len(t, published, 2)
	for _, ev := range published {
		assert.True(t, eventstest.Data[events.SessionRuleTriggeredData](t, ev).DryRun)
	}

	// switched to enforcement, the session is stopped once
	rule.Params = json.RawMessage(`{"max_duration_s": 7200, "warn_before_s": 600, "dry_run": false}`)
	require.NoError(t, f.store.UpdateSessionRule(f.ctx, rule))
	f.enforce(utc(2026, 12, 10, 12, 7))
	f.enforce(utc(2026, 12, 10, 12, 8))
	found := f.commands()
	require.Len(t, found, 1)
	assert.JSONEq(t, `{"transactionId": 17}`, string(found[0].Payload))
	stops = withStage(f.ruleEvents(), store.SessionRuleStageStop)
	require.Len(t, stops, 2)
	live := stops[0]
	assert.Equal(t, "stop:"+testStation+":"+id+":live", live.DedupeKey, "the newest first")
	assert.False(t, live.DryRun)
	assert.Equal(t, &found[0].Id, live.CommandId)
	assert.Len(t, withStage(f.ruleEvents(), store.SessionRuleStageWarn), 2, "and its warning, which does not act")
	assert.Len(t, f.events.Take(t), 2)
}

// A rule that does not count idle time takes off the time since the session last charged.
func TestEnforceTimeLimitsWithoutTheIdleTime(t *testing.T) {
	f, idle := newTimeFixture(t)
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "count_idle": false, "dry_run": false}`)
	id := f.charging(testStation, 17, 1)
	idle.seconds[id] = 30 * 60

	f.enforce(utc(2026, 12, 10, 11, 0))
	assert.Zero(t, idle.calls, "the idle time is read only for a session that may be over its limit")

	f.enforce(utc(2026, 12, 10, 12, 0))
	f.enforce(utc(2026, 12, 10, 12, 29).Add(59 * time.Second))
	assert.Empty(t, f.ruleEvents())
	assert.Empty(t, f.commands())
	assert.Equal(t, 2, idle.calls)

	f.enforce(utc(2026, 12, 10, 12, 30))
	found := f.commands()
	require.Len(t, found, 1)
	assert.JSONEq(t, `{"transactionId": 17}`, string(found[0].Payload))
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, map[string]any{"elapsed_s": 7200.0, "limit_s": 7200.0, "count_idle": false}, details(t, recorded[0]))

	t.Run("without an idle source", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		f.evaluator.Idle = nil
		f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 7200, "count_idle": false, "dry_run": false}`)
		f.charging(testStation, 17, 1)

		f.at(utc(2026, 12, 10, 12, 30))
		err := f.evaluator.EnforceTimeLimits(f.ctx)
		assert.ErrorContains(t, err, "1 of 1 sessions could not be checked")
		assert.Empty(t, f.ruleEvents())
		assert.Empty(t, f.commands())
	})
}

// The rule of a session is that of the location of its charge station, or that of the
// org when the location has none; an exempt location has no limit.
func TestEnforceTimeLimitsPicksTheRuleOfTheLocation(t *testing.T) {
	f, _ := newTimeFixture(t)
	const (
		exemptStation  = "k7f2.CP003"
		openStation    = "k7f2.CP004" // at a location without a rule
		nowhereStation = "k7f2.CP005" // at no location
	)
	for _, stationKey := range []string{exemptStation, openStation, nowhereStation} {
		f.station(stationKey, testOrg)
	}
	short := f.location(testOrg, testStation)
	exempt := f.location(testOrg, exemptStation)
	open := f.location(testOrg, openStation)
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 10800, "dry_run": false}`)
	f.timeRule(testOrg, store.SessionRuleScopeLocation, short, `{"max_duration_s": 3600, "dry_run": false}`)
	f.timeRule(testOrg, store.SessionRuleScopeLocation, exempt, `{"max_duration_s": 60, "exempt": true}`)
	// a rule of the same location of another org does not apply
	f.timeRule(otherOrg, store.SessionRuleScopeLocation, open, `{"max_duration_s": 60, "dry_run": false}`)
	for i, stationKey := range []string{testStation, exemptStation, openStation, nowhereStation} {
		f.charging(stationKey, 30+i, 1)
	}

	// after two hours only the session of the location with the short limit
	f.enforce(utc(2026, 12, 10, 12, 0))
	assert.Equal(t, map[string]string{testStation: `{"transactionId":30}`}, commandStations(f.commands()))
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, short, details(t, recorded[0])["location_id"])

	// after three hours the org limit, at the location without a rule and at no location
	f.enforce(utc(2026, 12, 10, 13, 0))
	assert.Equal(t, map[string]string{
		testStation: `{"transactionId":30}`, openStation: `{"transactionId":32}`, nowhereStation: `{"transactionId":33}`,
	}, commandStations(f.commands()))
	locations := map[string]any{}
	for _, evt := range f.ruleEvents() {
		locations[evt.StationKey] = details(t, evt)["location_id"]
	}
	assert.Equal(t, map[string]any{testStation: short, openStation: open, nowhereStation: nil}, locations)
	assert.Len(t, f.events.Take(t), 3)
}

// A session stays with its org: when its charge station has moved to another org, the
// location of the charge station is not one of the org of the session, and only the
// rules of that org itself apply.
func TestEnforceTimeLimitsOfASessionWhoseStationMovedToAnotherOrg(t *testing.T) {
	f, _ := newTimeFixture(t)
	locationId := f.location(testOrg, testStation)
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 10800, "dry_run": false}`)
	f.timeRule(testOrg, store.SessionRuleScopeLocation, locationId, `{"max_duration_s": 3600, "dry_run": false}`)
	id := f.charging(testStation, 17, 1)

	// the charge station and its location move to the other org, which has short limits
	_, err := f.store.TransferChargeStation(f.ctx, store.TransferParams{StationKey: testStation, FromOrgId: testOrg,
		ToOrgId: otherOrg, MoveLocation: true, TargetPartyRef: ptr("party-b")})
	require.NoError(t, err)
	f.timeRule(otherOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 60, "dry_run": false}`)
	f.timeRule(otherOrg, store.SessionRuleScopeLocation, locationId, `{"max_duration_s": 60, "dry_run": false}`)

	f.enforce(utc(2026, 12, 10, 12, 0))
	assert.Empty(t, f.ruleEvents(), "neither the location rule of its org nor the rules of the other org")
	assert.Empty(t, f.commands())

	f.enforce(utc(2026, 12, 10, 13, 0))
	found := f.commands()
	require.Len(t, found, 1)
	assert.Equal(t, testOrg, found[0].OrgId)
	assert.Equal(t, testStation, found[0].StationKey)
	recorded := f.ruleEvents()
	require.Len(t, recorded, 1)
	assert.Equal(t, testOrg, recorded[0].OrgId)
	assert.Equal(t, &id, recorded[0].TransactionId)
	assert.NotContains(t, details(t, recorded[0]), "location_id")
	published := f.events.Take(t)
	require.Len(t, published, 1)
	assert.Equal(t, testOrg, published[0].OrgId)
	assert.Nil(t, eventstest.Data[events.SessionRuleTriggeredData](t, published[0]).LocationId)

	t.Run("a transaction of the legacy org belongs to the org of its charge station", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		const laterStation = "k7f2.CP006"
		// the transaction starts before the charge station is registered
		id := f.charging(laterStation, 40, 1)
		f.station(laterStation, testOrg)
		locationId := f.location(testOrg, laterStation)
		f.timeRule(testOrg, store.SessionRuleScopeLocation, locationId, `{"max_duration_s": 3600, "dry_run": false}`)
		summary, err := f.store.FindTransactionSummary(f.ctx, laterStation, id)
		require.NoError(t, err)
		require.Equal(t, store.LegacyOrgId, summary.OrgId)

		f.enforce(utc(2026, 12, 10, 12, 0))
		found := f.commands()
		require.Len(t, found, 1)
		assert.Equal(t, testOrg, found[0].OrgId)
		recorded := f.ruleEvents()
		require.Len(t, recorded, 1)
		assert.Equal(t, testOrg, recorded[0].OrgId)
		assert.Equal(t, locationId, details(t, recorded[0])["location_id"])
	})

	t.Run("a session of no org has no rules", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 60, "dry_run": false}`)
		f.charging("k7f2.UNKNOWN", 41, 1)

		f.enforce(utc(2026, 12, 10, 12, 0))
		assert.Empty(t, f.ruleEvents())
		assert.Empty(t, f.commands())
	})
}

// A session that cannot be checked does not keep the pass from the next one.
func TestEnforceTimeLimitsGoesOnAfterASessionFails(t *testing.T) {
	f, _ := newTimeFixture(t)
	// by its key it comes before testStation
	const brokenStation = "k7f2.CP000"
	f.station(brokenStation, testOrg)
	f.evaluator.Locations = failingLocator{StationLocator: f.evaluator.Locations, failing: brokenStation}
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600, "dry_run": false}`)
	f.charging(brokenStation, 16, 1)
	f.charging(testStation, 17, 1)

	f.at(utc(2026, 12, 10, 12, 0))
	err := f.evaluator.EnforceTimeLimits(f.ctx)
	assert.ErrorContains(t, err, "1 of 2 sessions could not be checked")
	assert.Equal(t, map[string]string{testStation: `{"transactionId":17}`}, commandStations(f.commands()))
	assert.Len(t, f.ruleEvents(), 1)

	t.Run("a session whose stop cannot be queued", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		f.evaluator.Commands = failingEnqueuer{}
		f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600, "dry_run": false}`)
		f.charging(testStation, 17, 1)
		f.charging(otherStation, 18, 1)
		f.timeRule(otherOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600, "dry_run": false}`)

		f.at(utc(2026, 12, 10, 12, 0))
		err := f.evaluator.EnforceTimeLimits(f.ctx)
		assert.ErrorContains(t, err, "2 of 2 sessions could not be checked")
		recorded := f.ruleEvents()
		require.Len(t, recorded, 2, "each stop is recorded")
		for _, evt := range recorded {
			assert.Nil(t, evt.CommandId)
		}
		// the stop is recorded: the next pass does not try again
		f.evaluator.Commands = nil
		f.enforce(utc(2026, 12, 10, 12, 1))
	})

	t.Run("the rules cannot be read", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		f.evaluator.Rules = failingRules{Store: f.store, err: errors.New("the database is down")}
		f.charging(testStation, 17, 1)
		f.at(utc(2026, 12, 10, 12, 0))
		assert.ErrorContains(t, f.evaluator.EnforceTimeLimits(f.ctx), "1 of 1 sessions could not be checked")

		// a store without session rules has none
		f.evaluator.Rules = failingRules{Store: f.store, err: store.ErrNotImplemented}
		require.NoError(t, f.evaluator.EnforceTimeLimits(f.ctx))
	})

	t.Run("the transactions cannot be listed", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		f.evaluator.Transactions = failingLister{err: errors.New("the database is down")}
		assert.ErrorContains(t, f.evaluator.EnforceTimeLimits(f.ctx), "the database is down")

		// a store without the open transactions has none
		f.evaluator.Transactions = failingLister{err: store.ErrNotImplemented}
		require.NoError(t, f.evaluator.EnforceTimeLimits(f.ctx))

		// and an evaluator without what the time limits read applies none
		f.evaluator.Connectors = nil
		assert.Error(t, f.evaluator.EnforceTimeLimits(f.ctx))
	})
}

// An OCPP 2.0.1 session over its time limit is stopped with a RequestStopTransaction of
// the id that the charge station gave the transaction. Whether it charges is told by the
// charging state that the charge station reported for it, else by its connector.
func TestEnforceTimeLimitsOfAnOcpp201Session(t *testing.T) {
	f, _ := newTimeFixture(t)
	f.ocppVersion(testStation, "2.0.1")
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600, "dry_run": false}`)
	start := sessionStart
	for id, state := range map[string]*string{"tx-201": nil, "tx-202": ptr("Charging"), "tx-203": ptr("SuspendedEV"),
		"tx-204": ptr("EVConnected")} {
		require.NoError(t, f.store.CreateTransaction(f.ctx, testStation, id, "TAG1", "ISO14443", nil, 0, false))
		require.NoError(t, f.store.UpdateTransactionDetails(f.ctx, testStation, id,
			&store.TransactionDetails{StartedAt: &start, ConnectorId: ptr(1), ChargingState: state}))
	}
	// the connector tells only for the session without a charging state
	f.connector(testStation, 1, store.ConnectorStatusCharging)

	f.enforce(utc(2026, 12, 10, 12, 0))
	stopped := map[string]string{}
	for _, cmd := range f.commands() {
		assert.Equal(t, "RequestStopTransaction", cmd.Action)
		assert.Equal(t, "ocpp2.0.1", cmd.OcppVersion)
		var payload struct {
			TransactionId string `json:"transactionId"`
		}
		require.NoError(t, json.Unmarshal(cmd.Payload, &payload))
		stopped[payload.TransactionId] = cmd.Id
	}
	assert.Len(t, stopped, 2)
	assert.Contains(t, stopped, "tx-201", "charging by its connector")
	assert.Contains(t, stopped, "tx-202", "charging by its charging state")
	recorded := f.ruleEvents()
	require.Len(t, recorded, 2, "the idle sessions are left alone")
	for _, evt := range recorded {
		assert.Equal(t, store.SessionRuleStageStop, evt.Stage)
		require.NotNil(t, evt.TransactionId)
		require.NotNil(t, evt.CommandId)
		assert.Equal(t, stopped[*evt.TransactionId], *evt.CommandId)
	}
	assert.Len(t, f.events.Take(t), 2)

	t.Run("a charge station that has not booted", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		const newStation = "k7f2.CP007"
		require.NoError(t, f.store.SetChargeStationAuth(f.ctx, newStation, &store.ChargeStationAuth{OrgId: testOrg}))
		f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600, "dry_run": false}`)
		f.charging(newStation, 17, 1)

		f.at(utc(2026, 12, 10, 12, 0))
		assert.ErrorContains(t, f.evaluator.EnforceTimeLimits(f.ctx), "1 of 1 sessions could not be checked")
		assert.Empty(t, f.commands())
		assert.Len(t, f.ruleEvents(), 1)
	})
}

// The pass reads the sessions that run in pages of 500.
func TestEnforceTimeLimitsPagesOverTheSessions(t *testing.T) {
	f, _ := newTimeFixture(t)
	const secondStation = "k7f2.CP003"
	f.station(secondStation, testOrg)
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600}`)
	want := map[string]bool{}
	for i := range 501 {
		for _, stationKey := range []string{testStation, secondStation} {
			n := 1000 + 2*i
			if stationKey == secondStation {
				n++
			}
			want[stationKey+"/"+f.charging(stationKey, n, i+1)] = true
		}
	}

	f.enforce(utc(2026, 12, 10, 12, 0))
	published := f.events.Take(t)
	require.Len(t, published, 1002)
	got := map[string]bool{}
	for _, ev := range published {
		data := eventstest.Data[events.SessionRuleTriggeredData](t, ev)
		got[data.StationKey+"/"+*data.TransactionId] = true
	}
	assert.Equal(t, want, got, "every session once")
	assert.Empty(t, f.commands(), "in dry run")
}

func TestPurgeEvents(t *testing.T) {
	f, _ := newTimeFixture(t)
	f.evaluator.Config.EventRetention = 30 * 24 * time.Hour
	purge := &countingPurge{SessionRuleStore: f.store}
	f.evaluator.Rules = purge
	rule := f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600}`)
	cutoff := testNow.Add(-30 * 24 * time.Hour)
	record := func(key string, createdAt time.Time) {
		t.Helper()
		stored, err := f.store.RecordSessionRuleEvent(f.ctx, &store.SessionRuleEvent{
			OrgId: testOrg, RuleId: rule.Id, Kind: store.SessionRuleKindTimeLimit, Stage: store.SessionRuleStageWarn,
			DryRun: true, DedupeKey: key, StationKey: testStation, CreatedAt: createdAt,
		}, nil)
		require.NoError(t, err)
		require.True(t, stored)
	}
	// more old events than one delete removes
	for i := range 1001 {
		record(fmt.Sprintf("old-%d", i), cutoff.Add(-time.Duration(i+1)*time.Second))
	}
	record("at-the-cutoff", cutoff)
	record("new", testNow.Add(-time.Hour))

	require.NoError(t, f.evaluator.PurgeEvents(f.ctx))
	assert.Equal(t, 2, purge.deletes)
	kept := map[string]bool{}
	for _, evt := range f.ruleEvents() {
		kept[evt.DedupeKey] = true
	}
	assert.Equal(t, map[string]bool{"at-the-cutoff": true, "new": true}, kept)

	// nothing more to delete
	require.NoError(t, f.evaluator.PurgeEvents(f.ctx))
	assert.Equal(t, 3, purge.deletes)
	assert.Len(t, f.ruleEvents(), 2)

	t.Run("the default retention is a year", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		rule := f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600}`)
		for key, createdAt := range map[string]time.Time{
			"older": testNow.Add(-365*24*time.Hour - time.Second), "younger": testNow.Add(-364 * 24 * time.Hour),
		} {
			_, err := f.store.RecordSessionRuleEvent(f.ctx, &store.SessionRuleEvent{
				OrgId: testOrg, RuleId: rule.Id, Kind: store.SessionRuleKindTimeLimit, Stage: store.SessionRuleStageWarn,
				DedupeKey: key, StationKey: testStation, CreatedAt: createdAt,
			}, nil)
			require.NoError(t, err)
		}
		require.NoError(t, f.evaluator.PurgeEvents(f.ctx))
		recorded := f.ruleEvents()
		require.Len(t, recorded, 1)
		assert.Equal(t, "younger", recorded[0].DedupeKey)
	})

	t.Run("a store that fails", func(t *testing.T) {
		f, _ := newTimeFixture(t)
		f.evaluator.Rules = deleteFails{SessionRuleStore: f.store, err: errors.New("the database is down")}
		assert.ErrorContains(t, f.evaluator.PurgeEvents(f.ctx), "the database is down")
		f.evaluator.Rules = deleteFails{SessionRuleStore: f.store, err: store.ErrNotImplemented}
		require.NoError(t, f.evaluator.PurgeEvents(f.ctx))
	})
}

// deleteFails is a store whose events cannot be deleted.
type deleteFails struct {
	store.SessionRuleStore
	err error
}

func (d deleteFails) DeleteSessionRuleEventsBefore(context.Context, time.Time, int) (int, error) {
	return 0, d.err
}

func TestTimeLimitJobs(t *testing.T) {
	e := &sessionrules.Evaluator{}
	job := e.TimeLimitsJob()
	assert.Equal(t, "session-rules-time-limits", job.Name)
	assert.Equal(t, time.Minute, job.Interval)
	assert.NotNil(t, job.Run)
	purge := e.PurgeJob()
	assert.Equal(t, "session-rules-purge", purge.Name)
	assert.Equal(t, 24*time.Hour, purge.Interval)
	assert.NotNil(t, purge.Run)

	e.Config.TimeLimitInterval = 5 * time.Minute
	assert.Equal(t, 5*time.Minute, e.TimeLimitsJob().Interval)
}

func TestNoTimeLimitStopsTheSessionOfAnEmsp(t *testing.T) {
	f, _ := newTimeFixture(t)
	f.timeRule(testOrg, store.SessionRuleScopeOrg, "", `{"max_duration_s": 3600, "warn_before_s": 600, "dry_run": false}`)
	f.charging(testStation, 1, 1)
	f.evaluator.Roaming = roamingTokens{"TAG1": true}

	f.enforce(sessionStart.Add(2 * time.Hour))
	assert.Empty(t, f.commands())
	assert.Empty(t, f.ruleEvents(), "no warning either")

	f.evaluator.Roaming = roamingTokens{"another": true}
	f.enforce(sessionStart.Add(2 * time.Hour))
	assert.Len(t, f.commands(), 1, "the same session of a token of the org is stopped")
}
