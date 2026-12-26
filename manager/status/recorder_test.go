// SPDX-License-Identifier: Apache-2.0

package status_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	orgA       = "0193b2c4-0000-7000-8000-0000000000a1"
	orgB       = "0193b2c4-0000-7000-8000-0000000000b2"
	stationKey = "k7f2.CP001"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T {
	return &v
}

// stationOrgs is the org that owns every charge station, or the error of looking it up.
type stationOrgs struct {
	orgId string
	err   error
	asked int
}

func (o *stationOrgs) OrgIdForStationKey(context.Context, string) (string, error) {
	o.asked++
	return o.orgId, o.err
}

// failingHistory is a status history whose appends fail.
type failingHistory struct {
	store.StatusHistoryStore
	err error
}

func (h failingHistory) AppendStatusHistory(context.Context, *store.StatusHistoryEntry) error {
	return h.err
}

// writtenStatuses keeps the statuses that are written to a status store, as they were
// given: the in-memory store sets the time of the update itself.
type writtenStatuses struct {
	store.StatusStore
	written []*store.ConnectorStatus
}

func (w *writtenStatuses) SetConnectorStatus(ctx context.Context, chargeStationId string, connectorId int, connectorStatus *store.ConnectorStatus) error {
	w.written = append(w.written, connectorStatus)
	return w.StatusStore.SetConnectorStatus(ctx, chargeStationId, connectorId, connectorStatus)
}

type fixture struct {
	clock    *clockTest.FakePassiveClock
	engine   *inmemory.Store
	written  *writtenStatuses
	orgs     *stationOrgs
	events   *eventstest.Fixture
	recorder *status.Recorder
}

func newFixture() *fixture {
	clk := clockTest.NewFakePassiveClock(t0)
	engine := inmemory.NewStore(clk)
	orgs := &stationOrgs{orgId: orgA}
	written := &writtenStatuses{StatusStore: engine}
	domainEvents := eventstest.New(engine, orgA, clk)
	return &fixture{
		clock:   clk,
		engine:  engine,
		written: written,
		orgs:    orgs,
		events:  domainEvents,
		recorder: &status.Recorder{
			Status:  written,
			History: engine,
			Orgs:    orgs,
			Clock:   clk,
			Events:  domainEvents.Events,
			Tx:      domainEvents.Tx,
		},
	}
}

func update(connectorId int, connectorStatus store.ConnectorStatusType) status.ConnectorStatusUpdate {
	return status.ConnectorStatusUpdate{ConnectorId: connectorId, Status: connectorStatus, ErrorCode: store.ConnectorErrorCodeNoError}
}

// record records a status and returns whether it was a change.
func (f *fixture) record(t *testing.T, u status.ConnectorStatusUpdate) bool {
	t.Helper()
	changed, err := f.recorder.RecordConnectorStatus(context.Background(), stationKey, u)
	require.NoError(t, err)
	return changed
}

// history returns the entries of the station that belong to the org, the oldest first.
func (f *fixture) history(t *testing.T, orgId string) []*store.StatusHistoryEntry {
	t.Helper()
	page, err := f.engine.ListStatusHistory(context.Background(), store.StatusHistoryQuery{
		OrgId: orgId, StationKey: stationKey, From: t0.AddDate(0, 0, -30), To: t0.AddDate(0, 0, 30),
		Limit: store.MaxStatusHistoryQueryLimit,
	})
	require.NoError(t, err)
	entries := page.Entries
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries
}

// statuses returns the history of the org as "connector status", the oldest first.
func (f *fixture) statuses(t *testing.T, orgId string) []string {
	t.Helper()
	lines := []string{}
	for _, e := range f.history(t, orgId) {
		lines = append(lines, fmt.Sprintf("%d %s", e.ConnectorId, e.Status))
	}
	return lines
}

func (f *fixture) current(t *testing.T, connectorId int) *store.ConnectorStatus {
	t.Helper()
	current, err := f.engine.GetConnectorStatus(context.Background(), stationKey, connectorId)
	require.NoError(t, err)
	return current
}

func TestTheFirstStatusOfAConnectorIsAChange(t *testing.T) {
	f := newFixture()
	stationTime := t0.Add(-90 * time.Second)

	changed := f.record(t, status.ConnectorStatusUpdate{
		ConnectorId:      2,
		Status:           store.ConnectorStatusFaulted,
		ErrorCode:        store.ConnectorErrorCodeGroundFailure,
		Info:             ptr("door open"),
		VendorId:         ptr("Acme"),
		VendorErrorCode:  ptr("E42"),
		StationTimestamp: &stationTime,
	})
	assert.True(t, changed)

	// the current status
	current := f.current(t, 2)
	assert.Equal(t, store.ConnectorStatusFaulted, current.Status)
	assert.Equal(t, store.ConnectorErrorCodeGroundFailure, current.ErrorCode)
	assert.Equal(t, "door open", *current.Info)
	require.Len(t, f.written.written, 1)
	assert.Equal(t, &store.ConnectorStatus{
		ChargeStationId: stationKey,
		ConnectorId:     2,
		Status:          store.ConnectorStatusFaulted,
		ErrorCode:       store.ConnectorErrorCodeGroundFailure,
		Info:            ptr("door open"),
		Timestamp:       &stationTime,
		VendorErrorCode: ptr("E42"),
		VendorId:        ptr("Acme"),
		UpdatedAt:       t0,
	}, f.written.written[0])

	// its entry in the history, of the org that owns the station
	history := f.history(t, orgA)
	require.Len(t, history, 1)
	assert.Equal(t, &store.StatusHistoryEntry{
		Id:               history[0].Id,
		OrgId:            orgA,
		StationKey:       stationKey,
		EvseId:           0,
		ConnectorId:      2,
		Kind:             store.StatusHistoryKindConnector,
		Status:           "Faulted",
		ErrorCode:        ptr("GroundFailure"),
		Info:             ptr("door open"),
		VendorId:         ptr("Acme"),
		VendorErrorCode:  ptr("E42"),
		StationTimestamp: &stationTime,
		EffectiveAt:      stationTime,
		RecordedAt:       t0,
	}, history[0])

	// and its event
	evs := f.events.Take(t)
	require.Len(t, evs, 1)
	assert.Equal(t, "connector.status_changed", evs[0].Type)
	assert.Equal(t, "urn:cpms:"+orgA+":connector/"+stationKey+"#2", evs[0].Subject)
	assert.Equal(t, "station:"+stationKey, evs[0].Actor)
	assert.Equal(t, events.ConnectorStatusChangedData{
		StationKey:      stationKey,
		StationId:       "CP001",
		EvseId:          2, // OCPP 1.6 has no EVSEs: the connector id
		ConnectorId:     2,
		Status:          "Faulted",
		ErrorCode:       "GroundFailure",
		Info:            ptr("door open"),
		VendorId:        ptr("Acme"),
		VendorErrorCode: ptr("E42"),
		Timestamp:       stationTime,
	}, eventstest.Data[events.ConnectorStatusChangedData](t, evs[0]))
}

func TestTheSameStatusAgainIsNoChange(t *testing.T) {
	f := newFixture()
	require.True(t, f.record(t, update(1, store.ConnectorStatusAvailable)))
	f.events.Take(t)

	// a station repeats its statuses after every boot, sometimes with other words
	f.clock.SetTime(t0.Add(time.Hour))
	again := update(1, store.ConnectorStatusAvailable)
	again.Info = ptr("after boot")
	assert.False(t, f.record(t, again))

	assert.Equal(t, []string{"1 Available"}, f.statuses(t, orgA), "no second entry")
	assert.Empty(t, f.events.Take(t), "no event")
	// the current status is written all the same
	assert.Equal(t, "after boot", *f.current(t, 1).Info)
	require.Len(t, f.written.written, 2)
	assert.Equal(t, t0.Add(time.Hour), f.written.written[1].UpdatedAt)
}

func TestWhatIsAChange(t *testing.T) {
	faulted := func(errorCode store.ConnectorErrorCode, vendorErrorCode *string) status.ConnectorStatusUpdate {
		return status.ConnectorStatusUpdate{ConnectorId: 1, Status: store.ConnectorStatusFaulted, ErrorCode: errorCode, VendorErrorCode: vendorErrorCode}
	}
	for name, c := range map[string]struct {
		first, second status.ConnectorStatusUpdate
		changed       bool
	}{
		"another status": {update(1, store.ConnectorStatusAvailable), update(1, store.ConnectorStatusCharging), true},
		"another error code": {
			faulted(store.ConnectorErrorCodeGroundFailure, nil), faulted(store.ConnectorErrorCodeOverVoltage, nil), true,
		},
		"another vendor error code": {
			faulted(store.ConnectorErrorCodeOtherError, ptr("E1")), faulted(store.ConnectorErrorCodeOtherError, ptr("E2")), true,
		},
		"a vendor error code where there was none": {
			faulted(store.ConnectorErrorCodeOtherError, nil), faulted(store.ConnectorErrorCodeOtherError, ptr("E1")), true,
		},
		"no vendor error code any more": {
			faulted(store.ConnectorErrorCodeOtherError, ptr("E1")), faulted(store.ConnectorErrorCodeOtherError, nil), true,
		},
		"an empty vendor error code is none": {
			faulted(store.ConnectorErrorCodeOtherError, nil), faulted(store.ConnectorErrorCodeOtherError, ptr("")), false,
		},
		"another info, vendor or time is no change": {
			status.ConnectorStatusUpdate{ConnectorId: 1, Status: store.ConnectorStatusAvailable, ErrorCode: store.ConnectorErrorCodeNoError,
				Info: ptr("a"), VendorId: ptr("Acme"), StationTimestamp: ptr(t0.Add(-time.Minute))},
			status.ConnectorStatusUpdate{ConnectorId: 1, Status: store.ConnectorStatusAvailable, ErrorCode: store.ConnectorErrorCodeNoError,
				Info: ptr("b"), VendorId: ptr("Other"), StationTimestamp: ptr(t0)},
			false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			require.True(t, f.record(t, c.first))
			f.events.Take(t)

			assert.Equal(t, c.changed, f.record(t, c.second))

			want := 1
			if c.changed {
				want = 2
			}
			assert.Len(t, f.history(t, orgA), want, "an entry for a change only")
			assert.Len(t, f.events.Take(t), want-1, "an event for a change only")
		})
	}
}

func TestEachConnectorHasItsOwnHistory(t *testing.T) {
	f := newFixture()
	for _, u := range []status.ConnectorStatusUpdate{
		update(0, store.ConnectorStatusAvailable),
		update(1, store.ConnectorStatusAvailable),
		update(2, store.ConnectorStatusAvailable),
		update(1, store.ConnectorStatusPreparing),
		update(2, store.ConnectorStatusAvailable), // no change
		update(1, store.ConnectorStatusCharging),
		update(0, store.ConnectorStatusAvailable), // no change
	} {
		f.clock.SetTime(f.clock.Now().Add(time.Second))
		f.record(t, u)
	}

	assert.Equal(t, []string{"0 Available", "1 Available", "2 Available", "1 Preparing", "1 Charging"}, f.statuses(t, orgA))
	evs := f.events.Take(t)
	require.Len(t, evs, 5)
	last := eventstest.Data[events.ConnectorStatusChangedData](t, evs[4])
	assert.Equal(t, "Charging", last.Status)
	assert.Equal(t, "Preparing", last.PreviousStatus)
}

// OCPP 2.0.1 numbers the connectors within each EVSE: connector 1 of EVSE 1 and
// connector 1 of EVSE 2 are two connectors, each with its status, history and events.
func TestTheConnectorsOfEachEvseHaveTheirOwnStatus(t *testing.T) {
	f := newFixture()
	evse := func(evseId, connectorId int, connectorStatus store.ConnectorStatusType) status.ConnectorStatusUpdate {
		u := update(connectorId, connectorStatus)
		u.EvseId = evseId
		return u
	}
	for _, u := range []status.ConnectorStatusUpdate{
		evse(1, 1, store.ConnectorStatusAvailable),
		evse(2, 1, store.ConnectorStatusAvailable),
		evse(2, 2, store.ConnectorStatusAvailable),
		evse(1, 1, store.ConnectorStatusOccupied),
		evse(2, 1, store.ConnectorStatusAvailable), // no change: EVSE 1 changed, not EVSE 2
	} {
		f.clock.SetTime(f.clock.Now().Add(time.Second))
		f.record(t, u)
	}

	statuses, err := f.engine.ListConnectorStatuses(context.Background(), stationKey)
	require.NoError(t, err)
	got := []string{}
	for _, s := range statuses {
		got = append(got, fmt.Sprintf("%d/%d %s", s.EvseId, s.ConnectorId, s.Status))
	}
	assert.Equal(t, []string{"1/1 Occupied", "2/1 Available", "2/2 Available"}, got)

	entries := []string{}
	for _, e := range f.history(t, orgA) {
		entries = append(entries, fmt.Sprintf("%d/%d %s", e.EvseId, e.ConnectorId, e.Status))
	}
	assert.Equal(t, []string{"1/1 Available", "2/1 Available", "2/2 Available", "1/1 Occupied"}, entries)

	evs := f.events.Take(t)
	require.Len(t, evs, 4)
	subjects := []string{}
	for _, ev := range evs {
		subjects = append(subjects, ev.Subject)
	}
	prefix := "urn:cpms:" + orgA + ":connector/" + stationKey
	assert.Equal(t, []string{prefix + "#1", prefix + "#2", prefix + "#2.2", prefix + "#1"}, subjects)
	last := eventstest.Data[events.ConnectorStatusChangedData](t, evs[3])
	assert.Equal(t, 1, last.EvseId)
	assert.Equal(t, 1, last.ConnectorId)
	assert.Equal(t, "Occupied", last.Status)
	assert.Equal(t, "Available", last.PreviousStatus)
}

func TestTheTimeOfAnEntryIsTheTimeOfTheStationWhenItIsPlausible(t *testing.T) {
	for name, c := range map[string]struct {
		stationTime *time.Time
		want        time.Time
	}{
		"no time of the station":       {nil, t0},
		"3 hours ago: a queued status": {ptr(t0.Add(-3 * time.Hour)), t0.Add(-3 * time.Hour)},
		"24 hours ago":                 {ptr(t0.Add(-24 * time.Hour)), t0.Add(-24 * time.Hour)},
		"more than 24 hours ago":       {ptr(t0.Add(-24*time.Hour - time.Second)), t0},
		"5 minutes ahead":              {ptr(t0.Add(5 * time.Minute)), t0.Add(5 * time.Minute)},
		"10 minutes ahead":             {ptr(t0.Add(10 * time.Minute)), t0},
		"1970: a clock that was reset": {ptr(time.Unix(0, 0)), t0},
		"another zone":                 {ptr(t0.Add(-time.Hour).In(time.FixedZone("CET", 3600))), t0.Add(-time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			u := update(1, store.ConnectorStatusAvailable)
			u.StationTimestamp = c.stationTime
			f.record(t, u)

			history := f.history(t, orgA)
			require.Len(t, history, 1)
			assert.Equal(t, c.want, history[0].EffectiveAt)
			assert.Equal(t, t0, history[0].RecordedAt)
			// what the station said is kept as it said it
			if c.stationTime == nil {
				assert.Nil(t, history[0].StationTimestamp)
			} else {
				require.NotNil(t, history[0].StationTimestamp)
				assert.True(t, c.stationTime.Equal(*history[0].StationTimestamp))
			}
			// the event keeps the time of the station, as before
			evs := f.events.Take(t)
			require.Len(t, evs, 1)
			wantEvent := t0
			if c.stationTime != nil {
				wantEvent = c.stationTime.UTC()
			}
			assert.Equal(t, wantEvent, eventstest.Data[events.ConnectorStatusChangedData](t, evs[0]).Timestamp)
		})
	}

	assert.Equal(t, t0, status.EffectiveAt(t0, &time.Time{}), "a zero time is no time")
}

func TestAnEntryStaysWithTheOrgThatOwnedTheStation(t *testing.T) {
	f := newFixture()
	f.record(t, update(1, store.ConnectorStatusAvailable))
	f.record(t, update(1, store.ConnectorStatusCharging))

	// the station moves to another org
	f.orgs.orgId = orgB
	f.clock.SetTime(t0.Add(time.Hour))
	f.record(t, update(1, store.ConnectorStatusFinishing))
	require.NoError(t, f.recorder.RecordConnectivity(context.Background(), stationKey, false, t0.Add(2*time.Hour)))

	assert.Equal(t, []string{"1 Available", "1 Charging"}, f.statuses(t, orgA))
	assert.Equal(t, []string{"1 Finishing", "0 Disconnected"}, f.statuses(t, orgB))
}

func TestAStationOfNoOrgHasNoHistory(t *testing.T) {
	f := newFixture()
	f.orgs.orgId, f.orgs.err = "", msglog.ErrUnknownOrg

	assert.True(t, f.record(t, update(1, store.ConnectorStatusAvailable)))
	require.NoError(t, f.recorder.RecordConnectivity(context.Background(), stationKey, true, t0))

	assert.Equal(t, store.ConnectorStatusAvailable, f.current(t, 1).Status, "the status is stored")
	assert.Len(t, f.events.Take(t), 1, "and its event emitted")
	assert.Empty(t, f.history(t, orgA))
}

func TestWithoutAHistoryTheStatusesAreStoredAllTheSame(t *testing.T) {
	for name, change := range map[string]func(f *fixture){
		"no history store": func(f *fixture) { f.recorder.History = nil },
		"no org resolver":  func(f *fixture) { f.recorder.Orgs = nil },
		"a store that keeps no history (firestore)": func(f *fixture) {
			f.recorder.History = failingHistory{err: fmt.Errorf("AppendStatusHistory: %w", store.ErrNotImplemented)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			change(f)

			assert.True(t, f.record(t, update(1, store.ConnectorStatusAvailable)))
			assert.True(t, f.record(t, update(1, store.ConnectorStatusCharging)))
			assert.False(t, f.record(t, update(1, store.ConnectorStatusCharging)))
			require.NoError(t, f.recorder.RecordConnectivity(context.Background(), stationKey, true, t0))

			assert.Equal(t, store.ConnectorStatusCharging, f.current(t, 1).Status)
			assert.Len(t, f.events.Take(t), 2)
			assert.Empty(t, f.history(t, orgA))
		})
	}
}

// A connector id that the history cannot hold does not refuse what the station reports:
// the schema of OCPP 1.6 allows any integer.
func TestAStatusThatTheHistoryCannotHoldIsStoredWithoutAnEntry(t *testing.T) {
	f := newFixture()

	assert.True(t, f.record(t, update(-1, store.ConnectorStatusAvailable)))

	assert.Equal(t, store.ConnectorStatusAvailable, f.current(t, -1).Status)
	assert.Len(t, f.events.Take(t), 1)
	assert.Empty(t, f.history(t, orgA))
}

var errHistory = errors.New("history failed")

// The status, its entry and its event are written together or not at all: an entry or an
// org that cannot be had fails the report, and its event with it.
func TestAStatusFailsWhenItsEntryCannotBeWritten(t *testing.T) {
	for name, change := range map[string]func(f *fixture){
		"the history cannot be written":        func(f *fixture) { f.recorder.History = failingHistory{err: errHistory} },
		"the org of the station cannot be had": func(f *fixture) { f.orgs.orgId, f.orgs.err = "", errHistory },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			change(f)

			changed, err := f.recorder.RecordConnectorStatus(context.Background(), stationKey, update(1, store.ConnectorStatusAvailable))
			require.ErrorIs(t, err, errHistory)
			assert.False(t, changed)
			assert.Empty(t, f.events.Take(t), "no event without its entry")

			err = f.recorder.RecordConnectivity(context.Background(), stationKey, true, t0)
			assert.ErrorIs(t, err, errHistory)
		})
	}
}

func TestAStatusFailsWhenItsEventCannotBeStored(t *testing.T) {
	f := newFixture()
	errOutbox := errors.New("outbox failed")
	f.events.Events.Err = errOutbox

	changed, err := f.recorder.RecordConnectorStatus(context.Background(), stationKey, update(1, store.ConnectorStatusAvailable))
	require.ErrorIs(t, err, errOutbox)
	assert.False(t, changed)
}

// The org of a station is only asked for a change: a status that is repeated costs no
// lookup.
func TestTheOrgIsOnlyLookedUpForAChange(t *testing.T) {
	f := newFixture()
	f.record(t, update(1, store.ConnectorStatusAvailable))
	require.Equal(t, 1, f.orgs.asked)

	f.record(t, update(1, store.ConnectorStatusAvailable))
	f.record(t, update(1, store.ConnectorStatusAvailable))
	assert.Equal(t, 1, f.orgs.asked)
}

func TestConnectivityIsRecorded(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	connectedAt := t0.Add(-2 * time.Minute)
	f.clock.SetTime(t0.Add(time.Second))

	require.NoError(t, f.recorder.RecordConnectivity(ctx, stationKey, true, connectedAt))
	// the time of a connection is the time of the gateway, however old
	require.NoError(t, f.recorder.RecordConnectivity(ctx, stationKey, false, t0.AddDate(0, 0, -3)))
	// without a time: now
	require.NoError(t, f.recorder.RecordConnectivity(ctx, stationKey, true, time.Time{}))

	history := f.history(t, orgA)
	require.Len(t, history, 3)
	assert.Equal(t, &store.StatusHistoryEntry{
		Id: history[1].Id, OrgId: orgA, StationKey: stationKey, Kind: store.StatusHistoryKindConnectivity,
		Status: store.ConnectivityConnected, EffectiveAt: connectedAt, RecordedAt: t0.Add(time.Second),
	}, history[1])
	assert.Equal(t, store.ConnectivityDisconnected, history[0].Status)
	assert.Equal(t, t0.AddDate(0, 0, -3), history[0].EffectiveAt)
	assert.Equal(t, store.ConnectivityConnected, history[2].Status)
	assert.Equal(t, t0.Add(time.Second), history[2].EffectiveAt)
	assert.Empty(t, f.events.Take(t), "the events of the connections are those of the tracker")

	var none *status.Recorder
	assert.NoError(t, none.RecordConnectivity(ctx, stationKey, true, t0), "no recorder records nothing")
}

func TestARecorderWithoutAClockUsesTheRealOne(t *testing.T) {
	f := newFixture()
	f.recorder.Clock = nil
	before := time.Now()

	f.record(t, update(1, store.ConnectorStatusAvailable))

	require.Len(t, f.written.written, 1)
	assert.False(t, f.written.written[0].UpdatedAt.Before(before))
	entry, err := f.engine.LastStatusBefore(context.Background(), orgA, stationKey, store.StatusHistoryKindConnector, 0, 1, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.False(t, entry.RecordedAt.Before(before.Truncate(time.Microsecond)))
	assert.Equal(t, entry.RecordedAt, entry.EffectiveAt)
}
