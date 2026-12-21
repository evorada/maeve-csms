// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	clockTest "k8s.io/utils/clock/testing"
)

func TestHeartbeatHandler(t *testing.T) {
	now, err := time.Parse(time.RFC3339, "2023-06-15T15:05:00+01:00")
	require.NoError(t, err)
	clock := clockTest.NewFakePassiveClock(now)
	engine := inmemory.NewStore(clock)

	handler := handlers.HeartbeatHandler{
		Clock:       clock,
		StatusStore: engine,
	}

	req := &types.HeartbeatRequestJson{}

	got, err := handler.HandleCall(context.Background(), "cs001", req)
	assert.NoError(t, err)

	want := &types.HeartbeatResponseJson{
		CurrentTime: "2023-06-15T15:05:00+01:00",
	}

	assert.Equal(t, want, got)

	// the heartbeat is recorded, and the station is connected
	status, err := engine.GetChargeStationStatus(context.Background(), "cs001")
	require.NoError(t, err)
	require.NotNil(t, status.LastHeartbeat)
	assert.True(t, now.Equal(*status.LastHeartbeat))
	assert.True(t, status.Connected)
}

// failingHeartbeats fails every write of a heartbeat.
type failingHeartbeats struct {
	store.StatusStore
}

func (failingHeartbeats) UpdateHeartbeat(context.Context, string, time.Time) error {
	return errors.New("database is down")
}

func TestHeartbeatIsAnsweredWhenItCannotBeRecorded(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	handler := handlers.HeartbeatHandler{Clock: clockTest.NewFakePassiveClock(now), StatusStore: failingHeartbeats{}}

	got, err := handler.HandleCall(context.Background(), "cs001", &types.HeartbeatRequestJson{})
	require.NoError(t, err)
	assert.Equal(t, &types.HeartbeatResponseJson{CurrentTime: "2026-12-20T10:00:00Z"}, got)
}
