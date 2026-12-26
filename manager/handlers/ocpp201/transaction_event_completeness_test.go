// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	msghandlers "github.com/thoughtworks/maeve-csms/manager/handlers"
	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/money"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessionrules"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// What a transaction of OCPP 2.0.1 records, as one of OCPP 1.6 does: where and how it
// started, its token, its readings, its end, its cost so far (also for the station, with
// CostUpdated), its final cost and its session events; and an event that the station
// sends again changes nothing.

// withCostUpdates gives the handler of the fixture a CostUpdates on the queue that sends
// the cost so far at most once a minute, on a change of a cent or more.
func withCostUpdates(f *tariffFixture, queue *recordingQueue) *tariffFixture {
	f.handler.CostUpdates = &handlers.CostUpdates{Commands: queue, Interval: time.Minute, MinDelta: 0.01, Clock: f.handler.Clock}
	return f
}

// withEvents has the handler of the fixture emit its session events into the outbox of
// its store, and returns what takes them from there.
func withEvents(f *tariffFixture) *eventstest.Fixture {
	fixture := eventstest.New(f.engine, tariffOrgA, f.handler.Clock)
	f.handler.Store = fixture.Engine(f.engine)
	f.handler.Events = fixture.Events
	if f.handler.Sessions != nil {
		f.handler.Sessions.Tx = fixture.Tx
	}
	return fixture
}

// resend handles an event as the station sends it again: with its seqNo.
func (f *tariffFixture) resend(t *testing.T, req *types.TransactionEventRequestJson) *types.TransactionEventResponseJson {
	t.Helper()
	resp, err := f.handler.HandleCall(context.Background(), tariffStation, req)
	require.NoError(t, err)
	return resp.(*types.TransactionEventResponseJson)
}

// sessionMinute is the time of a minute of the sessions of analysisEvent.
func sessionMinute(minute int) time.Time {
	return analysisSessionStart.Add(time.Duration(minute) * time.Minute)
}

// withToken gives the event the token.
func withToken(req *types.TransactionEventRequestJson, idToken string) *types.TransactionEventRequestJson {
	req.IdToken = &types.IdTokenType{Type: types.IdTokenEnumTypeISO14443, IdToken: idToken}
	return req
}

// registerValue is a reading of the energy register in a unit, with a multiplier, in the
// context.
func registerValue(value float64, unit string, multiplier int, readingContext types.ReadingContextEnumType) types.SampledValueType {
	return types.SampledValueType{
		Value:         value,
		Context:       &readingContext,
		Measurand:     makePtr(types.MeasurandEnumTypeEnergyActiveImportRegister),
		UnitOfMeasure: &types.UnitOfMeasureType{Unit: unit, Multiplier: multiplier},
	}
}

func meterValueAt(at time.Time, sampled ...types.SampledValueType) types.MeterValueType {
	return types.MeterValueType{Timestamp: at.Format(time.RFC3339), SampledValue: sampled}
}

func TestStartedEventRecordsWhereAndHowTheTransactionStarted(t *testing.T) {
	ctx := context.Background()
	f := newTariffFixture(t)
	require.NoError(t, f.engine.CreateReservation(ctx, &store.Reservation{
		ReservationId: 42, ChargeStationId: tariffStation, ConnectorId: 2, IdTag: "RFID0001",
		ExpiryDate: tariffClockTime.Add(time.Hour), Status: store.ReservationStatusAccepted,
	}))
	eventTime, err := time.Parse(time.RFC3339, tariffEventTime)
	require.NoError(t, err)

	started := transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", "RFID0001", 1, 2)
	started.ReservationId = makePtr(42)
	started.TransactionInfo.RemoteStartId = makePtr(7)
	started.TransactionInfo.ChargingState = makePtr(types.ChargingStateEnumTypeEVConnected)
	started.MeterValue = []types.MeterValueType{meterValueAt(eventTime, registerValue(12.345, "kWh", 0, types.ReadingContextEnumTypeTransactionBegin))}
	transaction := f.send(t, started)

	assert.Equal(t, makePtr(1), transaction.EvseId)
	assert.Equal(t, makePtr(2), transaction.ConnectorId)
	require.NotNil(t, transaction.StartedAt)
	assert.True(t, eventTime.Equal(*transaction.StartedAt), "%s", transaction.StartedAt)
	assert.Equal(t, makePtr(int64(12_345)), transaction.MeterStartWh)
	assert.Equal(t, "RFID0001", transaction.IdToken)
	assert.Equal(t, string(types.IdTokenEnumTypeISO14443), transaction.TokenType)
	assert.Equal(t, makePtr(7), transaction.RemoteStartId)
	assert.Equal(t, makePtr(42), transaction.ReservationId)
	assert.Equal(t, makePtr("EVConnected"), transaction.ChargingState)
	assert.Equal(t, makePtr(0), transaction.LastSeqNo)
	reservation, err := f.engine.GetReservation(ctx, 42)
	require.NoError(t, err)
	assert.Equal(t, store.ReservationStatusUsed, reservation.Status, "the reservation is used")

	// the charging state is the one reported last; the start stays
	updated := transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "", 1, 2)
	updated.TransactionInfo.ChargingState = makePtr(types.ChargingStateEnumTypeCharging)
	updated.TransactionInfo.RemoteStartId = makePtr(8)
	updated.MeterValue = []types.MeterValueType{meterValueAt(eventTime.Add(time.Minute), registerValue(12_500, "Wh", 0, types.ReadingContextEnumTypeSamplePeriodic))}
	transaction = f.send(t, updated)

	assert.Equal(t, makePtr("Charging"), transaction.ChargingState)
	assert.Equal(t, makePtr(7), transaction.RemoteStartId)
	assert.Equal(t, makePtr(int64(12_345)), transaction.MeterStartWh)
	assert.True(t, eventTime.Equal(*transaction.StartedAt))
	assert.Equal(t, makePtr(1), transaction.LastSeqNo)
	assert.Len(t, transaction.MeterValues, 2)

	// connector 1 when the station names only the EVSE, and no meter start without a
	// reading
	other := f.send(t, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-2", "RFID0001", 2))
	assert.Equal(t, makePtr(2), other.EvseId)
	assert.Equal(t, makePtr(1), other.ConnectorId)
	assert.Nil(t, other.MeterStartWh)
	assert.Nil(t, other.RemoteStartId)
}

// The first event of a transaction may come without its EVSE, its reading or its token:
// a later event gives them.
func TestALaterEventGivesWhatTheTransactionDoesNotHaveYet(t *testing.T) {
	f := newTariffFixture(t)
	groupId := employeesGroup(t, f)

	transaction := f.send(t, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", ""))
	assert.Nil(t, transaction.EvseId)
	assert.Empty(t, transaction.IdToken)

	// the station reads a card after the start
	updated := withToken(transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "", 1, 1), "EMP00001")
	updated.MeterValue = []types.MeterValueType{meterValueAt(sessionMinute(0), registerValue(100_000, "Wh", 0, types.ReadingContextEnumTypeTransactionBegin))}
	answer := f.answer(t, updated)

	require.NotNil(t, answer.IdTokenInfo)
	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, answer.IdTokenInfo.Status)
	transaction = f.stored(t, "tx-1")
	assert.Equal(t, "EMP00001", transaction.IdToken)
	assert.Equal(t, string(types.IdTokenEnumTypeISO14443), transaction.TokenType)
	assert.Equal(t, &groupId, transaction.TokenGroupId, "the transaction counts for the group of the token")
	assert.Equal(t, makePtr(1), transaction.EvseId)
	assert.Equal(t, makePtr(1), transaction.ConnectorId)
	assert.Equal(t, makePtr(int64(100_000)), transaction.MeterStartWh)
	assertTariff(t, f.employee, 1, "token_group", transaction, "the tariff of the token of the transaction")

	// a later token, EVSE or reading at the start does not replace them
	later := withToken(transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "", 2, 1), "RFID0001")
	later.MeterValue = []types.MeterValueType{meterValueAt(sessionMinute(1), registerValue(90_000, "Wh", 0, types.ReadingContextEnumTypeTransactionBegin))}
	transaction = f.send(t, later)
	assert.Equal(t, "EMP00001", transaction.IdToken)
	assert.Equal(t, makePtr(1), transaction.EvseId)
	assert.Equal(t, makePtr(int64(100_000)), transaction.MeterStartWh)
}

func TestEndedEventEndsTheTransaction(t *testing.T) {
	session := func(t *testing.T, ended *types.TransactionEventRequestJson) *store.Transaction {
		t.Helper()
		f := newTariffFixture(t)
		f.send(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
		f.send(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1))
		return f.send(t, ended)
	}

	t.Run("with the reason that the station gives", func(t *testing.T) {
		ended := analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1)
		ended.TransactionInfo.StoppedReason = makePtr(types.ReasonEnumTypeEVDisconnected)
		transaction := session(t, ended)

		assert.Equal(t, makePtr("EVDisconnected"), transaction.StopReason)
		require.NotNil(t, transaction.StoppedAt)
		assert.True(t, sessionMinute(60).Equal(*transaction.StoppedAt))
		assert.Equal(t, makePtr(int64(100_000)), transaction.MeterStartWh)
		assert.Equal(t, makePtr(int64(111_000)), transaction.MeterStopWh)
		assert.Equal(t, makePtr(int64(11_000)), transaction.EnergyWh)
		assert.Equal(t, 2, transaction.EndedSeqNo)
		assert.Equal(t, makePtr(2), transaction.LastSeqNo)
	})

	t.Run("Local when the station gives none", func(t *testing.T) {
		transaction := session(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1))
		assert.Equal(t, makePtr("Local"), transaction.StopReason)
	})

	t.Run("without a reading: the newest reading that is stored", func(t *testing.T) {
		ended := transactionEvent(types.TransactionEventEnumTypeEnded, "tx-1", "", 1, 1)
		ended.SeqNo, ended.Timestamp = 2, sessionMinute(60).Format(time.RFC3339)
		transaction := session(t, ended)
		assert.Equal(t, makePtr(int64(105_500)), transaction.MeterStopWh)
		assert.Equal(t, makePtr(int64(5_500)), transaction.EnergyWh)
		assert.True(t, sessionMinute(60).Equal(*transaction.StoppedAt))
	})

	t.Run("a meter stop below the meter start: the energy is not known", func(t *testing.T) {
		transaction := session(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 99_000, 1, 1))
		assert.Equal(t, makePtr(int64(99_000)), transaction.MeterStopWh)
		assert.Nil(t, transaction.EnergyWh)
	})
}

// The register is read in Wh or kWh, with the multiplier, at the start and at the end.
func TestTheEnergyRegisterIsReadInItsUnit(t *testing.T) {
	for name, tc := range map[string]struct {
		unit         string
		multiplier   int
		start, stop  float64
		wantStart    int64
		wantStop     int64
		wantEnergyWh int64
	}{
		"Wh":                   {unit: "Wh", start: 12_000, stop: 23_000, wantStart: 12_000, wantStop: 23_000, wantEnergyWh: 11_000},
		"no unit is Wh":        {unit: "", start: 12_000, stop: 23_000, wantStart: 12_000, wantStop: 23_000, wantEnergyWh: 11_000},
		"kWh":                  {unit: "kWh", start: 12.0004, stop: 23.0005, wantStart: 12_000, wantStop: 23_001, wantEnergyWh: 11_001},
		"kWh with multiplier":  {unit: "kWh", multiplier: 1, start: 1.2, stop: 2.3, wantStart: 12_000, wantStop: 23_000, wantEnergyWh: 11_000},
		"Wh with multiplier 3": {unit: "Wh", multiplier: 3, start: 12, stop: 23, wantStart: 12_000, wantStop: 23_000, wantEnergyWh: 11_000},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTariffFixture(t)
			started := transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", "RFID0001", 1, 1)
			started.MeterValue = []types.MeterValueType{meterValueAt(sessionMinute(0), registerValue(tc.start, tc.unit, tc.multiplier, types.ReadingContextEnumTypeTransactionBegin))}
			f.send(t, started)
			ended := transactionEvent(types.TransactionEventEnumTypeEnded, "tx-1", "", 1, 1)
			ended.MeterValue = []types.MeterValueType{meterValueAt(sessionMinute(60), registerValue(tc.stop, tc.unit, tc.multiplier, types.ReadingContextEnumTypeTransactionEnd))}

			transaction := f.send(t, ended)

			assert.Equal(t, &tc.wantStart, transaction.MeterStartWh)
			assert.Equal(t, &tc.wantStop, transaction.MeterStopWh)
			assert.Equal(t, &tc.wantEnergyWh, transaction.EnergyWh)
		})
	}
}

// The cost so far goes to the station at most once a minute, and only when it changed by
// a cent; the end of the transaction is answered with the total cost instead.
func TestUpdatedEventsSendTheCostSoFarToTheStation(t *testing.T) {
	queue := &recordingQueue{}
	f := withCostUpdates(newCostFixture(t), queue)
	at := func(d time.Duration) { f.setTime(analysisSessionStart.Add(d)) }

	at(0)
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
	assert.Empty(t, queue.commands, "the start has no cost so far")

	// 5.5 kWh at 0.30
	at(30 * time.Minute)
	answer := f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1))
	assert.Nil(t, answer.TotalCost)
	assert.Equal(t, []types.CostUpdatedRequestJson{costUpdated("tx-1", 1.65)}, queue.costs(t))

	// 6 kWh within the minute: stored, not sent
	at(30*time.Minute + 30*time.Second)
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 2, 30, 106_000, 1, 1))
	assert.Equal(t, makePtr(1.8), f.stored(t, "tx-1").LastCost)
	assert.Len(t, queue.costs(t), 1)

	// after the minute: sent
	at(31*time.Minute + 30*time.Second)
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 3, 31, 106_000, 1, 1))
	assert.Equal(t, []types.CostUpdatedRequestJson{costUpdated("tx-1", 1.65), costUpdated("tx-1", 1.8)}, queue.costs(t))

	// the same cost is not sent again
	at(33 * time.Minute)
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 4, 33, 106_000, 1, 1))
	assert.Len(t, queue.costs(t), 2)

	at(34 * time.Minute)
	ended := f.answer(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 5, 34, 106_000, 1, 1))
	assert.Equal(t, makePtr(1.8), ended.TotalCost)
	assert.Len(t, queue.costs(t), 2, "the end gets its total cost with the answer")
}

// A transaction without a token and without a tariff has no cost for the station.
func TestNoCostUpdatedForATransactionWithoutTokenOrTariff(t *testing.T) {
	queue := &recordingQueue{}
	f := withCostUpdates(newCostFixture(t), queue)
	f.handler.Sessions.Fallback = nil
	// EVSE 2 has no tariff
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 2, 1))
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 2, 1))
	assert.Zero(t, queue.calls)
}

// A CostUpdated that cannot be queued is logged: the answer, and what is stored, are what
// they are without it.
func TestACostUpdatedThatCannotBeQueuedLeavesTheAnswer(t *testing.T) {
	plain := newCostFixture(t)
	queue := &recordingQueue{err: errors.New("the queue is down")}
	f := withCostUpdates(newCostFixture(t), queue)

	for _, req := range []func() *types.TransactionEventRequestJson{
		func() *types.TransactionEventRequestJson {
			return withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001")
		},
		func() *types.TransactionEventRequestJson {
			return analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1)
		},
		func() *types.TransactionEventRequestJson {
			return analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1)
		},
	} {
		want := plain.answer(t, req())
		assert.Equal(t, want, f.answer(t, req()))
	}
	assert.Equal(t, 1, queue.calls, "the cost so far was tried")
	assert.Equal(t, plain.stored(t, "tx-1").Cost, f.stored(t, "tx-1").Cost)
	assert.Equal(t, makePtr(3.3), f.stored(t, "tx-1").LastCost)
}

// An event that the station sends again (its seqNo was applied) changes nothing and gets
// the answer that it got.
func TestAnEventThatIsSentAgainChangesNothing(t *testing.T) {
	queue := &recordingQueue{}
	f := withCostUpdates(newCostFixture(t), queue)
	outbox := withEvents(f)
	f.setTime(analysisSessionStart.Add(30 * time.Minute))

	started := withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001")
	updated := analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1)
	ended := withToken(analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1), "RFID0001")

	answerToStart := f.resend(t, started)
	assert.Equal(t, answerToStart, f.resend(t, started))
	assert.Equal(t, []string{events.TypeSessionStarted}, eventstest.Types(outbox.Take(t)))
	assert.Len(t, f.stored(t, "tx-1").MeterValues, 1)

	first := f.resend(t, updated)
	assert.Equal(t, first, f.resend(t, updated))
	assert.Equal(t, answerToStart, f.resend(t, started), "an earlier event too")
	assert.Equal(t, []string{events.TypeSessionUpdated}, eventstest.Types(outbox.Take(t)))
	assert.Len(t, f.stored(t, "tx-1").MeterValues, 2)
	assert.Len(t, queue.commands, 1)

	first = f.resend(t, ended)
	require.NotNil(t, first.TotalCost)
	assert.Equal(t, makePtr(3.3), first.TotalCost)
	stored := f.stored(t, "tx-1")
	assert.Equal(t, first, f.resend(t, ended), "with the total cost")
	assert.Equal(t, []string{events.TypeSessionCompleted}, eventstest.Types(outbox.Take(t)))
	assert.Equal(t, stored, f.stored(t, "tx-1"))
	assert.Len(t, stored.MeterValues, 3)
}

// The seqNo of a transaction is stored with it: an event that is sent again is known as
// such by another instance of the manager, and after a restart.
func TestAnEventThatIsSentAgainIsKnownAfterARestart(t *testing.T) {
	f := newCostFixture(t)
	updated := analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1)
	f.resend(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
	want := f.resend(t, updated)

	// a handler with a new session service and nothing in memory, on the same store
	restarted := rated(&tariffFixture{engine: f.engine, handler: f.handler})
	restarted.handler.CostUpdates = &handlers.CostUpdates{Commands: &recordingQueue{}, Clock: f.handler.Clock}

	assert.Equal(t, want, restarted.resend(t, updated))
	transaction := f.stored(t, "tx-1")
	assert.Len(t, transaction.MeterValues, 2)
	assert.Equal(t, makePtr(1), transaction.LastSeqNo)

	// the next one is applied
	restarted.resend(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 2, 60, 111_000, 1, 1))
	assert.Len(t, f.stored(t, "tx-1").MeterValues, 3)
}

// The Ended event of a transaction that has not ended is applied whatever its seqNo: the
// station does not number its events, or sends them out of order.
func TestTheEndOfATransactionIsAppliedWhateverItsSeqNo(t *testing.T) {
	f := newCostFixture(t)
	f.resend(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
	f.resend(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 3, 30, 105_500, 1, 1))

	ended := f.resend(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1))

	assert.Equal(t, makePtr(3.3), ended.TotalCost)
	transaction := f.stored(t, "tx-1")
	assert.Equal(t, makePtr(int64(11_000)), transaction.EnergyWh)
	assert.Equal(t, makePtr(3), transaction.LastSeqNo, "the seqNo does not go back")
}

// A transaction whose Started event was lost is created by the event that comes first,
// also by its Ended event.
func TestAnEndedEventCreatesTheTransactionThatItEnds(t *testing.T) {
	f := newCostFixture(t)
	outbox := withEvents(f)

	ended := withToken(transactionEvent(types.TransactionEventEnumTypeEnded, "tx-1", "", 1, 1), "RFID0001")
	ended.SeqNo, ended.Timestamp = 3, sessionMinute(60).Format(time.RFC3339)
	ended.MeterValue = []types.MeterValueType{
		meterValueAt(sessionMinute(0), registerValue(100_000, "Wh", 0, types.ReadingContextEnumTypeTransactionBegin)),
		meterValueAt(sessionMinute(60), registerValue(111_000, "Wh", 0, types.ReadingContextEnumTypeTransactionEnd)),
	}

	answer := f.resend(t, ended)

	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, answer.IdTokenInfo.Status)
	assert.Equal(t, makePtr(3.3), answer.TotalCost)
	transaction := f.stored(t, "tx-1")
	assert.True(t, sessionMinute(0).Equal(*transaction.StartedAt), "the start is the reading at the start")
	assert.True(t, sessionMinute(60).Equal(*transaction.StoppedAt))
	assert.Equal(t, makePtr(int64(100_000)), transaction.MeterStartWh)
	assert.Equal(t, makePtr(int64(111_000)), transaction.MeterStopWh)
	assert.Equal(t, makePtr(int64(11_000)), transaction.EnergyWh)
	assert.Equal(t, makePtr("Local"), transaction.StopReason)
	assert.Equal(t, "RFID0001", transaction.IdToken)
	assert.Equal(t, 3, transaction.EndedSeqNo)
	assert.Len(t, transaction.MeterValues, 2)
	assertTariff(t, f.regular, 1, "connector", transaction)
	require.NotNil(t, transaction.Cost)
	assert.True(t, transaction.Cost.Final)
	assert.Equal(t, []string{events.TypeSessionStarted, events.TypeSessionCompleted}, eventstest.Types(outbox.Take(t)))
}

// The session events of a 2.0.1 transaction are those of a 1.6 one.
func TestTheSessionEventsOfATransaction(t *testing.T) {
	f := newCostFixture(t)
	outbox := withEvents(f)
	f.setTime(analysisSessionStart.Add(time.Hour))

	f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 2), "RFID0001"))
	evs := outbox.Take(t)
	require.Equal(t, []string{events.TypeSessionStarted}, eventstest.Types(evs))
	started := eventstest.Data[events.SessionStartedData](t, evs[0])
	assert.Equal(t, tariffStation, started.StationKey)
	assert.Equal(t, "tx-1", started.TransactionId)
	assert.Equal(t, "tx-1", started.OcppTransactionId)
	assert.Equal(t, "ocpp2.0.1", started.OcppVersion)
	assert.Equal(t, makePtr(1), started.EvseId)
	assert.Equal(t, makePtr(2), started.ConnectorId)
	assert.Equal(t, "RFID0001", started.IdToken)
	assert.Equal(t, "ISO14443", started.TokenType)
	assert.Equal(t, "Accepted", started.AuthStatus)
	assert.True(t, sessionMinute(0).Equal(started.StartedAt))
	assert.Equal(t, makePtr(int64(100_000)), started.MeterStartWh)
	assert.Equal(t, &f.second.Id, started.TariffId)
	assert.Equal(t, makePtr("connector"), started.TariffSource)

	f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 2))
	evs = outbox.Take(t)
	require.Equal(t, []string{events.TypeSessionUpdated}, eventstest.Types(evs))
	updated := eventstest.Data[events.SessionUpdatedData](t, evs[0])
	assert.Equal(t, "tx-1", updated.TransactionId)
	assert.Equal(t, makePtr(1), updated.EvseId)
	assert.Equal(t, makePtr(2), updated.ConnectorId)
	assert.True(t, sessionMinute(30).Equal(updated.SampledAt))
	assert.Equal(t, makePtr(int64(105_500)), updated.MeterWh)
	assert.Equal(t, makePtr(int64(5_500)), updated.EnergyWh)
	require.NotNil(t, updated.Cost)
	// 5.5 kWh at 0.35, to the cent
	assert.Equal(t, money.Amount(1_9300), updated.Cost.InclVat)
	assert.False(t, updated.Cost.Final)

	f.answer(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 2))
	evs = outbox.Take(t)
	require.Equal(t, []string{events.TypeSessionCompleted}, eventstest.Types(evs))
	completed := eventstest.Data[events.SessionCompletedData](t, evs[0])
	assert.Equal(t, "tx-1", completed.TransactionId)
	assert.Equal(t, "RFID0001", completed.IdToken)
	assert.Equal(t, makePtr(1), completed.EvseId)
	assert.Equal(t, makePtr(2), completed.ConnectorId)
	assert.True(t, sessionMinute(60).Equal(completed.StoppedAt))
	assert.Equal(t, makePtr(int64(3600)), completed.DurationS)
	assert.Equal(t, makePtr(int64(100_000)), completed.MeterStartWh)
	assert.Equal(t, makePtr(int64(111_000)), completed.MeterStopWh)
	assert.Equal(t, makePtr(int64(11_000)), completed.EnergyWh)
	assert.Equal(t, "Local", completed.StopReason)
	require.NotNil(t, completed.Cost)
	// 11 kWh at 0.35
	assert.Equal(t, money.Amount(3_8500), completed.Cost.InclVat)
	assert.True(t, completed.Cost.Final)

	// the transaction that the event was about has the same cost
	assert.Equal(t, money.Amount(3_8500), f.stored(t, "tx-1").Cost.Total.InclVat)
}

// fakeRuleChecker gives its decision for every token, and remembers the stages and the
// EVSEs that it was asked at.
type fakeRuleChecker struct {
	decision sessionrules.AuthDecision
	stages   []sessionrules.Stage
	evses    []*int
}

func (c *fakeRuleChecker) CheckAuthorization(_ context.Context, _, _ string, _ *store.Token, stage sessionrules.Stage, connectorId *int) (sessionrules.AuthDecision, error) {
	c.stages = append(c.stages, stage)
	c.evses = append(c.evses, connectorId)
	return c.decision, nil
}

// The energy limit of a token (Module 7) refuses it as Blocked when its transaction
// starts. The transaction is recorded all the same: the station stops it. The token that
// stops a transaction is not held to the limit.
func TestAnEnergyLimitBlocksTheTokenOfATransaction(t *testing.T) {
	f := newTariffFixture(t)
	rules := &fakeRuleChecker{decision: sessionrules.AuthDecision{Allowed: false, Status: store.RejectStatusBlocked}}
	f.handler.TokenAuthService = &services.OcppTokenAuthService{
		Clock: f.handler.Clock, TokenStore: f.engine, OrgResolver: f.handler.OrgResolver, Registry: f.engine,
		AllowAnyToken: true, SessionRules: rules,
	}

	answer := f.answer(t, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", "RFID0001", 1, 2))

	require.NotNil(t, answer.IdTokenInfo)
	assert.Equal(t, types.AuthorizationStatusEnumTypeBlocked, answer.IdTokenInfo.Status)
	assert.Equal(t, makePtr(tariffClockTime.Format(time.RFC3339)), answer.IdTokenInfo.CacheExpiryDateTime)
	assert.Equal(t, []sessionrules.Stage{sessionrules.StageStartTransaction}, rules.stages)
	assert.Equal(t, []*int{makePtr(1)}, rules.evses)
	assert.Equal(t, "RFID0001", f.stored(t, "tx-1").IdToken, "the transaction is recorded")

	ended := f.answer(t, transactionEvent(types.TransactionEventEnumTypeEnded, "tx-1", "RFID0001", 1, 2))
	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, ended.IdTokenInfo.Status)
	assert.Len(t, rules.stages, 1, "the token that stops the transaction")
}

// Nothing that a charge station of a suspended tenant does is refused or left out: its
// transaction is recorded, rated, and its station gets the cost so far.
func TestATransactionOfASuspendedTenantIsRecordedAndRated(t *testing.T) {
	ctx := context.Background()
	queue := &recordingQueue{}
	f := withCostUpdates(newCostFixture(t), queue)
	require.NoError(t, f.engine.PutTenant(ctx, &store.Tenant{
		OrgId: tariffOrgA, Path: store.OrgPathLabel(tariffOrgA), Slug: "tenant-a", OrgKey: "aaaa", Hostnames: []string{"a.example"},
	}))
	found, err := f.engine.SetTenantStatus(ctx, tariffOrgA, store.TenantStatusSuspended)
	require.NoError(t, err)
	require.True(t, found)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: f.engine, Stations: f.engine}
	f.handler.OrgResolver = resolver
	f.handler.TokenAuthService = &services.OcppTokenAuthService{
		Clock: f.handler.Clock, TokenStore: f.engine, OrgResolver: resolver, Registry: f.engine, AllowAnyToken: true,
	}

	started := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, started.IdTokenInfo.Status)
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1))
	ended := f.answer(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1))

	assert.Equal(t, makePtr(3.3), ended.TotalCost)
	require.Len(t, queue.commands, 1)
	assert.Equal(t, tariffOrgA, queue.commands[0].OrgId)
	assert.Equal(t, []types.CostUpdatedRequestJson{costUpdated("tx-1", 1.65)}, queue.costs(t))
	transaction := f.stored(t, "tx-1")
	assert.Equal(t, tariffOrgA, transaction.OrgId)
	require.NotNil(t, transaction.Cost)
	assert.True(t, transaction.Cost.Final)
}

// The meter values that a station sends with MeterValues are stored with the transaction
// that runs on their EVSE, now that a transaction has its EVSE.
func TestMeterValuesAreStoredWithTheTransactionOfTheirEvse(t *testing.T) {
	ctx := context.Background()
	f := newTariffFixture(t)
	f.send(t, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", "RFID0001", 1, 2))
	f.send(t, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-2", "RFID0001", 2))
	handler := handlers.MeterValuesHandler{Store: f.engine, Transactions: f.engine}

	transactionOf := func(evseId int) string {
		t.Helper()
		_, err := handler.HandleCall(ctx, tariffStation, &types.MeterValuesRequestJson{
			EvseId:     evseId,
			MeterValue: []types.MeterValueType{meterValueAt(sessionMinute(evseId), registerValue(1000, "Wh", 0, types.ReadingContextEnumTypeSamplePeriodic))},
		})
		require.NoError(t, err)
		result, err := f.engine.QueryMeterValues(ctx, store.MeterValuesFilter{ChargeStationId: tariffStation, ConnectorId: &evseId, Limit: 100})
		require.NoError(t, err)
		require.NotEmpty(t, result.MeterValues)
		return result.MeterValues[len(result.MeterValues)-1].TransactionId
	}

	assert.Equal(t, "tx-1", transactionOf(1))
	assert.Equal(t, "tx-2", transactionOf(2))
	assert.Empty(t, transactionOf(3), "no transaction runs on EVSE 3")

	f.send(t, transactionEvent(types.TransactionEventEnumTypeEnded, "tx-1", "", 1, 2))
	assert.Empty(t, transactionOf(1), "the transaction of EVSE 1 has ended")
}

// recordingCdrs remembers the transactions whose CDR it was asked to make.
type recordingCdrs struct {
	transactions []string
	finals       []*sessions.FinalRating
}

func (c *recordingCdrs) GenerateAtEnd(_ context.Context, _, transactionId string, final *sessions.FinalRating) error {
	c.transactions = append(c.transactions, transactionId)
	c.finals = append(c.finals, final)
	return nil
}

// The end of a transaction has its CDR made, with its final cost, once; not again when
// the station sends the end again.
func TestTheEndOfATransactionHasItsCdrMade(t *testing.T) {
	f := newCostFixture(t)
	cdrs := &recordingCdrs{}
	f.handler.Sessions.Cdrs = cdrs

	ended := chargeAndPark(t, f, "tx-1")
	assert.Empty(t, cdrs.transactions, "not while it runs")
	f.answer(t, ended)
	f.resend(t, ended)

	require.Equal(t, []string{"tx-1"}, cdrs.transactions)
	require.NotNil(t, cdrs.finals[0])
	assert.True(t, cdrs.finals[0].Result.Breakdown.Total.InclVat > 0)
}

// The router authorises the tokens of Authorize and of the transactions alike: a token
// that the org does not know is accepted at a station that accepts any token, and the
// session rules apply. It gives the transaction events the session events and the
// CostUpdated.
func TestNewRouterAuthorisesTheTokensAndSendsTheCostSoFar(t *testing.T) {
	ctx := context.Background()
	clk := clockTest.NewFakePassiveClock(tariffClockTime)
	engine := inmemory.NewStore(clk)
	for _, stationKey := range []string{"aaaa.ANY", "aaaa.KNOWN"} {
		require.NoError(t, engine.SetChargeStationAuth(ctx, stationKey, &store.ChargeStationAuth{OrgId: tariffOrgA}))
	}
	record, err := engine.LookupChargeStation(ctx, "aaaa.ANY")
	require.NoError(t, err)
	record.AllowAnyToken = true
	require.NoError(t, engine.UpdateChargeStation(ctx, record))
	domainEvents := &eventstest.Emitter{Emitter: events.NopEmitter{}}
	rules := &sessionrules.Evaluator{}
	costs := &handlers.CostUpdates{}
	newRouter := func(rules *sessionrules.Evaluator) *msghandlers.Router {
		router, ok := handlers.NewRouter(&fakeEmitter{}, clk, engine, &tenancy.Resolver{Stations: engine, DefaultOrgId: tariffOrgA}, nil,
			&fakeCertValidationService{}, &fakeChargeStationCertProvider{}, &fakeContractCertProvider{}, 5*time.Minute, schemas.OcppSchemas,
			nil, nil, nil, nil, nil, domainEvents, rules, costs, nil, nil, nil, nil, nil, nil).(*msghandlers.Router)
		require.True(t, ok)
		return router
	}
	tokenAuthOf := func(router *msghandlers.Router) []*services.OcppTokenAuthService {
		transactionEvents, ok := router.CallRoutes["TransactionEvent"].Handler.(handlers.TransactionEventHandler)
		require.True(t, ok)
		authorize, ok := router.CallRoutes["Authorize"].Handler.(handlers.AuthorizeHandler)
		require.True(t, ok)
		var authServices []*services.OcppTokenAuthService
		for _, auth := range []services.TokenAuthService{transactionEvents.TokenAuthService, authorize.TokenAuthService} {
			service, ok := auth.(*services.OcppTokenAuthService)
			require.True(t, ok)
			assert.True(t, service.AllowAnyToken)
			authServices = append(authServices, service)
		}
		return authServices
	}

	router := newRouter(rules)
	transactionEvents := router.CallRoutes["TransactionEvent"].Handler.(handlers.TransactionEventHandler)
	assert.Same(t, costs, transactionEvents.CostUpdates)
	assert.Same(t, domainEvents, transactionEvents.Events)
	for _, service := range tokenAuthOf(router) {
		assert.Same(t, rules, service.SessionRules)
	}
	assert.Same(t, rules, transactionEvents.SessionRules, "the energy of the transactions goes to the rules")
	// without an evaluator no rule applies (and there is no checker that is nil)
	for _, service := range tokenAuthOf(newRouter(nil)) {
		assert.True(t, service.SessionRules == nil)
	}
	withoutRules := newRouter(nil).CallRoutes["TransactionEvent"].Handler.(handlers.TransactionEventHandler)
	assert.True(t, withoutRules.SessionRules == nil)

	authorize := func(stationKey string) types.AuthorizationStatusEnumType {
		t.Helper()
		resp, err := router.CallRoutes["Authorize"].Handler.HandleCall(ctx, stationKey, &types.AuthorizeRequestJson{
			IdToken: types.IdTokenType{Type: types.IdTokenEnumTypeISO14443, IdToken: "NOTKNOWN"},
		})
		require.NoError(t, err)
		return resp.(*types.AuthorizeResponseJson).IdTokenInfo.Status
	}
	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, authorize("aaaa.ANY"))
	assert.Equal(t, types.AuthorizationStatusEnumTypeUnknown, authorize("aaaa.KNOWN"))
}

// session.updated has the newest power and state of charge of the connector besides its
// register: the power in W or kW at the outlet, not that of a phase.
func TestSessionUpdatedHasThePowerAndTheStateOfCharge(t *testing.T) {
	f := newTariffFixture(t)
	outbox := withEvents(f)
	f.answer(t, analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1))
	outbox.Take(t)

	power := func(value float64, unit string, phase *types.PhaseEnumType) types.SampledValueType {
		return types.SampledValueType{
			Value: value, Measurand: makePtr(types.MeasurandEnumTypePowerActiveImport), Phase: phase,
			UnitOfMeasure: &types.UnitOfMeasureType{Unit: unit},
		}
	}
	updated := transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "", 1, 1)
	updated.MeterValue = []types.MeterValueType{
		meterValueAt(sessionMinute(29), power(7, "kW", nil), types.SampledValueType{Value: 40, Measurand: makePtr(types.MeasurandEnumTypeSoC)}),
		meterValueAt(sessionMinute(30),
			registerValue(105.5, "kWh", 0, types.ReadingContextEnumTypeSamplePeriodic),
			power(11, "kW", nil),
			power(3_700, "W", makePtr(types.PhaseEnumTypeL1)),
			types.SampledValueType{Value: 55, Measurand: makePtr(types.MeasurandEnumTypeSoC), UnitOfMeasure: &types.UnitOfMeasureType{Unit: "Percent"}},
		),
	}
	f.answer(t, updated)

	evs := outbox.Take(t)
	require.Equal(t, []string{events.TypeSessionUpdated}, eventstest.Types(evs))
	data := eventstest.Data[events.SessionUpdatedData](t, evs[0])
	assert.True(t, sessionMinute(30).Equal(data.SampledAt))
	assert.Equal(t, makePtr(int64(105_500)), data.MeterWh)
	assert.Equal(t, makePtr(int64(5_500)), data.EnergyWh)
	assert.Equal(t, makePtr(11_000.0), data.PowerW)
	assert.Equal(t, makePtr(55.0), data.SocPercent)
}

// A station may leave the reading out of the Started event: the first reading that comes
// is the meter start, else the transaction would escape the energy limits.
func TestTheFirstReadingIsTheMeterStart(t *testing.T) {
	f := newTariffFixture(t)
	reading := func(minute, wh int, context types.ReadingContextEnumType) []types.MeterValueType {
		return []types.MeterValueType{meterValueAt(sessionMinute(minute), registerValue(float64(wh), "Wh", 0, context))}
	}
	periodic := types.ReadingContextEnumTypeSamplePeriodic
	f.send(t, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-1", "RFID0001", 1))
	updated := transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "", 1, 1)
	updated.MeterValue = reading(1, 100_000, periodic)
	assert.Equal(t, makePtr(int64(100_000)), f.send(t, updated).MeterStartWh)
	updated = transactionEvent(types.TransactionEventEnumTypeUpdated, "tx-1", "", 2, 1)
	updated.MeterValue = reading(2, 140_000, periodic)
	assert.Equal(t, makePtr(int64(100_000)), f.send(t, updated).MeterStartWh)
	ended := transactionEvent(types.TransactionEventEnumTypeEnded, "tx-1", "", 3, 1)
	ended.MeterValue = reading(3, 150_000, types.ReadingContextEnumTypeTransactionEnd)
	assert.Equal(t, makePtr(int64(50_000)), f.send(t, ended).EnergyWh)

	// only a meter stop: the energy is not known, it is not 0
	f.send(t, transactionEvent(types.TransactionEventEnumTypeStarted, "tx-2", "RFID0001", 1))
	ended = transactionEvent(types.TransactionEventEnumTypeEnded, "tx-2", "", 1, 1)
	ended.MeterValue = reading(3, 150_000, types.ReadingContextEnumTypeTransactionEnd)
	transaction := f.send(t, ended)
	assert.Nil(t, transaction.MeterStartWh)
	assert.Nil(t, transaction.EnergyWh)
}
