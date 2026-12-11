// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

func TestParsePresenceConfig(t *testing.T) {
	for value, want := range map[string]time.Duration{"15m": 15 * time.Minute, "15m0s": 15 * time.Minute, "1s": time.Second, "2h": 2 * time.Hour} {
		throttle, err := parsePresenceConfig(&PresenceConfig{Throttle: value, RetentionDays: 400})
		require.NoError(t, err, value)
		assert.Equal(t, want, throttle, value)
	}
	for _, days := range []int{1, 30, 400, 3650} {
		_, err := parsePresenceConfig(&PresenceConfig{Throttle: "15m", RetentionDays: days})
		assert.NoError(t, err, days)
	}

	for value, want := range map[string]string{
		"":       "failed to parse presence throttle",
		"often":  "failed to parse presence throttle",
		"15":     "failed to parse presence throttle",
		"0s":     "presence throttle must be positive: 0s",
		"-15m":   "presence throttle must be positive: -15m",
		"-1ns":   "presence throttle must be positive: -1ns",
		"0h0m0s": "presence throttle must be positive: 0h0m0s",
	} {
		_, err := parsePresenceConfig(&PresenceConfig{Throttle: value, RetentionDays: 400})
		assert.ErrorContains(t, err, want, value)
	}
	_, err := parsePresenceConfig(&PresenceConfig{Throttle: "15m"})
	assert.EqualError(t, err, "presence retention_days must be at least 1: 0")
	_, err = parsePresenceConfig(&PresenceConfig{Throttle: "15m", RetentionDays: -7})
	assert.EqualError(t, err, "presence retention_days must be at least 1: -7")
}

func TestGetPresenceTracker(t *testing.T) {
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))

	assert.Nil(t, getPresenceTracker(time.Minute, "firestore", engine), "Firestore has no presence ledger")
	assert.Nil(t, getPresenceRollover(nil, engine), "nothing to roll over without a tracker")
	for _, storageType := range []string{"postgres", "in_memory"} {
		tracker := getPresenceTracker(5*time.Minute, storageType, engine)
		require.NotNil(t, tracker, storageType)
		assert.Equal(t, 5*time.Minute, tracker.Throttle())
		assert.True(t, tracker.Tracking())

		rollover := getPresenceRollover(tracker, engine)
		require.NotNil(t, rollover, storageType)
		assert.Same(t, tracker, rollover.Tracker)
		assert.Same(t, engine, rollover.Stations)
		assert.NotNil(t, rollover.Clock)
	}
}

// The tracker counts what the inventory of an org counts: an active station of the org,
// with the connectors that the asset model has of it.
func TestGetPresenceTrackerCountsTheStationsOfTheStore(t *testing.T) {
	const orgId = "0193b2c4-0000-7000-8000-0000000000a1"
	ctx := context.Background()
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))
	require.NoError(t, engine.SetChargeStationAuth(ctx, "k7f2.CP001", &store.ChargeStationAuth{OrgId: orgId}))
	require.NoError(t, engine.SetConnectorStatus(ctx, "k7f2.CP001", 2, &store.ConnectorStatus{
		ChargeStationId: "k7f2.CP001", ConnectorId: 2, Status: store.ConnectorStatusAvailable,
	}))

	tracker := getPresenceTracker(time.Minute, "in_memory", engine)
	before := time.Now()
	tracker.Sight("k7f2.CP001")
	tracker.Sight("k7f2.UNKNOWN")
	require.NoError(t, tracker.Close(ctx))

	// the day of the sighting: the day of before, or the next one when midnight fell in
	// between
	var rows []*store.ConnectorPresenceDay
	for _, day := range []time.Time{before, before.AddDate(0, 0, 1)} {
		ofDay, err := engine.ListConnectorPresence(ctx, orgId, day)
		require.NoError(t, err)
		rows = append(rows, ofDay...)
	}
	require.Len(t, rows, 1)
	assert.Equal(t, "k7f2.CP001", rows[0].StationKey)
	assert.Equal(t, 2, rows[0].EvseId)
	assert.Equal(t, 1, rows[0].ConnectorId)
	assert.Equal(t, "k7f2.CP001#2", rows[0].SubjectKey)
	assert.False(t, rows[0].FirstSeen.Before(before.Truncate(time.Microsecond)), "the time of the clock of the manager")
	assert.False(t, rows[0].LastSeen.After(time.Now()))
}

func TestGetPresenceRetention(t *testing.T) {
	cfg := &PresenceConfig{Throttle: "15m", RetentionDays: 30}
	engine := inmemory.NewStore(clockTest.NewFakePassiveClock(time.Now()))

	assert.Nil(t, getPresenceRetention(cfg, "firestore", engine), "Firestore has no presence ledger")
	for _, storageType := range []string{"postgres", "in_memory"} {
		retention := getPresenceRetention(cfg, storageType, engine)
		require.NotNil(t, retention, storageType)
		assert.Same(t, engine, retention.Store)
		assert.NotNil(t, retention.Clock)
		assert.Equal(t, 30, retention.RetentionDays)
	}
}

func TestFrameObservers(t *testing.T) {
	clk := clockTest.NewFakeClock(time.Now())
	engine := inmemory.NewStore(clk)
	recorder := msglog.NewRecorder(msglog.RecorderConfig{Enabled: true}, engine, getStationOrgs(&tenancy.Scoper{}), clk)
	tracker := presence.NewTracker(engine, engine, &presence.AssetResolver{Registry: engine, Assets: engine}, clk, presence.TrackerConfig{})

	t.Run("the recorder sees every frame, the tracker those of the stations", func(t *testing.T) {
		sent, received := frameObservers(recorder, tracker)
		assert.Equal(t, []tap.Observer{recorder}, sent)
		assert.Equal(t, []tap.Observer{recorder, tracker}, received)
	})

	t.Run("the tracker sees the frames of the stations without a recorder", func(t *testing.T) {
		sent, received := frameObservers(nil, tracker)
		assert.Empty(t, sent)
		assert.Equal(t, []tap.Observer{tracker}, received)
	})

	t.Run("the recorder alone", func(t *testing.T) {
		sent, received := frameObservers(recorder, nil)
		assert.Equal(t, []tap.Observer{recorder}, sent)
		assert.Equal(t, []tap.Observer{recorder}, received)
	})

	t.Run("without either nothing observes: no nil pointer in an interface", func(t *testing.T) {
		sent, received := frameObservers(nil, nil)
		assert.Empty(t, sent)
		assert.Empty(t, received)
	})
}
