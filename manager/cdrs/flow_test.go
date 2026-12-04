// SPDX-License-Identifier: Apache-2.0

package cdrs_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/money"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	types201 "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// endOf is a fixture whose session service has the CDR made when it has worked out the
// final cost of a transaction, as the manager is wired.
func endOf(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.service.Cdrs = f.generator
	return f
}

// countingTransactions counts how often the transactions are read.
type countingTransactions struct {
	store.TransactionStore
	summaries, full int
}

func (s *countingTransactions) FindTransactionSummary(ctx context.Context, chargeStationId, transactionId string) (*store.Transaction, error) {
	s.summaries++
	return s.TransactionStore.FindTransactionSummary(ctx, chargeStationId, transactionId)
}

func (s *countingTransactions) FindTransaction(ctx context.Context, chargeStationId, transactionId string) (*store.Transaction, error) {
	s.full++
	return s.TransactionStore.FindTransaction(ctx, chargeStationId, transactionId)
}

// The end of a transaction makes its CDR, from the rating that gave the transaction its
// final cost: the transaction is not read and rated a second time for it.
func TestTheEndOfATransactionMakesItsCdr(t *testing.T) {
	ctx := context.Background()
	f := endOf(t)
	f.chargeAndPark(t, "tx-1")
	_, err := f.service.Analyzer.AnalyseAndStore(ctx, testStation, "tx-1")
	require.NoError(t, err)
	counting := &countingTransactions{TransactionStore: f.engine}
	f.service.Transactions = counting

	result, err := f.service.End(ctx, testStation, "tx-1")

	require.NoError(t, err)
	require.NotNil(t, result)
	stored := f.cdrsOf(t, testStation, "tx-1")
	require.Len(t, stored, 1)
	cdr := stored[0]
	assert.Equal(t, result.Breakdown.Total, cdr.TotalCost)
	assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost)
	assert.Equal(t, result.ChargingPeriods, periods(t, cdr))
	assert.Equal(t, result.Breakdown, breakdown(t, cdr))
	assert.Equal(t, int64(6000), cdr.TotalParkingS)
	assert.Equal(t, &f.parking.Id, cdr.TariffId)
	assert.Equal(t, ptr(1), cdr.TariffVersion)
	assert.Equal(t, parkingVersion(t).Elements, cdr.Tariff.Elements)
	assert.Equal(t, "LOC-1", cdr.Location.Id)
	assert.Equal(t, ptr("party-a"), cdr.PartyRef)
	assert.Equal(t, testToken, cdr.Token.Uid)
	assert.Equal(t, ptr(minute(160)), ratingInput(t, cdr).Stop)
	// the cost of the transaction and of its CDR are the same
	transaction := f.transaction(t, testStation, "tx-1")
	assert.Equal(t, cdr.TotalCost, transaction.Cost.Total)
	assert.True(t, transaction.Cost.Final)
	assert.Equal(t, 1, counting.full, "the transaction is read in full once, for the rating")
	assert.Equal(t, 1, counting.summaries)
	created := f.created(t)
	require.Len(t, created, 1)
	assert.Equal(t, cdr.Id, eventstest.Data[events.CdrCreatedData](t, created[0]).CdrId)

	// a stop that the charge station sends again makes no second CDR
	again, err := f.service.End(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, result, again)
	assert.Equal(t, stored, f.cdrsOf(t, testStation, "tx-1"))
	assert.Empty(t, f.created(t))

	// GenerateForTransaction returns the CDR of the end
	got, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, cdr, got)
}

// A transaction without a price has no final cost, and gets its CDR at its end all the
// same: unpriced, with what happened in it.
func TestTheEndOfATransactionWithoutAPriceMakesItsCdr(t *testing.T) {
	ctx := context.Background()
	f := endOf(t)
	f.start(t, testStation, "tx-1", 1, nil, 0)
	f.readings(t, testStation, "tx-1", 30, 5500)
	f.stop(t, testStation, "tx-1", 60, 11000)

	result, err := f.service.End(ctx, testStation, "tx-1")

	require.NoError(t, err)
	assert.Nil(t, result)
	stored := f.cdrsOf(t, testStation, "tx-1")
	require.Len(t, stored, 1)
	assert.True(t, stored[0].Unpriced)
	assert.Equal(t, money.Price{}, stored[0].TotalCost)
	assert.Equal(t, int64(11000), stored[0].TotalEnergyWh)
	assert.Equal(t, int64(3600), stored[0].TotalTimeS)
	assert.Nil(t, f.transaction(t, testStation, "tx-1").Cost)
	assert.Len(t, f.created(t), 1)
}

// With a delay the end of a transaction makes no CDR: the sweep makes it once the delay
// has passed.
func TestTheEndOfATransactionWithAFinalizeDelay(t *testing.T) {
	ctx := context.Background()
	f := endOf(t)
	f.generator.FinalizeDelay = 15 * time.Minute
	sweeper := f.sweeper()
	sweeper.FinalizeDelay = 15 * time.Minute
	f.chargeAndPark(t, "tx-1")
	f.start(t, testStation, "tx-free", 1, nil, 0)
	f.stop(t, testStation, "tx-free", 160, 11000)
	f.clock.SetTime(minute(160))

	result, err := f.service.End(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, price(t, "5.80", "7.02"), result.Breakdown.Total, "the transaction has its final cost at once")
	_, err = f.service.End(ctx, testStation, "tx-free")
	require.NoError(t, err)
	assert.Empty(t, f.withCdr(t, "tx-1", "tx-free"))
	assert.Empty(t, f.created(t))

	f.clock.SetTime(minute(176))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, []string{"tx-1", "tx-free"}, f.withCdr(t, "tx-1", "tx-free"))
	assert.Equal(t, price(t, "5.80", "7.02"), f.cdrsOf(t, testStation, "tx-1")[0].TotalCost)
	assert.Len(t, f.created(t), 2)
}

// A CDR that cannot be made at the end of its transaction does not change the end: the
// final cost is stored and returned, and the sweep makes the CDR later.
func TestTheSweepMakesTheCdrThatTheEndCouldNotMake(t *testing.T) {
	ctx := context.Background()

	t.Run("a store that fails at the end", func(t *testing.T) {
		f := endOf(t)
		f.chargeAndPark(t, "tx-1")
		f.events.Events.Err = errStore

		result, err := f.service.End(ctx, testStation, "tx-1")

		require.NoError(t, err)
		assert.Equal(t, price(t, "5.80", "7.02"), result.Breakdown.Total)
		assert.True(t, f.transaction(t, testStation, "tx-1").Cost.Final)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))

		f.events.Events.Err = nil
		require.NoError(t, f.sweeper().Sweep(ctx))
		stored := f.cdrsOf(t, testStation, "tx-1")
		require.Len(t, stored, 1)
		assert.Equal(t, price(t, "5.80", "7.02"), stored[0].TotalCost)
		assert.Len(t, f.created(t), 1)
	})

	t.Run("a transaction whose rating fails at its end", func(t *testing.T) {
		f := endOf(t)
		f.chargeAndPark(t, "tx-1")
		f.service.Tariffs = failingTariffs{TariffStore: f.engine, err: errStore}

		_, err := f.service.End(ctx, testStation, "tx-1")
		require.ErrorIs(t, err, errStore)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))
		sweeper := f.sweeper()
		require.NoError(t, sweeper.Sweep(ctx))
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"), "not rated with anything else")

		f.service.Tariffs = f.engine
		f.clock.SetTime(generationTime.Add(time.Minute))
		require.NoError(t, sweeper.Sweep(ctx))
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
	})

	t.Run("a stop of a transaction that never started here", func(t *testing.T) {
		f := endOf(t)
		f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.25")}
		// recorded when its stop arrived, which is after the stop that the station names
		arrived := minute(200)
		require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-1", testToken, "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{StartedAt: &arrived}))
		f.stop(t, testStation, "tx-1", 160, 0)

		_, err := f.service.End(ctx, testStation, "tx-1")
		require.Error(t, err, "it has no final cost: the rating refuses a session that ends before its start")
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))

		// the sweep gives it a CDR that says so, once
		sweeper := f.sweeper()
		require.NoError(t, sweeper.Sweep(ctx))
		stored := f.cdrsOf(t, testStation, "tx-1")
		require.Len(t, stored, 1)
		assert.True(t, stored[0].Unpriced)
		assert.Equal(t, ptr("no EVSE in the asset model; not rated: the transaction ends before its start"), stored[0].Remark)
		assert.Equal(t, money.Price{}, stored[0].TotalCost)
		assert.Len(t, f.created(t), 1)
		for run := 0; run < 3; run++ {
			f.clock.SetTime(generationTime.Add(time.Duration(run+1) * time.Hour))
			require.NoError(t, sweeper.Sweep(ctx))
		}
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
		assert.Empty(t, f.created(t))
	})

	t.Run("a storage backend without CDRs", func(t *testing.T) {
		f := endOf(t)
		f.chargeAndPark(t, "tx-1")
		f.generator.Cdrs = failing{Engine: f.engine, err: store.ErrNotImplemented}

		result, err := f.service.End(ctx, testStation, "tx-1")

		require.NoError(t, err)
		assert.Equal(t, price(t, "5.80", "7.02"), result.Breakdown.Total)
		require.NoError(t, f.sweeper().Sweep(ctx))
		assert.Empty(t, f.created(t))
	})
}

// An OCPP 1.6 transaction gets one CDR when its StopTransaction.req is handled, after its
// session.completed event, and a StopTransaction.req that is sent again makes no other.
func TestOcpp16StopTransactionMakesOneCdr(t *testing.T) {
	ctx := context.Background()
	f := endOf(t)
	orgs := events.StaticOrgResolver{OrgId: testOrg}
	startHandler := ocpp16.StartTransactionHandler{
		Clock: f.clock, TokenStore: f.engine, RegistryStore: f.engine, OrgResolver: orgs, TransactionStore: f.engine,
		ReservationStore: f.engine, Tx: f.events.Tx, Events: f.events.Events,
	}
	meterValuesHandler := ocpp16.MeterValuesHandler{
		TransactionStore: f.engine, MeterValuesStore: f.engine, Tx: f.events.Tx, Events: f.events.Events, Sessions: f.service,
	}
	stopHandler := ocpp16.StopTransactionHandler{
		Clock: f.clock, TokenStore: f.engine, RegistryStore: f.engine, OrgResolver: orgs, TransactionStore: f.engine,
		Tx: f.events.Tx, Events: f.events.Events, Analyzer: f.service.Analyzer, Sessions: f.service,
	}

	// the station sends each message at the time that the message names
	f.clock.SetTime(minute(0))
	resp, err := startHandler.HandleCall(ctx, testStation, &types.StartTransactionJson{
		ConnectorId: 1, IdTag: testToken, MeterStart: meterStartWh, Timestamp: minute(0).Format(time.RFC3339),
	})
	require.NoError(t, err)
	transactionId := resp.(*types.StartTransactionResponseJson).TransactionId
	id := ocpp16.ConvertToUUID(transactionId)
	require.NoError(t, f.engine.SetTransactionTariff(ctx, testStation, id, &f.parking.Id, ptr(1), "connector"))
	wh := types.MeterValuesJsonMeterValueElemSampledValueElemUnitWh
	for _, reading := range [][2]int{{30, 105_500}, {60, 111_000}, {90, 111_000}, {120, 111_000}} {
		f.clock.SetTime(minute(float64(reading[0])))
		_, err := meterValuesHandler.HandleCall(ctx, testStation, &types.MeterValuesJson{
			ConnectorId: 1, TransactionId: &transactionId,
			MeterValue: []types.MeterValuesJsonMeterValueElem{{
				Timestamp:    minute(float64(reading[0])).Format(time.RFC3339),
				SampledValue: []types.MeterValuesJsonMeterValueElemSampledValueElem{{Value: strconv.Itoa(reading[1]), Unit: &wh}},
			}},
		})
		require.NoError(t, err)
	}
	assert.Empty(t, f.cdrsOf(t, testStation, id), "a transaction that runs has no CDR")
	f.events.Take(t)
	stop := &types.StopTransactionJson{TransactionId: transactionId, MeterStop: 111_000, Timestamp: minute(160).Format(time.RFC3339)}

	f.clock.SetTime(minute(160))
	_, err = stopHandler.HandleCall(ctx, testStation, stop)

	require.NoError(t, err)
	stored := f.cdrsOf(t, testStation, id)
	require.Len(t, stored, 1)
	cdr := stored[0]
	assert.Equal(t, testOrg, cdr.OrgId)
	assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost)
	assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
	assert.Equal(t, int64(6000), cdr.TotalParkingS)
	assert.Equal(t, sessionStart, cdr.StartDateTime)
	assert.Equal(t, minute(160), cdr.EndDateTime)
	assert.Equal(t, minute(160), cdr.CreatedAt)
	assert.Equal(t, ptr(int64(100_000)), cdr.MeterStartWh)
	assert.Equal(t, ptr(int64(111_000)), cdr.MeterStopWh)
	assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"}, cdr.Token)
	assert.Equal(t, store.CdrAuthMethodAuthRequest, cdr.AuthMethod)
	assert.Equal(t, &f.evse.Id, cdr.EvseUid)
	assert.Nil(t, cdr.Remark)
	transaction := f.transaction(t, testStation, id)
	assert.Equal(t, cdr.TotalCost, transaction.Cost.Total)
	require.NotNil(t, transaction.Analysis)

	evs := f.events.Take(t)
	require.Equal(t, []string{events.TypeSessionCompleted, events.TypeCdrCreated}, eventstest.Types(evs))
	completed := eventstest.Data[events.SessionCompletedData](t, evs[0])
	created := eventstest.Data[events.CdrCreatedData](t, evs[1])
	assert.Equal(t, completed.Cost.ExclVat, created.TotalCost.ExclVat, "the session and its CDR cost the same")
	assert.Equal(t, completed.Cost.InclVat, created.TotalCost.InclVat)
	assert.Equal(t, id, created.TransactionId)
	assert.Equal(t, cdr.Id, created.CdrId)

	// the station did not get the answer and sends its stop again
	f.clock.SetTime(minute(161))
	_, err = stopHandler.HandleCall(ctx, testStation, stop)
	require.NoError(t, err)
	assert.Equal(t, stored, f.cdrsOf(t, testStation, id), "the CDR is as it was")
	assert.Equal(t, []string{events.TypeSessionCompleted}, eventstest.Types(f.events.Take(t)))

	// without a session service the handler makes no CDR, and the sweep does
	resp, err = startHandler.HandleCall(ctx, testStation, &types.StartTransactionJson{
		ConnectorId: 1, IdTag: testToken, MeterStart: 111_000, Timestamp: minute(200).Format(time.RFC3339),
	})
	require.NoError(t, err)
	second := resp.(*types.StartTransactionResponseJson).TransactionId
	stopHandler.Sessions, stopHandler.Analyzer = nil, nil
	_, err = stopHandler.HandleCall(ctx, testStation, &types.StopTransactionJson{
		TransactionId: second, MeterStop: 115_000, Timestamp: minute(230).Format(time.RFC3339),
	})
	require.NoError(t, err)
	secondId := ocpp16.ConvertToUUID(second)
	assert.Empty(t, f.cdrsOf(t, testStation, secondId))
	f.clock.SetTime(minute(231))
	require.NoError(t, f.sweeper().Sweep(ctx))
	swept := f.cdrsOf(t, testStation, secondId)
	require.Len(t, swept, 1)
	assert.True(t, swept[0].Unpriced, "its tariff was not chosen, and there is no price for such transactions")
	assert.Equal(t, int64(4000), swept[0].TotalEnergyWh)
	assert.Equal(t, int64(1800), swept[0].TotalTimeS)
	assert.Len(t, f.cdrsOf(t, testStation, id), 1)
}

// An OCPP 2.0.1 transaction gets one CDR when its Ended event is handled.
func TestOcpp201EndedEventMakesOneCdr(t *testing.T) {
	ctx := context.Background()
	f := endOf(t)
	require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, testStation, &store.ChargeStationRuntimeDetails{OcppVersion: "2.0.1"}))
	orgs := events.StaticOrgResolver{OrgId: testOrg}
	handler := ocpp201.TransactionEventHandler{
		Store:            f.events.Engine(f.engine),
		TokenAuthService: &services.OcppTokenAuthService{Clock: f.clock, TokenStore: f.engine, OrgResolver: orgs, Registry: f.engine},
		OrgResolver:      orgs,
		Clock:            f.clock,
		Analyzer:         f.service.Analyzer,
		Sessions:         f.service,
	}
	event := func(eventType types201.TransactionEventEnumType, transactionId string, seqNo int, m float64, registerWh float64) *float64 {
		t.Helper()
		f.clock.SetTime(minute(m))
		sampled := types201.SampledValueType{Value: registerWh, Measurand: ptr(types201.MeasurandEnumTypeEnergyActiveImportRegister)}
		request := &types201.TransactionEventRequestJson{
			EventType: eventType, TriggerReason: types201.TriggerReasonEnumTypeMeterValuePeriodic, Timestamp: minute(m).Format(time.RFC3339),
			SeqNo: seqNo, Evse: &types201.EVSEType{Id: 1, ConnectorId: ptr(1)},
			TransactionInfo: types201.TransactionType{TransactionId: transactionId},
			MeterValue:      []types201.MeterValueType{{Timestamp: minute(m).Format(time.RFC3339), SampledValue: []types201.SampledValueType{sampled}}},
		}
		if eventType == types201.TransactionEventEnumTypeStarted {
			request.IdToken = &types201.IdTokenType{IdToken: testToken, Type: types201.IdTokenEnumTypeISO14443}
		}
		resp, err := handler.HandleCall(ctx, testStation, request)
		require.NoError(t, err)
		return resp.(*types201.TransactionEventResponseJson).TotalCost
	}

	assert.Nil(t, event(types201.TransactionEventEnumTypeStarted, "tx-201", 0, 0, 100_000))
	require.NoError(t, f.engine.SetTransactionTariff(ctx, testStation, "tx-201", &f.parking.Id, ptr(1), "location"))
	for seqNo, reading := range [][2]float64{{30, 105_500}, {60, 111_000}, {90, 111_000}, {120, 111_000}} {
		assert.Nil(t, event(types201.TransactionEventEnumTypeUpdated, "tx-201", seqNo+1, reading[0], reading[1]))
	}
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-201"))

	total := event(types201.TransactionEventEnumTypeEnded, "tx-201", 5, 160, 111_000)

	assert.Equal(t, ptr(7.02), total)
	stored := f.cdrsOf(t, testStation, "tx-201")
	require.Len(t, stored, 1)
	cdr := stored[0]
	assert.Equal(t, testOrg, cdr.OrgId)
	assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost)
	assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
	assert.Equal(t, int64(6000), cdr.TotalParkingS)
	assert.Equal(t, sessionStart, cdr.StartDateTime)
	assert.Equal(t, minute(160), cdr.EndDateTime)
	assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"}, cdr.Token)
	assert.Equal(t, ptr("location"), cdr.TariffSource)
	// the transactions of OCPP 2.0.1 do not keep their EVSE: the location is that of the
	// charge station
	assert.Equal(t, "LOC-1", cdr.Location.Id)
	assert.Equal(t, ptr("party-a"), cdr.PartyRef)
	assert.Equal(t, ptr(cdrs.RemarkNoEvse), cdr.Remark)
	created := f.created(t)
	require.Len(t, created, 1)
	assert.Equal(t, cdr.Id, eventstest.Data[events.CdrCreatedData](t, created[0]).CdrId)
	assert.Equal(t, testOrg, created[0].OrgId)

	// the sweep finds nothing left to do
	f.clock.SetTime(minute(200))
	require.NoError(t, f.sweeper().Sweep(ctx))
	assert.Len(t, f.cdrsOf(t, testStation, "tx-201"), 1)
	assert.Empty(t, f.created(t))
}
