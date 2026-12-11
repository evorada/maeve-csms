// SPDX-License-Identifier: Apache-2.0

package connectivity_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// recordedHistory keeps what the tracker gives to the history of the connections.
type recordedHistory struct {
	err   error
	calls []string
	// outsideTx counts the calls that were not made in the transaction of their change
	outsideTx int
}

func (h *recordedHistory) RecordConnectivity(ctx context.Context, stationKey string, connected bool, at time.Time) error {
	if !eventstest.InTx(ctx) {
		h.outsideTx++
	}
	state := "disconnected"
	if connected {
		state = "connected"
	}
	h.calls = append(h.calls, fmt.Sprintf("%s %s %s", stationKey, state, at.UTC().Format("15:04:05")))
	return h.err
}

func TestEachChangeOfTheConnectivityIsGivenToTheHistory(t *testing.T) {
	f := newFixture()
	history := &recordedHistory{}
	f.tracker.History = history

	// the time of the gateway, not of the manager
	f.clock.SetTime(t0.Add(time.Hour))
	f.event(transport.ConnectionEventConnected, "conn-a", t0.In(time.FixedZone("CET", 3600)))
	f.disconnected("conn-a", t0.Add(time.Minute))
	f.event(transport.ConnectionEventConnected, "conn-b", t0.Add(2*time.Minute))

	assert.Equal(t, []string{
		stationKey + " connected 10:00:00",
		stationKey + " disconnected 10:01:00",
		stationKey + " connected 10:02:00",
	}, history.calls)
	assert.Zero(t, history.outsideTx, "each in the transaction of its change and its event")
	assert.Len(t, f.events.Take(t), 3)
}

func TestEventsOfAGatewayThatDoNotApplyAreNoChange(t *testing.T) {
	f := newFixture()
	history := &recordedHistory{}
	f.tracker.History = history
	f.event(transport.ConnectionEventConnected, "conn-b", t0)
	require.Len(t, history.calls, 1)

	// the late connected event of an older socket, the alive events, a message of the
	// station, and the old socket that closes after the station reconnected
	f.event(transport.ConnectionEventConnected, "conn-a", t0.Add(-time.Minute))
	f.event(transport.ConnectionEventAlive, "conn-b", t0.Add(time.Minute))
	f.tracker.WrapHandler(transport.MessageHandlerFunc(func(context.Context, string, *transport.Message) {})).
		Handle(context.Background(), stationKey, &transport.Message{})
	f.disconnected("conn-a", t0.Add(2*time.Minute))

	assert.Len(t, history.calls, 1)
	assert.True(t, f.status(t).Connected)
}

func TestSweepGivesEachStaleStationToTheHistory(t *testing.T) {
	f := newFixture()
	history := &recordedHistory{}
	f.tracker.History = history
	ctx := context.Background()
	for _, key := range []string{"k7f2.CP002", "k7f2.CP001", "k7f2.CP003"} {
		_, err := f.engine.RecordStationConnected(ctx, key, "conn-"+key, t0)
		require.NoError(t, err)
	}
	// CP003 is still alive
	require.NoError(t, f.engine.TouchStationLastSeen(ctx, "k7f2.CP003", t0.Add(4*time.Minute)))

	f.clock.SetTime(t0.Add(5*time.Minute + time.Second))
	require.NoError(t, f.tracker.SweepStale(ctx))

	// at the time of the sweep
	assert.ElementsMatch(t, []string{"k7f2.CP001 disconnected 10:05:01", "k7f2.CP002 disconnected 10:05:01"}, history.calls)
	assert.Zero(t, history.outsideTx)
	assert.Len(t, f.events.Take(t), 2)

	// a second sweep finds nothing
	require.NoError(t, f.tracker.SweepStale(ctx))
	assert.Len(t, history.calls, 2)
}

// A change whose entry cannot be written is not stored either, like one whose event
// cannot be: the error is logged and never reaches the caller.
func TestAHistoryThatFailsIsLoggedAndNeverReachesTheCaller(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture()
	f.tracker.History = &recordedHistory{err: errors.New("history unavailable")}
	observer := &recordingObserver{engine: f.engine}
	f.tracker.OnConnected = observer

	f.event(transport.ConnectionEventConnected, "conn-a", t0)
	f.disconnected("conn-a", t0.Add(time.Second))

	assert.Empty(t, f.events.Take(t), "no event without its entry")
	assert.Empty(t, observer.stations, "a connection that was not recorded is not reported")
	assert.Equal(t, 2, strings.Count(logs.String(), "level=ERROR"), logs.String())
	assert.Contains(t, logs.String(), "history unavailable")

	// the job runner logs the error of the sweep
	f.clock.SetTime(t0.Add(time.Hour))
	_, err := f.engine.RecordStationConnected(context.Background(), "k7f2.CP009", "conn-x", t0)
	require.NoError(t, err)
	assert.ErrorContains(t, f.tracker.SweepStale(context.Background()), "history unavailable")
	assert.Empty(t, f.events.Take(t))
}

// stationOrgs gives every charge station to one org.
type stationOrgs string

func (o stationOrgs) OrgIdForStationKey(context.Context, string) (string, error) {
	return string(o), nil
}

// The recorder of the statuses is the history of the tracker: a connection, its end and a
// sweep each leave one entry of the org of the station.
func TestTheStatusRecorderKeepsTheHistoryOfTheConnections(t *testing.T) {
	f := newFixture()
	ctx := context.Background()
	f.tracker.History = &status.Recorder{
		Status: f.engine, History: f.engine, Orgs: stationOrgs(orgId), Clock: f.clock, Events: f.events.Events, Tx: f.events.Tx,
	}

	f.event(transport.ConnectionEventConnected, "conn-a", t0)
	f.event(transport.ConnectionEventAlive, "conn-a", t0.Add(30*time.Second))
	f.disconnected("conn-a", t0.Add(time.Minute))
	f.event(transport.ConnectionEventConnected, "conn-b", t0.Add(2*time.Minute))
	sweptAt := t0.Add(10 * time.Minute)
	f.clock.SetTime(sweptAt)
	require.NoError(t, f.tracker.SweepStale(ctx))

	entries, err := f.engine.ListStatusHistoryRange(ctx, orgId, stationKey, store.StatusHistoryKindConnectivity, 0, 0, t0, t0.Add(time.Hour))
	require.NoError(t, err)
	got := []string{}
	for _, e := range entries {
		got = append(got, e.Status+" "+e.EffectiveAt.Format("15:04:05"))
	}
	assert.Equal(t, []string{"Connected 10:00:00", "Disconnected 10:01:00", "Connected 10:02:00", "Disconnected 10:10:00"}, got)
	assert.Len(t, f.events.Take(t), 4, "one event for each of them")
}
