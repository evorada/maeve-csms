// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	clockTest "k8s.io/utils/clock/testing"
)

const statusOrg = "0193b2c4-0000-7000-8000-0000000000a1"

// statusOrgs gives every charge station to one org.
type statusOrgs string

func (o statusOrgs) OrgIdForStationKey(context.Context, string) (string, error) {
	return string(o), nil
}

type statusFixture struct {
	clock   *clockTest.FakePassiveClock
	engine  *inmemory.Store
	events  *eventstest.Fixture
	handler handlers.StatusNotificationHandler
}

func newStatusFixture() *statusFixture {
	clk := clockTest.NewFakePassiveClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	engine := inmemory.NewStore(clk)
	domainEvents := eventstest.New(engine, statusOrg, clk)
	return &statusFixture{
		clock:  clk,
		engine: engine,
		events: domainEvents,
		handler: handlers.StatusNotificationHandler{Recorder: &status.Recorder{
			Status: engine, History: engine, Orgs: statusOrgs(statusOrg), Clock: clk,
			Events: domainEvents.Events, Tx: domainEvents.Tx,
		}},
	}
}

func (f *statusFixture) notify(t *testing.T, evseId, connectorId int, connectorStatus types.ConnectorStatusEnumType) {
	t.Helper()
	got, err := f.handler.HandleCall(context.Background(), "cs001", &types.StatusNotificationRequestJson{
		Timestamp:       f.clock.Now().Format(time.RFC3339),
		EvseId:          evseId,
		ConnectorId:     connectorId,
		ConnectorStatus: connectorStatus,
	})
	require.NoError(t, err)
	assert.Equal(t, &types.StatusNotificationResponseJson{}, got)
}

func (f *statusFixture) history(t *testing.T) []*store.StatusHistoryEntry {
	t.Helper()
	page, err := f.engine.ListStatusHistory(context.Background(), store.StatusHistoryQuery{
		OrgId: statusOrg, StationKey: "cs001", From: f.clock.Now().Add(-time.Hour), To: f.clock.Now().Add(time.Hour),
		Limit: store.MaxStatusHistoryQueryLimit,
	})
	require.NoError(t, err)
	return page.Entries
}

func TestStatusNotificationMapsEveryStatus(t *testing.T) {
	for reported, stored := range map[types.ConnectorStatusEnumType]store.ConnectorStatusType{
		types.ConnectorStatusEnumTypeAvailable:   store.ConnectorStatusAvailable,
		types.ConnectorStatusEnumTypeOccupied:    store.ConnectorStatusOccupied,
		types.ConnectorStatusEnumTypeReserved:    store.ConnectorStatusReserved,
		types.ConnectorStatusEnumTypeUnavailable: store.ConnectorStatusUnavailable,
		types.ConnectorStatusEnumTypeFaulted:     store.ConnectorStatusFaulted,
		"Charging":                               store.ConnectorStatusUnavailable, // not a status of OCPP 2.0.1
	} {
		t.Run(string(reported), func(t *testing.T) {
			f := newStatusFixture()
			f.notify(t, 1, 2, reported)

			current, err := f.engine.GetEvseConnectorStatus(context.Background(), "cs001", 1, 2)
			require.NoError(t, err)
			assert.Equal(t, stored, current.Status)
			assert.Equal(t, store.ConnectorErrorCodeNoError, current.ErrorCode)
		})
	}
}

// The status goes to the status store with its EVSE, gets an entry in the history and an
// event, and is no setting of the charge station any more.
func TestStatusNotificationStoresTheStatusOfTheConnectorOfTheEvse(t *testing.T) {
	f := newStatusFixture()
	stationTime := f.clock.Now()
	f.notify(t, 1, 2, types.ConnectorStatusEnumTypeOccupied)

	current, err := f.engine.GetEvseConnectorStatus(context.Background(), "cs001", 1, 2)
	require.NoError(t, err)
	assert.Equal(t, &store.ConnectorStatus{
		ChargeStationId: "cs001",
		EvseId:          1,
		ConnectorId:     2,
		Status:          store.ConnectorStatusOccupied,
		ErrorCode:       store.ConnectorErrorCodeNoError,
		Timestamp:       &stationTime,
		UpdatedAt:       current.UpdatedAt,
	}, current)

	history := f.history(t)
	require.Len(t, history, 1)
	assert.Equal(t, 1, history[0].EvseId)
	assert.Equal(t, 2, history[0].ConnectorId)
	assert.Equal(t, "Occupied", history[0].Status)
	assert.Equal(t, stationTime, history[0].EffectiveAt)

	evs := f.events.Take(t)
	require.Len(t, evs, 1)
	assert.Equal(t, "urn:cpms:"+statusOrg+":connector/cs001#1.2", evs[0].Subject)
	data := eventstest.Data[events.ConnectorStatusChangedData](t, evs[0])
	assert.Equal(t, 1, data.EvseId)
	assert.Equal(t, 2, data.ConnectorId)
	assert.Equal(t, "Occupied", data.Status)

	settings, err := f.engine.LookupChargeStationSettings(context.Background(), "cs001")
	require.NoError(t, err)
	assert.Nil(t, settings, "no settings key")
}

func TestStatusNotificationOfTheSameStatusAddsNoHistory(t *testing.T) {
	f := newStatusFixture()
	f.notify(t, 1, 1, types.ConnectorStatusEnumTypeAvailable)
	f.clock.SetTime(f.clock.Now().Add(time.Minute))
	f.notify(t, 1, 1, types.ConnectorStatusEnumTypeAvailable)

	assert.Len(t, f.history(t), 1)
	assert.Len(t, f.events.Take(t), 1)
}

// Connector 1 of EVSE 1 and connector 1 of EVSE 2 are two connectors.
func TestStatusNotificationKeepsTheConnectorsOfEachEvseApart(t *testing.T) {
	f := newStatusFixture()
	f.notify(t, 1, 1, types.ConnectorStatusEnumTypeOccupied)
	f.notify(t, 2, 1, types.ConnectorStatusEnumTypeAvailable)

	statuses, err := f.engine.ListConnectorStatuses(context.Background(), "cs001")
	require.NoError(t, err)
	require.Len(t, statuses, 2)
	assert.Equal(t, []int{1, 2}, []int{statuses[0].EvseId, statuses[1].EvseId})
	assert.Equal(t, store.ConnectorStatusOccupied, statuses[0].Status)
	assert.Equal(t, store.ConnectorStatusAvailable, statuses[1].Status)
}

// failingConnectorStatuses fails every write of a connector status.
type failingConnectorStatuses struct {
	store.StatusStore
}

func (failingConnectorStatuses) SetConnectorStatus(context.Context, string, int, *store.ConnectorStatus) error {
	return errors.New("database is down")
}

func TestStatusNotificationIsAnErrorWhenTheStatusCannotBeStored(t *testing.T) {
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))
	handler := handlers.StatusNotificationHandler{Recorder: &status.Recorder{
		Status: failingConnectorStatuses{StatusStore: engine}, Events: events.NopEmitter{}, Tx: engine,
	}}

	_, err := handler.HandleCall(context.Background(), "cs001", &types.StatusNotificationRequestJson{
		Timestamp: "2026-12-20T10:00:00Z", EvseId: 1, ConnectorId: 1, ConnectorStatus: types.ConnectorStatusEnumTypeAvailable,
	})
	assert.ErrorContains(t, err, "database is down")
}

func TestStatusNotificationWithATimestampThatCannotBeReadHasNone(t *testing.T) {
	f := newStatusFixture()
	_, err := f.handler.HandleCall(context.Background(), "cs001", &types.StatusNotificationRequestJson{
		Timestamp: "yesterday", EvseId: 1, ConnectorId: 1, ConnectorStatus: types.ConnectorStatusEnumTypeAvailable,
	})
	require.NoError(t, err)

	current, err := f.engine.GetEvseConnectorStatus(context.Background(), "cs001", 1, 1)
	require.NoError(t, err)
	assert.Nil(t, current.Timestamp)
	assert.Equal(t, f.clock.Now(), f.history(t)[0].EffectiveAt, "the time of the manager")
}
