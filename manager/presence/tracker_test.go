// SPDX-License-Identifier: Apache-2.0

package presence_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"github.com/thoughtworks/maeve-csms/manager/transport/tap"
)

const (
	orgA    = "0193b2c4-0000-7000-8000-0000000000a1"
	orgB    = "0193b2c4-0000-7000-8000-0000000000b2"
	orgSync = "0193b2c4-0000-7000-8000-0000000000ff"

	stationA = "aaaa.CP001"
	stationB = "bbbb.CP001"
)

// noon is a time far from both ends of its UTC day.
var noon = time.Date(2026, 12, 5, 12, 0, 0, 123456000, time.UTC)

// answer is what the resolver of a test says about a charge station.
type answer struct {
	orgId      string
	connectors []store.ConnectorRef
	ok         bool
	err        error
}

// counted is the answer for an active station of the org with n connectors, each on an
// EVSE of its own.
func counted(orgId, stationKey string, n int) answer {
	a := answer{orgId: orgId, ok: true}
	for i := 1; i <= n; i++ {
		a.connectors = append(a.connectors, store.ConnectorRef{EvseId: i, ConnectorId: 1, SubjectKey: stationKey + "#" + strconv.Itoa(i)})
	}
	return a
}

// stationsByKey is a StationResolver over a map; it counts its lookups. A station whose
// key starts with "sync." is an active station with one connector.
type stationsByKey struct {
	mu      sync.Mutex
	answers map[string]answer
	lookups map[string]int
}

func newStations() *stationsByKey {
	return &stationsByKey{answers: make(map[string]answer), lookups: make(map[string]int)}
}

func (s *stationsByKey) set(stationKey string, a answer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[stationKey] = a
}

func (s *stationsByKey) Resolve(_ context.Context, stationKey string) (string, []store.ConnectorRef, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups[stationKey]++
	if strings.HasPrefix(stationKey, "sync.") {
		a := counted(orgSync, stationKey, 1)
		return a.orgId, a.connectors, a.ok, nil
	}
	a := s.answers[stationKey]
	return a.orgId, a.connectors, a.ok, a.err
}

func (s *stationsByKey) count(stationKey string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups[stationKey]
}

// ledger is a presence ledger that counts its touches. The touches of a station in
// failing fail with its error, and every touch waits for release when it is set.
type ledger struct {
	store.PresenceStore

	mu      sync.Mutex
	touches map[string]int
	failing map[string]error
	release chan struct{}
}

func newLedger(inner store.PresenceStore) *ledger {
	return &ledger{PresenceStore: inner, touches: make(map[string]int), failing: make(map[string]error)}
}

func (l *ledger) TouchConnectorPresence(ctx context.Context, orgId, stationKey string, connectors []store.ConnectorRef, seenAt time.Time) error {
	l.mu.Lock()
	l.touches[stationKey]++
	err, release := l.failing[stationKey], l.release
	l.mu.Unlock()
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err != nil {
		return err
	}
	return l.PresenceStore.TouchConnectorPresence(ctx, orgId, stationKey, connectors, seenAt)
}

func (l *ledger) fail(stationKey string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		delete(l.failing, stationKey)
		return
	}
	l.failing[stationKey] = err
}

func (l *ledger) touched(stationKey string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.touches[stationKey]
}

func (l *ledger) allTouches() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	total := 0
	for _, n := range l.touches {
		total += n
	}
	return total
}

// fixture is a tracker over the in-memory store, with a clock that the test moves.
type fixture struct {
	clock    *clockTest.FakeClock
	engine   *inmemory.Store
	ledger   *ledger
	stations *stationsByKey
	tracker  *presence.Tracker
}

func newFixture(now time.Time, cfg presence.TrackerConfig) *fixture {
	clk := clockTest.NewFakeClock(now)
	engine := inmemory.NewStore(clk)
	f := &fixture{clock: clk, engine: engine, ledger: newLedger(engine), stations: newStations()}
	f.stations.set(stationA, counted(orgA, stationA, 2))
	f.stations.set(stationB, counted(orgB, stationB, 1))
	f.tracker = presence.NewTracker(f.ledger, engine, f.stations, clk, cfg)
	return f
}

// run starts the writer of the tracker and stops it when the test ends.
func (f *fixture) run(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.tracker.Run(context.Background())
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.tracker.Close(ctx)
		<-done
	})
}

func (f *fixture) close(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, f.tracker.Close(ctx))
}

var syncStations atomic.Int64

// settle returns when the writer has worked on everything that was sighted before: it
// sights a station that no test has sighted, which the one writer reaches after all the
// others, and waits for its row.
func (f *fixture) settle(t *testing.T) {
	t.Helper()
	stationKey := "sync." + strconv.FormatInt(syncStations.Add(1), 10)
	day := f.clock.Now()
	require.Eventually(t, func() bool {
		// again when it found the buffer full; once it is in, the throttle holds it back
		f.tracker.Sight(stationKey)
		rows, err := f.engine.ListConnectorPresence(context.Background(), orgSync, day)
		if err != nil {
			return false
		}
		for _, row := range rows {
			if row.StationKey == stationKey {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "the writer did not reach the sighting of %s", stationKey)
}

// rows returns the rows of an org for the UTC day of day, one line each.
func (f *fixture) rows(t *testing.T, orgId string, day time.Time) []string {
	t.Helper()
	rows, err := f.engine.ListConnectorPresence(context.Background(), orgId, day)
	require.NoError(t, err)
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		lines = append(lines, fmt.Sprintf("%s %s %d/%d %s first=%s last=%s", row.Day.Format(time.DateOnly), row.StationKey,
			row.EvseId, row.ConnectorId, row.SubjectKey, row.FirstSeen.Format(clockLayout), row.LastSeen.Format(clockLayout)))
	}
	return lines
}

const clockLayout = "15:04:05.000000"

// line is a row of rows.
func line(day time.Time, stationKey string, evseId int, first, last time.Time) string {
	return fmt.Sprintf("%s %s %d/1 %s#%d first=%s last=%s", day.UTC().Format(time.DateOnly), stationKey, evseId, stationKey, evseId,
		first.UTC().Format(clockLayout), last.UTC().Format(clockLayout))
}

func inbound(stationKey string) tap.Frame {
	return tap.Frame{
		Direction: tap.DirectionIn, OcppVersion: transport.OcppVersion16, StationKey: stationKey,
		Message: &transport.Message{MessageType: transport.MessageTypeCall, Action: "Heartbeat", MessageId: "m1"},
	}
}

// metric reads a counter of the default registry, which /metrics serves.
func metric(t *testing.T, name string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == name {
			require.Len(t, family.GetMetric(), 1)
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s is not registered", name)
	return 0
}

// counters reads the counters of the tracker.
type counters struct{ dropped, writeErrors, writes float64 }

func readCounters(t *testing.T) counters {
	t.Helper()
	return counters{
		dropped:     metric(t, "maeve_presence_dropped_total"),
		writeErrors: metric(t, "maeve_presence_write_errors_total"),
		writes:      metric(t, "maeve_presence_writes_total"),
	}
}

func (c counters) since(before counters) counters {
	return counters{dropped: c.dropped - before.dropped, writeErrors: c.writeErrors - before.writeErrors, writes: c.writes - before.writes}
}

// captureLogs sends what is logged to the buffer that it returns, until the test ends.
func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	previous, previousOutput, previousFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() {
		// SetDefault also sends the output of the log package to the handler
		slog.SetDefault(previous)
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})
	return logs
}

// lockedBuffer is a buffer that the writer of the tracker and the test may use at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestTrackerWritesTheFirstSightingOfTheDayAndThenOneInEveryThrottle(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)
	before := readCounters(t)
	ctx := context.Background()

	f.tracker.ObserveFrame(ctx, inbound(stationA))
	f.settle(t)
	assert.Equal(t, []string{
		line(noon, stationA, 1, noon, noon),
		line(noon, stationA, 2, noon, noon),
	}, f.rows(t, orgA, noon), "every connector of the station, under its org")
	assert.Empty(t, f.rows(t, orgB, noon))

	// the frames of the next quarter of an hour are not written, and not looked up
	for _, after := range []time.Duration{time.Second, 5 * time.Minute, 15*time.Minute - time.Millisecond} {
		f.clock.SetTime(noon.Add(after))
		f.tracker.ObserveFrame(ctx, inbound(stationA))
	}
	f.settle(t)
	assert.Equal(t, 1, f.stations.count(stationA))
	assert.Equal(t, 1, f.ledger.touched(stationA))
	assert.Equal(t, []string{
		line(noon, stationA, 1, noon, noon),
		line(noon, stationA, 2, noon, noon),
	}, f.rows(t, orgA, noon))

	// the first frame after it moves last_seen, and starts the next quarter
	later := noon.Add(15 * time.Minute)
	f.clock.SetTime(later)
	f.tracker.ObserveFrame(ctx, inbound(stationA))
	f.settle(t)
	f.clock.SetTime(later.Add(10 * time.Minute))
	f.tracker.ObserveFrame(ctx, inbound(stationA))
	f.settle(t)
	assert.Equal(t, 2, f.stations.count(stationA))
	assert.Equal(t, []string{
		line(noon, stationA, 1, noon, later),
		line(noon, stationA, 2, noon, later),
	}, f.rows(t, orgA, noon))

	// each station has its own throttle
	f.tracker.ObserveFrame(ctx, inbound(stationB))
	f.settle(t)
	assert.Equal(t, []string{line(noon, stationB, 1, later.Add(10*time.Minute), later.Add(10*time.Minute))}, f.rows(t, orgB, noon))

	got := readCounters(t).since(before)
	assert.Zero(t, got.dropped)
	assert.Zero(t, got.writeErrors)
	assert.Equal(t, float64(3+5), got.writes, "three sightings of the stations and the five of settle")
}

func TestTrackerThrottleIsConfigured(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{Throttle: time.Minute})
	f.run(t)
	assert.Equal(t, time.Minute, f.tracker.Throttle())
	assert.Equal(t, presence.DefaultThrottle, newFixture(noon, presence.TrackerConfig{}).tracker.Throttle())

	f.tracker.Sight(stationA)
	f.clock.SetTime(noon.Add(59 * time.Second))
	f.tracker.Sight(stationA)
	f.settle(t)
	assert.Equal(t, 1, f.ledger.touched(stationA))

	f.clock.SetTime(noon.Add(time.Minute))
	f.tracker.Sight(stationA)
	f.settle(t)
	assert.Equal(t, 2, f.ledger.touched(stationA))
}

func TestTrackerWritesANewDayAtOnce(t *testing.T) {
	evening := time.Date(2026, 12, 5, 23, 55, 0, 0, time.UTC)
	f := newFixture(evening, presence.TrackerConfig{})
	f.run(t)

	f.tracker.Sight(stationA)
	f.settle(t)

	// six minutes later it is another day: the sighting is written though the last one
	// is not a quarter of an hour old
	morning := time.Date(2026, 12, 6, 0, 1, 0, 0, time.UTC)
	f.clock.SetTime(morning)
	f.tracker.Sight(stationA)
	f.settle(t)
	assert.Equal(t, []string{
		line(evening, stationA, 1, evening, evening),
		line(evening, stationA, 2, evening, evening),
	}, f.rows(t, orgA, evening), "the day before is left as it was")
	assert.Equal(t, []string{
		line(morning, stationA, 1, morning, morning),
		line(morning, stationA, 2, morning, morning),
	}, f.rows(t, orgA, morning))

	// and the throttle of the new day starts there
	f.clock.SetTime(morning.Add(14 * time.Minute))
	f.tracker.Sight(stationA)
	f.settle(t)
	assert.Equal(t, 2, f.ledger.touched(stationA))
}

func TestTrackerTakesTheTimeOfASightingFromItsClock(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)

	// whatever time comes with the frame: one of a day before, or of a day to come
	early := inbound(stationA)
	early.At = noon.AddDate(0, 0, -3)
	f.tracker.ObserveFrame(context.Background(), early)
	late := inbound(stationB)
	late.At = noon.AddDate(0, 0, 2)
	f.tracker.ObserveFrame(context.Background(), late)
	f.settle(t)

	assert.Equal(t, []string{
		line(noon, stationA, 1, noon, noon),
		line(noon, stationA, 2, noon, noon),
	}, f.rows(t, orgA, noon))
	assert.Equal(t, []string{line(noon, stationB, 1, noon, noon)}, f.rows(t, orgB, noon))
	for _, day := range []time.Time{early.At, late.At} {
		assert.Empty(t, f.rows(t, orgA, day))
		assert.Empty(t, f.rows(t, orgB, day))
	}
}

func TestTrackerIgnoresTheFramesThatTheManagerSends(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)

	sent := inbound(stationA)
	sent.Direction = tap.DirectionOut
	f.tracker.ObserveFrame(context.Background(), sent)
	empty := inbound(stationA)
	empty.Message = nil
	f.tracker.ObserveFrame(context.Background(), empty)
	f.tracker.Sight("")
	f.settle(t)
	assert.Zero(t, f.stations.count(stationA))
	assert.Zero(t, f.stations.count(""))
	assert.Empty(t, f.rows(t, orgA, noon))

	// the answer of a station to a call of the manager is a frame of the station
	answered := inbound(stationA)
	answered.Message = &transport.Message{MessageType: transport.MessageTypeCallResult, MessageId: "m1"}
	f.tracker.ObserveFrame(context.Background(), answered)
	f.settle(t)
	assert.Len(t, f.rows(t, orgA, noon), 2)
}

func TestTrackerWritesNothingForAStationThatDoesNotCount(t *testing.T) {
	const pending, bare = "aaaa.PENDING", "aaaa.BARE"
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)
	before := readCounters(t)
	f.stations.set(pending, answer{})
	f.stations.set(bare, answer{orgId: orgA, ok: true})

	f.tracker.Sight(pending)
	f.tracker.Sight(bare)
	f.settle(t)
	assert.Empty(t, f.rows(t, orgA, noon))
	assert.Zero(t, f.ledger.touched(pending))
	assert.Zero(t, f.ledger.touched(bare), "a station without a connector")
	assert.Equal(t, counters{writes: 1}, readCounters(t).since(before), "only the sighting of settle: no error, nothing dropped")

	// it is not looked up for each of its frames
	f.clock.SetTime(noon.Add(time.Minute))
	f.tracker.Sight(pending)
	f.settle(t)
	assert.Equal(t, 1, f.stations.count(pending))

	// once it counts, its next sighting that is due is written
	f.stations.set(pending, counted(orgA, pending, 1))
	approved := noon.Add(15 * time.Minute)
	f.clock.SetTime(approved)
	f.tracker.Sight(pending)
	f.settle(t)
	assert.Equal(t, 2, f.stations.count(pending))
	assert.Equal(t, []string{line(noon, pending, 1, approved, approved)}, f.rows(t, orgA, noon))
}

func TestTrackerTriesAgainAtTheNextSightingAfterAnError(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)
	captureLogs(t)
	before := readCounters(t)

	// the station cannot be looked up
	f.stations.set(stationA, answer{err: errors.New("the database is down")})
	f.tracker.Sight(stationA)
	f.settle(t)
	assert.Empty(t, f.rows(t, orgA, noon))
	assert.Equal(t, counters{writeErrors: 1, writes: 1}, readCounters(t).since(before))

	// the next sighting is tried, without waiting for the throttle
	f.stations.set(stationA, counted(orgA, stationA, 2))
	second := noon.Add(time.Second)
	f.clock.SetTime(second)
	f.tracker.Sight(stationA)
	f.settle(t)
	assert.Equal(t, []string{
		line(noon, stationA, 1, second, second),
		line(noon, stationA, 2, second, second),
	}, f.rows(t, orgA, noon))

	// the rows cannot be written
	f.ledger.fail(stationB, errors.New("the database is down"))
	f.tracker.Sight(stationB)
	f.settle(t)
	assert.Empty(t, f.rows(t, orgB, noon))
	f.ledger.fail(stationB, nil)
	f.tracker.Sight(stationB)
	f.settle(t)
	assert.Equal(t, []string{line(noon, stationB, 1, second, second)}, f.rows(t, orgB, noon))
	assert.Equal(t, 2, f.ledger.touched(stationB))

	got := readCounters(t).since(before)
	assert.Equal(t, float64(2), got.writeErrors)
	assert.Zero(t, got.dropped)
}

// What the store refuses is an error like any other: nothing of the station is written.
func TestTrackerCountsWhatTheStoreRefuses(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)
	captureLogs(t)
	before := readCounters(t)
	f.stations.set(stationA, answer{orgId: "not-a-uuid", ok: true, connectors: counted(orgA, stationA, 1).connectors})

	f.tracker.Sight(stationA)
	f.settle(t)
	assert.Equal(t, counters{writeErrors: 1, writes: 1}, readCounters(t).since(before))
	assert.Empty(t, f.rows(t, orgA, noon))
}

func TestTrackerWritesUnderTheOrgThatOwnsTheStationAtEachSighting(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)

	f.tracker.Sight(stationA)
	f.settle(t)

	// the station moves to another org, and gets a third connector
	f.stations.set(stationA, counted(orgB, stationA, 3))
	moved := noon.Add(time.Hour)
	f.clock.SetTime(moved)
	f.tracker.Sight(stationA)
	f.settle(t)

	assert.Equal(t, []string{
		line(noon, stationA, 1, noon, noon),
		line(noon, stationA, 2, noon, noon),
	}, f.rows(t, orgA, noon), "what was written for the org before stays")
	assert.Equal(t, []string{
		line(noon, stationA, 1, moved, moved),
		line(noon, stationA, 2, moved, moved),
		line(noon, stationA, 3, moved, moved),
	}, f.rows(t, orgB, noon))
}

func TestTrackerDropsWhenTheBufferIsFull(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{BufferSize: 2})
	captureLogs(t)
	before := readCounters(t)
	for i := 1; i <= 5; i++ {
		f.stations.set("aaaa.CP00"+strconv.Itoa(i), counted(orgA, "aaaa.CP00"+strconv.Itoa(i), 1))
	}

	// nothing reads the buffer: the third station and the later ones are dropped, at once
	start := time.Now()
	for i := 1; i <= 5; i++ {
		f.tracker.Sight("aaaa.CP00" + strconv.Itoa(i))
	}
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, counters{dropped: 3}, readCounters(t).since(before))

	// a station that was dropped is not held back by the throttle: with room in the
	// buffer its next sighting would be written (here the buffer is still full)
	f.tracker.Sight("aaaa.CP005")
	assert.Equal(t, counters{dropped: 4}, readCounters(t).since(before))
	// one that waits in the buffer is not sighted twice
	f.tracker.Sight("aaaa.CP001")
	assert.Equal(t, counters{dropped: 4}, readCounters(t).since(before))

	f.close(t)
	assert.Equal(t, []string{
		line(noon, "aaaa.CP001", 1, noon, noon),
		line(noon, "aaaa.CP002", 1, noon, noon),
	}, f.rows(t, orgA, noon))
	assert.Equal(t, counters{dropped: 4, writes: 2}, readCounters(t).since(before))
}

// Sighting never waits for the store: a store that does not answer costs sightings, not
// time, and the stations that were dropped are written at their next sighting.
func TestTrackerSightDoesNotWaitForTheStore(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{BufferSize: 5})
	captureLogs(t)
	release := make(chan struct{})
	f.ledger.release = release
	f.run(t)
	before := readCounters(t)
	key := func(i int) string { return "aaaa.S" + strconv.Itoa(i) }
	for i := range 1000 {
		f.stations.set(key(i), counted(orgA, key(i), 1))
	}

	f.tracker.Sight(key(0))
	require.Eventually(t, func() bool { return f.ledger.allTouches() == 1 }, 5*time.Second, time.Millisecond)

	start := time.Now()
	for i := 1; i < 1000; i++ {
		f.tracker.Sight(key(i))
	}
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, counters{dropped: 994}, readCounters(t).since(before))

	close(release)
	f.settle(t)
	assert.Len(t, f.rows(t, orgA, noon), 6)

	// a station that found the buffer full is written when it is sighted again
	f.tracker.Sight(key(999))
	f.settle(t)
	assert.Len(t, f.rows(t, orgA, noon), 7)
	assert.Equal(t, 1, f.ledger.touched(key(999)))
}

func TestTrackerDropsASightingThatWaitedTooLong(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	captureLogs(t)
	release := make(chan struct{})
	f.ledger.release = release
	f.run(t)
	before := readCounters(t)

	// the writer is held up by the store while the sighting of the second station waits
	f.tracker.Sight(stationA)
	require.Eventually(t, func() bool { return f.ledger.allTouches() == 1 }, 5*time.Second, time.Millisecond)
	f.tracker.Sight(stationB)
	late := noon.Add(presence.MaxSightingAge + time.Second)
	f.clock.SetTime(late)
	close(release)
	f.settle(t)

	assert.Len(t, f.rows(t, orgA, noon), 2, "the write that was under way ends")
	assert.Empty(t, f.rows(t, orgB, noon))
	assert.Zero(t, f.stations.count(stationB), "not even looked up")
	assert.Equal(t, counters{dropped: 1, writes: 2}, readCounters(t).since(before))

	// its next sighting is written, with the time of that sighting
	f.tracker.Sight(stationB)
	f.settle(t)
	assert.Equal(t, []string{line(noon, stationB, 1, late, late)}, f.rows(t, orgB, noon))
}

func TestTrackerWritesASightingThatWaitedAsLongAsItMay(t *testing.T) {
	night := time.Date(2026, 12, 5, 23, 59, 59, 999999000, time.UTC)
	f := newFixture(night, presence.TrackerConfig{})
	f.tracker.Sight(stationB)

	// it is written on the next day, in the row of the day of the sighting
	f.clock.SetTime(night.Add(presence.MaxSightingAge))
	f.close(t)
	assert.Equal(t, []string{line(night, stationB, 1, night, night)}, f.rows(t, orgB, night))
	assert.Empty(t, f.rows(t, orgB, night.Add(presence.MaxSightingAge)))
}

func TestTrackerCloseWritesWhatIsBuffered(t *testing.T) {
	t.Run("when the writer never ran", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		before := readCounters(t)
		f.tracker.Sight(stationA)
		f.tracker.Sight(stationB)
		assert.True(t, f.tracker.Tracking())

		f.close(t)
		assert.False(t, f.tracker.Tracking())
		assert.Len(t, f.rows(t, orgA, noon), 2)
		assert.Len(t, f.rows(t, orgB, noon), 1)
		assert.Equal(t, counters{writes: 2}, readCounters(t).since(before))

		// a second Close has nothing to do, and Run neither
		f.close(t)
		f.tracker.Run(context.Background())
	})

	t.Run("when the writer runs", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		release := make(chan struct{})
		f.ledger.release = release
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.tracker.Run(context.Background())
		}()
		f.tracker.Sight(stationA)
		require.Eventually(t, func() bool { return f.ledger.allTouches() == 1 }, 5*time.Second, time.Millisecond)
		f.tracker.Sight(stationB)

		close(release)
		f.close(t)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the writer did not return")
		}
		assert.Len(t, f.rows(t, orgA, noon), 2)
		assert.Len(t, f.rows(t, orgB, noon), 1)
	})

	t.Run("when the context of the writer is done", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		f.tracker.Sight(stationA)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f.tracker.Run(ctx)
		assert.Len(t, f.rows(t, orgA, noon), 2)
		f.close(t)
	})

	t.Run("what is sighted after it is not written", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		f.close(t)
		before := readCounters(t)
		f.tracker.Sight(stationA)
		f.tracker.ObserveFrame(context.Background(), inbound(stationB))
		assert.Equal(t, counters{dropped: 2}, readCounters(t).since(before))
		assert.Zero(t, f.stations.count(stationA))
		assert.Empty(t, f.rows(t, orgA, noon))
	})
}

func TestTrackerCloseGivesUpWhenItsContextIsDone(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	captureLogs(t)
	f.ledger.release = make(chan struct{})
	before := readCounters(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.tracker.Run(context.Background())
	}()

	f.tracker.Sight(stationA)
	require.Eventually(t, func() bool { return f.ledger.allTouches() == 1 }, 5*time.Second, time.Millisecond)
	f.tracker.Sight(stationB)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := f.tracker.Close(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)

	// the write under way is ended, and the writer returns without trying the rest
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer did not return")
	}
	assert.Equal(t, 1, f.ledger.allTouches())
	assert.Empty(t, f.rows(t, orgA, noon))
	assert.Empty(t, f.rows(t, orgB, noon))
	assert.Equal(t, counters{dropped: 1, writeErrors: 1}, readCounters(t).since(before))
}

// A store without a presence ledger switches the tracker off, with one line in the log.
func TestTrackerSwitchesItselfOffWhenTheStoreKeepsNoLedger(t *testing.T) {
	for name, where := range map[string]string{"the ledger": "touch", "the lookup": "resolve"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(noon, presence.TrackerConfig{})
			logs := captureLogs(t)
			before := readCounters(t)
			notImplemented := fmt.Errorf("TouchConnectorPresence: %w", store.ErrNotImplemented)
			if where == "touch" {
				f.ledger.fail(stationA, notImplemented)
				f.ledger.fail(stationB, notImplemented)
			} else {
				f.stations.set(stationA, answer{err: notImplemented})
			}

			f.tracker.Sight(stationA)
			f.tracker.Sight(stationB)
			assert.True(t, f.tracker.Tracking())
			f.run(t)
			require.Eventually(t, func() bool { return !f.tracker.Tracking() }, 5*time.Second, time.Millisecond)

			// what is sighted from then on costs nothing
			f.clock.SetTime(noon.Add(time.Hour))
			f.tracker.Sight(stationA)
			f.tracker.ObserveFrame(context.Background(), inbound(stationB))
			wrote, err := f.tracker.RollOver(context.Background(), []string{stationA, stationB})
			require.NoError(t, err)
			assert.Zero(t, wrote)
			f.close(t)

			assert.Equal(t, 1, f.stations.count(stationA))
			assert.Zero(t, f.stations.count(stationB))
			assert.Equal(t, counters{}, readCounters(t).since(before), "no error and nothing dropped: there is no ledger")
			assert.Equal(t, 1, strings.Count(logs.String(), "keeps no presence ledger"), logs.String())
			assert.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), logs.String())
		})
	}
}

func TestTrackerWithoutATransactionWritesTheSame(t *testing.T) {
	clk := clockTest.NewFakeClock(noon)
	engine := inmemory.NewStore(clk)
	stations := newStations()
	stations.set(stationA, counted(orgA, stationA, 1))
	tracker := presence.NewTracker(engine, nil, stations, clk, presence.TrackerConfig{})

	tracker.Sight(stationA)
	require.NoError(t, tracker.Close(context.Background()))
	rows, err := engine.ListConnectorPresence(context.Background(), orgA, noon)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, stationA+"#1", rows[0].SubjectKey)
}

// failingTx is a Transactor whose transactions cannot be committed.
type failingTx struct{ err error }

func (f failingTx) RunInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if err := fn(ctx); err != nil {
		return err
	}
	return f.err
}

func TestTrackerCountsATransactionThatFails(t *testing.T) {
	clk := clockTest.NewFakeClock(noon)
	captureLogs(t)
	stations := newStations()
	stations.set(stationA, counted(orgA, stationA, 1))
	tracker := presence.NewTracker(inmemory.NewStore(clk), failingTx{err: errors.New("commit transaction: broken pipe")}, stations, clk, presence.TrackerConfig{})
	before := readCounters(t)

	tracker.Sight(stationA)
	require.NoError(t, tracker.Close(context.Background()))
	assert.Equal(t, counters{writeErrors: 1}, readCounters(t).since(before), "not counted as written")
}

func TestTrackerNilSightsNothing(t *testing.T) {
	var tracker *presence.Tracker
	tracker.Sight(stationA)
	tracker.ObserveFrame(context.Background(), inbound(stationA))
	assert.False(t, tracker.Tracking())
	wrote, err := tracker.RollOver(context.Background(), []string{stationA})
	require.NoError(t, err)
	assert.Zero(t, wrote)

	var observer tap.Observer = tracker
	observer.ObserveFrame(context.Background(), inbound(stationA))
}

func TestTrackerSightedFromManyGoroutines(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	f.run(t)
	const stationCount, goroutines = 20, 16
	key := func(i int) string { return "aaaa.M" + strconv.Itoa(i) }
	for i := range stationCount {
		f.stations.set(key(i), counted(orgA, key(i), 1))
	}

	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := range 50 {
				f.tracker.Sight(key(round % stationCount))
				f.tracker.ObserveFrame(context.Background(), inbound(key((round+7)%stationCount)))
			}
		}()
	}
	wg.Wait()
	f.settle(t)

	assert.Len(t, f.rows(t, orgA, noon), stationCount)
	for i := range stationCount {
		assert.Equal(t, 1, f.stations.count(key(i)), "station %s is written once in a throttle", key(i))
	}
}

func TestRollOverWritesTheStationsNow(t *testing.T) {
	const pending = "aaaa.PENDING"
	ctx := context.Background()

	t.Run("each station that counts, at the time of the clock", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		before := readCounters(t)
		f.stations.set(pending, answer{})

		wrote, err := f.tracker.RollOver(ctx, []string{stationA, stationB, pending, ""})
		require.NoError(t, err)
		assert.Equal(t, 2, wrote)
		assert.Equal(t, []string{
			line(noon, stationA, 1, noon, noon),
			line(noon, stationA, 2, noon, noon),
		}, f.rows(t, orgA, noon), "written when it returns, without the writer")
		assert.Equal(t, []string{line(noon, stationB, 1, noon, noon)}, f.rows(t, orgB, noon))
		assert.Equal(t, counters{writes: 2}, readCounters(t).since(before))

		// a rollover that is repeated writes nothing again
		f.clock.SetTime(noon.Add(time.Minute))
		wrote, err = f.tracker.RollOver(ctx, []string{stationA, stationB, pending})
		require.NoError(t, err)
		assert.Zero(t, wrote)
		assert.Equal(t, 1, f.stations.count(stationA))
		assert.Equal(t, 1, f.stations.count(pending))
	})

	t.Run("a station that was sighted is left to its sighting", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		f.tracker.Sight(stationA)

		wrote, err := f.tracker.RollOver(ctx, []string{stationA, stationB})
		require.NoError(t, err)
		assert.Equal(t, 1, wrote)
		assert.Zero(t, f.stations.count(stationA))
		f.close(t)
		assert.Len(t, f.rows(t, orgA, noon), 2)
	})

	t.Run("a new day is written whatever the throttle", func(t *testing.T) {
		evening := time.Date(2026, 12, 5, 23, 59, 30, 0, time.UTC)
		f := newFixture(evening, presence.TrackerConfig{})
		_, err := f.tracker.RollOver(ctx, []string{stationA})
		require.NoError(t, err)

		morning := time.Date(2026, 12, 6, 0, 0, 30, 0, time.UTC)
		f.clock.SetTime(morning)
		wrote, err := f.tracker.RollOver(ctx, []string{stationA})
		require.NoError(t, err)
		assert.Equal(t, 1, wrote)
		assert.Equal(t, []string{
			line(morning, stationA, 1, morning, morning),
			line(morning, stationA, 2, morning, morning),
		}, f.rows(t, orgA, morning), "at the time of the rollover, not at midnight")
		assert.Len(t, f.rows(t, orgA, evening), 2)
	})

	t.Run("the stations that fail are an error and are tried again", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		captureLogs(t)
		before := readCounters(t)
		down := errors.New("the database is down")
		f.ledger.fail(stationB, down)

		wrote, err := f.tracker.RollOver(ctx, []string{stationB, stationA})
		require.ErrorIs(t, err, down)
		assert.ErrorContains(t, err, "1 of 2 charge stations")
		assert.Equal(t, 1, wrote, "the others are written")
		assert.Equal(t, counters{writeErrors: 1, writes: 1}, readCounters(t).since(before))

		f.ledger.fail(stationB, nil)
		wrote, err = f.tracker.RollOver(ctx, []string{stationB, stationA})
		require.NoError(t, err)
		assert.Equal(t, 1, wrote)
		assert.Equal(t, 1, f.stations.count(stationA))
		assert.Len(t, f.rows(t, orgB, noon), 1)
	})

	t.Run("it stops when its context is done", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		wrote, err := f.tracker.RollOver(cancelled, []string{stationA, stationB})
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, wrote)
		assert.Zero(t, f.stations.count(stationA))

		// and what it did not write is written by the next one
		wrote, err = f.tracker.RollOver(ctx, []string{stationA, stationB})
		require.NoError(t, err)
		assert.Equal(t, 2, wrote)
	})

	t.Run("a tracker that is closed writes nothing", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		f.close(t)
		wrote, err := f.tracker.RollOver(ctx, []string{stationA})
		require.NoError(t, err)
		assert.Zero(t, wrote)
		assert.Empty(t, f.rows(t, orgA, noon))
	})
}
