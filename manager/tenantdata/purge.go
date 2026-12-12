// SPDX-License-Identifier: Apache-2.0

package tenantdata

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The purge of a tenant deletes everything that the manager holds of it, and cannot be
// undone. It runs for a tenant that is cancelled and whose legal archive is complete,
// and for no other. This file is the only code that asks a store to delete the data of
// a tenant.

const (
	// PurgeActivityWindow is how long a session that has not ended keeps a purge away
	// after its last sign of life. A session that showed none for longer does not: it is
	// deleted without a CDR.
	PurgeActivityWindow = 24 * time.Hour
	// PurgeRefuseMargin is how much longer than the caches of the org of a charge station
	// a purge waits after it made the tenant purging, before it deletes anything: by then
	// every instance of the manager refuses the charge stations of the tenant, and what
	// they were working on has been written.
	PurgeRefuseMargin = 30 * time.Second
	// DefaultPurgeWait is that wait when Service.PurgeWait is not set: the default cache
	// TTL of the tenant resolver, then the time for which what records about the charge
	// stations (the message log, the status history) keeps the org of a station that it
	// read until then, and the margin.
	DefaultPurgeWait = tenancy.DefaultCacheTTL + msglog.DefaultOrgCacheTTL + PurgeRefuseMargin
	// purgeMaxPasses is how often a purge goes over the tables of a tenant before it
	// gives up because rows keep appearing.
	purgeMaxPasses = 5
	// purgeFilePage is how many files a purge reads at a time.
	purgeFilePage = 100
)

// The codes with which a purge is refused. They are the error of the answer to the
// request, and the error of a purge job that found the same when it started.
const (
	PurgeTenantNotCancelled = "tenant_not_cancelled"
	PurgeArchiveInProgress  = "archive_in_progress"
	PurgeExportInProgress   = "export_in_progress"
	PurgeArchiveRequired    = "archive_required"
	PurgeArchiveStale       = "archive_stale"
	PurgeCdrsPending        = "cdrs_pending"
	PurgeSessionsActive     = "sessions_active"
	PurgeForeignReferences  = "foreign_references"
)

// The fixed words of a purge job that failed for another reason than a refusal. None of
// them holds a value of the tenant.
const (
	errPurgeAbandoned   = "the purge was given up: it was started as often as a purge may be and never finished"
	errPurgeTenantGone  = "the org is not a tenant any more; nothing was deleted"
	errPurgeNoFileStore = "the tenant has files and the manager has no file store to delete their content from; the purge does not go on without it"
	errPurgeRowsLeft    = "rows of the tenant were still there after the purge went over its tables again and again; the tenant stays purging and a new request goes on"
	errPurgeCdrsLeft    = "the tenant has CDRs that came after its CDRs were deleted against the legal archive; they are not deleted, the tenant stays purging"
	errPurgeFailed      = "the data of the tenant could not be deleted; a new request goes on"
)

// PurgeRefusal says that a purge is refused, with its code. Nothing was deleted.
type PurgeRefusal struct {
	Code string
}

func (e *PurgeRefusal) Error() string { return "the purge is refused: " + e.Code }

func refusePurge(code string) error { return &PurgeRefusal{Code: code} }

func (s *Service) purgeWait() time.Duration {
	if s.PurgeWait > 0 {
		return s.PurgeWait
	}
	return DefaultPurgeWait
}

func (s *Service) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) invalidate(orgId string) {
	if s.Invalidate != nil {
		s.Invalidate(orgId)
	}
}

// activeJob returns the queued or running job of the kind of the org, or nil.
func (s *Service) activeJob(ctx context.Context, orgId string, kind store.TenantDataJobKind) (*store.TenantDataJob, error) {
	for _, status := range []store.TenantDataJobStatus{store.TenantDataJobQueued, store.TenantDataJobRunning} {
		job, err := s.Jobs.LatestTenantDataJob(ctx, orgId, kind, &status)
		if err == nil {
			return job, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	return nil, nil
}

// purgeArchive returns the legal archive that a purge of the org relies on: its archive
// job that succeeded last. It is refused when there is none (archive_required), and when
// that archive is not complete any more or is not retained any longer (archive_stale).
// Complete means that the org has exactly as many CDRs as the archive holds; the
// manager does not read the archive, and cannot.
func (s *Service) purgeArchive(ctx context.Context, orgId string, checks *store.TenantPurgeChecks, now time.Time) (*store.TenantDataJob, error) {
	succeeded := store.TenantDataJobSucceeded
	archive, err := s.Jobs.LatestTenantDataJob(ctx, orgId, store.TenantDataJobArchive, &succeeded)
	if errors.Is(err, store.ErrNotFound) {
		return nil, refusePurge(PurgeArchiveRequired)
	}
	if err != nil {
		return nil, err
	}
	request, ok := ArchiveOf(archive)
	cdrs, counted := archive.Counts[string(store.TenantArchiveCdrs)]
	if !ok || !counted || !request.RetainUntil.After(now) || cdrs != checks.Cdrs {
		return nil, refusePurge(PurgeArchiveStale)
	}
	return archive, nil
}

// purgeAllowed makes the checks of a purge of a tenant that is not purging yet, in this
// order, and returns the legal archive that the purge relies on. The first check that
// fails refuses the purge with its code:
//
//  1. tenant_not_cancelled: the tenant is not cancelled.
//  2. archive_in_progress: an archive of the org is queued or running.
//  3. export_in_progress: an export of the org is queued or running.
//  4. archive_required: no archive of the org has succeeded.
//  5. archive_stale: the archive that succeeded last does not hold exactly the CDRs that
//     the org has now, or the time until which it is retained is not in the future.
//  6. cdrs_pending: an ended session of the org has no CDR and will get one.
//  7. sessions_active: a session of the org has not ended and showed a sign of life in
//     the last PurgeActivityWindow.
//  8. foreign_references: a row of another org refers to a row of the org, so that the
//     purge would have to change or delete that row.
func (s *Service) purgeAllowed(ctx context.Context, tenant *store.Tenant, now time.Time) (*store.TenantDataJob, *store.TenantPurgeChecks, error) {
	if tenant.Status != store.TenantStatusCancelled {
		return nil, nil, refusePurge(PurgeTenantNotCancelled)
	}
	for _, other := range []struct {
		kind store.TenantDataJobKind
		code string
	}{{store.TenantDataJobArchive, PurgeArchiveInProgress}, {store.TenantDataJobExport, PurgeExportInProgress}} {
		active, err := s.activeJob(ctx, tenant.OrgId, other.kind)
		if err != nil {
			return nil, nil, err
		}
		if active != nil {
			return nil, nil, refusePurge(other.code)
		}
	}
	checks, err := s.Data.TenantPurgeChecks(ctx, tenant.OrgId, now.Add(-PurgeActivityWindow))
	if err != nil {
		return nil, nil, err
	}
	archive, err := s.purgeArchive(ctx, tenant.OrgId, checks, now)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case checks.CdrsPending > 0:
		return nil, nil, refusePurge(PurgeCdrsPending)
	case checks.SessionsActive > 0:
		return nil, nil, refusePurge(PurgeSessionsActive)
	case checks.ForeignReferences > 0:
		return nil, nil, refusePurge(PurgeForeignReferences)
	}
	return archive, checks, nil
}

// RequestPurge asks for the purge of a tenant and returns its job, which a later run of
// the job runs. requestedBy is the subject of who asks. done is true when the tenant is
// purged already: the job is the purge job that succeeded then.
//
// An org that is not a tenant is ErrTenantNotFound. While a purge of the org is queued or
// running, a request gets that job, whatever else holds. A tenant that is not purging
// yet is checked as purgeAllowed says, and a check that fails is a *PurgeRefusal with
// its code: nothing is queued and nothing is changed. A tenant that is purging and has
// no such job (its purge failed) gets a new job without those checks: the tenant cannot
// go back to being served, and the job itself looks again at everything that matters
// before it deletes what it has not deleted yet.
//
// The request changes nothing but the job: the tenant keeps its status, and its charge
// stations keep charging, until the job has started and made the tenant purging.
func (s *Service) RequestPurge(ctx context.Context, orgId, requestedBy string) (job *store.TenantDataJob, done bool, err error) {
	id, tenant, err := s.lookupTenant(ctx, orgId)
	if err != nil {
		return nil, false, err
	}
	if tenant.Status == store.TenantStatusPurged {
		succeeded := store.TenantDataJobSucceeded
		job, err := s.Jobs.LatestTenantDataJob(ctx, id, store.TenantDataJobPurge, &succeeded)
		if err != nil {
			return nil, false, fmt.Errorf("request purge: the purge job of the purged tenant %s: %w", id, err)
		}
		return job, true, nil
	}
	active, err := s.activeJob(ctx, id, store.TenantDataJobPurge)
	if err != nil {
		return nil, false, fmt.Errorf("request purge: %w", err)
	}
	if active != nil {
		return active, false, nil
	}
	switch tenant.Status {
	case store.TenantStatusPurging:
		// no checks: see above
	default:
		if _, _, err := s.purgeAllowed(ctx, tenant, s.Clock.Now()); err != nil {
			var refused *PurgeRefusal
			if errors.As(err, &refused) {
				return nil, false, err
			}
			return nil, false, fmt.Errorf("request purge: %w", err)
		}
	}
	job, _, err = s.Jobs.CreateTenantDataJob(ctx, &store.TenantDataJob{
		OrgId:       id,
		Kind:        store.TenantDataJobPurge,
		RequestedBy: requestedBy,
		CreatedAt:   s.Clock.Now(),
	})
	if err != nil {
		return nil, false, fmt.Errorf("request purge: %w", err)
	}
	return job, false, nil
}

// purgeCountName returns the name under which the rows that were deleted from a table
// are counted in the job: the dataset of the table when it has one, else the table.
func purgeCountName(table string) string {
	for i := range store.TenantDatasets {
		if store.TenantDatasets[i].Table == table {
			return string(store.TenantDatasets[i].Name)
		}
	}
	return table
}

// The names of what a purge counts besides the rows of the tables.
const (
	// PurgeCountLegacySessions counts the sessions without an org of their own that
	// were deleted with the CDRs that named them.
	PurgeCountLegacySessions = "legacy_sessions"
	// PurgeCountFileObjects counts the files whose content was deleted from the file
	// store.
	PurgeCountFileObjects = "file_objects"
)

// runPurge runs a claimed purge job and ends it. It sends heartbeats while it works and
// stops when the job is not its job any more. service is the file service, nil when the
// manager has no file store. The purge has no handle to the legal archive: it cannot
// touch it.
func (s *Service) runPurge(ctx context.Context, service *files.Service, job *store.TenantDataJob) error {
	runCtx, done := s.working(ctx, job)
	counts := map[string]int64{}
	purgeErr := s.purge(runCtx, service, job, counts)
	lost := done()

	switch {
	case lost:
		slog.Warn("tenant purge: the job was claimed again while it ran", "job", job.Id, "org", job.OrgId)
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("tenant purge %s: %w", job.Id, ctx.Err())
	}

	var (
		refused *PurgeRefusal
		stopped *refusal
	)
	reason := ""
	switch {
	case purgeErr == nil:
	case errors.As(purgeErr, &refused):
		reason = refused.Code
	case errors.As(purgeErr, &stopped):
		reason = stopped.reason
	default:
		// the store or the file store failed: the job stays running without a runner
		// and a later run starts it again, as often as a job may be started
		slog.Error("tenant purge: the run failed and is started again later", "job", job.Id, "org", job.OrgId, "attempt", job.Attempts, "err", purgeErr)
		return fmt.Errorf("tenant purge %s: %w", job.Id, purgeErr)
	}

	now := store.TenantDataTimestamp(s.Clock.Now())
	finished := *job
	finished.CompletedAt = &now
	var event events.Event
	if reason != "" {
		slog.Error("tenant purge failed", "job", job.Id, "org", job.OrgId, "attempt", job.Attempts, "err", reason, "counts", counts)
		finished.Status = store.TenantDataJobFailed
		finished.Error = &reason
		finished.Counts = counts
		event = failedEvent(job, reason)
	} else {
		finished.Status = store.TenantDataJobSucceeded
		finished.Counts = counts
		event = events.Event{
			Type:         events.TypeTenantPurged,
			OrgId:        job.OrgId,
			ResourceType: events.ResourceTenantDataJob,
			ResourceId:   job.Id,
			Actor:        job.RequestedBy,
			Data:         events.TenantPurgedData{JobId: job.Id, OrgId: job.OrgId, Counts: counts},
		}
	}
	err := s.finish(ctx, &finished, event)
	if errors.Is(err, store.ErrInvalidState) || errors.Is(err, store.ErrNotFound) {
		slog.Warn("tenant purge: the job was claimed again before it could be ended", "job", job.Id, "org", job.OrgId)
		return nil
	}
	if err != nil {
		return fmt.Errorf("tenant purge %s: %w", job.Id, err)
	}
	if reason == "" {
		slog.Info("tenant purged", "job", job.Id, "org", job.OrgId, "counts", counts)
	}
	return nil
}

// purge is the work of a purge job. Every step can be done again: a job that is started
// again, and a new job after one that failed, begin at the top and find done what is
// done. An error that is a *PurgeRefusal or a *refusal ends the job failed; any other
// error leaves it to be started again.
func (s *Service) purge(ctx context.Context, service *files.Service, job *store.TenantDataJob, counts map[string]int64) error {
	org := job.OrgId
	tenant, err := s.Tenants.GetTenant(ctx, org)
	if err != nil {
		return err
	}
	if tenant == nil {
		return &refusal{reason: errPurgeTenantGone}
	}
	if tenant.Status == store.TenantStatusPurged {
		// an earlier run got as far as the last step and could not end the job: what it
		// deleted from the tables is not known any more, the CDRs are
		return s.purgeProgressCounts(ctx, org, counts)
	}

	// begun is whether this run made the tenant purging: it then waits the whole time of
	// step 3, whatever the clock of the database said when it wrote the status
	begun := false
	if tenant.Status != store.TenantStatusPurging {
		// step 1: everything that the request looked at, once more: the tenant can have
		// been made active again, and its data can have changed
		_, checks, err := s.purgeAllowed(ctx, tenant, s.Clock.Now())
		if err != nil {
			return err
		}
		if checks.Files > 0 && service == nil {
			return &refusal{reason: errPurgeNoFileStore}
		}
		// step 2: the store looks at the status and writes it in one step, so a tenant
		// that was resumed between the check and here is not purged
		err = s.Tenants.BeginTenantPurge(ctx, org)
		if errors.Is(err, store.ErrInvalidState) || errors.Is(err, store.ErrNotFound) {
			return refusePurge(PurgeTenantNotCancelled)
		}
		if err != nil {
			return err
		}
		s.invalidate(org)
		begun = true
		slog.Info("tenant purge started: the tenant is purging", "job", job.Id, "org", org)
		if tenant, err = s.Tenants.GetTenant(ctx, org); err != nil {
			return err
		}
		if tenant == nil || tenant.Status != store.TenantStatusPurging {
			return &refusal{reason: errPurgeTenantGone}
		}
	}
	s.invalidate(org)

	_, cdrsDeleted, err := s.Data.TenantPurgeProgress(ctx, org)
	if err != nil {
		return err
	}
	if !cdrsDeleted {
		if err := s.purgeCdrs(ctx, job, tenant, begun); err != nil {
			return err
		}
	}

	if err := s.purgeProgressCounts(ctx, org, counts); err != nil {
		return err
	}

	// steps 4 to 6: the files and the rows, until a whole pass finds nothing to delete
	clean := false
	for pass := 1; pass <= purgeMaxPasses && !clean; pass++ {
		deleted, err := s.purgeFiles(ctx, service, org, counts)
		if err != nil {
			return err
		}
		for _, table := range store.TenantPurgeTables() {
			name := purgeCountName(table.Table)
			for {
				n, err := s.Data.PurgeTenantTable(ctx, org, table.Table, store.TenantPurgeBatchSize)
				if err != nil {
					return fmt.Errorf("purge the table %s: %w", table.Table, err)
				}
				if n > 0 {
					counts[name] += n
					deleted += n
				}
				if n < store.TenantPurgeBatchSize {
					break
				}
				if err := ctx.Err(); err != nil {
					return err
				}
			}
		}
		if deleted > 0 {
			// something was there: look once more
			continue
		}
		left, err := s.Data.CountTenantRows(ctx, org)
		if err != nil {
			return err
		}
		if left[string(store.TenantArchiveCdrs)] > 0 {
			// CDRs that are not in the legal archive are never deleted
			return &refusal{reason: errPurgeCdrsLeft}
		}
		for _, rows := range left {
			if rows > 0 {
				// rows that the purge may not delete: nothing more to try
				return &refusal{reason: errPurgeRowsLeft}
			}
		}
		clean = true
	}
	if !clean {
		return &refusal{reason: errPurgeRowsLeft}
	}

	// step 7: what is left of the tenant
	if err := s.Tenants.FinishTenantPurge(ctx, org); err != nil {
		return err
	}
	s.invalidate(org)
	return nil
}

// purgeProgressCounts adds to the counts what an earlier run or an earlier job deleted
// against the legal archive: it is part of what this purge deleted.
func (s *Service) purgeProgressCounts(ctx context.Context, orgId string, counts map[string]int64) error {
	progress, recorded, err := s.Data.TenantPurgeProgress(ctx, orgId)
	if err != nil {
		return err
	}
	if recorded {
		counts[string(store.TenantArchiveCdrs)] = progress.Cdrs
		if progress.LegacySessions > 0 {
			counts[PurgeCountLegacySessions] = progress.LegacySessions
		}
	}
	return nil
}

// purgeCdrs is step 3 of a purge: it waits until every instance of the manager refuses
// the tenant, looks once more at what must hold, and deletes the CDRs of the tenant in
// the one transaction that compares them with the legal archive. Until that transaction
// is committed nothing of the tenant is deleted and the purge can go back: when a check
// fails, the tenant is made cancelled again and the purge is refused.
//
// begun says that the run made the tenant purging a moment ago: it waits the whole
// purgeWait. A run that finds the tenant purging already waits what is left of it after
// tenant.UpdatedAt, when the status was written.
func (s *Service) purgeCdrs(ctx context.Context, job *store.TenantDataJob, tenant *store.Tenant, begun bool) error {
	org := job.OrgId
	// every instance has seen the status when the cache of its resolver has run out, and
	// has written what it was working on a little later
	wait := s.purgeWait()
	if !begun {
		wait = min(wait, tenant.UpdatedAt.Add(s.purgeWait()).Sub(s.Clock.Now()))
	}
	if wait > 0 {
		if err := s.sleep(ctx, wait); err != nil {
			return err
		}
	}

	back := func(code string) error {
		err := s.Tenants.RevertTenantPurge(ctx, org)
		s.invalidate(org)
		if err != nil {
			return fmt.Errorf("take the purge back (%s): %w", code, err)
		}
		slog.Warn("tenant purge taken back before anything was deleted: the tenant is cancelled again",
			"job", job.Id, "org", org, "err", code)
		return refusePurge(code)
	}

	now := s.Clock.Now()
	checks, err := s.Data.TenantPurgeChecks(ctx, org, now.Add(-PurgeActivityWindow))
	if err != nil {
		return err
	}
	archive, err := s.purgeArchive(ctx, org, checks, now)
	var refused *PurgeRefusal
	switch {
	case errors.As(err, &refused):
		return back(refused.Code)
	case err != nil:
		return err
	case checks.CdrsPending > 0:
		return back(PurgeCdrsPending)
	}

	// the point of no return: the first delete, and the exact comparison
	deleted, err := s.Data.DeleteTenantCdrs(ctx, job, archive.Id, archive.Counts[string(store.TenantArchiveCdrs)], now)
	if errors.Is(err, store.ErrTenantCdrsDiffer) {
		return back(PurgeArchiveStale)
	}
	if err != nil {
		return err
	}
	slog.Info("tenant purge: the CDRs are deleted against the legal archive", "job", job.Id, "org", org,
		"archive_job", archive.Id, "cdrs", deleted)
	return nil
}

// purgeFiles is step 4 of a purge: it deletes the content of every file of the org that
// still has one, of every kind, through the file service, which marks the record
// deleted. The records go with the rows, and only the records of files whose content is
// deleted do. It returns how many files it deleted. Without a file service nothing can be
// deleted: a tenant that has files with content then is refused with fixed words.
func (s *Service) purgeFiles(ctx context.Context, service *files.Service, orgId string, counts map[string]int64) (int64, error) {
	if service == nil {
		checks, err := s.Data.TenantPurgeChecks(ctx, orgId, s.Clock.Now().Add(-PurgeActivityWindow))
		if err != nil {
			return 0, err
		}
		if checks.Files > 0 {
			return 0, &refusal{reason: errPurgeNoFileStore}
		}
		return 0, nil
	}
	var deleted int64
	seen := map[string]bool{}
	for _, status := range []store.FileStatus{store.FileStatusPending, store.FileStatusAvailable, store.FileStatusFailed} {
		for {
			page, _, err := service.Store.ListFiles(ctx, store.FileFilter{
				OrgIds: []string{orgId},
				Status: &status,
				Page:   store.PageRequest{Limit: purgeFilePage},
			})
			if err != nil {
				return deleted, fmt.Errorf("list the files of the tenant: %w", err)
			}
			if len(page) == 0 {
				break
			}
			for _, file := range page {
				switch {
				case file.OrgId != orgId:
					return deleted, fmt.Errorf("the list of the files of org %s holds a file of another org", orgId)
				case seen[file.Id]:
					return deleted, fmt.Errorf("a file of org %s is still listed after it was deleted", orgId)
				}
				seen[file.Id] = true
				if err := service.Delete(ctx, file.Id); err != nil && !errors.Is(err, store.ErrNotFound) {
					return deleted, fmt.Errorf("delete a file of the tenant: %w", err)
				}
				deleted++
				counts[PurgeCountFileObjects]++
			}
			if err := ctx.Err(); err != nil {
				return deleted, err
			}
		}
	}
	return deleted, nil
}
