// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

type meterValuesStoreStub struct {
	storeMeterValuesFn func(ctx context.Context, chargeStationId string, evseId int, transactionId string, meterValues []store.MeterValue) error
}

func (s meterValuesStoreStub) StoreMeterValues(ctx context.Context, chargeStationId string, evseId int, transactionId string, meterValues []store.MeterValue) error {
	if s.storeMeterValuesFn != nil {
		return s.storeMeterValuesFn(ctx, chargeStationId, evseId, transactionId, meterValues)
	}
	return nil
}

// evseTransactions answers FindActiveTransactionForEvse with its function, and remembers the
// EVSEs it was asked for.
type evseTransactions struct {
	find  func(evseId int) (*store.Transaction, error)
	asked []int
}

func (e *evseTransactions) FindActiveTransactionForEvse(_ context.Context, _ string, evseId int) (*store.Transaction, error) {
	e.asked = append(e.asked, evseId)
	return e.find(evseId)
}

// storedMeterValues records the meter values the handler stores.
type storedMeterValues struct {
	chargeStationId string
	evseId          int
	transactionId   string
	meterValues     []store.MeterValue
	calls           int
}

func (s *storedMeterValues) stub() meterValuesStoreStub {
	return meterValuesStoreStub{storeMeterValuesFn: func(_ context.Context, chargeStationId string, evseId int, transactionId string, meterValues []store.MeterValue) error {
		s.chargeStationId, s.evseId, s.transactionId, s.meterValues = chargeStationId, evseId, transactionId, meterValues
		s.calls++
		return nil
	}}
}

func TestMeterValuesHandler_StoresMeterValues(t *testing.T) {
	stored := &storedMeterValues{}
	transactions := &evseTransactions{find: func(evseId int) (*store.Transaction, error) {
		return &store.Transaction{ChargeStationId: "cs001", EvseId: &evseId, TransactionId: "txn-123"}, nil
	}}
	handler := ocpp201.MeterValuesHandler{Store: stored.stub(), Transactions: transactions}

	req := &types.MeterValuesRequestJson{
		EvseId: 1,
		MeterValue: []types.MeterValueType{{
			Timestamp: "2026-02-16T18:30:00Z",
			SampledValue: []types.SampledValueType{{
				Value:     100,
				Measurand: makePtr(types.MeasurandEnumTypeEnergyActiveImportRegister),
				Phase:     makePtr(types.PhaseEnumTypeL1),
				Location:  makePtr(types.LocationEnumTypeOutlet),
				UnitOfMeasure: &types.UnitOfMeasureType{
					Unit:       "Wh",
					Multiplier: 0,
				},
			}},
		}},
	}

	resp, err := handler.HandleCall(context.Background(), "cs001", req)
	require.NoError(t, err)
	assert.Equal(t, &types.MeterValuesResponseJson{}, resp)

	assert.Equal(t, []int{1}, transactions.asked, "the transaction of the EVSE of the values")
	assert.Equal(t, "cs001", stored.chargeStationId)
	assert.Equal(t, 1, stored.evseId)
	assert.Equal(t, "txn-123", stored.transactionId)
	require.Len(t, stored.meterValues, 1)
	require.Len(t, stored.meterValues[0].SampledValues, 1)
	assert.Equal(t, 100.0, stored.meterValues[0].SampledValues[0].Value)
	require.NotNil(t, stored.meterValues[0].SampledValues[0].Measurand)
	assert.Equal(t, "Energy.Active.Import.Register", *stored.meterValues[0].SampledValues[0].Measurand)
}

func TestMeterValuesHandler_StoresValuesWithoutATransaction(t *testing.T) {
	for name, find := range map[string]func(int) (*store.Transaction, error){
		"none runs on the EVSE":   func(int) (*store.Transaction, error) { return nil, nil },
		"the lookup fails":        func(int) (*store.Transaction, error) { return nil, errors.New("db unavailable") },
		"the storage cannot tell": func(int) (*store.Transaction, error) { return nil, fmt.Errorf("find: %w", store.ErrNotImplemented) },
	} {
		t.Run(name, func(t *testing.T) {
			stored := &storedMeterValues{}
			handler := ocpp201.MeterValuesHandler{Store: stored.stub(), Transactions: &evseTransactions{find: find}}

			resp, err := handler.HandleCall(context.Background(), "cs001", &types.MeterValuesRequestJson{EvseId: 2})
			require.NoError(t, err)
			assert.Equal(t, &types.MeterValuesResponseJson{}, resp)
			assert.Equal(t, 1, stored.calls)
			assert.Equal(t, 2, stored.evseId)
			assert.Empty(t, stored.transactionId)
		})
	}
}

// The values of the main meter (EVSE 0) belong to no transaction: no lookup.
func TestMeterValuesHandler_ValuesOfTheMainMeterHaveNoTransaction(t *testing.T) {
	stored := &storedMeterValues{}
	transactions := &evseTransactions{find: func(int) (*store.Transaction, error) {
		return &store.Transaction{TransactionId: "txn-123"}, nil
	}}
	handler := ocpp201.MeterValuesHandler{Store: stored.stub(), Transactions: transactions}

	_, err := handler.HandleCall(context.Background(), "cs001", &types.MeterValuesRequestJson{EvseId: 0})
	require.NoError(t, err)
	assert.Empty(t, transactions.asked)
	assert.Equal(t, 1, stored.calls)
	assert.Empty(t, stored.transactionId)
}

func TestMeterValuesHandler_StoreErrorDoesNotFailRequest(t *testing.T) {
	handler := ocpp201.MeterValuesHandler{
		Store: meterValuesStoreStub{storeMeterValuesFn: func(_ context.Context, _ string, _ int, _ string, _ []store.MeterValue) error {
			return errors.New("db unavailable")
		}},
	}

	resp, err := handler.HandleCall(context.Background(), "cs001", &types.MeterValuesRequestJson{EvseId: 1})
	require.NoError(t, err)
	assert.Equal(t, &types.MeterValuesResponseJson{}, resp)
}
