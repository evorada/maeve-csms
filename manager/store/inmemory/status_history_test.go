// SPDX-License-Identifier: Apache-2.0

package inmemory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestConnectorStatusStore(t *testing.T) {
	storetest.TestConnectorStatusStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestStatusHistoryStore(t *testing.T) {
	storetest.TestStatusHistoryStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestStatusHistoryIsRecordedByTheClockOfTheStore(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 123456789, time.UTC)
	s := inmemory.NewStore(clockTest.NewFakePassiveClock(now))

	entry := &store.StatusHistoryEntry{
		OrgId: messageLogOrg, StationKey: "cs001", ConnectorId: 1, Kind: store.StatusHistoryKindConnector,
		Status: string(store.ConnectorStatusCharging), EffectiveAt: now.Add(-time.Minute),
	}
	require.NoError(t, s.AppendStatusHistory(ctx, entry))
	assert.Equal(t, time.Date(2026, 12, 1, 9, 0, 0, 123456000, time.UTC), entry.RecordedAt)
}

// Like the statuses of the connectors, the status history of the in-memory store is not
// part of a transaction.
func TestStatusHistoryStaysWhenItsTransactionFails(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	errStop := errors.New("stop")
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, s.AppendStatusHistory(ctx, &store.StatusHistoryEntry{
			OrgId: messageLogOrg, StationKey: "cs001", Kind: store.StatusHistoryKindConnectivity,
			Status: store.ConnectivityConnected, EffectiveAt: at,
		}))
		return errStop
	})
	require.ErrorIs(t, err, errStop)

	last, err := s.LastStatusBefore(ctx, messageLogOrg, "cs001", store.StatusHistoryKindConnectivity, 0, 0, at.Add(time.Hour))
	require.NoError(t, err)
	require.NotNil(t, last)
	assert.Equal(t, store.ConnectivityConnected, last.Status)
}
