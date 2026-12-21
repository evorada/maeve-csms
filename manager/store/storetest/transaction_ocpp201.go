// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// TestTransactionSeqNo tests store.TransactionStore.AdvanceTransactionSeqNo: the last
// seqNo of a transaction only goes up, and is read back with the transaction. reopen
// returns a store on the same data, as a manager that starts again has it; nil uses the
// store of newStore.
func TestTransactionSeqNo(t *testing.T, newStore func(t *testing.T) store.Engine, reopen func(t *testing.T, s store.Engine) store.Engine) {
	ctx := context.Background()
	s := newStore(t)
	registerStation(t, s, cdrStation, orgA)
	require.NoError(t, s.CreateTransaction(ctx, cdrStation, "tx-1", "TAG1", "ISO14443", nil, 0, false))
	require.NoError(t, s.CreateTransaction(ctx, cdrStation, "tx-2", "TAG1", "ISO14443", nil, 0, false))

	lastSeqNo := func(t *testing.T, s store.Engine, transactionId string) *int {
		t.Helper()
		summary, err := s.FindTransactionSummary(ctx, cdrStation, transactionId)
		require.NoError(t, err)
		require.NotNil(t, summary)
		transaction, err := s.FindTransaction(ctx, cdrStation, transactionId)
		require.NoError(t, err)
		require.NotNil(t, transaction)
		assert.Equal(t, summary.LastSeqNo, transaction.LastSeqNo, "with and without the meter values")
		return transaction.LastSeqNo
	}
	advance := func(t *testing.T, s store.Engine, transactionId string, seqNo int) bool {
		t.Helper()
		advanced, err := s.AdvanceTransactionSeqNo(ctx, cdrStation, transactionId, seqNo)
		require.NoError(t, err)
		return advanced
	}

	assert.Nil(t, lastSeqNo(t, s, "tx-1"), "a transaction without an event")

	assert.True(t, advance(t, s, "tx-1", 0), "the first event may have seqNo 0")
	assert.Equal(t, ptr(0), lastSeqNo(t, s, "tx-1"))
	assert.False(t, advance(t, s, "tx-1", 0), "the same seqNo again")
	assert.True(t, advance(t, s, "tx-1", 3), "a seqNo may skip some")
	assert.False(t, advance(t, s, "tx-1", 2), "a lower one")
	assert.False(t, advance(t, s, "tx-1", 3))
	assert.Equal(t, ptr(3), lastSeqNo(t, s, "tx-1"))
	assert.Nil(t, lastSeqNo(t, s, "tx-2"), "each transaction has its own")

	_, err := s.AdvanceTransactionSeqNo(ctx, cdrStation, "unknown", 1)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.AdvanceTransactionSeqNo(ctx, cdrOtherStation, "tx-1", 4)
	assert.ErrorIs(t, err, store.ErrNotFound, "the transaction ids of another charge station")
	_, err = s.AdvanceTransactionSeqNo(ctx, cdrStation, "tx-1", -1)
	assert.Error(t, err)
	assert.Equal(t, ptr(3), lastSeqNo(t, s, "tx-1"))

	// the other updates of a transaction keep it
	require.NoError(t, s.UpdateTransaction(ctx, cdrStation, "tx-1", nil))
	require.NoError(t, s.UpdateTransactionDetails(ctx, cdrStation, "tx-1", &store.TransactionDetails{ConnectorId: ptr(1)}))
	require.NoError(t, s.EndTransaction(ctx, cdrStation, "tx-1", "TAG1", "ISO14443", nil, 4))
	assert.Equal(t, ptr(3), lastSeqNo(t, s, "tx-1"))

	if reopen == nil {
		return
	}
	again := reopen(t, s)
	assert.Equal(t, ptr(3), lastSeqNo(t, again, "tx-1"), "a manager that starts again")
	assert.False(t, advance(t, again, "tx-1", 3), "knows the seqNo that was applied")
	assert.True(t, advance(t, again, "tx-1", 4))
}

// TestTransactionOcpp201Details tests the details of a transaction that OCPP 2.0.1
// reports (store.TransactionDetails): a token given after the start, the remote start and
// the charging state are written, read back, and kept when they are not given.
func TestTransactionOcpp201Details(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	s := newStore(t)
	registerStation(t, s, cdrStation, orgA)
	require.NoError(t, s.CreateTransaction(ctx, cdrStation, "tx-1", "", "", nil, 0, false))
	require.NoError(t, s.CreateTransaction(ctx, cdrStation, "tx-2", "TAG2", "ISO14443", nil, 0, false))

	read := func(t *testing.T, transactionId string) *store.Transaction {
		t.Helper()
		transaction, err := s.FindTransactionSummary(ctx, cdrStation, transactionId)
		require.NoError(t, err)
		require.NotNil(t, transaction)
		full, err := s.FindTransaction(ctx, cdrStation, transactionId)
		require.NoError(t, err)
		require.NotNil(t, full)
		assert.Equal(t, transaction.RemoteStartId, full.RemoteStartId)
		assert.Equal(t, transaction.ChargingState, full.ChargingState)
		assert.Equal(t, transaction.IdToken, full.IdToken)
		return transaction
	}

	started := read(t, "tx-1")
	assert.Equal(t, "", started.IdToken)
	assert.Nil(t, started.RemoteStartId)
	assert.Nil(t, started.ChargingState)

	require.NoError(t, s.UpdateTransactionDetails(ctx, cdrStation, "tx-1", &store.TransactionDetails{
		IdToken: ptr("TAG1"), TokenType: ptr("ISO14443"), RemoteStartId: ptr(42), ChargingState: ptr("EVConnected"),
	}))
	got := read(t, "tx-1")
	assert.Equal(t, "TAG1", got.IdToken)
	assert.Equal(t, "ISO14443", got.TokenType)
	assert.Equal(t, ptr(42), got.RemoteStartId)
	assert.Equal(t, ptr("EVConnected"), got.ChargingState)

	// a later charging state replaces the one before; what is not given stays
	require.NoError(t, s.UpdateTransactionDetails(ctx, cdrStation, "tx-1", &store.TransactionDetails{ChargingState: ptr("Charging")}))
	require.NoError(t, s.UpdateTransactionDetails(ctx, cdrStation, "tx-1", &store.TransactionDetails{}))
	got = read(t, "tx-1")
	assert.Equal(t, "TAG1", got.IdToken)
	assert.Equal(t, "ISO14443", got.TokenType)
	assert.Equal(t, ptr(42), got.RemoteStartId)
	assert.Equal(t, ptr("Charging"), got.ChargingState)

	other := read(t, "tx-2")
	assert.Equal(t, "TAG2", other.IdToken, "another transaction is not changed")
	assert.Nil(t, other.RemoteStartId)
	assert.Nil(t, other.ChargingState)

	err := s.UpdateTransactionDetails(ctx, cdrStation, "unknown", &store.TransactionDetails{ChargingState: ptr("Charging")})
	assert.ErrorIs(t, err, store.ErrNotFound)
}
