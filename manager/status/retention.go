// SPDX-License-Identifier: Apache-2.0

package status

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// DefaultRetentionDays is how many days of the status history are kept: more than a
	// year, so that a month can be compared with the same month of the year before.
	DefaultRetentionDays = 400
	// PruneJobName is the job that removes the entries older than the retention.
	PruneJobName = "status-history-prune"
	// PruneJobInterval is the pause between two runs of the job.
	PruneJobInterval = 24 * time.Hour
)

// Retention removes the entries of the status history that are older than RetentionDays
// days, of every org.
type Retention struct {
	Store store.StatusHistoryStore
	// Clock is nil for the real clock.
	Clock         clock.PassiveClock
	RetentionDays int
}

// Run removes the entries whose time is more than RetentionDays days before now.
func (r *Retention) Run(ctx context.Context) error {
	if r.RetentionDays < 1 {
		return fmt.Errorf("status history prune: the retention must be at least 1 day, got %d", r.RetentionDays)
	}
	now := time.Now()
	if r.Clock != nil {
		now = r.Clock.Now()
	}
	before := now.UTC().AddDate(0, 0, -r.RetentionDays)
	removed, err := r.Store.PruneStatusHistory(ctx, before)
	if err != nil {
		return fmt.Errorf("status history prune: %w", err)
	}
	if removed > 0 {
		slog.Info("pruned the status history", "removed", removed, "before", before.Format(time.RFC3339))
	}
	return nil
}

// Job returns the job that runs Run every PruneJobInterval.
func (r *Retention) Job() jobs.Job {
	return jobs.Job{Name: PruneJobName, Interval: PruneJobInterval, Run: r.Run}
}
