// SPDX-License-Identifier: Apache-2.0

package cdrs_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The tests below are about the transactions that get no CDR: those that had already
// ended when the storage was upgraded to keep CDRs, which the upgrade marks. The
// in-memory store is never upgraded, so the tests mark the transactions themselves.

// markNoCdr marks a transaction as the upgrade of the storage marks the transactions that
// have ended by then.
func (f *fixture) markNoCdr(t *testing.T, station, transactionId string) {
	t.Helper()
	require.NoError(t, f.engine.MarkTransactionNoCdr(station, transactionId))
}

// The generator makes no CDR and no event for a marked transaction, and stores nothing
// else for it either. A transaction that is not marked gets its CDR as before.
func TestGenerateRefusesATransactionThatGetsNoCdr(t *testing.T) {
	ctx := context.Background()

	t.Run("a marked transaction and one that is not", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-old")
		f.chargeAndPark(t, "tx-new")
		f.markNoCdr(t, testStation, "tx-old")

		cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-old")

		require.ErrorIs(t, err, cdrs.ErrNoCdr)
		assert.ErrorContains(t, err, "generate the CDR of transaction aaaa.CP001/tx-old")
		assert.Nil(t, cdr)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))
		assert.Empty(t, f.created(t))
		assert.Nil(t, f.transaction(t, testStation, "tx-old").Analysis, "nothing is worked out for it")

		// again, and for ever
		f.clock.SetTime(generationTime.Add(48 * time.Hour))
		_, err = f.generator.GenerateForTransaction(ctx, testStation, "tx-old")
		require.ErrorIs(t, err, cdrs.ErrNoCdr)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))

		got := f.generate(t, testStation, "tx-new")
		assert.Equal(t, price(t, "5.80", "7.02"), got.TotalCost)
		assert.Len(t, f.created(t), 1)
		assert.NotNil(t, f.transaction(t, testStation, "tx-new").Analysis)
	})

	t.Run("it is refused before it is rated", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-old")
		f.markNoCdr(t, testStation, "tx-old")
		// a transaction of the past may not be rateable any more
		f.service.Tariffs = failingTariffs{TariffStore: f.engine, err: errStore}

		_, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-old")

		require.ErrorIs(t, err, cdrs.ErrNoCdr)
		assert.NotErrorIs(t, err, errStore)
	})

	t.Run("without an Analyzer", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-old")
		f.markNoCdr(t, testStation, "tx-old")
		f.service.Analyzer = nil

		_, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-old")

		require.ErrorIs(t, err, cdrs.ErrNoCdr)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))
		assert.Empty(t, f.created(t))
	})

	t.Run("a mark that only the rating sees", func(t *testing.T) {
		// the first read of the transaction is behind (a read replica): the transaction that
		// the CDR is made from has the last word
		f := newFixture(t)
		f.chargeAndPark(t, "tx-old")
		f.markNoCdr(t, testStation, "tx-old")
		f.service.Transactions = unmarkedSummaries{TransactionStore: f.engine}

		cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-old")

		require.ErrorIs(t, err, cdrs.ErrNoCdr)
		assert.Nil(t, cdr)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))
		assert.Empty(t, f.created(t))
	})

	t.Run("a marked transaction that has a CDR", func(t *testing.T) {
		// a CDR that was made before the transaction was marked stays, and is what the
		// generator returns: nothing is made a second time
		f := newFixture(t)
		f.chargeAndPark(t, "tx-old")
		existing := f.generate(t, testStation, "tx-old")
		f.created(t)
		f.markNoCdr(t, testStation, "tx-old")

		cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-old")

		require.NoError(t, err)
		assert.Equal(t, existing, cdr)
		require.NoError(t, f.generator.GenerateAtEnd(ctx, testStation, "tx-old", nil))
		assert.Equal(t, []*store.Cdr{existing}, f.cdrsOf(t, testStation, "tx-old"))
		assert.Empty(t, f.created(t))
	})
}

// unmarkedSummaries is a transaction store whose summaries do not have the mark of a
// transaction that gets no CDR; the transactions that are read in full have it.
type unmarkedSummaries struct {
	store.TransactionStore
}

func (s unmarkedSummaries) FindTransactionSummary(ctx context.Context, chargeStationId, transactionId string) (*store.Transaction, error) {
	summary, err := s.TransactionStore.FindTransactionSummary(ctx, chargeStationId, transactionId)
	if summary != nil {
		summary.NoCdr = false
	}
	return summary, err
}

// The end of a marked transaction makes no CDR either: it has ended before, so this is a
// stop that its charge station sends once more. The end itself is as it was: the
// transaction gets its final cost, and nothing fails.
func TestTheEndOfATransactionThatGetsNoCdr(t *testing.T) {
	ctx := context.Background()

	t.Run("with a price", func(t *testing.T) {
		f := endOf(t)
		f.chargeAndPark(t, "tx-old")
		f.markNoCdr(t, testStation, "tx-old")

		result, err := f.service.End(ctx, testStation, "tx-old")

		require.NoError(t, err)
		assert.Equal(t, price(t, "5.80", "7.02"), result.Breakdown.Total)
		assert.True(t, f.transaction(t, testStation, "tx-old").Cost.Final)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))
		assert.Empty(t, f.created(t))

		// the generator is asked, and says that there is nothing to do: not an error, which
		// the session service would log as a CDR that is made later
		final, err := f.service.RateFinal(ctx, testStation, "tx-old")
		require.NoError(t, err)
		require.NoError(t, f.generator.GenerateAtEnd(ctx, testStation, "tx-old", final))
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))
		assert.Empty(t, f.created(t))
	})

	t.Run("without a price", func(t *testing.T) {
		f := endOf(t)
		f.start(t, testStation, "tx-old", 1, nil, 0)
		f.stop(t, testStation, "tx-old", 60, 11000)
		f.markNoCdr(t, testStation, "tx-old")

		result, err := f.service.End(ctx, testStation, "tx-old")

		require.NoError(t, err)
		assert.Nil(t, result)
		require.NoError(t, f.generator.GenerateAtEnd(ctx, testStation, "tx-old", nil))
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))
		assert.Empty(t, f.created(t))
	})

	t.Run("a transaction that is not marked gets its CDR at its end", func(t *testing.T) {
		f := endOf(t)
		f.chargeAndPark(t, "tx-old")
		f.markNoCdr(t, testStation, "tx-old")
		f.chargeAndPark(t, "tx-new")

		_, err := f.service.End(ctx, testStation, "tx-new")

		require.NoError(t, err)
		assert.Equal(t, []string{"tx-new"}, f.withCdr(t, "tx-old", "tx-new"))
		assert.Len(t, f.created(t), 1)
	})
}

// An OCPP 1.6 charge station sends the StopTransaction.req of a marked transaction once
// more: the stop is handled as before, and no CDR is made, then or later.
func TestOcpp16StopTransactionOfATransactionThatGetsNoCdr(t *testing.T) {
	ctx := context.Background()
	f := endOf(t)
	orgs := events.StaticOrgResolver{OrgId: testOrg}
	startHandler := ocpp16.StartTransactionHandler{
		Clock: f.clock, TokenStore: f.engine, RegistryStore: f.engine, OrgResolver: orgs, TransactionStore: f.engine,
		ReservationStore: f.engine, Tx: f.events.Tx, Events: f.events.Events,
	}
	stopHandler := ocpp16.StopTransactionHandler{
		Clock: f.clock, TokenStore: f.engine, RegistryStore: f.engine, OrgResolver: orgs, TransactionStore: f.engine,
		Tx: f.events.Tx, Events: f.events.Events, Analyzer: f.service.Analyzer, Sessions: f.service,
	}
	f.clock.SetTime(minute(0))
	resp, err := startHandler.HandleCall(ctx, testStation, &types.StartTransactionJson{
		ConnectorId: 1, IdTag: testToken, MeterStart: meterStartWh, Timestamp: minute(0).Format(time.RFC3339),
	})
	require.NoError(t, err)
	transactionId := resp.(*types.StartTransactionResponseJson).TransactionId
	id := ocpp16.ConvertToUUID(transactionId)
	require.NoError(t, f.engine.SetTransactionTariff(ctx, testStation, id, &f.parking.Id, ptr(1), "connector"))
	stop := &types.StopTransactionJson{TransactionId: transactionId, MeterStop: 111_000, Timestamp: minute(60).Format(time.RFC3339)}
	// it ended while the manager made no CDRs, and was marked when CDRs came
	withoutCdrs := stopHandler
	withoutCdrs.Sessions = nil
	f.clock.SetTime(minute(60))
	_, err = withoutCdrs.HandleCall(ctx, testStation, stop)
	require.NoError(t, err)
	f.markNoCdr(t, testStation, id)
	f.events.Take(t)

	f.clock.SetTime(minute(61))
	_, err = stopHandler.HandleCall(ctx, testStation, stop)

	require.NoError(t, err)
	assert.Empty(t, f.cdrsOf(t, testStation, id))
	assert.Equal(t, []string{events.TypeSessionCompleted}, eventstest.Types(f.events.Take(t)), "the stop is handled, without a CDR")
	assert.Equal(t, price(t, "3.30", "3.99"), f.transaction(t, testStation, id).Cost.Total, "rated as before")
	f.clock.SetTime(minute(120))
	require.NoError(t, f.sweeper().Sweep(ctx))
	assert.Empty(t, f.cdrsOf(t, testStation, id))
	assert.Empty(t, f.created(t))
}

// The sweep leaves the marked transactions alone and makes the CDRs of the others. What
// counts is the mark and not the time of the stop: a transaction that was not marked
// gets its CDR also when it ended before the marked ones.
func TestSweepLeavesTheTransactionsThatGetNoCdr(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.25")}
	sweeper := f.sweeper()
	// two transactions that had ended when the CDRs came, and one that ran then
	f.endedAt(t, "tx-old-1", 100)
	f.endedAt(t, "tx-old-2", 110)
	f.markNoCdr(t, testStation, "tx-old-1")
	f.markNoCdr(t, testStation, "tx-old-2")
	f.start(t, testStation, "tx-ran", 1, f.parking, 1)

	// the first run with CDRs, and the next ones: nothing to do
	for run := 0; run < 3; run++ {
		f.clock.SetTime(generationTime.Add(time.Duration(run) * time.Hour))
		require.NoError(t, sweeper.Sweep(ctx))
	}
	assert.Empty(t, f.withCdr(t, "tx-old-1", "tx-old-2", "tx-ran"))
	assert.Empty(t, f.created(t))

	// the transaction that ran ends: its charge station was offline, and names a stop
	// before those of the marked transactions
	f.stop(t, testStation, "tx-ran", 90, 11000)
	// a transaction that the manager first hears of with its stop, which is before the
	// time at which it is recorded
	arrived := minute(300)
	require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-unknown", testToken, "ISO14443", nil, 0, false))
	require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-unknown", &store.TransactionDetails{StartedAt: &arrived}))
	f.stop(t, testStation, "tx-unknown", 50, 0)
	// and one that started and ended since
	f.endedAt(t, "tx-new", 400)

	require.NoError(t, sweeper.Sweep(ctx))

	assert.Equal(t, []string{"tx-ran", "tx-unknown", "tx-new"}, f.withCdr(t, "tx-old-1", "tx-old-2", "tx-ran", "tx-unknown", "tx-new"))
	created := f.created(t)
	require.Len(t, created, 3)
	var order []string
	for _, ev := range created {
		order = append(order, eventstest.Data[events.CdrCreatedData](t, ev).TransactionId)
	}
	assert.Equal(t, []string{"tx-unknown", "tx-ran", "tx-new"}, order, "the one that ended first first")
	unknown := f.cdrsOf(t, testStation, "tx-unknown")[0]
	assert.True(t, unknown.Unpriced, "a transaction that cannot be rated gets its unpriced CDR, as before")
	assert.Equal(t, ptr("no EVSE in the asset model; not rated: the transaction ends before its start"), unknown.Remark)

	require.NoError(t, sweeper.Sweep(ctx))
	assert.Empty(t, f.created(t))
}

// listingMarked is a transaction store whose list of the transactions without a CDR is
// behind: it still has a transaction that was marked since.
type listingMarked struct {
	store.TransactionStore
	stationKey, transactionId string
}

func (s listingMarked) ListEndedTransactionsWithoutCdr(ctx context.Context, endedBefore time.Time, offset, limit int) ([]*store.Transaction, error) {
	page, err := s.TransactionStore.ListEndedTransactionsWithoutCdr(ctx, endedBefore, offset, limit)
	if err != nil || offset > 0 {
		return page, err
	}
	marked, err := s.FindTransactionSummary(ctx, s.stationKey, s.transactionId)
	if err != nil {
		return nil, err
	}
	return append([]*store.Transaction{marked}, page...), nil
}

// A marked transaction that the sweep is given all the same gets no CDR, and that is not
// a failure of the run or of the transaction: nothing is noted for a later attempt.
func TestSweepIsGivenATransactionThatGetsNoCdr(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	counting := &brokenFor{CdrStore: f.engine}
	f.generator.Cdrs = counting
	sweeper := f.sweeper()
	sweeper.Transactions = listingMarked{TransactionStore: f.engine, stationKey: testStation, transactionId: "tx-old"}
	f.endedAt(t, "tx-old", 10)
	f.markNoCdr(t, testStation, "tx-old")
	f.endedAt(t, "tx-new", 20)

	require.NoError(t, sweeper.Sweep(ctx))

	assert.Equal(t, []string{"tx-new"}, f.withCdr(t, "tx-old", "tx-new"))
	assert.Len(t, f.created(t), 1)
	assert.Equal(t, 1, counting.tried("tx-old"))

	// a transaction whose CDR failed would wait for a minute now
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, 2, counting.tried("tx-old"), "it was not noted as a failure")
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-old"))
	assert.Empty(t, f.created(t))
}
