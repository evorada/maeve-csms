// SPDX-License-Identifier: Apache-2.0

package inmemory_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestCdrStore(t *testing.T) {
	storetest.TestCdrStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestCdrCorrection(t *testing.T) {
	storetest.TestCdrCorrection(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestEndedTransactionsWithoutCdr(t *testing.T) {
	storetest.TestEndedTransactionsWithoutCdr(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

// The in-memory store keeps no start and no stop of a transaction that its handler does
// not give them to (OCPP 2.0.1): such a transaction ended with its last meter value, and
// one that was ended without any meter value is not listed, as nothing says when it was.
func TestEndedTransactionsWithoutCdr_WithoutAStoredStop(t *testing.T) {
	ctx := context.Background()
	s := inmemory.NewStore(clock.RealClock{})
	at := func(minute int) time.Time { return time.Date(2026, 10, 1, 10, minute, 0, 0, time.UTC) }
	meterValue := func(minute int) store.MeterValue {
		return store.MeterValue{Timestamp: at(minute).Format(time.RFC3339), SampledValues: []store.SampledValue{{Value: 1000}}}
	}
	// the meter values of the end in another order than their times
	require.NoError(t, s.CreateTransaction(ctx, "cs001", "tx-sampled", "TAG1", "Central", []store.MeterValue{meterValue(0)}, 0, false))
	require.NoError(t, s.EndTransaction(ctx, "cs001", "tx-sampled", "TAG1", "Central", []store.MeterValue{meterValue(30), meterValue(20)}, 1))
	require.NoError(t, s.CreateTransaction(ctx, "cs001", "tx-earlier", "TAG1", "Central", []store.MeterValue{meterValue(0)}, 0, false))
	require.NoError(t, s.EndTransaction(ctx, "cs001", "tx-earlier", "TAG1", "Central", []store.MeterValue{meterValue(10)}, 1))
	require.NoError(t, s.CreateTransaction(ctx, "cs001", "tx-bare", "TAG1", "Central", nil, 0, false))
	require.NoError(t, s.EndTransaction(ctx, "cs001", "tx-bare", "TAG1", "Central", nil, 1))
	require.NoError(t, s.CreateTransaction(ctx, "cs001", "tx-running", "TAG1", "Central", []store.MeterValue{meterValue(0)}, 0, false))

	ids := func(endedBefore time.Time) []string {
		transactions, err := s.ListEndedTransactionsWithoutCdr(ctx, endedBefore, 0, 10)
		require.NoError(t, err)
		result := []string{}
		for _, transaction := range transactions {
			assert.Nil(t, transaction.MeterValues)
			result = append(result, transaction.TransactionId)
		}
		return result
	}
	assert.Equal(t, []string{"tx-earlier", "tx-sampled"}, ids(at(59)))
	assert.Equal(t, []string{"tx-earlier"}, ids(at(30)), "the last meter value is the end")
	assert.Empty(t, ids(at(10)))

	// the stored transactions keep their meter values
	stored, err := s.FindTransaction(ctx, "cs001", "tx-sampled")
	require.NoError(t, err)
	assert.Len(t, stored.MeterValues, 3)
}
