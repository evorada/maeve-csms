// SPDX-License-Identifier: Apache-2.0

package tenantdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/jobs"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	// JobName is the name of the job that runs the jobs on the data of the tenants, and
	// JobInterval the pause between two of its runs.
	JobName     = "tenant-data-jobs"
	JobInterval = 30 * time.Second

	// DefaultHeartbeatInterval is how often a runner says that it still works on a job,
	// DefaultStaleAfter how old the last heartbeat of a running job is when its runner is
	// taken for gone and the job is claimed again, and DefaultMaxAttempts how often a job
	// is claimed before it ends failed.
	DefaultHeartbeatInterval = 30 * time.Second
	DefaultStaleAfter        = 5 * time.Minute
	DefaultMaxAttempts       = 3

	// DefaultExportURLTTL is how long the URL to an export works unless the configuration
	// says otherwise.
	DefaultExportURLTTL = 24 * time.Hour

	// ExportContentType is the content type of an export.
	ExportContentType = "application/zip"
)

var (
	// ErrTenantNotFound is returned for an org that is not a tenant.
	ErrTenantNotFound = errors.New("tenant not found")
	// ErrNotConfigured is returned when the manager has no file store: an export has
	// nowhere to go.
	ErrNotConfigured = errors.New("the export of tenant data is not configured: the file store is off")
	// ErrForbidden is returned when an unmasked export, or the URL to the file of one, is
	// asked for by a principal that may not see the identifiers of tokens.
	ErrForbidden = errors.New("an unmasked export needs the permission " + tenancy.PermMessageLogReadSensitive)
	// ErrExportInProgress is returned when an export is asked for while another one of
	// the org, with the other choice of masking, is queued or running.
	ErrExportInProgress = errors.New("an export of the tenant with another choice of masking is in progress")
	// ErrNoDownload is returned when a job has no file to download: it is not a succeeded
	// export, or its file is deleted.
	ErrNoDownload = errors.New("the job has no file to download")
)

// Config is the configuration of the service.
type Config struct {
	// ExportURLTTL is how long the URL to an export works; DefaultExportURLTTL when 0. It
	// is files.MaxURLLifetime at most.
	ExportURLTTL time.Duration
	// ArchivePrefix is what the key of every object of a legal archive starts with: empty,
	// or path segments that end with "/" (files.ValidKeyPrefix).
	ArchivePrefix string
	// ArchiveRetention is how long a legal archive is retained when the request names no
	// date; DefaultArchiveRetention when 0. It is MaxArchiveDefaultRetention at most.
	ArchiveRetention time.Duration
}

// Validate checks the configuration.
func (c Config) Validate() error {
	switch {
	case c.ExportURLTTL < 0 || c.ExportURLTTL > files.MaxURLLifetime:
		return fmt.Errorf("tenantdata: the lifetime of the URL to an export must not be below 0 and is %s at most", files.MaxURLLifetime)
	case !files.ValidKeyPrefix(c.ArchivePrefix):
		return errors.New("tenantdata: the prefix of the legal archive must be empty or path segments that end with \"/\"")
	case c.ArchiveRetention < 0 || c.ArchiveRetention > MaxArchiveDefaultRetention:
		return fmt.Errorf("tenantdata: the retention of a legal archive must not be below 0 and is %s at most", MaxArchiveDefaultRetention)
	}
	return nil
}

// Service asks for and runs the jobs on the data of the tenants: the export, the legal
// archive and the purge. Make it with NewService.
type Service struct {
	Jobs    store.TenantDataJobStore
	Data    store.TenantDataStore
	Tenants store.TenantStore
	// Tx makes the end of a job and its event one change.
	Tx store.Transactor
	// Files hands out the file service; nil when the manager has no file store. The
	// service is asked for each time it is needed, because it can come after the manager
	// has started.
	Files *files.Provider
	// Archive hands out the object store of the legal archive; nil when the manager has no
	// legal archive. Like the file service it can come after the manager has started. The
	// store can check its bucket and write a retained object, and nothing else.
	Archive *files.ArchiveProvider
	Events  events.Emitter
	Clock   clock.PassiveClock
	Config  Config

	// Version is the version of the manager in the manifest of an export and of a legal
	// archive; when empty, the version of the build, or "dev".
	Version string
	// HeartbeatInterval, StaleAfter and MaxAttempts are the defaults when 0.
	HeartbeatInterval time.Duration
	StaleAfter        time.Duration
	MaxAttempts       int

	// Invalidate makes this instance of the manager forget what it remembers of a tenant,
	// so that it sees at once that the tenant is purging; nil when nothing remembers. The
	// other instances see it when the cache of their tenant resolver has run out.
	Invalidate func(orgId string)
	// PurgeWait is how long a purge waits after it made the tenant purging before it
	// deletes anything: longer than the caches of the org of a charge station of every
	// instance (the TTL of the tenant resolver, then that of the org cache of what
	// records about the stations, and PurgeRefuseMargin). DefaultPurgeWait when 0.
	PurgeWait time.Duration
	// Sleep waits for d or until ctx ends; nil waits on the clock of the machine.
	Sleep func(ctx context.Context, d time.Duration) error
}

// NewService returns the service. files is nil when the manager has no file store:
// exports are refused then (ErrNotConfigured), and no export job is run. The legal
// archive is off until Service.Archive is set.
func NewService(engine store.Engine, provider *files.Provider, emitter events.Emitter, clk clock.PassiveClock, cfg Config) (*Service, error) {
	switch {
	case engine == nil:
		return nil, errors.New("tenantdata: no store")
	case emitter == nil:
		return nil, errors.New("tenantdata: no event emitter")
	case clk == nil:
		return nil, errors.New("tenantdata: no clock")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Service{Jobs: engine, Data: engine, Tenants: engine, Tx: engine, Files: provider, Events: emitter, Clock: clk, Config: cfg}, nil
}

func (s *Service) heartbeatInterval() time.Duration {
	if s.HeartbeatInterval > 0 {
		return s.HeartbeatInterval
	}
	return DefaultHeartbeatInterval
}

func (s *Service) staleAfter() time.Duration {
	if s.StaleAfter > 0 {
		return s.StaleAfter
	}
	return DefaultStaleAfter
}

func (s *Service) maxAttempts() int {
	if s.MaxAttempts > 0 {
		return s.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (s *Service) exportURLTTL() time.Duration {
	if s.Config.ExportURLTTL > 0 {
		return s.Config.ExportURLTTL
	}
	return DefaultExportURLTTL
}

func (s *Service) version() string {
	if s.Version != "" {
		return s.Version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// exportParams are the parameters of an export job.
type exportParams struct {
	Unmasked bool `json:"unmasked"`
}

// Masked reports whether the identifiers of tokens are masked in the export of the job.
// A job whose parameters cannot be read is masked.
func Masked(job *store.TenantDataJob) bool {
	var params exportParams
	if job == nil || json.Unmarshal(job.Params, &params) != nil {
		return true
	}
	return !params.Unmasked
}

// tenant returns the canonical id of the org when it is a tenant, whatever its status.
func (s *Service) tenant(ctx context.Context, orgId string) (string, error) {
	id, _, err := s.lookupTenant(ctx, orgId)
	return id, err
}

// servedTenant returns the canonical id of the org and the tenant that it is, for what
// is done for a tenant that still has its data. A tenant that is purging or purged is no
// such tenant: ErrTenantNotFound, as for an org that is not a tenant.
func (s *Service) servedTenant(ctx context.Context, orgId string) (string, *store.Tenant, error) {
	id, tenant, err := s.lookupTenant(ctx, orgId)
	if err != nil {
		return "", nil, err
	}
	if tenant.Status.Purged() {
		return "", nil, fmt.Errorf("%w: %s is %s", ErrTenantNotFound, id, tenant.Status)
	}
	return id, tenant, nil
}

// lookupTenant returns the canonical id of the org and the tenant that it is.
func (s *Service) lookupTenant(ctx context.Context, orgId string) (string, *store.Tenant, error) {
	id, err := uuid.Parse(orgId)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %q is not an org id", ErrTenantNotFound, orgId)
	}
	tenant, err := s.Tenants.GetTenant(ctx, id.String())
	if err != nil {
		return "", nil, fmt.Errorf("tenant %s: %w", id, err)
	}
	if tenant == nil {
		return "", nil, fmt.Errorf("%w: %s", ErrTenantNotFound, id)
	}
	return id.String(), tenant, nil
}

// RequestExport asks for an export of the data of the org and returns its job, which a
// later run of the job writes. requestedBy is the subject of who asks.
//
// The tenant may have any status but purging and purged, which are ErrTenantNotFound: its
// data is being deleted or is gone. While an export of the org is queued or running, a
// second request gets that job; when it asks for the other choice of masking, it is
// refused with ErrExportInProgress. After a job has ended, a request makes a new one.
//
// An unmasked export shows the identifiers of tokens: the principal of ctx must hold
// tenancy.PermMessageLogReadSensitive, or the request is ErrForbidden. Without a file
// store the request is ErrNotConfigured and no job is made; a file store that is not
// ready yet does not refuse the request, and the job waits for it. An org that is not a
// tenant is ErrTenantNotFound.
func (s *Service) RequestExport(ctx context.Context, orgId, requestedBy string, unmasked bool) (*store.TenantDataJob, error) {
	if s.Files == nil {
		return nil, ErrNotConfigured
	}
	org, _, err := s.servedTenant(ctx, orgId)
	if err != nil {
		return nil, err
	}
	if unmasked {
		if p, ok := tenancy.FromContext(ctx); !ok || !p.Has(tenancy.PermMessageLogReadSensitive) {
			return nil, ErrForbidden
		}
	}
	params, err := json.Marshal(exportParams{Unmasked: unmasked})
	if err != nil {
		return nil, fmt.Errorf("request export: %w", err)
	}
	job, created, err := s.Jobs.CreateTenantDataJob(ctx, &store.TenantDataJob{
		OrgId:       org,
		Kind:        store.TenantDataJobExport,
		Params:      params,
		RequestedBy: requestedBy,
		CreatedAt:   s.Clock.Now(),
	})
	if err != nil {
		return nil, fmt.Errorf("request export of org %s: %w", org, err)
	}
	if !created && Masked(job) == unmasked {
		return nil, fmt.Errorf("%w: job %s", ErrExportInProgress, job.Id)
	}
	return job, nil
}

// GetJob returns a job of the org. An org that is not a tenant is ErrTenantNotFound, a
// job that the org does not have store.ErrNotFound. The jobs of a tenant that is purging
// or purged are still answered: its archive jobs and its purge jobs are kept.
func (s *Service) GetJob(ctx context.Context, orgId, jobId string) (*store.TenantDataJob, error) {
	org, err := s.tenant(ctx, orgId)
	if err != nil {
		return nil, err
	}
	return s.Jobs.GetTenantDataJob(ctx, org, jobId)
}

// DownloadURL returns a new URL with which the file of a succeeded export can be
// downloaded, and when the URL stops working: after the configured lifetime, or when the
// retention deletes the file if that is earlier. The URL is made for the org of the job.
//
// The URL holds a secret: the caller hands it on and never logs or stores it. A job that
// is not a succeeded export, and a job whose file is deleted, is ErrNoDownload. While the
// file store is off or not ready the error says so (ErrNotConfigured, files.ErrNotReady).
//
// The file of an unmasked export shows the identifiers of tokens: like asking for it,
// getting it needs tenancy.PermMessageLogReadSensitive, or the error is ErrForbidden.
func (s *Service) DownloadURL(ctx context.Context, job *store.TenantDataJob) (string, time.Time, error) {
	if job == nil || job.Kind != store.TenantDataJobExport || job.Status != store.TenantDataJobSucceeded || job.FileId == nil {
		return "", time.Time{}, ErrNoDownload
	}
	if !Masked(job) {
		if p, ok := tenancy.FromContext(ctx); !ok || !p.Has(tenancy.PermMessageLogReadSensitive) {
			return "", time.Time{}, ErrForbidden
		}
	}
	if s.Files == nil {
		return "", time.Time{}, ErrNotConfigured
	}
	service, err := s.Files.Service()
	if err != nil {
		return "", time.Time{}, err
	}
	file, err := service.Store.GetFile(ctx, *job.FileId)
	if errors.Is(err, store.ErrNotFound) {
		return "", time.Time{}, ErrNoDownload
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("download URL of job %s: %w", job.Id, err)
	}
	if file.Status != store.FileStatusAvailable || file.OrgId != job.OrgId || file.Kind != store.FileKindExport {
		return "", time.Time{}, ErrNoDownload
	}
	now := s.Clock.Now()
	ttl := s.exportURLTTL()
	if file.ExpiresAt != nil {
		// the URL does not outlive the file
		left := file.ExpiresAt.Sub(now).Truncate(time.Second)
		if left < time.Second {
			return "", time.Time{}, ErrNoDownload
		}
		ttl = min(ttl, left)
	}
	downloadURL, err := service.DownloadURL(ctx, file, files.DownloadOptions{TTL: ttl, ForOrgId: job.OrgId})
	if errors.Is(err, files.ErrFileNotUsable) {
		return "", time.Time{}, ErrNoDownload
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("download URL of job %s: %w", job.Id, err)
	}
	return downloadURL, now.Add(ttl).UTC(), nil
}

// Job returns the job of the job runner that runs the jobs on the data of the tenants: a
// run takes one job after the other until none is left.
func (s *Service) Job() jobs.Job {
	return jobs.Job{Name: JobName, Interval: JobInterval, Run: func(ctx context.Context) error {
		for {
			ran, err := s.RunOnce(ctx)
			if err != nil {
				return err
			}
			if !ran {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}}
}

// The sentence with which a job of each kind ends when it is given up, and the name of
// the kind in the log.
var (
	abandonedErrors = map[store.TenantDataJobKind]string{
		store.TenantDataJobExport:  errAbandoned,
		store.TenantDataJobArchive: errArchiveAbandoned,
		store.TenantDataJobPurge:   errPurgeAbandoned,
	}
	jobLogNames = map[store.TenantDataJobKind]string{
		store.TenantDataJobExport:  "tenant export",
		store.TenantDataJobArchive: "tenant archive",
		store.TenantDataJobPurge:   "tenant purge",
	}
)

// RunOnce claims one job and runs it, and reports whether there was one. A job that fails
// ends failed with its error and is no error of the run; the error of the run is that the
// job could not be run or recorded at all.
//
// Only the kinds of job that can run now are claimed: an export needs the file store, a
// legal archive the object store of the legal archive. Without them, and while they are
// not ready, their jobs stay queued and a later run takes them; the one does not wait for
// the other. A purge needs neither and is claimed also when the manager has no file
// store and no legal archive; only while a file store is configured and not ready yet do
// the purges stay queued, because a purge deletes the files of its tenant through it. A running job whose runner is gone (its heartbeat is old) is claimed again
// and starts from the beginning, with a new file; one that was claimed as often as a job
// may be ends failed.
func (s *Service) RunOnce(ctx context.Context) (bool, error) {
	var (
		kinds   []store.TenantDataJobKind
		service *files.Service
		archive files.ArchiveStore
	)
	// not ready yet: nothing is failed, the next run tries again
	purges := s.Files == nil
	if s.Files != nil {
		if ready, err := s.Files.Service(); err == nil {
			service = ready
			kinds = append(kinds, store.TenantDataJobExport)
			purges = true
		}
	}
	if purges {
		kinds = append(kinds, store.TenantDataJobPurge)
	}
	if s.Archive != nil {
		if ready, err := s.Archive.Store(); err == nil {
			archive = ready
			kinds = append(kinds, store.TenantDataJobArchive)
		}
	}
	if len(kinds) == 0 {
		return false, nil
	}

	now := s.Clock.Now()
	// the end of the jobs that are given up and their events are one change, as the end of
	// a job that was run is
	var abandoned []*store.TenantDataJob
	err := s.Tx.RunInTx(ctx, func(ctx context.Context) error {
		abandoned = nil
		for _, kind := range kinds {
			reason := abandonedErrors[kind]
			stale, err := s.Jobs.FailStaleTenantDataJobs(ctx, []store.TenantDataJobKind{kind}, now, s.staleAfter(), s.maxAttempts(), reason)
			if err != nil {
				return err
			}
			for _, job := range stale {
				if err := s.Events.Emit(ctx, failedEvent(job, reason)); err != nil {
					return err
				}
			}
			abandoned = append(abandoned, stale...)
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("tenant data jobs: %w", err)
	}
	for _, job := range abandoned {
		slog.Error(jobLogNames[job.Kind]+" failed", "job", job.Id, "org", job.OrgId, "attempts", job.Attempts, "err", abandonedErrors[job.Kind])
	}

	job, err := s.Jobs.ClaimTenantDataJob(ctx, kinds, now, s.staleAfter(), s.maxAttempts())
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("tenant data jobs: %w", err)
	}
	switch job.Kind {
	case store.TenantDataJobExport:
		return true, s.runExport(ctx, service, job)
	case store.TenantDataJobArchive:
		return true, s.runArchive(ctx, archive, job)
	case store.TenantDataJobPurge:
		// the purge gets the file service and not the object store of the legal archive
		return true, s.runPurge(ctx, service, job)
	}
	// the store gives only the kinds that were asked for
	return true, fmt.Errorf("tenant data jobs: the job %s has the kind %q that was not claimed", job.Id, job.Kind)
}

// failedEvent is the event of a job that ended failed: tenant.export_failed,
// tenant.archive_failed or tenant.purge_failed, with the fixed words of why.
func failedEvent(job *store.TenantDataJob, reason string) events.Event {
	event := events.Event{
		Type:         events.TypeTenantExportFailed,
		OrgId:        job.OrgId,
		ResourceType: events.ResourceTenantDataJob,
		ResourceId:   job.Id,
		Actor:        job.RequestedBy,
		Data:         events.TenantExportFailedData{JobId: job.Id, OrgId: job.OrgId, Error: reason},
	}
	switch job.Kind {
	case store.TenantDataJobArchive:
		event.Type = events.TypeTenantArchiveFailed
		event.Data = events.TenantArchiveFailedData{JobId: job.Id, OrgId: job.OrgId, Error: reason}
	case store.TenantDataJobPurge:
		event.Type = events.TypeTenantPurgeFailed
		event.Data = events.TenantPurgeFailedData{JobId: job.Id, OrgId: job.OrgId, Error: reason}
	}
	return event
}

// working starts the heartbeats of a claimed job. It returns the context that the work on
// the job runs with, and a function that ends the heartbeats and reports whether the job
// was lost: a heartbeat said that the job is not the job of this runner any more, and the
// context of the work was cancelled for that. When ctx ends, the job stays running: its
// heartbeat grows old, and a later run claims it again.
func (s *Service) working(ctx context.Context, job *store.TenantDataJob) (context.Context, func() bool) {
	runCtx, stop := context.WithCancelCause(ctx)
	var heartbeats sync.WaitGroup
	heartbeats.Add(1)
	go func() {
		defer heartbeats.Done()
		ticker := time.NewTicker(s.heartbeatInterval())
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			}
			err := s.Jobs.HeartbeatTenantDataJob(runCtx, job.Id, job.Attempts, s.Clock.Now())
			switch {
			case err == nil || runCtx.Err() != nil:
			case errors.Is(err, store.ErrInvalidState) || errors.Is(err, store.ErrNotFound):
				stop(errJobLost)
				return
			default:
				// a heartbeat that could not be written is tried again at the next tick
				slog.Warn(jobLogNames[job.Kind]+": heartbeat failed", "job", job.Id, "err", err)
			}
		}
	}()
	return runCtx, func() bool {
		lost := errors.Is(context.Cause(runCtx), errJobLost)
		stop(nil)
		heartbeats.Wait()
		return lost
	}
}

// finish ends a job and emits its event as one change: there is no event for a job that
// did not end, and no job that ended without its event. The event comes first, so that a
// store whose transactions hold back only the events (the in-memory store) keeps to this
// as well.
func (s *Service) finish(ctx context.Context, finished *store.TenantDataJob, event events.Event) error {
	return s.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.Events.Emit(ctx, event); err != nil {
			return err
		}
		return s.Jobs.FinishTenantDataJob(ctx, finished)
	})
}
