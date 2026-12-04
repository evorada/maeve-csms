// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TestListOpenTransactions tests store.TransactionStore.ListOpenTransactions.
func TestListOpenTransactions(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	const (
		// by their bytes the capital letters come first: CP001, CP002, UNKNOWN, cp001
		lowerStation   = "k7f2.cp001"
		unknownStation = "k7f2.UNKNOWN"
	)
	at := func(minutes int) time.Time { return cdrStart.Add(time.Duration(minutes) * time.Minute) }
	started := func(t *testing.T, s store.Engine, stationKey, transactionId string) {
		t.Helper()
		begin := at(-60)
		require.NoError(t, s.CreateTransaction(ctx, stationKey, transactionId, "TAG1", "ISO14443",
			[]store.MeterValue{analysisMeterValue(begin, 100_000)}, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
			StartedAt: &begin, ConnectorId: ptr(1)}))
	}
	// ended stops a transaction as OCPP 1.6 does: the end, then its time
	ended := func(t *testing.T, s store.Engine, stationKey, transactionId string) {
		t.Helper()
		require.NoError(t, s.EndTransaction(ctx, stationKey, transactionId, "TAG1", "ISO14443",
			[]store.MeterValue{analysisMeterValue(at(0), 111_000)}, 1))
		require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{StoppedAt: ptr(at(0))}))
	}
	keys := func(transactions []*store.Transaction) []string {
		result := make([]string, len(transactions))
		for i, transaction := range transactions {
			result[i] = transaction.ChargeStationId + "/" + transaction.TransactionId
		}
		return result
	}
	list := func(t *testing.T, s store.Engine, afterStationKey, afterTransactionId string, limit int) []string {
		t.Helper()
		transactions, err := s.ListOpenTransactions(ctx, afterStationKey, afterTransactionId, limit)
		require.NoError(t, err)
		require.NotNil(t, transactions)
		return keys(transactions)
	}
	// stations stores the transactions of the cases below: six that run, at four charge
	// stations of two orgs and one that is not registered, and three that have ended
	stations := func(t *testing.T) store.Engine {
		s := newStore(t)
		registerStation(t, s, cdrStation, orgA)
		registerStation(t, s, cdrOtherStation, orgB)
		registerStation(t, s, lowerStation, orgA)
		for _, key := range []struct{ station, id string }{
			{cdrStation, "tx-9"}, {cdrStation, "tx-10"}, {cdrStation, "tx-1"},
			// the same id at another charge station is another transaction
			{cdrOtherStation, "tx-1"}, {lowerStation, "tx-1"}, {unknownStation, "tx-5"},
			{cdrStation, "tx-ended"}, {cdrOtherStation, "tx-ended"}, {lowerStation, "tx-stopped"},
		} {
			started(t, s, key.station, key.id)
		}
		ended(t, s, cdrStation, "tx-ended")
		ended(t, s, cdrOtherStation, "tx-ended")
		// a stop time alone ends a transaction too
		require.NoError(t, s.UpdateTransactionDetails(ctx, lowerStation, "tx-stopped", &store.TransactionDetails{StoppedAt: ptr(at(5))}))
		return s
	}
	all := []string{
		cdrStation + "/tx-1", cdrStation + "/tx-10", cdrStation + "/tx-9", cdrOtherStation + "/tx-1",
		unknownStation + "/tx-5", lowerStation + "/tx-1",
	}

	t.Run("the transactions that have not ended, by charge station and id", func(t *testing.T) {
		s := stations(t)

		assert.Equal(t, all, list(t, s, "", "", 100))
		assert.Equal(t, all, list(t, s, "", "", len(all)))

		// in pages, each after the last transaction of the page before
		assert.Equal(t, all[:2], list(t, s, "", "", 2))
		assert.Equal(t, all[2:4], list(t, s, cdrStation, "tx-10", 2))
		assert.Equal(t, all[4:], list(t, s, cdrOtherStation, "tx-1", 2))
		assert.Empty(t, list(t, s, lowerStation, "tx-1", 2))
		assert.Equal(t, all[:1], list(t, s, "", "", 1))

		// after a transaction that has ended, after one that never existed and after a
		// charge station without transactions
		assert.Equal(t, all[3:], list(t, s, cdrStation, "tx-ended", 100))
		assert.Equal(t, all[2:], list(t, s, cdrStation, "tx-2", 100))
		assert.Equal(t, all[3:], list(t, s, cdrStation+"5", "", 100))
		assert.Equal(t, all[1:], list(t, s, cdrStation, "tx-1", 100), "after a transaction the next one of the same charge station")
		assert.Equal(t, all[4:], list(t, s, "k7f2.CP003", "", 100))
		assert.Empty(t, list(t, s, "k7f2.z", "", 100))
	})

	t.Run("a limit below 1", func(t *testing.T) {
		s := stations(t)
		for _, limit := range []int{0, -1} {
			transactions, err := s.ListOpenTransactions(ctx, "", "", limit)
			assert.Error(t, err, limit)
			assert.Nil(t, transactions, limit)
		}
	})

	t.Run("a transaction that ends or starts between two pages", func(t *testing.T) {
		s := stations(t)
		first := list(t, s, "", "", 3)
		require.Equal(t, all[:3], first)

		// one of the first page and one of the next page end; one starts before and one
		// after where the next page starts
		ended(t, s, cdrStation, "tx-10")
		ended(t, s, cdrOtherStation, "tx-1")
		started(t, s, cdrStation, "tx-0")
		started(t, s, lowerStation, "tx-2")

		assert.Equal(t, []string{unknownStation + "/tx-5", lowerStation + "/tx-1", lowerStation + "/tx-2"},
			list(t, s, cdrStation, "tx-9", 3), "the ended transaction of the first page moves nothing")
		assert.Equal(t, []string{cdrStation + "/tx-0", cdrStation + "/tx-1", cdrStation + "/tx-9", unknownStation + "/tx-5",
			lowerStation + "/tx-1", lowerStation + "/tx-2"}, list(t, s, "", "", 100))
	})

	t.Run("the transactions come without their meter values, with their org", func(t *testing.T) {
		s := stations(t)
		require.NoError(t, s.UpdateTransactionDetails(ctx, cdrStation, "tx-1", &store.TransactionDetails{
			EvseId: ptr(1), MeterStartWh: ptr(int64(100_000)), IdTokenGroup: ptr("PARENT1")}))
		require.NoError(t, s.UpdateTransaction(ctx, cdrStation, "tx-1", []store.MeterValue{analysisMeterValue(at(-30), 105_000)}))
		// the charge station moves to another org: its transaction stays with its org
		_, err := s.TransferChargeStation(ctx, store.TransferParams{StationKey: cdrStation, FromOrgId: orgA, ToOrgId: orgB})
		require.NoError(t, err)

		transactions, err := s.ListOpenTransactions(ctx, "", "", 100)
		require.NoError(t, err)
		require.Equal(t, all, keys(transactions))
		got := transactions[0]
		summary, err := s.FindTransactionSummary(ctx, cdrStation, "tx-1")
		require.NoError(t, err)
		assert.Equal(t, summary, got)
		assert.Nil(t, got.MeterValues)
		assert.Equal(t, orgA, got.OrgId)
		assert.Equal(t, "TAG1", got.IdToken)
		assert.Equal(t, ptr(at(-60)), got.StartedAt)
		assert.Nil(t, got.StoppedAt)
		assert.Equal(t, ptr(1), got.ConnectorId)
		assert.Equal(t, ptr(1), got.EvseId)
		assert.Equal(t, ptr("PARENT1"), got.IdTokenGroup)

		orgs := map[string]string{}
		for _, transaction := range transactions {
			orgs[transaction.ChargeStationId+"/"+transaction.TransactionId] = transaction.OrgId
			assert.Nil(t, transaction.MeterValues)
		}
		assert.Equal(t, map[string]string{
			cdrStation + "/tx-1": orgA, cdrStation + "/tx-10": orgA, cdrStation + "/tx-9": orgA,
			cdrOtherStation + "/tx-1": orgB, unknownStation + "/tx-5": store.LegacyOrgId, lowerStation + "/tx-1": orgA,
		}, orgs)
	})
}
