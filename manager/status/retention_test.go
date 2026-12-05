// SPDX-License-Identifier: Apache-2.0

package status_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

func TestRetentionRemovesTheEntriesOlderThanItsDays(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC)
	engine := inmemory.NewStore(clock.RealClock{})
	for _, daysAgo := range []int{500, 401, 400, 399, 1} {
		// an entry at the time of day of the job and one a second earlier
		for _, offset := range []time.Duration{0, -time.Second} {
			require.NoError(t, engine.AppendStatusHistory(ctx, &store.StatusHistoryEntry{
				OrgId: orgA, StationKey: stationKey, ConnectorId: 1, Kind: store.StatusHistoryKindConnector,
				Status: "Available", EffectiveAt: now.AddDate(0, 0, -daysAgo).Add(offset),
			}))
		}
	}
	// of another org and another kind
	require.NoError(t, engine.AppendStatusHistory(ctx, &store.StatusHistoryEntry{
		OrgId: orgB, StationKey: "bbbb.CP001", Kind: store.StatusHistoryKindConnectivity,
		Status: store.ConnectivityConnected, EffectiveAt: now.AddDate(-2, 0, 0),
	}))
	retention := &status.Retention{Store: engine, Clock: clockTest.NewFakePassiveClock(now), RetentionDays: 400}

	require.NoError(t, retention.Run(ctx))

	page, err := engine.ListStatusHistory(ctx, store.StatusHistoryQuery{
		OrgId: orgA, StationKey: stationKey, From: now.AddDate(-5, 0, 0), To: now, Limit: 100,
	})
	require.NoError(t, err)
	kept := []time.Duration{}
	for _, e := range page.Entries {
		kept = append(kept, now.Sub(e.EffectiveAt))
	}
	const days = 24 * time.Hour
	assert.Equal(t, []time.Duration{1 * days, 1*days + time.Second, 399 * days, 399*days + time.Second, 400 * days}, kept,
		"what is exactly as old as the retention is kept")
	ofB, err := engine.LastStatusBefore(ctx, orgB, "bbbb.CP001", store.StatusHistoryKindConnectivity, 0, 0, now)
	require.NoError(t, err)
	assert.Nil(t, ofB, "the entries of every org are pruned")

	// a second run finds nothing
	require.NoError(t, retention.Run(ctx))
}

// pruneRecorder records the time that a prune is asked for.
type pruneRecorder struct {
	store.StatusHistoryStore
	before []time.Time
	err    error
}

func (p *pruneRecorder) PruneStatusHistory(_ context.Context, before time.Time) (int64, error) {
	p.before = append(p.before, before)
	return 3, p.err
}

func TestRetentionPrunesBeforeNowMinusItsDays(t *testing.T) {
	now := time.Date(2026, 12, 1, 3, 30, 0, 0, time.FixedZone("CET", 3600))
	recorder := &pruneRecorder{}
	retention := &status.Retention{Store: recorder, Clock: clockTest.NewFakePassiveClock(now), RetentionDays: 30}

	require.NoError(t, retention.Run(context.Background()))
	require.Len(t, recorder.before, 1)
	assert.Equal(t, time.Date(2026, 11, 1, 2, 30, 0, 0, time.UTC), recorder.before[0])

	// without a clock: the real one
	retention.Clock = nil
	require.NoError(t, retention.Run(context.Background()))
	require.Len(t, recorder.before, 2)
	assert.WithinDuration(t, time.Now().AddDate(0, 0, -30), recorder.before[1], time.Minute)
}

func TestRetentionReturnsTheErrorOfTheStore(t *testing.T) {
	errPrune := errors.New("prune failed")
	retention := &status.Retention{Store: &pruneRecorder{err: errPrune}, RetentionDays: 400}
	assert.ErrorIs(t, retention.Run(context.Background()), errPrune)
}

// A retention of no days would remove the whole history.
func TestRetentionRefusesLessThanADay(t *testing.T) {
	for _, days := range []int{0, -1} {
		recorder := &pruneRecorder{}
		retention := &status.Retention{Store: recorder, RetentionDays: days}
		assert.ErrorContains(t, retention.Run(context.Background()), "at least 1 day")
		assert.Empty(t, recorder.before)
	}
}

func TestRetentionJob(t *testing.T) {
	recorder := &pruneRecorder{}
	job := (&status.Retention{Store: recorder, RetentionDays: status.DefaultRetentionDays}).Job()

	assert.Equal(t, "status-history-prune", job.Name)
	assert.Equal(t, 24*time.Hour, job.Interval)
	require.NoError(t, jobs.Validate([]jobs.Job{job}))
	require.NoError(t, job.Run(context.Background()))
	assert.Len(t, recorder.before, 1)
	assert.Equal(t, 400, status.DefaultRetentionDays)
}
