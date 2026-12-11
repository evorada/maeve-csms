// SPDX-License-Identifier: Apache-2.0

// Package msglog keeps the OCPP message log: it records the frames between the charge
// stations and the manager (Recorder), creates the partitions of the days ahead and drops
// the data older than the retention (Maintenance).
package msglog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// DefaultRetentionDays is how many days of the message log are kept (besides today).
	DefaultRetentionDays = 90
	// DefaultPrecreateDays is how many days after today have their partition ahead of time.
	DefaultPrecreateDays = 3
	// JobName is the job that runs Maintain.
	JobName = "message-log-maintenance"
	// JobInterval is the pause between two runs of the job.
	JobInterval = time.Hour
)

// Maintain creates partitions for yesterday .. today+precreateDays and drops data older than retention.
//
// Today is the UTC day of clk. The partitions of yesterday, today and the precreateDays
// days after it are created when they are missing (yesterday, so that a frame seen just
// before midnight that is written just after it has its partition). Then everything from
// before the day retentionDays days before today is removed: that day and the later ones
// are kept. Both steps run when the first one fails; the errors of both are returned.
func Maintain(ctx context.Context, st store.MessageLogStore, clk clock.PassiveClock, retentionDays, precreateDays int) error {
	if retentionDays < 1 {
		return fmt.Errorf("message log maintenance: the retention must be at least 1 day, got %d", retentionDays)
	}
	if precreateDays < 0 {
		return fmt.Errorf("message log maintenance: the days created ahead must not be negative, got %d", precreateDays)
	}
	today := store.MessageLogDay(clk.Now())

	var errs []error
	if err := st.EnsureMessageLogPartitions(ctx, today.AddDate(0, 0, -1), precreateDays+2); err != nil {
		errs = append(errs, fmt.Errorf("message log maintenance: %w", err))
	}
	cutoff := today.AddDate(0, 0, -retentionDays)
	removed, err := st.PruneMessageLog(ctx, cutoff)
	if err != nil {
		errs = append(errs, fmt.Errorf("message log maintenance: %w", err))
	}
	if removed > 0 {
		slog.Info("pruned the message log", "removed", removed, "before", cutoff.Format(time.DateOnly))
	}
	return errors.Join(errs...)
}

// Maintenance runs Maintain with its settings, at startup and as a job.
type Maintenance struct {
	Store         store.MessageLogStore
	Clock         clock.PassiveClock
	RetentionDays int
	PrecreateDays int
}

// Run runs Maintain once.
func (m *Maintenance) Run(ctx context.Context) error {
	return Maintain(ctx, m.Store, m.Clock, m.RetentionDays, m.PrecreateDays)
}

// Job returns the job that runs Maintain every JobInterval.
func (m *Maintenance) Job() jobs.Job {
	return jobs.Job{Name: JobName, Interval: JobInterval, Run: m.Run}
}
