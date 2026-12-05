// SPDX-License-Identifier: Apache-2.0

package presence_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/presence"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

// connected lists the stations that are marked connected; it counts how often it is
// asked.
type connected struct {
	stationKeys []string
	err         error
	asked       int
}

func (c *connected) ListConnectedStationKeys(context.Context) ([]string, error) {
	c.asked++
	if c.err != nil {
		return nil, c.err
	}
	return c.stationKeys, nil
}

func TestRolloverRunsAfterAStartAndOnceEachDay(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 5, 23, 58, 0, 0, time.UTC)
	f := newFixture(start, presence.TrackerConfig{})
	captureLogs(t)
	stations := &connected{stationKeys: []string{stationA, stationB}}
	rollover := &presence.Rollover{Tracker: f.tracker, Stations: stations, Clock: f.clock}

	// the first run of an instance: the stations that are connected are in the ledger of
	// today, whenever the instance started
	require.NoError(t, rollover.Run(ctx))
	assert.Equal(t, 1, stations.asked)
	assert.Equal(t, []string{
		line(start, stationA, 1, start, start),
		line(start, stationA, 2, start, start),
	}, f.rows(t, orgA, start))
	assert.Equal(t, []string{line(start, stationB, 1, start, start)}, f.rows(t, orgB, start))

	// the runs of the rest of the day do nothing
	f.clock.SetTime(start.Add(time.Minute))
	require.NoError(t, rollover.Run(ctx))
	f.clock.SetTime(time.Date(2026, 12, 5, 23, 59, 59, 999999000, time.UTC))
	require.NoError(t, rollover.Run(ctx))
	assert.Equal(t, 1, stations.asked)

	// the first run of the new day rolls over, the stations that say nothing included
	morning := time.Date(2026, 12, 6, 0, 0, 40, 0, time.UTC)
	f.clock.SetTime(morning)
	require.NoError(t, rollover.Run(ctx))
	assert.Equal(t, 2, stations.asked)
	assert.Equal(t, []string{
		line(morning, stationA, 1, morning, morning),
		line(morning, stationA, 2, morning, morning),
	}, f.rows(t, orgA, morning), "at the time of the rollover, not at midnight")
	assert.Equal(t, []string{line(morning, stationB, 1, morning, morning)}, f.rows(t, orgB, morning))
	assert.Len(t, f.rows(t, orgA, start), 2, "the day before is left as it was")

	f.clock.SetTime(morning.Add(time.Minute))
	require.NoError(t, rollover.Run(ctx))
	assert.Equal(t, 2, stations.asked)
}

func TestRolloverIsRepeatedUntilItWroteEveryStation(t *testing.T) {
	ctx := context.Background()
	down := errors.New("the database is down")

	t.Run("the stations cannot be listed", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		captureLogs(t)
		stations := &connected{err: down}
		rollover := &presence.Rollover{Tracker: f.tracker, Stations: stations, Clock: f.clock}

		err := rollover.Run(ctx)
		require.ErrorIs(t, err, down)
		assert.ErrorContains(t, err, "presence rollover")

		stations.err, stations.stationKeys = nil, []string{stationA}
		f.clock.SetTime(noon.Add(time.Minute))
		require.NoError(t, rollover.Run(ctx))
		assert.Equal(t, 2, stations.asked)
		assert.Len(t, f.rows(t, orgA, noon), 2)

		require.NoError(t, rollover.Run(ctx))
		assert.Equal(t, 2, stations.asked, "it is done for the day")
	})

	t.Run("the rows of a station cannot be written", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		captureLogs(t)
		stations := &connected{stationKeys: []string{stationA, stationB}}
		rollover := &presence.Rollover{Tracker: f.tracker, Stations: stations, Clock: f.clock}
		f.ledger.fail(stationB, down)

		err := rollover.Run(ctx)
		require.ErrorIs(t, err, down)
		assert.ErrorContains(t, err, "presence rollover")
		assert.Len(t, f.rows(t, orgA, noon), 2, "the other stations are written")

		// the next run writes the station that failed, and only that one
		f.ledger.fail(stationB, nil)
		again := noon.Add(time.Minute)
		f.clock.SetTime(again)
		require.NoError(t, rollover.Run(ctx))
		assert.Equal(t, 2, stations.asked)
		assert.Equal(t, 1, f.ledger.touched(stationA))
		assert.Equal(t, []string{line(noon, stationB, 1, again, again)}, f.rows(t, orgB, noon))

		require.NoError(t, rollover.Run(ctx))
		assert.Equal(t, 2, stations.asked, "it is done for the day")
	})
}

func TestRolloverWithoutALedger(t *testing.T) {
	ctx := context.Background()

	t.Run("a storage that does not list the connected stations", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		logs := captureLogs(t)
		stations := &connected{err: fmt.Errorf("ListConnectedStationKeys: %w", store.ErrNotImplemented)}
		rollover := &presence.Rollover{Tracker: f.tracker, Stations: stations, Clock: f.clock}

		require.NoError(t, rollover.Run(ctx))
		require.NoError(t, rollover.Run(ctx))
		assert.Equal(t, 1, stations.asked, "not asked again that day")
		f.clock.SetTime(noon.AddDate(0, 0, 1))
		require.NoError(t, rollover.Run(ctx))
		assert.Equal(t, 1, strings.Count(logs.String(), "does not list the connected charge stations"), logs.String())
	})

	t.Run("a tracker that is closed", func(t *testing.T) {
		f := newFixture(noon, presence.TrackerConfig{})
		f.close(t)
		stations := &connected{stationKeys: []string{stationA}}
		rollover := &presence.Rollover{Tracker: f.tracker, Stations: stations, Clock: f.clock}
		require.NoError(t, rollover.Run(ctx))
		assert.Zero(t, stations.asked)
		assert.Empty(t, f.rows(t, orgA, noon))
	})

	t.Run("no tracker", func(t *testing.T) {
		stations := &connected{stationKeys: []string{stationA}}
		rollover := &presence.Rollover{Stations: stations}
		require.NoError(t, rollover.Run(ctx))
		assert.Zero(t, stations.asked)
	})
}

func TestRolloverJob(t *testing.T) {
	f := newFixture(noon, presence.TrackerConfig{})
	captureLogs(t)
	rollover := &presence.Rollover{Tracker: f.tracker, Stations: &connected{stationKeys: []string{stationB}}, Clock: f.clock}

	job := rollover.Job()
	assert.Equal(t, "presence-rollover", job.Name)
	assert.Equal(t, time.Minute, job.Interval)
	require.NoError(t, jobs.Validate([]jobs.Job{job}))
	require.NoError(t, job.Run(context.Background()))
	assert.Len(t, f.rows(t, orgB, noon), 1)
}

func TestRolloverWithTheRealClock(t *testing.T) {
	clk := clockTest.NewFakeClock(time.Now())
	engine := inmemory.NewStore(clk)
	stations := newStations()
	stations.set(stationA, counted(orgA, stationA, 1))
	tracker := presence.NewTracker(engine, engine, stations, clk, presence.TrackerConfig{})
	rollover := &presence.Rollover{Tracker: tracker, Stations: &connected{stationKeys: []string{stationA}}}

	require.NoError(t, rollover.Run(context.Background()))
	rows, err := engine.ListConnectorPresence(context.Background(), orgA, clk.Now())
	require.NoError(t, err)
	assert.Len(t, rows, 1)
}

func TestRetentionRemovesTheDaysBeforeTheRetention(t *testing.T) {
	ctx := context.Background()
	clk := clockTest.NewFakeClock(noon)
	engine := inmemory.NewStore(clk)
	connectors := counted(orgA, stationA, 1).connectors
	for _, daysAgo := range []int{0, 1, 399, 400, 401, 500} {
		require.NoError(t, engine.TouchConnectorPresence(ctx, orgA, stationA, connectors, noon.AddDate(0, 0, -daysAgo)))
		require.NoError(t, engine.TouchConnectorPresence(ctx, orgB, stationB, connectors, noon.AddDate(0, 0, -daysAgo)))
	}
	kept := func(orgId string) []int {
		var days []int
		for _, daysAgo := range []int{0, 1, 399, 400, 401, 500} {
			rows, err := engine.ListConnectorPresence(ctx, orgId, noon.AddDate(0, 0, -daysAgo))
			require.NoError(t, err)
			if len(rows) > 0 {
				days = append(days, daysAgo)
			}
		}
		return days
	}
	captureLogs(t)

	retention := &presence.Retention{Store: engine, Clock: clk, RetentionDays: 400}
	require.NoError(t, retention.Run(ctx))
	assert.Equal(t, []int{0, 1, 399, 400}, kept(orgA), "today and the 400 days before it")
	assert.Equal(t, []int{0, 1, 399, 400}, kept(orgB), "of every org")

	// the same at any time of the day, and a second run removes nothing
	clk.SetTime(time.Date(2026, 12, 5, 23, 59, 59, 0, time.UTC))
	require.NoError(t, retention.Run(ctx))
	clk.SetTime(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	require.NoError(t, retention.Run(ctx))
	assert.Equal(t, []int{0, 1, 399, 400}, kept(orgA))

	// a day later the oldest day goes
	clk.SetTime(noon.AddDate(0, 0, 1))
	require.NoError(t, retention.Run(ctx))
	assert.Equal(t, []int{0, 1, 399}, kept(orgA))

	require.NoError(t, (&presence.Retention{Store: engine, Clock: clk, RetentionDays: 1}).Run(ctx))
	assert.Equal(t, []int{0}, kept(orgA), "the shortest retention keeps today and the day before")
}

func TestRetentionRefusesToRemoveEverything(t *testing.T) {
	ctx := context.Background()
	clk := clockTest.NewFakeClock(noon)
	engine := inmemory.NewStore(clk)
	require.NoError(t, engine.TouchConnectorPresence(ctx, orgA, stationA, counted(orgA, stationA, 1).connectors, noon))

	for _, days := range []int{0, -1} {
		err := (&presence.Retention{Store: engine, Clock: clk, RetentionDays: days}).Run(ctx)
		require.ErrorContains(t, err, "at least 1 day")
	}
	rows, err := engine.ListConnectorPresence(ctx, orgA, noon)
	require.NoError(t, err)
	assert.Len(t, rows, 1)
}

// pruneFails is a presence ledger that cannot be pruned.
type pruneFails struct {
	store.PresenceStore
	err error
}

func (p pruneFails) PruneConnectorPresence(context.Context, time.Time) (int64, error) {
	return 0, p.err
}

func TestRetentionReturnsTheErrorOfTheStore(t *testing.T) {
	down := errors.New("the database is down")
	err := (&presence.Retention{Store: pruneFails{err: down}, RetentionDays: 400}).Run(context.Background())
	require.ErrorIs(t, err, down)
	assert.ErrorContains(t, err, "presence prune")
}

func TestRetentionJob(t *testing.T) {
	engine := inmemory.NewStore(clockTest.NewFakeClock(noon))
	job := (&presence.Retention{Store: engine, RetentionDays: presence.DefaultRetentionDays}).Job()
	assert.Equal(t, "presence-prune", job.Name)
	assert.Equal(t, time.Hour, job.Interval)
	assert.Equal(t, 400, presence.DefaultRetentionDays)
	require.NoError(t, jobs.Validate([]jobs.Job{job}))
	require.NoError(t, job.Run(context.Background()), "with the real clock")
}
