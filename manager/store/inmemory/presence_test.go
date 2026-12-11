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

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestPresenceStore(t *testing.T) {
	storetest.TestPresenceStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

// What a list returns is a copy: changing it does not change the ledger.
func TestConnectorPresenceIsReadAsACopy(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	connectors := []store.ConnectorRef{{EvseId: 1, ConnectorId: 1, SubjectKey: "cs001#1"}}
	require.NoError(t, s.TouchConnectorPresence(ctx, messageLogOrg, "cs001", connectors, at))

	days, err := s.ListConnectorPresence(ctx, messageLogOrg, at)
	require.NoError(t, err)
	require.Len(t, days, 1)
	days[0].SubjectKey, days[0].LastSeen = "changed", at.Add(time.Hour)

	again, err := s.ListConnectorPresence(ctx, messageLogOrg, at)
	require.NoError(t, err)
	require.Len(t, again, 1)
	assert.Equal(t, "cs001#1", again[0].SubjectKey)
	assert.Equal(t, at, again[0].LastSeen)
}

// Like the status history, the presence ledger of the in-memory store is not part of a
// transaction.
func TestConnectorPresenceStaysWhenItsTransactionFails(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	errStop := errors.New("stop")
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, s.TouchConnectorPresence(ctx, messageLogOrg, "cs001",
			[]store.ConnectorRef{{EvseId: 1, ConnectorId: 1, SubjectKey: "cs001#1"}}, at))
		return errStop
	})
	require.ErrorIs(t, err, errStop)

	days, err := s.ListConnectorPresence(ctx, messageLogOrg, at)
	require.NoError(t, err)
	assert.Len(t, days, 1)
}
