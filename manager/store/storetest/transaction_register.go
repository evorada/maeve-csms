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

// registerSample is a reading of the energy register of the connector in a unit, with
// the fields that the options set.
func registerSample(value float64, unit string, multiplier int, options ...func(*store.SampledValue)) store.SampledValue {
	sv := store.SampledValue{
		Measurand:     &analysisMeasurand,
		UnitOfMeasure: &store.UnitOfMeasure{Unit: unit, Multipler: multiplier},
		Value:         value,
	}
	for _, option := range options {
		option(&sv)
	}
	return sv
}

func ofPhase(phase string) func(*store.SampledValue) {
	return func(sv *store.SampledValue) { sv.Phase = &phase }
}

func atLocation(location string) func(*store.SampledValue) {
	return func(sv *store.SampledValue) { sv.Location = &location }
}

// meterStartAndStopWh returns the energy register at the start and at the end of an
// ended transaction as a reader of the store has them: the meter start and the meter
// stop that the store keeps with the transaction or, of a store that keeps none, the
// readings of its first and of its last meter value (store.MeterValue.EnergyRegisterWh).
// The meter values must have these readings in either case: a store gives them back with
// their unit.
func meterStartAndStopWh(t *testing.T, tx *store.Transaction) (start, stop int64) {
	t.Helper()
	require.NotEmpty(t, tx.MeterValues)
	start, ok := tx.MeterValues[0].EnergyRegisterWh()
	require.True(t, ok, "the first meter value has no reading of the register: %+v", tx.MeterValues[0])
	stop, ok = tx.MeterValues[len(tx.MeterValues)-1].EnergyRegisterWh()
	require.True(t, ok, "the last meter value has no reading of the register: %+v", tx.MeterValues[len(tx.MeterValues)-1])

	if tx.MeterStartWh != nil {
		assert.Equal(t, start, *tx.MeterStartWh, "the meter start that the store keeps is not the reading of the first meter value in Wh")
		start = *tx.MeterStartWh
	}
	if tx.MeterStopWh != nil {
		assert.Equal(t, stop, *tx.MeterStopWh, "the meter stop that the store keeps is not the reading of the last meter value in Wh")
		stop = *tx.MeterStopWh
	}
	return start, stop
}

// TestTransactionEnergyRegister is the contract of what a store tells of the energy
// register of a transaction that was created and ended with meter values
// (TransactionStore.CreateTransaction and EndTransaction, as for OCPP 2.0.1): the meter
// start, the meter stop and the energy of the transaction are in Wh, whatever the unit
// that the charge station reports the register in.
//
// A store keeps the meter start and the meter stop with the transaction
// (Transaction.MeterStartWh and MeterStopWh) in whole Wh, by the rule of
// store.MeterValue.EnergyRegisterWh, or it leaves them unknown; and it gives the meter
// values back with their unit, so that who reads them has Wh too. newStore returns an
// empty store.
func TestTransactionEnergyRegister(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	for name, tc := range map[string]struct {
		start, update, stop                 []store.SampledValue
		wantStartWh, wantStopWh, wantEnergy int64
	}{
		"in Wh": {
			start:       []store.SampledValue{registerSample(12_500, "Wh", 0)},
			update:      []store.SampledValue{registerSample(18_000, "Wh", 0)},
			stop:        []store.SampledValue{registerSample(23_500, "Wh", 0)},
			wantStartWh: 12_500, wantStopWh: 23_500, wantEnergy: 11_000,
		},
		"in kWh": {
			start:       []store.SampledValue{registerSample(12.5, "kWh", 0)},
			update:      []store.SampledValue{registerSample(18, "kWh", 0)},
			stop:        []store.SampledValue{registerSample(23.5, "kWh", 0)},
			wantStartWh: 12_500, wantStopWh: 23_500, wantEnergy: 11_000,
		},
		"in Wh with a multiplier": {
			start:       []store.SampledValue{registerSample(12.5, "Wh", 3)},
			update:      []store.SampledValue{registerSample(18, "Wh", 3)},
			stop:        []store.SampledValue{registerSample(2350, "Wh", 1)},
			wantStartWh: 12_500, wantStopWh: 23_500, wantEnergy: 11_000,
		},
		"in kWh, without a measurand": {
			start:       []store.SampledValue{{UnitOfMeasure: &store.UnitOfMeasure{Unit: "kWh"}, Value: 12.5}},
			update:      []store.SampledValue{{UnitOfMeasure: &store.UnitOfMeasure{Unit: "kWh"}, Value: 18}},
			stop:        []store.SampledValue{{UnitOfMeasure: &store.UnitOfMeasure{Unit: "kWh"}, Value: 23.5}},
			wantStartWh: 12_500, wantStopWh: 23_500, wantEnergy: 11_000,
		},
		"in kWh, after the readings of the phases and of the inlet": {
			start: []store.SampledValue{
				registerSample(4.1, "kWh", 0, ofPhase("L1")), registerSample(4.2, "kWh", 0, ofPhase("L2")), registerSample(4.2, "kWh", 0, ofPhase("L3")),
				registerSample(98_765.4, "kWh", 0, atLocation("Inlet")),
				registerSample(12.5, "kWh", 0, atLocation("Outlet")),
			},
			stop: []store.SampledValue{
				registerSample(7.8, "kWh", 0, ofPhase("L1")), registerSample(7.9, "kWh", 0, ofPhase("L2")), registerSample(7.8, "kWh", 0, ofPhase("L3")),
				registerSample(98_776.4, "kWh", 0, atLocation("Inlet")),
				registerSample(23.5, "kWh", 0, atLocation("Outlet")),
			},
			wantStartWh: 12_500, wantStopWh: 23_500, wantEnergy: 11_000,
		},
		"in kWh, rounded to the nearest Wh": {
			// 999.5 Wh and 2010 Wh, which a float64 has as 2009.9999999999998
			start:       []store.SampledValue{registerSample(0.9995, "kWh", 0)},
			stop:        []store.SampledValue{registerSample(2.01, "kWh", 0)},
			wantStartWh: 1000, wantStopWh: 2010, wantEnergy: 1010,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			registerStation(t, s, analysisStation, orgA)
			meterValue := func(minute int, samples []store.SampledValue) []store.MeterValue {
				return []store.MeterValue{{Timestamp: analysisStart.Add(time.Duration(minute) * time.Minute).Format(time.RFC3339), SampledValues: samples}}
			}

			require.NoError(t, s.CreateTransaction(ctx, analysisStation, "tx-1", "TAG1", "ISO14443", meterValue(0, tc.start), 0, false))
			started := findTransaction(t, s, "tx-1")
			if started.MeterStartWh != nil {
				assert.Equal(t, tc.wantStartWh, *started.MeterStartWh, "the meter start of a transaction that runs")
			}
			assert.Nil(t, started.MeterStopWh, "a transaction that runs has no meter stop")

			if tc.update != nil {
				require.NoError(t, s.UpdateTransaction(ctx, analysisStation, "tx-1", meterValue(30, tc.update)))
			}
			require.NoError(t, s.EndTransaction(ctx, analysisStation, "tx-1", "TAG1", "ISO14443", meterValue(60, tc.stop), 2))

			ended := findTransaction(t, s, "tx-1")
			start, stop := meterStartAndStopWh(t, ended)
			assert.Equal(t, tc.wantStartWh, start, "meter start")
			assert.Equal(t, tc.wantStopWh, stop, "meter stop")
			assert.Equal(t, tc.wantEnergy, stop-start, "the energy of the transaction")
			if ended.EnergyWh != nil {
				assert.Equal(t, tc.wantEnergy, *ended.EnergyWh, "the energy that the store keeps")
			}

			// without its meter values the transaction has the same meter start and stop
			summary, err := s.FindTransactionSummary(ctx, analysisStation, "tx-1")
			require.NoError(t, err)
			require.NotNil(t, summary)
			assert.Equal(t, ended.MeterStartWh, summary.MeterStartWh)
			assert.Equal(t, ended.MeterStopWh, summary.MeterStopWh)
		})
	}

	t.Run("without a reading of the register the meter start and stop are not known", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, analysisStation, orgA)
		power := "Power.Active.Import"
		noRegister := func(at time.Time) []store.MeterValue {
			return []store.MeterValue{{Timestamp: at.Format(time.RFC3339), SampledValues: []store.SampledValue{
				{Measurand: &power, UnitOfMeasure: &store.UnitOfMeasure{Unit: "kW"}, Value: 11},
				registerSample(4.1, "kWh", 0, ofPhase("L1")),
				registerSample(98_765.4, "kWh", 0, atLocation("Inlet")),
			}}}
		}

		require.NoError(t, s.CreateTransaction(ctx, analysisStation, "tx-1", "TAG1", "ISO14443", noRegister(analysisStart), 0, false))
		require.NoError(t, s.EndTransaction(ctx, analysisStation, "tx-1", "TAG1", "ISO14443", noRegister(analysisStop), 1))

		ended := findTransaction(t, s, "tx-1")
		assert.Nil(t, ended.MeterStartWh, "not the power, the register of a phase or of the inlet")
		assert.Nil(t, ended.MeterStopWh)
		assert.Nil(t, ended.EnergyWh)
	})
}
