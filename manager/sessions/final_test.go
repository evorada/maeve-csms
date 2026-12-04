// SPDX-License-Identifier: Apache-2.0

package sessions_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The final rating of the worked example is the rating of Rate, with what it was worked
// out from: the transaction, its tariff version and its session.
func TestRateFinal(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	f.stop(t, testStation, "tx-1", 160, 11000)
	rated, session, err := f.service.Rate(ctx, testStation, "tx-1", true)
	require.NoError(t, err)

	final, err := f.service.RateFinal(ctx, testStation, "tx-1")

	require.NoError(t, err)
	assert.Equal(t, rated, final.Result)
	assert.Equal(t, session, final.Session)
	assert.Equal(t, price(t, "5.80", "7.02"), final.Result.Breakdown.Total)
	assert.True(t, final.Result.Final)
	assert.False(t, final.Unpriced)
	assert.Empty(t, final.NotRated)
	assert.Equal(t, f.transaction(t, testStation, "tx-1"), final.Transaction, "the transaction with its meter values")
	assert.NotEmpty(t, final.Transaction.MeterValues)
	version, err := f.engine.LookupTariffVersion(ctx, f.parking.Id, 1)
	require.NoError(t, err)
	assert.Equal(t, version, final.Tariff)

	// nothing is stored
	stored := f.transaction(t, testStation, "tx-1")
	assert.Nil(t, stored.Cost)
	assert.Nil(t, stored.Analysis)

	// the version that the transaction started under, also after the tariff changed
	require.NoError(t, f.engine.AddTariffVersion(ctx, f.parking.Id, 1, energyVersion(t, "0.99")))
	final, err = f.service.RateFinal(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, 1, final.Tariff.Version)
	assert.Equal(t, price(t, "5.80", "7.02"), final.Result.Breakdown.Total)
}

// A transaction without a price has a final rating all the same: what happened in it, at
// no cost. With the price of the manager for such transactions it is rated with that.
func TestRateFinalWithoutATariff(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.start(t, testStation, "tx-1", 1, nil, 0)
	f.readings(t, testStation, "tx-1", 30, 5500, 60, 11000, 90, 11000, 120, 11000)
	f.stop(t, testStation, "tx-1", 160, 11000)
	rated, _, err := f.service.Rate(ctx, testStation, "tx-1", true)
	require.NoError(t, err)
	require.Nil(t, rated, "Rate has no result for it")

	final, err := f.service.RateFinal(ctx, testStation, "tx-1")

	require.NoError(t, err)
	assert.True(t, final.Unpriced)
	assert.Empty(t, final.NotRated)
	assert.Nil(t, final.Tariff)
	result := final.Result
	assert.True(t, result.Final)
	assert.Empty(t, result.Currency)
	assert.Empty(t, result.TariffId)
	assert.Zero(t, result.TariffVersion)
	assert.Equal(t, money.Price{}, result.Breakdown.Total)
	assert.Equal(t, int64(11000), result.TotalEnergyWh)
	assert.Equal(t, int64(9600), result.TotalTimeS)
	assert.Equal(t, int64(3600), result.ChargingTimeS)
	assert.Equal(t, int64(6000), result.ParkingTimeS)
	assert.Equal(t, []rating.ChargingPeriod{
		{StartDateTime: minute(0), Dimensions: []rating.Dimension{{Type: rating.DimensionEnergy, Volume: 11}, {Type: rating.DimensionTime, Volume: 1}}},
		{StartDateTime: minute(60), Dimensions: []rating.Dimension{{Type: rating.DimensionParkingTime, Volume: 1.6667}}},
	}, result.ChargingPeriods)
	assert.Equal(t, ptr(minute(160)), final.Session.Stop)
	assert.Equal(t, ptr(minute(60)), final.Session.IdleStartedAt)
	assert.Equal(t, "Europe/Madrid", final.Session.Location.String())

	// the price of the manager for the transactions without a tariff
	f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.25")}
	final, err = f.service.RateFinal(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.False(t, final.Unpriced)
	assert.Equal(t, price(t, "2.75", "2.75"), final.Result.Breakdown.Total)
	assert.Empty(t, final.Result.TariffId)
	assert.Equal(t, &store.TariffVersion{Currency: "EUR", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
		{Type: store.PriceComponentEnergy, Price: amount(t, "0.25"), StepSize: 1},
	}}}}, final.Tariff)
}

// A transaction whose record does not describe a session that can be rated is not rated:
// the final rating says why, and holds what the record says.
func TestRateFinalOfATransactionThatCannotBeRated(t *testing.T) {
	ctx := context.Background()

	t.Run("it ends before its start", func(t *testing.T) {
		f := newFixture(t)
		arrived := minute(200)
		require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-1", "RFID0001", "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{StartedAt: &arrived, EvseId: ptr(1), ConnectorId: ptr(1)}))
		require.NoError(t, f.engine.SetTransactionTariff(ctx, testStation, "tx-1", &f.parking.Id, ptr(1), "connector"))
		f.stop(t, testStation, "tx-1", 160, 11000)

		final, err := f.service.RateFinal(ctx, testStation, "tx-1")

		require.NoError(t, err)
		assert.Equal(t, "the transaction ends before its start", final.NotRated)
		assert.Equal(t, sessions.NotRatedEndsBeforeStart, final.NotRated)
		assert.False(t, final.Unpriced, "it has a tariff")
		require.NotNil(t, final.Tariff)
		assert.Equal(t, 1, final.Tariff.Version)
		assert.Equal(t, &rating.Result{Currency: "EUR", TariffId: f.parking.Id, TariffVersion: 1, Final: true, TotalEnergyWh: 11000}, final.Result)
		assert.Equal(t, &rating.Session{Start: arrived, Stop: ptr(minute(160)), TotalEnergyWh: ptr(11000.0)}, final.Session)

		// Rate and End refuse it, as before
		_, _, err = f.service.Rate(ctx, testStation, "tx-1", true)
		require.Error(t, err)
		_, err = f.service.End(ctx, testStation, "tx-1")
		require.Error(t, err)

		// a transaction that ends at its start is rated
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{StartedAt: ptr(minute(160))}))
		final, err = f.service.RateFinal(ctx, testStation, "tx-1")
		require.NoError(t, err)
		assert.Empty(t, final.NotRated)
		assert.Equal(t, price(t, "3.30", "3.99"), final.Result.Breakdown.Total)
	})

	t.Run("it ends before its start and has no price", func(t *testing.T) {
		f := newFixture(t)
		arrived := minute(200)
		require.NoError(t, f.engine.CreateTransaction(ctx, bareStation, "tx-1", "", "", nil, 0, false))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, bareStation, "tx-1", &store.TransactionDetails{
			StartedAt: &arrived, StoppedAt: ptr(minute(160)), MeterStopWh: ptr(int64(111_000)),
		}))

		final, err := f.service.RateFinal(ctx, bareStation, "tx-1")

		require.NoError(t, err)
		assert.Equal(t, sessions.NotRatedEndsBeforeStart, final.NotRated)
		assert.True(t, final.Unpriced)
		assert.Nil(t, final.Tariff)
		assert.Equal(t, &rating.Result{Final: true}, final.Result, "no energy: the meter start is not known")
		assert.Equal(t, &rating.Session{Start: arrived, Stop: ptr(minute(160))}, final.Session)
	})

	t.Run("its start is not known", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-1", "RFID0001", "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.EndTransaction(ctx, testStation, "tx-1", "RFID0001", "ISO14443", nil, 1))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{
			StoppedAt: ptr(minute(160)), EnergyWh: ptr(int64(7000)),
		}))
		f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.25")}

		final, err := f.service.RateFinal(ctx, testStation, "tx-1")

		require.NoError(t, err)
		assert.Equal(t, "the start of the transaction is not known", final.NotRated)
		assert.Equal(t, sessions.NotRatedStartNotKnown, final.NotRated)
		assert.False(t, final.Unpriced)
		assert.Equal(t, &rating.Result{Currency: "EUR", Final: true, TotalEnergyWh: 7000}, final.Result)
		assert.Equal(t, &rating.Session{Start: minute(160), Stop: ptr(minute(160)), TotalEnergyWh: ptr(7000.0)}, final.Session,
			"its end stands in for its start")
	})
}

// What has no final rating: a transaction that does not exist, one that runs, one that
// was ended without a time, and one whose rating fails.
func TestRateFinalErrors(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)

	_, err := f.service.RateFinal(ctx, testStation, "tx-none")
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorContains(t, err, "rate transaction aaaa.CP001/tx-none")

	f.start(t, testStation, "tx-running", 1, f.parking, 1)
	f.readings(t, testStation, "tx-running", 30, 5500)
	final, err := f.service.RateFinal(ctx, testStation, "tx-running")
	require.ErrorIs(t, err, store.ErrInvalidState)
	assert.ErrorContains(t, err, "has not ended")
	assert.Nil(t, final)

	// ended by its event number, without a stop time or a meter value to tell it from
	require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-bare", "RFID0001", "ISO14443", nil, 0, false))
	require.NoError(t, f.engine.EndTransaction(ctx, testStation, "tx-bare", "RFID0001", "ISO14443", nil, 1))
	_, err = f.service.RateFinal(ctx, testStation, "tx-bare")
	require.ErrorIs(t, err, store.ErrInvalidState)

	// a tariff version that is gone: not rated with another price, and not without one
	f.start(t, testStation, "tx-gone", 1, f.parking, 7)
	f.stop(t, testStation, "tx-gone", 60, 11000)
	_, err = f.service.RateFinal(ctx, testStation, "tx-gone")
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorContains(t, err, "tariff version")

	// a store that fails
	f.chargeAndPark(t, "tx-1")
	f.stop(t, testStation, "tx-1", 160, 11000)
	storeErr := errors.New("the store is down")
	for _, method := range []string{"FindTransaction", "LookupTariffVersion", "QueryMeterValues", "LookupChargeStation", "LookupAssetEvseByOcpp", "LookupAssetLocation"} {
		broken := failingBackend{Engine: f.engine, fail: method, err: storeErr}
		f.service.Transactions, f.service.Tariffs, f.service.MeterValues, f.service.Registry, f.service.Assets = broken, broken, broken, broken, broken
		final, err := f.service.RateFinal(ctx, testStation, "tx-1")
		require.ErrorIs(t, err, storeErr, method)
		assert.Nil(t, final, method)
	}

	// a time zone that is not known fails the rating of a transaction with a price, as in Rate
	f.service.Transactions, f.service.Tariffs, f.service.MeterValues, f.service.Registry, f.service.Assets = f.engine, f.engine, f.engine, f.engine, f.engine
	f.site.TimeZone = "Mars/Olympus"
	require.NoError(t, f.engine.UpdateAssetLocation(ctx, f.site))
	_, err = f.service.RateFinal(ctx, testStation, "tx-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, "Mars/Olympus")
}

// The final rating reads in a database transaction: on the primary, which has the end of
// the transaction also while a read replica is behind.
func TestRateFinalReadsInADatabaseTransaction(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	f.stop(t, testStation, "tx-1", 160, 11000)
	observed := &observingFinal{TransactionStore: f.engine}
	f.service.Transactions = observed
	f.service.Tx = &eventstest.Transactor{Store: f.engine}

	_, err := f.service.RateFinal(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, []bool{true}, observed.inTx, "the transaction is read once, in a database transaction")

	// an error of the commit is an error of the rating
	commitErr := errors.New("the commit failed")
	f.service.Tx = &eventstest.Transactor{Store: f.engine, CommitErr: commitErr}
	_, err = f.service.RateFinal(ctx, testStation, "tx-1")
	require.ErrorIs(t, err, commitErr)

	// without a transactor it reads as it is
	f.service.Tx = nil
	observed.inTx = nil
	final, err := f.service.RateFinal(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, []bool{false}, observed.inTx)
	assert.Equal(t, price(t, "5.80", "7.02"), final.Result.Breakdown.Total)
}

type observingFinal struct {
	store.TransactionStore
	inTx []bool
}

func (s *observingFinal) FindTransaction(ctx context.Context, chargeStationId, transactionId string) (*store.Transaction, error) {
	s.inTx = append(s.inTx, eventstest.InTx(ctx))
	return s.TransactionStore.FindTransaction(ctx, chargeStationId, transactionId)
}

// cdrCall is one call of the CDR generator of a Service.
type cdrCall struct {
	chargeStationId, transactionId string
	final                          *sessions.FinalRating
	inTx                           bool
	// costStored is whether the final cost of the transaction was stored when the
	// generator was called
	costStored bool
	// deadlineIn is the time that the call was given
	deadlineIn time.Duration
}

// recordingCdrs is a CDR generator that notes its calls.
type recordingCdrs struct {
	f     *fixture
	calls []cdrCall
	err   error
	// panicWith, when set, is what a call panics with
	panicWith any
	// block makes a call wait until its ctx is done
	block bool
}

func (g *recordingCdrs) GenerateAtEnd(ctx context.Context, chargeStationId, transactionId string, final *sessions.FinalRating) error {
	call := cdrCall{chargeStationId: chargeStationId, transactionId: transactionId, final: final, inTx: eventstest.InTx(ctx)}
	if deadline, ok := ctx.Deadline(); ok {
		call.deadlineIn = time.Until(deadline)
	}
	if stored, err := g.f.engine.FindTransactionSummary(context.Background(), chargeStationId, transactionId); err == nil && stored != nil {
		call.costStored = stored.Cost != nil && stored.Cost.Final
	}
	g.calls = append(g.calls, call)
	if g.panicWith != nil {
		panic(g.panicWith)
	}
	if g.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return g.err
}

// When the final cost of a transaction is worked out and stored, End has its CDR made,
// from the same rating, after the database transaction of the cost.
func TestEndHasTheCdrMade(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	generator := &recordingCdrs{f: f}
	f.service.Cdrs = generator
	f.service.Tx = &eventstest.Transactor{Store: f.engine}
	f.chargeAndPark(t, "tx-1")
	f.stop(t, testStation, "tx-1", 160, 11000)

	result, err := f.service.End(ctx, testStation, "tx-1")

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, generator.calls, 1)
	call := generator.calls[0]
	assert.Equal(t, testStation, call.chargeStationId)
	assert.Equal(t, "tx-1", call.transactionId)
	require.NotNil(t, call.final)
	assert.Same(t, result, call.final.Result, "the rating that End worked out, not another one")
	assert.Equal(t, price(t, "5.80", "7.02"), call.final.Result.Breakdown.Total)
	assert.Equal(t, ptr(minute(160)), call.final.Session.Stop)
	assert.Equal(t, ptr(minute(60)), call.final.Session.IdleStartedAt)
	assert.Equal(t, f.parking.Id, call.final.Tariff.TariffId)
	assert.Equal(t, 1, call.final.Tariff.Version)
	assert.Equal(t, "tx-1", call.final.Transaction.TransactionId)
	assert.NotEmpty(t, call.final.Transaction.MeterValues)
	assert.False(t, call.final.Unpriced)
	assert.Empty(t, call.final.NotRated)
	assert.True(t, call.costStored, "the cost is stored first")
	assert.False(t, call.inTx, "after the database transaction of the cost, not in it")
	assert.Greater(t, call.deadlineIn, time.Duration(0))
	assert.LessOrEqual(t, call.deadlineIn, sessions.RatingTimeout)

	// with the fallback price: the price as its tariff
	f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.25")}
	f.start(t, testStation, "tx-2", 1, nil, 0)
	f.stop(t, testStation, "tx-2", 60, 11000)
	_, err = f.service.End(ctx, testStation, "tx-2")
	require.NoError(t, err)
	require.Len(t, generator.calls, 2)
	assert.Empty(t, generator.calls[1].final.Result.TariffId)
	assert.Equal(t, amount(t, "0.25"), generator.calls[1].final.Tariff.Elements[0].PriceComponents[0].Price)

	// a transaction without a price is not read by End: the generator rates it
	f.service.Fallback = nil
	f.start(t, testStation, "tx-3", 1, nil, 0)
	f.stop(t, testStation, "tx-3", 60, 11000)
	result, err = f.service.End(ctx, testStation, "tx-3")
	require.NoError(t, err)
	assert.Nil(t, result)
	require.Len(t, generator.calls, 3)
	assert.Equal(t, "tx-3", generator.calls[2].transactionId)
	assert.Nil(t, generator.calls[2].final)

	// the other ratings make no CDR
	f.start(t, testStation, "tx-4", 1, f.parking, 1)
	_, err = f.service.UpdateRunningCost(ctx, testStation, "tx-4")
	require.NoError(t, err)
	_, err = f.service.RunningCost(ctx, testStation, "tx-4", nil)
	require.NoError(t, err)
	_, err = f.service.PreviewEnd(ctx, testStation, "tx-4", sessions.Pending{StoppedAt: ptr(minute(60)), MeterStopWh: ptr(int64(111_000))})
	require.NoError(t, err)
	_, _, err = f.service.Rate(ctx, testStation, "tx-1", true)
	require.NoError(t, err)
	_, err = f.service.RateFinal(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Len(t, generator.calls, 3)
}

// A rating that fails makes no CDR at the end of the transaction: whoever makes the CDRs
// that are missing makes it later.
func TestEndMakesNoCdrWhenTheRatingFails(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	generator := &recordingCdrs{f: f}
	f.service.Cdrs = generator

	_, err := f.service.End(ctx, testStation, "tx-none")
	require.ErrorIs(t, err, store.ErrNotFound)

	f.start(t, testStation, "tx-running", 1, f.parking, 1)
	_, err = f.service.End(ctx, testStation, "tx-running")
	require.ErrorIs(t, err, store.ErrInvalidState)

	// a cost that cannot be stored
	f.chargeAndPark(t, "tx-1")
	f.stop(t, testStation, "tx-1", 160, 11000)
	storeErr := errors.New("the store is down")
	f.service.Transactions = failingBackend{Engine: f.engine, fail: "SetTransactionCost", err: storeErr}
	_, err = f.service.End(ctx, testStation, "tx-1")
	require.ErrorIs(t, err, storeErr)

	assert.Empty(t, generator.calls)
}

// Nothing that the CDR generator does changes what End returns: an error and a panic are
// logged, and a storage backend without CDRs is not even that.
func TestEndDoesNotDependOnTheCdr(t *testing.T) {
	ctx := context.Background()
	for name, generator := range map[string]*recordingCdrs{
		"an error":               {err: errors.New("the CDR could not be made")},
		"a backend without CDRs": {err: fmt.Errorf("CreateCdr: %w", store.ErrNotImplemented)},
		"a panic":                {panicWith: "the generator broke"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			generator.f = f
			f.service.Cdrs = generator
			f.chargeAndPark(t, "tx-1")
			f.stop(t, testStation, "tx-1", 160, 11000)

			result, err := f.service.End(ctx, testStation, "tx-1")

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, price(t, "5.80", "7.02"), result.Breakdown.Total)
			assert.Len(t, generator.calls, 1)
			stored := f.transaction(t, testStation, "tx-1")
			require.NotNil(t, stored.Cost)
			assert.True(t, stored.Cost.Final, "the final cost stays stored")
		})
	}
}

// slowTransactions takes its time to read a transaction in full.
type slowTransactions struct {
	store.TransactionStore
	delay time.Duration
}

func (s slowTransactions) FindTransaction(ctx context.Context, chargeStationId, transactionId string) (*store.Transaction, error) {
	time.Sleep(s.delay)
	return s.TransactionStore.FindTransaction(ctx, chargeStationId, transactionId)
}

// The rating and the CDR share the time that the end of a transaction has for its rating:
// End takes no longer with a CDR than the rating may take alone.
func TestEndGivesTheCdrWhatIsLeftOfItsTime(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	generator := &recordingCdrs{f: f, block: true}
	f.service.Cdrs = generator
	f.service.Transactions = slowTransactions{TransactionStore: f.engine, delay: 300 * time.Millisecond}
	f.chargeAndPark(t, "tx-1")
	f.stop(t, testStation, "tx-1", 160, 11000)

	started := time.Now()
	result, err := f.service.End(ctx, testStation, "tx-1")
	took := time.Since(started)

	require.NoError(t, err)
	require.NotNil(t, result, "the cost is worked out and returned, whatever the generator does")
	require.Len(t, generator.calls, 1)
	assert.LessOrEqual(t, generator.calls[0].deadlineIn, sessions.RatingTimeout-300*time.Millisecond, "what the rating left")
	assert.Greater(t, generator.calls[0].deadlineIn, sessions.RatingTimeout-time.Second)
	assert.GreaterOrEqual(t, took, sessions.RatingTimeout-100*time.Millisecond, "the generator waited for the end of its time")
	assert.Less(t, took, sessions.RatingTimeout+500*time.Millisecond, "and End did not wait longer than its rating may take")
	assert.True(t, f.transaction(t, testStation, "tx-1").Cost.Final)
}
