// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// RetentionJobName is the job that deletes the files whose time is over.
	RetentionJobName = "files-retention"
	// RetentionJobInterval is the pause between two runs of the job.
	RetentionJobInterval = time.Hour
	// CredentialRetention is how long a file credential is kept after it expired, so that
	// a transfer can still be traced to its command, before the job deletes it.
	CredentialRetention = 7 * 24 * time.Hour

	// retentionBatchSize is how many expired files one query of the job fetches, and
	// credentialBatchSize how many credentials one statement deletes.
	retentionBatchSize  = 500
	credentialBatchSize = 1000
	// maxRetentionBatches bounds one run of the job: what is left is done by the next run.
	maxRetentionBatches = 100
	// maxRetentionErrors is how many failures one run reports one by one.
	maxRetentionErrors = 10
)

// Job returns the job that runs EnforceRetention every RetentionJobInterval.
func (s *Service) Job() jobs.Job {
	return jobs.Job{Name: RetentionJobName, Interval: RetentionJobInterval, Run: s.EnforceRetention}
}

// EnforceRetention deletes the content of the files whose time is over and marks their
// records deleted: the uploads of the charge stations that are older than the retention of
// their kind, and the files that waited for their upload longer than a pending file may.
// A file without an expiry (firmware, with the default retention of 0) is never touched.
// Then it deletes the file credentials that expired more than CredentialRetention ago.
//
// It treats the files of every tenant the same, whatever the status of the tenant. A file
// that cannot be deleted does not stop the others: the run goes on, reports the failures
// in its error, and the next run tries those files again.
func (s *Service) EnforceRetention(ctx context.Context) error {
	now := s.now()
	var (
		failures []error
		failed   = map[string]struct{}{}
		deleted  int
	)
	fail := func(id string, err error) {
		failed[id] = struct{}{}
		if len(failures) < maxRetentionErrors {
			failures = append(failures, err)
		}
	}

	for batch := 0; batch < maxRetentionBatches; batch++ {
		expired, err := s.Store.ListExpiredFiles(ctx, now, retentionBatchSize)
		if err != nil {
			return fmt.Errorf("files retention: %w", err)
		}
		progress := 0
		for _, f := range expired {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("files retention: %w", err)
			}
			// a file that could not be deleted comes back with every query of this run
			if _, again := failed[f.Id]; again {
				continue
			}
			removed, err := s.expire(ctx, f, now)
			if err != nil {
				fail(f.Id, err)
				continue
			}
			progress++
			if removed {
				deleted++
			}
		}
		if len(expired) < retentionBatchSize || progress == 0 {
			break
		}
	}

	if len(failed) > len(failures) {
		failures = append(failures, fmt.Errorf("and %d more files", len(failed)-len(failures)))
	}

	credentials := 0
	for batch := 0; batch < maxRetentionBatches; batch++ {
		n, err := s.Store.DeleteExpiredFileCredentials(ctx, now.Add(-CredentialRetention), credentialBatchSize)
		if err != nil {
			failures = append(failures, fmt.Errorf("deleting the expired file credentials: %w", err))
			break
		}
		credentials += n
		if n < credentialBatchSize {
			break
		}
	}

	if deleted > 0 || credentials > 0 {
		slog.Info("files retention", "deletedFiles", deleted, "deletedCredentials", credentials)
	}
	if len(failures) > 0 {
		return fmt.Errorf("files retention: %w", errors.Join(failures...))
	}
	return nil
}

// expire deletes one file whose time is over. It reports false when the file was left
// alone: an upload made it available just now, so that its time starts again, or it was
// deleted meanwhile.
func (s *Service) expire(ctx context.Context, f *store.FileRecord, now time.Time) (bool, error) {
	if f.Status == store.FileStatusPending {
		// the upload did not come in time. Failing the file first makes an upload that
		// is on its way lose: it finds the file failed and deletes what it stored.
		abandoned := *f
		abandoned.Status = store.FileStatusFailed
		err := s.Store.UpdateFile(ctx, &abandoned)
		switch {
		case err == nil:
			f = &abandoned
		case errors.Is(err, store.ErrInvalidState):
			current, getErr := s.Store.GetFile(ctx, f.Id)
			if getErr != nil {
				return false, fmt.Errorf("file %s: %w", f.Id, getErr)
			}
			if current.Status == store.FileStatusDeleted ||
				(current.Status == store.FileStatusAvailable && (current.ExpiresAt == nil || current.ExpiresAt.After(now))) {
				return false, nil
			}
			f = current
		default:
			return false, fmt.Errorf("file %s: %w", f.Id, err)
		}
	}
	if err := s.deleteFile(ctx, f); err != nil {
		return false, err
	}
	return true, nil
}
