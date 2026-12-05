// SPDX-License-Identifier: Apache-2.0

package presence

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// RolloverJobName is the job that gives the connected charge stations their rows of
	// a new day.
	RolloverJobName = "presence-rollover"
	// RolloverJobInterval is the pause between two runs of the job: a run that finds the
	// day unchanged does nothing, so the rollover starts at most this long after
	// midnight UTC, and after the start of the instance that runs the job.
	RolloverJobInterval = time.Minute
	// DefaultRetentionDays is how many days of the presence ledger are kept besides
	// today: more than a year, so that the usage of a month can be checked against the
	// same month of the year before.
	DefaultRetentionDays = 400
	// PruneJobName is the job that removes the days older than the retention.
	PruneJobName = "presence-prune"
	// PruneJobInterval is the pause between two runs of the job. It is short for a job
	// that has something to do once a day: a job first runs one interval after its
	// instance started, and a daily one would not run at all where the instances are
	// replaced more often than that.
	PruneJobInterval = time.Hour
)

// ConnectedStations lists the charge stations that are marked connected
// (store.ConnectivityStore).
type ConnectedStations interface {
	ListConnectedStationKeys(ctx context.Context) ([]string, error)
}

// Rollover gives the charge stations that are connected their rows of a new UTC day: a
// station that stays connected over midnight and says nothing is then in the ledger of
// the new day all the same, without waiting for the next alive event of its gateway.
//
// The time of the rows is the time at which they are written, not midnight. The stations
// are the ones that are marked connected then: one whose gateway vanished shortly before
// stays marked until the sweep of the connectivity finds it stale.
type Rollover struct {
	Tracker  *Tracker
	Stations ConnectedStations
	// Clock is nil for the real clock.
	Clock clock.PassiveClock

	mu sync.Mutex
	// day is the UTC day of the last rollover that wrote every station; zero before the
	// first one of this instance.
	day time.Time
	// notImplemented logs, once, that the store does not list the connected stations.
	notImplemented sync.Once
}

// Run rolls over when the UTC day is new for this instance: on its first run, which
// covers an instance that was not running at midnight, and on the first run of each day
// after. On the other runs it does nothing. A rollover that could not list the stations,
// or could not write the rows of one of them, is an error and is tried again on the next
// run; the stations that it wrote are not written again then (the throttle of the
// tracker).
func (r *Rollover) Run(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	if r.Clock != nil {
		now = r.Clock.Now()
	}
	today := store.PresenceDay(now)
	if today.Equal(r.day) || !r.Tracker.Tracking() {
		return nil
	}

	stationKeys, err := r.Stations.ListConnectedStationKeys(ctx)
	if errors.Is(err, store.ErrNotImplemented) {
		r.notImplemented.Do(func() {
			slog.Warn("presence rollover: the storage engine does not list the connected charge stations, nothing is rolled over")
		})
		r.day = today
		return nil
	}
	if err != nil {
		return fmt.Errorf("presence rollover: list the connected charge stations: %w", err)
	}
	written, err := r.Tracker.RollOver(ctx, stationKeys)
	if err != nil {
		return fmt.Errorf("presence rollover: %w", err)
	}
	r.day = today
	slog.Info("presence rollover: the connected charge stations are in the ledger of the day",
		"day", today.Format(time.DateOnly), "connected", len(stationKeys), "written", written)
	return nil
}

// Job returns the job that runs Run every RolloverJobInterval.
func (r *Rollover) Job() jobs.Job {
	return jobs.Job{Name: RolloverJobName, Interval: RolloverJobInterval, Run: r.Run}
}

// Retention removes the days of the presence ledger that are older than RetentionDays
// days, of every org.
type Retention struct {
	Store store.PresenceStore
	// Clock is nil for the real clock.
	Clock         clock.PassiveClock
	RetentionDays int
}

// Run removes the rows whose day is more than RetentionDays days before today (UTC):
// today and the RetentionDays days before it are kept.
func (r *Retention) Run(ctx context.Context) error {
	if r.RetentionDays < 1 {
		return fmt.Errorf("presence prune: the retention must be at least 1 day, got %d", r.RetentionDays)
	}
	now := time.Now()
	if r.Clock != nil {
		now = r.Clock.Now()
	}
	before := store.PresenceDay(now).AddDate(0, 0, -r.RetentionDays)
	removed, err := r.Store.PruneConnectorPresence(ctx, before)
	if err != nil {
		return fmt.Errorf("presence prune: %w", err)
	}
	if removed > 0 {
		slog.Info("pruned the presence ledger", "removed", removed, "before", before.Format(time.DateOnly))
	}
	return nil
}

// Job returns the job that runs Run every PruneJobInterval.
func (r *Retention) Job() jobs.Job {
	return jobs.Job{Name: PruneJobName, Interval: PruneJobInterval, Run: r.Run}
}
