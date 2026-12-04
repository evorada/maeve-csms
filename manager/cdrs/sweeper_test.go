// SPDX-License-Identifier: Apache-2.0

package cdrs_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func (f *fixture) sweeper() *cdrs.Sweeper {
	return &cdrs.Sweeper{Generator: f.generator, Transactions: f.engine, Clock: f.clock, Interval: time.Minute}
}

// endedAt stores an ended transaction of the charge station that took 11 kWh and stopped
// at the minute.
func (f *fixture) endedAt(t *testing.T, transactionId string, stopMinute float64) {
	t.Helper()
	f.start(t, testStation, transactionId, 1, f.parking, 1)
	f.stop(t, testStation, transactionId, stopMinute, 11000)
}

// withCdr returns the ids of the transactions of the charge station that have a CDR.
func (f *fixture) withCdr(t *testing.T, transactionIds ...string) []string {
	t.Helper()
	have := []string{}
	for _, id := range transactionIds {
		if len(f.cdrsOf(t, testStation, id)) > 0 {
			have = append(have, id)
		}
	}
	return have
}

// brokenFor is a CDR store that cannot say which CDRs some transactions have: no CDR can
// be made for them. It counts the attempts for each transaction.
type brokenFor struct {
	store.CdrStore
	mu       sync.Mutex
	broken   map[string]bool
	attempts map[string]int
	// deadlines are the time that each attempt was given
	deadlines []time.Duration
}

func (s *brokenFor) ListCdrsForTransaction(ctx context.Context, stationKey, transactionId string) ([]*store.Cdr, error) {
	s.mu.Lock()
	if s.attempts == nil {
		s.attempts = map[string]int{}
	}
	s.attempts[transactionId]++
	if deadline, ok := ctx.Deadline(); ok {
		s.deadlines = append(s.deadlines, time.Until(deadline))
	}
	broken := s.broken[transactionId]
	s.mu.Unlock()
	if broken {
		return nil, fmt.Errorf("the CDRs of %s: %w", transactionId, errStore)
	}
	return s.CdrStore.ListCdrsForTransaction(ctx, stationKey, transactionId)
}

func (s *brokenFor) tried(transactionId string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts[transactionId]
}

// The sweep makes the CDRs of the ended transactions that have none, with their events.
// A transaction with a CDR and a transaction that runs are left alone.
func TestSweepMakesTheCdrsThatAreMissing(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	f.endedAt(t, "tx-2", 60)
	f.endedAt(t, "tx-has-one", 30)
	existing := f.generate(t, testStation, "tx-has-one")
	f.start(t, testStation, "tx-running", 1, f.parking, 1)
	// a transaction of a charge station of which nothing is known gets a CDR too
	f.charge(t, bareStation, "tx-1", f.parking)
	f.created(t)
	sweeper := f.sweeper()

	require.NoError(t, sweeper.Sweep(ctx))

	first := f.cdrsOf(t, testStation, "tx-1")
	require.Len(t, first, 1)
	assert.Equal(t, price(t, "5.80", "7.02"), first[0].TotalCost)
	assert.Equal(t, int64(6000), first[0].TotalParkingS, "analysed before it was rated")
	require.NotNil(t, f.transaction(t, testStation, "tx-1").Analysis)
	require.Len(t, f.cdrsOf(t, testStation, "tx-2"), 1)
	require.Len(t, f.cdrsOf(t, bareStation, "tx-1"), 1)
	assert.Equal(t, []*store.Cdr{existing}, f.cdrsOf(t, testStation, "tx-has-one"))
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-running"))

	created := f.created(t)
	require.Len(t, created, 3)
	// the transaction that ended first first
	var order []string
	for _, ev := range created {
		data := eventstest.Data[events.CdrCreatedData](t, ev)
		order = append(order, data.StationKey+"/"+data.TransactionId)
	}
	assert.Equal(t, []string{testStation + "/tx-2", bareStation + "/tx-1", testStation + "/tx-1"}, order)

	// the next runs find nothing to do
	require.NoError(t, sweeper.Sweep(ctx))
	f.clock.SetTime(generationTime.Add(time.Hour))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Empty(t, f.created(t))
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)

	// until the running transaction ends
	f.stop(t, testStation, "tx-running", 300, 11000)
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Len(t, f.cdrsOf(t, testStation, "tx-running"), 1)
	assert.Len(t, f.created(t), 1)
}

// With a delay a transaction gets its CDR once it has ended for longer than the delay:
// the meter values that come in until then are in it.
func TestSweepWaitsForTheFinalizeDelay(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.generator.FinalizeDelay = 15 * time.Minute
	sweeper := f.sweeper()
	sweeper.FinalizeDelay = 15 * time.Minute
	f.start(t, testStation, "tx-1", 1, f.parking, 1)
	f.stop(t, testStation, "tx-1", 160, 11000)
	f.endedAt(t, "tx-later", 170)

	// the end of the transaction makes no CDR
	require.NoError(t, f.generator.GenerateAtEnd(ctx, testStation, "tx-1", nil))
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))

	for _, m := range []float64{160, 170, 175} {
		f.clock.SetTime(minute(m))
		require.NoError(t, sweeper.Sweep(ctx))
		assert.Empty(t, f.withCdr(t, "tx-1", "tx-later"), "minute %v", m)
	}
	// readings that the charge station sends after the stop, while it was offline before
	f.readings(t, testStation, "tx-1", 30, 5500, 60, 11000, 90, 11000, 120, 11000)

	f.clock.SetTime(minute(175).Add(time.Second))
	require.NoError(t, sweeper.Sweep(ctx))

	assert.Equal(t, []string{"tx-1"}, f.withCdr(t, "tx-1", "tx-later"), "ended for longer than the delay")
	cdr := f.cdrsOf(t, testStation, "tx-1")[0]
	assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost, "with the readings that came late")
	assert.Equal(t, minute(175).Add(time.Second), cdr.CreatedAt)

	f.clock.SetTime(minute(185).Add(time.Second))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, []string{"tx-1", "tx-later"}, f.withCdr(t, "tx-1", "tx-later"))
	assert.Len(t, f.created(t), 2)
}

// Without a delay the sweep is for the transactions whose CDR could not be made at their
// end; it takes the transactions that ended before now.
func TestSweepWithoutADelay(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sweeper := f.sweeper()
	f.endedAt(t, "tx-1", 60)

	f.clock.SetTime(minute(60))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"), "a charge station whose clock is not behind that of the manager")

	f.clock.SetTime(minute(60).Add(time.Millisecond))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
}

// A run makes the CDRs of a batch of transactions; the next runs make the rest.
func TestSweepInBatches(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	sweeper := f.sweeper()
	sweeper.BatchSize = 2
	ids := []string{"tx-a", "tx-b", "tx-c", "tx-d", "tx-e"}
	for i, id := range ids {
		f.endedAt(t, id, float64(10*(i+1)))
	}

	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, []string{"tx-a", "tx-b"}, f.withCdr(t, ids...), "the transactions that ended first")
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, []string{"tx-a", "tx-b", "tx-c", "tx-d"}, f.withCdr(t, ids...))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, ids, f.withCdr(t, ids...))
	assert.Len(t, f.created(t), 5)

	// the default batch
	other := newFixture(t)
	for i := 0; i < cdrs.DefaultSweepBatchSize+1; i++ {
		other.endedAt(t, fmt.Sprintf("tx-%03d", i), float64(i))
	}
	require.NoError(t, other.sweeper().Sweep(ctx))
	assert.Len(t, other.created(t), 100)
	assert.Equal(t, 100, cdrs.DefaultSweepBatchSize)
}

// A transaction whose CDR cannot be made is left for a later run: after the interval the
// first time, after twice as long each further time, an hour at most. The other
// transactions get their CDRs all the same.
func TestSweepTriesAFailedTransactionLessAndLessOften(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	broken := &brokenFor{CdrStore: f.engine, broken: map[string]bool{"tx-bad": true}}
	f.generator.Cdrs = broken
	sweeper := f.sweeper()
	f.endedAt(t, "tx-bad", 10)
	f.endedAt(t, "tx-good", 20)
	start := generationTime
	sweepAt := func(after time.Duration) {
		t.Helper()
		f.clock.SetTime(start.Add(after))
		require.NoError(t, sweeper.Sweep(ctx), "a transaction that fails does not fail the run")
	}

	sweepAt(0)
	assert.Equal(t, 1, broken.tried("tx-bad"))
	assert.Equal(t, []string{"tx-good"}, f.withCdr(t, "tx-bad", "tx-good"), "the transaction after it got its CDR")

	// the runs that try it, by the time since the first one: the retry comes after 1, 2, 4,
	// 8, 16, 32 minutes and then every hour
	want := 1
	for _, step := range []struct {
		after time.Duration
		tried bool
	}{
		{30 * time.Second, false},
		{time.Minute - time.Second, false},
		{time.Minute, true},                  // 1 minute after the first failure; the next after 2
		{2 * time.Minute, false},             //
		{3*time.Minute - time.Second, false}, //
		{3 * time.Minute, true},              // the next after 4
		{6 * time.Minute, false},             //
		{7 * time.Minute, true},              // the next after 8
		{15 * time.Minute, true},             // 16
		{30 * time.Minute, false},            //
		{31 * time.Minute, true},             // 32
		{63 * time.Minute, true},             // an hour, not 64 minutes
		{122 * time.Minute, false},           //
		{123 * time.Minute, true},            // an hour
		{182 * time.Minute, false},           //
		{183 * time.Minute, true},            //
	} {
		sweepAt(step.after)
		if step.tried {
			want++
		}
		require.Equal(t, want, broken.tried("tx-bad"), "after %s", step.after)
	}
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-bad"))

	// once it can be made it is made, and forgotten: a later failure starts anew
	broken.mu.Lock()
	broken.broken = map[string]bool{"tx-new": true}
	broken.mu.Unlock()
	f.endedAt(t, "tx-new", 30)
	sweepAt(243 * time.Minute)
	assert.Len(t, f.cdrsOf(t, testStation, "tx-bad"), 1)
	assert.Equal(t, 1, broken.tried("tx-new"))
	sweepAt(244 * time.Minute)
	assert.Equal(t, 2, broken.tried("tx-new"), "a minute after its first failure")
	assert.Equal(t, time.Hour, cdrs.MaxRetryDelay)
}

// The transactions that wait for their next attempt do not keep the others from their
// CDRs, however many they are: the run goes on with the transactions after them.
func TestSweepPassesOverTheTransactionsThatWait(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	broken := &brokenFor{CdrStore: f.engine, broken: map[string]bool{}}
	f.generator.Cdrs = broken
	sweeper := f.sweeper()
	sweeper.BatchSize = 2
	// five transactions that fail, which ended first, and three that do not
	bad := []string{"tx-bad-1", "tx-bad-2", "tx-bad-3", "tx-bad-4", "tx-bad-5"}
	for i, id := range bad {
		broken.broken[id] = true
		f.endedAt(t, id, float64(i+1))
	}
	good := []string{"tx-good-1", "tx-good-2", "tx-good-3"}
	for i, id := range good {
		f.endedAt(t, id, float64(10+i))
	}

	// each run tries two transactions; those that failed a moment ago are passed over
	for run := 1; run <= 3; run++ {
		require.NoError(t, sweeper.Sweep(ctx))
	}
	for i, id := range bad {
		assert.Equal(t, 1, broken.tried(id), "%d", i)
	}
	assert.Equal(t, []string{"tx-good-1"}, f.withCdr(t, good...), "the sixth transaction, in the third run")
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, good, f.withCdr(t, good...))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Len(t, f.created(t), 3)
	for _, id := range bad {
		assert.Equal(t, 1, broken.tried(id), id)
	}

	// a new transaction gets its CDR at once, behind all that wait
	f.endedAt(t, "tx-good-4", 20)
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Len(t, f.cdrsOf(t, testStation, "tx-good-4"), 1)
}

// The time of the manager, or a lease that is lost, ends a run: that is an error of the
// run, and not of the transaction that was being worked on.
func TestSweepStopsWhenItsContextEnds(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancelling := &cancellingCdrs{CdrStore: f.engine, cancel: cancel}
	f.generator.Cdrs = cancelling
	sweeper := f.sweeper()
	f.endedAt(t, "tx-1", 10)
	f.endedAt(t, "tx-2", 20)

	err := sweeper.Sweep(ctx)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, cancelling.lists, "the run ended with the transaction that it was working on")
	assert.Empty(t, f.withCdr(t, "tx-1", "tx-2"))

	// the next run tries it at once: it did not fail
	f.generator.Cdrs = f.engine
	require.NoError(t, sweeper.Sweep(context.Background()))
	assert.Equal(t, []string{"tx-1", "tx-2"}, f.withCdr(t, "tx-1", "tx-2"))

	// a context that has ended before the run, also when there is nothing to do
	require.ErrorIs(t, sweeper.Sweep(ctx), context.Canceled)
	f.endedAt(t, "tx-3", 30)
	err = sweeper.Sweep(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-3"))
}

// cancellingCdrs ends the context of the run when the CDRs of a transaction are looked
// for.
type cancellingCdrs struct {
	store.CdrStore
	cancel context.CancelFunc
	lists  int
}

func (c *cancellingCdrs) ListCdrsForTransaction(ctx context.Context, _, _ string) ([]*store.Cdr, error) {
	c.lists++
	c.cancel()
	return nil, ctx.Err()
}

// The CDR of one transaction gets a limited time, so that one that hangs does not hold up
// the others for ever.
func TestSweepGivesEachTransactionALimitedTime(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	broken := &brokenFor{CdrStore: f.engine}
	f.generator.Cdrs = broken
	f.endedAt(t, "tx-1", 10)

	require.NoError(t, f.sweeper().Sweep(ctx))

	require.NotEmpty(t, broken.deadlines)
	for _, left := range broken.deadlines {
		assert.LessOrEqual(t, left, cdrs.GenerateTimeout)
		assert.Greater(t, left, cdrs.GenerateTimeout-10*time.Second)
	}
	assert.Equal(t, 30*time.Second, cdrs.GenerateTimeout)
}

// listFailing is a transaction store that cannot list the transactions without a CDR.
type listFailing struct {
	store.TransactionStore
	err   error
	lists int
}

func (s *listFailing) ListEndedTransactionsWithoutCdr(context.Context, time.Time, int, int) ([]*store.Transaction, error) {
	s.lists++
	return nil, s.err
}

// A storage backend without CDRs is not an error: the run ends, every time. A list that
// fails is the error of the run.
func TestSweepWithABackendWithoutCdrs(t *testing.T) {
	ctx := context.Background()

	t.Run("the transactions without a CDR cannot be listed there", func(t *testing.T) {
		f := newFixture(t)
		f.endedAt(t, "tx-1", 10)
		transactions := &listFailing{TransactionStore: f.engine, err: fmt.Errorf("list: %w", store.ErrNotImplemented)}
		sweeper := f.sweeper()
		sweeper.Transactions = transactions

		for run := 0; run < 3; run++ {
			require.NoError(t, sweeper.Sweep(ctx))
		}
		assert.Equal(t, 3, transactions.lists)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))
	})

	t.Run("the CDRs cannot be stored there", func(t *testing.T) {
		f := newFixture(t)
		f.endedAt(t, "tx-1", 10)
		f.endedAt(t, "tx-2", 20)
		notImplemented := &countingNotImplemented{CdrStore: f.engine}
		f.generator.Cdrs = notImplemented
		sweeper := f.sweeper()

		for run := 0; run < 3; run++ {
			require.NoError(t, sweeper.Sweep(ctx))
		}
		assert.Equal(t, 3, notImplemented.lists, "a run ends with the first transaction")

		// it is not remembered as a failure of the transaction
		f.generator.Cdrs = f.engine
		require.NoError(t, sweeper.Sweep(ctx))
		assert.Equal(t, []string{"tx-1", "tx-2"}, f.withCdr(t, "tx-1", "tx-2"))
	})

	t.Run("a list that fails", func(t *testing.T) {
		f := newFixture(t)
		sweeper := f.sweeper()
		sweeper.Transactions = &listFailing{TransactionStore: f.engine, err: errStore}
		require.ErrorIs(t, sweeper.Sweep(ctx), errStore)
	})
}

type countingNotImplemented struct {
	store.CdrStore
	lists int
}

func (c *countingNotImplemented) ListCdrsForTransaction(context.Context, string, string) ([]*store.Cdr, error) {
	c.lists++
	return nil, fmt.Errorf("ListCdrsForTransaction: %w", store.ErrNotImplemented)
}

// The sweep is a background job of the manager.
func TestSweepJob(t *testing.T) {
	f := newFixture(t)
	sweeper := f.sweeper()
	sweeper.Interval = 45 * time.Second
	f.endedAt(t, "tx-1", 10)

	job := sweeper.Job()

	assert.Equal(t, "cdr-sweep", job.Name)
	assert.Equal(t, cdrs.SweepJobName, job.Name)
	assert.Equal(t, 45*time.Second, job.Interval)
	require.NoError(t, jobs.Validate([]jobs.Job{job}))
	require.NoError(t, job.Run(context.Background()))
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)

	// the defaults
	job = (&cdrs.Sweeper{Generator: f.generator, Transactions: f.engine}).Job()
	assert.Equal(t, time.Minute, job.Interval)
	assert.Equal(t, time.Minute, cdrs.DefaultSweepInterval)
	f.endedAt(t, "tx-2", 20)
	require.NoError(t, job.Run(context.Background()), "with the real clock")
	assert.Len(t, f.cdrsOf(t, testStation, "tx-2"), 1)
}

// A run stops at its batch also when it has passed over transactions that wait: what it
// passes over does not count, and what is left is for the next run.
func TestSweepStopsAtItsBatchBehindTheTransactionsThatWait(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	broken := &brokenFor{CdrStore: f.engine, broken: map[string]bool{"tx-bad": true}}
	f.generator.Cdrs = broken
	sweeper := f.sweeper()
	sweeper.BatchSize = 2
	f.endedAt(t, "tx-bad", 1)
	require.NoError(t, sweeper.Sweep(ctx))
	require.Equal(t, 1, broken.tried("tx-bad"))
	good := []string{"tx-good-1", "tx-good-2", "tx-good-3"}
	for i, id := range good {
		f.endedAt(t, id, float64(10+i))
	}

	require.NoError(t, sweeper.Sweep(ctx))

	assert.Equal(t, []string{"tx-good-1", "tx-good-2"}, f.withCdr(t, good...), "two CDRs, not three")
	assert.Equal(t, 1, broken.tried("tx-bad"))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, good, f.withCdr(t, good...))
}
