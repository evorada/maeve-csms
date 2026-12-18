// SPDX-License-Identifier: Apache-2.0

package cdrs

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// SweepJobName is the name of the job that makes the CDRs that are missing.
	SweepJobName = "cdr-sweep"
	// DefaultSweepInterval is the pause between two runs of that job.
	DefaultSweepInterval = time.Minute
	// DefaultSweepBatchSize is the most transactions that one run of the job makes a CDR
	// for.
	DefaultSweepBatchSize = 100
	// GenerateTimeout is the most time that the job gives to the CDR of one transaction.
	GenerateTimeout = 30 * time.Second
	// MaxRetryDelay is the longest time for which the job leaves a transaction alone
	// whose CDR could not be made.
	MaxRetryDelay = time.Hour

	// the transactions whose CDR could not be made are remembered up to this number, and
	// for this long after they could have been tried again
	maxRemembered = 10_000
	forgetAfter   = 2 * MaxRetryDelay
)

// Sweeper makes the CDRs of the ended transactions that have none: the transactions
// whose CDR could not be made when they ended, and every transaction when the CDRs are
// made with a delay (FinalizeDelay). It is a background job that one replica of the
// manager runs at a time.
//
// It makes no CDR for a transaction that had already ended when the storage was upgraded
// to keep CDRs (store.Transaction.NoCdr): the store does not list such a transaction,
// and the Generator refuses it.
//
// A run takes the transactions that ended at least FinalizeDelay ago, the one that ended
// first first, and makes the CDR of at most BatchSize of them. A transaction whose CDR
// cannot be made is logged and left for a later run: after Interval the first time, and
// each further time after twice as long, up to MaxRetryDelay. In the meantime the runs
// pass over it and go on with the transactions after it, so that a transaction that
// cannot get its CDR does not keep the others from theirs. What failed is kept in memory:
// after a restart, or when another replica takes the job over, each such transaction is
// tried once more.
//
// A storage backend without CDRs (store.ErrNotImplemented) is not an error: the run ends,
// and that is logged once.
type Sweeper struct {
	Generator    *Generator
	Transactions store.TransactionStore
	// Clock gives the time of a run. Nil is the real clock.
	Clock clock.PassiveClock
	// FinalizeDelay is how long after its end a transaction gets its CDR.
	FinalizeDelay time.Duration
	// Interval is the pause between two runs, and the time after which a transaction
	// whose CDR could not be made is tried again first. 0 is DefaultSweepInterval.
	Interval time.Duration
	// BatchSize is the most transactions that one run makes a CDR for. 0 is
	// DefaultSweepBatchSize.
	BatchSize int

	mu sync.Mutex
	// failed holds the transactions whose CDR could not be made, by station key and
	// transaction id
	failed map[transactionKey]failure
	// noCdrs logs, once, that the storage has no CDRs
	noCdrs sync.Once
}

type transactionKey struct {
	stationKey, transactionId string
}

// failure is what is remembered of a transaction whose CDR could not be made.
type failure struct {
	attempts int
	// retryAt is when the transaction is tried again
	retryAt time.Time
}

// Job returns the Sweeper as a background job.
func (s *Sweeper) Job() jobs.Job {
	return jobs.Job{Name: SweepJobName, Interval: s.interval(), Run: s.Sweep}
}

func (s *Sweeper) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return DefaultSweepInterval
}

func (s *Sweeper) batchSize() int {
	if s.BatchSize > 0 {
		return s.BatchSize
	}
	return DefaultSweepBatchSize
}

func (s *Sweeper) now() time.Time {
	if s.Clock != nil {
		return s.Clock.Now()
	}
	return time.Now()
}

// Sweep is one run of the job. It returns an error when the transactions without a CDR
// cannot be listed, and when ctx ends; a transaction whose CDR cannot be made is logged
// and does not end the run.
func (s *Sweeper) Sweep(ctx context.Context) error {
	now := s.now()
	endedBefore := now.Add(-s.FinalizeDelay)
	batch := s.batchSize()

	// the transactions that this run leaves without a CDR stay in the list: the next page
	// starts after them
	left, generated := 0, 0
	for tried := 0; tried < batch; {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.Transactions.ListEndedTransactionsWithoutCdr(ctx, endedBefore, left, batch)
		if errors.Is(err, store.ErrNotImplemented) {
			s.logNoCdrs(err)
			return nil
		}
		if err != nil {
			return err
		}
		for _, transaction := range page {
			if tried == batch {
				break
			}
			key := transactionKey{transaction.ChargeStationId, transaction.TransactionId}
			if !s.due(key, now) {
				left++
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			tried++
			err := s.generate(ctx, key)
			switch {
			case err == nil:
				generated++
				s.forget(key)
			case errors.Is(err, store.ErrNotImplemented):
				s.logNoCdrs(err)
				return nil
			case errors.Is(err, ErrNoCdr):
				// a transaction that gets no CDR, which was listed all the same (it was
				// marked a moment ago): not a failure, and the next list leaves it out
			case errors.Is(err, ErrTenantPurged):
				// the tenant of the transaction is being purged: it gets no CDR, and the
				// transaction goes with the purge. It stays in the list until then
				left++
			case ctx.Err() != nil:
				// the manager stops, or the job lost its lease: not a failure of the
				// transaction
				return ctx.Err()
			default:
				left++
				attempts, retryAfter := s.failedNow(key, now)
				slog.Error("failed to generate the CDR of an ended transaction, it is tried again later",
					slog.String("chargeStationId", key.stationKey), slog.String("transactionId", key.transactionId),
					slog.Int("attempt", attempts), slog.Duration("retryAfter", retryAfter), "err", err)
			}
		}
		if len(page) < batch {
			break
		}
	}

	s.prune(now)
	if generated > 0 {
		slog.Info("generated the CDRs of ended transactions", slog.Int("count", generated))
	}
	return nil
}

// generate makes the CDR of one transaction, in at most GenerateTimeout.
func (s *Sweeper) generate(ctx context.Context, key transactionKey) error {
	ctx, cancel := context.WithTimeout(ctx, GenerateTimeout)
	defer cancel()
	_, err := s.Generator.GenerateForTransaction(ctx, key.stationKey, key.transactionId)
	return err
}

func (s *Sweeper) logNoCdrs(err error) {
	s.noCdrs.Do(func() {
		slog.Info("no CDRs are generated: the storage has no CDR store", "err", err)
	})
}

// due reports whether the CDR of the transaction may be tried now: always, but for a
// transaction whose CDR could not be made a while ago.
func (s *Sweeper) due(key transactionKey, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed, remembered := s.failed[key]
	return !remembered || !now.Before(failed.retryAt)
}

// failedNow notes that the CDR of the transaction could not be made, and returns how
// often that happened and after which time it is tried again: Interval after the first
// time, twice as long after each further one, MaxRetryDelay at most.
func (s *Sweeper) failedNow(key transactionKey, now time.Time) (attempts int, retryAfter time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed == nil {
		s.failed = map[transactionKey]failure{}
	}
	attempts = s.failed[key].attempts + 1
	retryAfter = s.interval()
	for i := 1; i < attempts && retryAfter < MaxRetryDelay; i++ {
		retryAfter *= 2
	}
	retryAfter = min(retryAfter, MaxRetryDelay)
	s.failed[key] = failure{attempts: attempts, retryAt: now.Add(retryAfter)}
	return attempts, retryAfter
}

func (s *Sweeper) forget(key transactionKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failed, key)
}

// prune forgets the transactions that were not tried again for a long time after they
// could have been (they got their CDR in another way, or left the list), and all of them
// when there are too many to remember.
func (s *Sweeper) prune(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, failed := range s.failed {
		if now.Sub(failed.retryAt) > forgetAfter {
			delete(s.failed, key)
		}
	}
	if len(s.failed) > maxRemembered {
		s.failed = nil
	}
}
