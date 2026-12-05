// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/connectivity"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// The tests in this file check that the recorder of the statuses writes the status of a
// connector, its entry in the status history and its domain event in one PostgreSQL
// transaction, and the entry of a connection in the transaction of its change: they are
// stored together or not at all.

const statusRecorderStation = "k7f2.cs001"

// orgOfEveryStation gives every charge station to one org.
type orgOfEveryStation string

func (o orgOfEveryStation) OrgIdForStationKey(context.Context, string) (string, error) {
	return string(o), nil
}

var errHistoryFailed = errors.New("history failed")

// failingStatusHistory writes the entries in the transaction and then fails, so the
// rollback has to undo them.
type failingStatusHistory struct {
	store.StatusHistoryStore
}

func (h failingStatusHistory) AppendStatusHistory(ctx context.Context, entry *store.StatusHistoryEntry) error {
	if err := h.StatusHistoryStore.AppendStatusHistory(ctx, entry); err != nil {
		return err
	}
	return errHistoryFailed
}

func statusRecorder(fixture *eventstest.Fixture, history store.StatusHistoryStore) *status.Recorder {
	return &status.Recorder{
		Status:  testStore,
		History: history,
		Orgs:    orgOfEveryStation(testOrgA),
		Clock:   clockTest.NewFakePassiveClock(statusHistoryDay.Add(9 * time.Hour)),
		Events:  fixture.Events,
		Tx:      fixture.Tx,
	}
}

func reportStatus(recorder *status.Recorder, reported store.ConnectorStatusType) (bool, error) {
	return recorder.RecordConnectorStatus(context.Background(), statusRecorderStation, status.ConnectorStatusUpdate{
		ConnectorId: 1, Status: reported, ErrorCode: store.ConnectorErrorCodeNoError,
	})
}

func currentStatuses(t *testing.T) []store.ConnectorStatusType {
	t.Helper()
	statuses, err := testStore.ListConnectorStatuses(context.Background(), statusRecorderStation)
	require.NoError(t, err)
	current := []store.ConnectorStatusType{}
	for _, s := range statuses {
		current = append(current, s.Status)
	}
	return current
}

// connectionHistory is the entries of the connections of the station, the oldest first.
func connectionHistory(t *testing.T) []string {
	t.Helper()
	entries, err := testStore.ListStatusHistoryRange(context.Background(), testOrgA, statusRecorderStation,
		store.StatusHistoryKindConnectivity, 0, 0, statusHistoryDay, statusHistoryDay.AddDate(0, 0, 1))
	require.NoError(t, err)
	history := []string{}
	for _, e := range entries {
		history = append(history, e.Status+" "+e.EffectiveAt.Format("15:04:05"))
	}
	return history
}

func TestStatusRecorder_StoresTheStatusItsEntryAndItsEventTogether(t *testing.T) {
	defer truncateAll(t)
	recorder := statusRecorder(ocpp16EventsFixture(), testStore)

	changed, err := reportStatus(recorder, store.ConnectorStatusAvailable)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, []string{"Available"}, statusHistoryOf(t, testStore))
	assert.Equal(t, 1, outboxRows(t))

	// the same status again: the current status is written, nothing else
	changed, err = reportStatus(recorder, store.ConnectorStatusAvailable)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, []string{"Available"}, statusHistoryOf(t, testStore))
	assert.Equal(t, 1, outboxRows(t))

	changed, err = reportStatus(recorder, store.ConnectorStatusCharging)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, []string{"Available", "Charging"}, statusHistoryOf(t, testStore))
	assert.Equal(t, 2, outboxRows(t))
	assert.Equal(t, []store.ConnectorStatusType{store.ConnectorStatusCharging}, currentStatuses(t))
	requireNoOpenTransaction(t)
}

func TestStatusRecorder_AStatusWhoseEventFailsStoresNothing(t *testing.T) {
	defer truncateAll(t)
	recorder := statusRecorder(failingOutboxFixture(), testStore)

	_, err := reportStatus(recorder, store.ConnectorStatusAvailable)

	require.ErrorIs(t, err, errAppendFailed)
	assert.Empty(t, currentStatuses(t))
	assert.Empty(t, statusHistoryOf(t, testStore))
	assert.Zero(t, outboxRows(t))
	requireNoOpenTransaction(t)
}

func TestStatusRecorder_AStatusWhoseEntryFailsStoresNothing(t *testing.T) {
	defer truncateAll(t)
	fixture := ocpp16EventsFixture()
	_, err := reportStatus(statusRecorder(fixture, testStore), store.ConnectorStatusAvailable)
	require.NoError(t, err)

	_, err = reportStatus(statusRecorder(fixture, failingStatusHistory{testStore}), store.ConnectorStatusFaulted)

	require.ErrorIs(t, err, errHistoryFailed)
	// the status, the history and the outbox are what they were
	assert.Equal(t, []store.ConnectorStatusType{store.ConnectorStatusAvailable}, currentStatuses(t))
	assert.Equal(t, []string{"Available"}, statusHistoryOf(t, testStore))
	assert.Equal(t, 1, outboxRows(t))
	requireNoOpenTransaction(t)
}

func TestStatusRecorder_TheEntryOfAConnectionIsWrittenWithItsChange(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()
	at := statusHistoryDay.Add(9 * time.Hour)
	tracker := func(fixture *eventstest.Fixture, history store.StatusHistoryStore) *connectivity.Tracker {
		return &connectivity.Tracker{
			Store:          testStore,
			Tx:             fixture.Tx,
			Events:         fixture.Events,
			Clock:          clockTest.NewFakePassiveClock(at.Add(time.Hour)),
			SeenWriteEvery: 30 * time.Second,
			StaleAfter:     5 * time.Minute,
			History:        statusRecorder(fixture, history),
		}
	}
	event := func(eventType, connectionId string, at time.Time) *transport.ConnectionEvent {
		return &transport.ConnectionEvent{
			Type: eventType, StationKey: statusRecorderStation, OcppVersion: "ocpp1.6",
			ConnectionId: connectionId, GatewayId: "gateway-0", At: at,
		}
	}
	connected := func() bool {
		stationStatus, err := testStore.GetChargeStationStatus(ctx, statusRecorderStation)
		if errors.Is(err, store.ErrNotFound) {
			// rolled back with the transaction of the connection
			return false
		}
		require.NoError(t, err)
		return stationStatus.Connected
	}

	// a connection whose entry cannot be written is not recorded, and has no event
	tracker(ocpp16EventsFixture(), failingStatusHistory{testStore}).HandleConnectionEvent(ctx, event(transport.ConnectionEventConnected, "conn-a", at))
	assert.False(t, connected())
	assert.Empty(t, connectionHistory(t))
	assert.Zero(t, outboxRows(t))

	// nor is one whose event cannot be stored
	tracker(failingOutboxFixture(), testStore).HandleConnectionEvent(ctx, event(transport.ConnectionEventConnected, "conn-a", at))
	assert.False(t, connected())
	assert.Empty(t, connectionHistory(t))
	assert.Zero(t, outboxRows(t))

	// the change, its entry and its event
	working := tracker(ocpp16EventsFixture(), testStore)
	working.HandleConnectionEvent(ctx, event(transport.ConnectionEventConnected, "conn-a", at))
	assert.True(t, connected())
	assert.Equal(t, []string{"Connected 09:00:00"}, connectionHistory(t))
	assert.Equal(t, 1, outboxRows(t))

	// an event that changes nothing leaves no entry
	working.HandleConnectionEvent(ctx, event(transport.ConnectionEventAlive, "conn-a", at.Add(time.Minute)))
	working.HandleConnectionEvent(ctx, event(transport.ConnectionEventDisconnected, "conn-older", at.Add(2*time.Minute)))
	assert.Equal(t, []string{"Connected 09:00:00"}, connectionHistory(t))

	// the sweep: the station showed no sign of life for an hour
	require.NoError(t, working.SweepStale(ctx))
	assert.False(t, connected())
	assert.Equal(t, []string{"Connected 09:00:00", "Disconnected 10:00:00"}, connectionHistory(t))
	assert.Equal(t, 2, outboxRows(t))
	requireNoOpenTransaction(t)
}
