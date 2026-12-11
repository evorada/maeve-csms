// SPDX-License-Identifier: Apache-2.0

// Package presence keeps the presence ledger: on which UTC days a connector was
// registered to its org while its charge station was connected to the manager or talked
// to it. The usage of an org is counted from the ledger, and from nothing else, so what
// is written to it follows three rules: the time of a sighting is the time of the clock
// of the manager, never a time that a charge station or a gateway reports; a sighting
// may be written any number of times (the store widens the row of the day); and a row is
// written under the org that owns the charge station when it is sighted.
//
// The ledger only records. It is kept for every active charge station, whatever the
// status of its tenant, and it never decides anything about a station or a session.
package presence

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

const (
	// DefaultThrottle is how often, at most, the sightings of one charge station are
	// written by one instance within a day.
	DefaultThrottle = 15 * time.Minute
	// DefaultBufferSize is how many sightings wait to be written.
	DefaultBufferSize = 10_000
	// MaxSightingAge is how long a sighting may wait to be written. An older one is
	// dropped, so that the rows of a day are not written long after the day has ended:
	// the last write of a day starts at most MaxSightingAge after its end, and takes at
	// most writeTimeout.
	MaxSightingAge = 5 * time.Minute

	// writeTimeout bounds the work on one sighting: looking up the charge station and
	// its connectors and writing their rows.
	writeTimeout = 10 * time.Second
	// MaxWriteDelay is how long after a sighting its rows can still be written, by the
	// clock of the instance that writes them: the sighting waits at most MaxSightingAge
	// and its write takes at most writeTimeout. So the rows of a UTC day can change until
	// MaxWriteDelay after the end of the day, and no longer: who reads a day as final
	// waits longer than this.
	MaxWriteDelay = MaxSightingAge + writeTimeout
	// warnEvery is the shortest time between two warnings about the same kind of loss.
	warnEvery = time.Minute
)

var (
	droppedSightings = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_presence_dropped_total",
		Help: "Sightings of charge stations that were not written to the presence ledger because the buffer of the tracker was full, they waited too long to be written or the tracker had stopped. The next sighting of the station is written.",
	})
	writeErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_presence_write_errors_total",
		Help: "Sightings of charge stations that were not written to the presence ledger because the station or its connectors could not be looked up or the rows could not be written. The next sighting of the station is written.",
	})
	writtenSightings = promauto.NewCounter(prometheus.CounterOpts{
		Name: "maeve_presence_writes_total",
		Help: "Sightings of charge stations that wrote the rows of their connectors to the presence ledger.",
	})
)

// StationResolver says whether a charge station counts and which connectors it has.
type StationResolver interface {
	// Resolve returns the org that owns the charge station now and the connectors that
	// are registered to it. ok is false for a station that does not count: one that is
	// not known, that is pending or that is decommissioned.
	Resolve(ctx context.Context, stationKey string) (orgId string, connectors []store.ConnectorRef, ok bool, err error)
}

// TrackerConfig says how a Tracker throttles and buffers the sightings.
type TrackerConfig struct {
	// Throttle is how often, at most, the sightings of one charge station are written
	// within a day; the first sighting of a day is always written. DefaultThrottle when
	// not positive.
	Throttle time.Duration
	// BufferSize is how many sightings can wait to be written; a sighting that finds the
	// buffer full is dropped. DefaultBufferSize when not positive.
	BufferSize int
}

// sighting says that a charge station was seen: it was connected or it talked.
type sighting struct {
	stationKey string
	// at is the time of the clock of the manager at which the station was sighted.
	at time.Time
}

// Tracker writes the sightings of the charge stations to the presence ledger, in the
// background: sighting a station only puts it in a buffer, and never waits or fails.
//
// For each station, the first sighting of a UTC day is written and then one in every
// Throttle; the others are left out. Each instance of the manager throttles on its own,
// which the store allows for: touching a row again only widens it. A sighting that is
// dropped (the buffer is full, it waited longer than MaxSightingAge) or that could not be
// written is forgotten, so that the next sighting of its station is written instead: a
// later frame, the next alive event of its gateway or the rollover.
type Tracker struct {
	store    store.PresenceStore
	tx       store.Transactor
	resolver StationResolver
	clock    clock.PassiveClock
	throttle time.Duration

	buffer chan sighting
	// stop is closed by Close; done is closed when the writer has returned.
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
	// started says that Run was called or that Close took its place.
	started atomic.Bool
	// stopped says that Close was called: what is sighted later is dropped.
	stopped atomic.Bool
	// disabled says that the store keeps no presence ledger.
	disabled atomic.Bool
	// writeCtx is cancelled when Close gives up waiting, which ends the write under way.
	writeCtx    context.Context
	cancelWrite context.CancelFunc

	mu sync.Mutex
	// day is the UTC day of the sightings in admitted.
	day time.Time
	// admitted is when each charge station was last sighted on day with a sighting that
	// was let through, to be written.
	admitted map[string]time.Time

	warnings warnLimiter
}

var _ tap.Observer = (*Tracker)(nil)

// NewTracker returns a Tracker that writes to st the sightings of the charge stations
// that resolver counts. tx, when it is not nil, runs the lookup of a station and the
// write of its rows in one transaction, which lets a store with read replicas look the
// station up where it writes. The time of every sighting is the time of clk. Nothing is
// written before Run is called.
func NewTracker(st store.PresenceStore, tx store.Transactor, resolver StationResolver, clk clock.PassiveClock, cfg TrackerConfig) *Tracker {
	if cfg.Throttle <= 0 {
		cfg.Throttle = DefaultThrottle
	}
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = DefaultBufferSize
	}
	writeCtx, cancelWrite := context.WithCancel(context.Background())
	return &Tracker{
		store:       st,
		tx:          tx,
		resolver:    resolver,
		clock:       clk,
		throttle:    cfg.Throttle,
		buffer:      make(chan sighting, cfg.BufferSize),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
		writeCtx:    writeCtx,
		cancelWrite: cancelWrite,
		admitted:    make(map[string]time.Time),
		warnings:    warnLimiter{clock: clk},
	}
}

// Throttle returns how often, at most, the sightings of one charge station are written
// within a day.
func (t *Tracker) Throttle() time.Duration {
	return t.throttle
}

// Tracking reports whether the sightings of now are written: the tracker is not closed
// and its store keeps a presence ledger.
func (t *Tracker) Tracking() bool {
	return t != nil && !t.stopped.Load() && !t.disabled.Load()
}

// Sight says that the charge station is connected or talked, now: the time of the
// sighting is the time of the clock of the tracker, whatever time came with what the
// station or its gateway sent. It never blocks and never fails: a sighting that finds
// the buffer full is dropped and counted. A nil Tracker sights nothing.
func (t *Tracker) Sight(stationKey string) {
	if t == nil || stationKey == "" || t.disabled.Load() {
		return
	}
	now := t.clock.Now()

	t.mu.Lock()
	if !t.due(stationKey, now) {
		t.mu.Unlock()
		return
	}
	if t.stopped.Load() {
		// a sighting that passes here while Close ends is the one loss that is not counted
		t.mu.Unlock()
		droppedSightings.Inc()
		return
	}
	select {
	case t.buffer <- sighting{stationKey: stationKey, at: now}:
		t.admitted[stationKey] = now
		t.mu.Unlock()
	default:
		t.mu.Unlock()
		droppedSightings.Inc()
		t.warnings.warn("full", "presence: dropped the sighting of a charge station, the buffer is full",
			"chargeStationId", stationKey, "buffer_size", cap(t.buffer))
	}
}

// ObserveFrame sights the charge station of a frame that the manager received. The
// frames that the manager sends are no sign of the station, and the time of the frame is
// not used (Sight).
func (t *Tracker) ObserveFrame(_ context.Context, f tap.Frame) {
	if f.Direction != tap.DirectionIn || f.Message == nil {
		return
	}
	t.Sight(f.StationKey)
}

// due reports whether a sighting of the station at now is to be written: it is the first
// of its UTC day, or the last one that was let through is Throttle old. The first
// sighting of a new day forgets the day before. It must be called with mu held.
func (t *Tracker) due(stationKey string, now time.Time) bool {
	if day := store.PresenceDay(now); !day.Equal(t.day) {
		t.day = day
		clear(t.admitted)
		return true
	}
	last, ok := t.admitted[stationKey]
	if !ok {
		return true
	}
	// a clock that was set back does not hold the sightings up
	since := now.Sub(last)
	return since >= t.throttle || since < 0
}

// admit lets the sighting of the station at now through when it is due, and reports
// whether it did.
func (t *Tracker) admit(stationKey string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.due(stationKey, now) {
		return false
	}
	t.admitted[stationKey] = now
	return true
}

// forget takes back that the sighting was let through, so that the next sighting of its
// station is: unless a later one already was.
func (t *Tracker) forget(s sighting) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.admitted[s.stationKey]; ok && last.Equal(s.at) {
		delete(t.admitted, s.stationKey)
	}
}

// Run writes the sightings of the buffer to the ledger, one after the other. It returns
// when ctx is done or Close is called, after it has written what was buffered. Only the
// first call does anything.
func (t *Tracker) Run(ctx context.Context) {
	if !t.started.CompareAndSwap(false, true) {
		return
	}
	defer close(t.done)
	for {
		select {
		case s := <-t.buffer:
			t.write(s)
		case <-ctx.Done():
			t.drain()
			return
		case <-t.stop:
			t.drain()
			return
		}
	}
}

// Close stops the tracker: it writes what is buffered and returns when that is done, or
// with the error of ctx when ctx is done first; what is not written by then is dropped
// and counted. Stations that are sighted after Close are not written.
func (t *Tracker) Close(ctx context.Context) error {
	t.stopped.Store(true)
	t.stopOnce.Do(func() { close(t.stop) })
	if t.started.CompareAndSwap(false, true) {
		// Run was never called: what was sighted is written here
		go func() {
			defer close(t.done)
			t.drain()
		}()
	}
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		// ends the write under way; the writer counts what it could not write
		t.cancelWrite()
		return ctx.Err()
	}
}

// drain writes what the buffer holds. After a write that failed, and once Close gave up
// waiting, the rest is dropped and counted instead: a store that is down is not waited
// for once for each sighting.
func (t *Tracker) drain() {
	ok := true
	for {
		select {
		case s := <-t.buffer:
			switch {
			case t.disabled.Load():
			case ok:
				ok = t.write(s)
			default:
				droppedSightings.Inc()
				t.forget(s)
			}
		default:
			return
		}
	}
}

// write writes the rows of a sighting of the buffer, and reports false when they could
// not be written. A sighting that waited longer than MaxSightingAge is dropped.
func (t *Tracker) write(s sighting) bool {
	if t.disabled.Load() {
		return true
	}
	if t.writeCtx.Err() != nil {
		// Close gave up waiting
		droppedSightings.Inc()
		t.forget(s)
		return false
	}
	if age := t.clock.Since(s.at); age > MaxSightingAge {
		droppedSightings.Inc()
		t.forget(s)
		t.warnings.warn("late", "presence: dropped the sighting of a charge station that waited too long to be written",
			"chargeStationId", s.stationKey, "waited", age.String())
		return true
	}
	ctx, cancel := context.WithTimeout(t.writeCtx, writeTimeout)
	defer cancel()
	_, err := t.record(ctx, s)
	return err == nil
}

// record looks up the charge station of a sighting and writes the rows of its
// connectors, under the org that owns the station now; it reports whether it wrote them.
// A station that does not count, or that has no connector, writes nothing and is no
// error: it is looked up again when its next sighting is due. An error is counted and the
// sighting forgotten, except for a store without a presence ledger: the tracker then
// switches itself off.
func (t *Tracker) record(ctx context.Context, s sighting) (written bool, err error) {
	touch := func(ctx context.Context) error {
		orgId, connectors, ok, err := t.resolver.Resolve(ctx, s.stationKey)
		if err != nil {
			return fmt.Errorf("look up the charge station: %w", err)
		}
		if !ok || len(connectors) == 0 {
			return nil
		}
		if err := t.store.TouchConnectorPresence(ctx, orgId, s.stationKey, connectors, s.at); err != nil {
			return err
		}
		written = true
		return nil
	}

	if t.tx != nil {
		err = t.tx.RunInTx(ctx, touch)
	} else {
		err = touch(ctx)
	}
	switch {
	case err == nil:
		if written {
			writtenSightings.Inc()
		}
		return written, nil
	case errors.Is(err, store.ErrNotImplemented):
		if t.disabled.CompareAndSwap(false, true) {
			slog.Warn("presence: the storage engine keeps no presence ledger, the presence of the connectors is not recorded")
		}
		return false, nil
	default:
		writeErrors.Inc()
		t.forget(s)
		t.warnings.warn("write", "presence: the sighting of a charge station was not written, its next sighting is",
			"chargeStationId", s.stationKey, "err", err)
		return false, err
	}
}

// RollOver sights each of the charge stations now and writes their rows before it
// returns: it is how the stations that are connected and say nothing get their row of a
// new day. A station whose sighting is not due (it was sighted less than Throttle ago,
// on the same day) is left out, and so is one that does not count. It returns the number
// of stations whose rows it wrote, and an error when the rows of a station could not be
// written or ctx is done: calling it again then tries those again. A nil Tracker, one
// that is closed and one whose store keeps no presence ledger write nothing.
func (t *Tracker) RollOver(ctx context.Context, stationKeys []string) (int, error) {
	var (
		wrote, failed int
		firstErr      error
	)
	for _, stationKey := range stationKeys {
		if !t.Tracking() {
			break
		}
		if err := ctx.Err(); err != nil {
			return wrote, err
		}
		if stationKey == "" {
			continue
		}
		s := sighting{stationKey: stationKey, at: t.clock.Now()}
		if !t.admit(s.stationKey, s.at) {
			continue
		}
		writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
		written, err := t.record(writeCtx, s)
		cancel()
		switch {
		case err != nil:
			failed++
			if firstErr == nil {
				firstErr = err
			}
		case written:
			wrote++
		}
	}
	if failed > 0 {
		return wrote, fmt.Errorf("the presence of %d of %d charge stations was not written, the first: %w", failed, len(stationKeys), firstErr)
	}
	return wrote, nil
}

// warnLimiter logs the first warning of a kind and then at most one every warnEvery, with
// the number of warnings of the kind that were not logged since.
type warnLimiter struct {
	clock clock.PassiveClock

	mu         sync.Mutex
	last       map[string]time.Time
	suppressed map[string]int
}

func (l *warnLimiter) warn(kind, msg string, args ...any) {
	l.mu.Lock()
	now := l.clock.Now()
	if last, ok := l.last[kind]; ok && now.Sub(last) < warnEvery {
		l.suppressed[kind]++
		l.mu.Unlock()
		return
	}
	if l.last == nil {
		l.last, l.suppressed = make(map[string]time.Time), make(map[string]int)
	}
	suppressed := l.suppressed[kind]
	l.last[kind], l.suppressed[kind] = now, 0
	l.mu.Unlock()

	if suppressed > 0 {
		args = append(args, "not_logged_before", suppressed)
	}
	slog.Warn(msg, args...)
}
