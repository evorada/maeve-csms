// SPDX-License-Identifier: Apache-2.0

package tenantdata

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// DefaultArchiveRetention is how long a legal archive is retained when neither the
	// request nor the configuration says: 3650 days.
	DefaultArchiveRetention = 87600 * time.Hour
	// MaxArchiveRetentionYears is the upper bound of the date until which a legal archive
	// is retained, in years from the request: a date that is further away is taken for a
	// typing mistake, because an object that is locked for a century cannot be corrected.
	MaxArchiveRetentionYears = 30
	// MaxArchiveDefaultRetention is the most that the configured retention may be: it
	// stays within MaxArchiveRetentionYears whatever the year.
	MaxArchiveDefaultRetention = MaxArchiveRetentionYears * 365 * 24 * time.Hour
	// MaxArchiveReasonLength is the most characters of the reason of an archive request.
	MaxArchiveReasonLength = 500
	// ArchiveDateLayout is the form of the date until which an archive is retained.
	ArchiveDateLayout = "2006-01-02"

	// ArchiveFileSuffix is what follows the name of a set in the name of its object: JSON
	// lines, compressed with gzip.
	ArchiveFileSuffix = ".ndjson.gz"
	// ArchiveFileContentType is the content type of the objects of the sets, and
	// ArchiveManifestContentType that of the manifest.
	ArchiveFileContentType     = "application/gzip"
	ArchiveManifestContentType = "application/json"

	// archiveCheckTimeout is how long the check of the bucket of the legal archive may
	// take before the object store is taken for not answering.
	archiveCheckTimeout = 30 * time.Second
)

var (
	// ErrArchiveNotConfigured is returned when the manager has no legal archive: an
	// archive has nowhere to go.
	ErrArchiveNotConfigured = errors.New("the legal archive is not configured")
	// ErrTenantNotCancelled is returned when an archive is asked for a tenant that is not
	// cancelled.
	ErrTenantNotCancelled = errors.New("the tenant is not cancelled")
	// ErrArchiveInProgress is returned when an archive is asked for while another one of
	// the org, which was asked for with another date or another reason, is queued or
	// running.
	ErrArchiveInProgress = errors.New("an archive of the tenant with another retention or another reason is in progress")
)

// InvalidRequestError says that a field of a request is not what it may be. Message holds
// no value of the request.
type InvalidRequestError struct {
	Field   string
	Message string
}

func (e *InvalidRequestError) Error() string {
	return e.Field + ": " + e.Message
}

// The errors that an archive job is failed with: fixed words, as those of an export. The
// one of a bucket that is not as it must be starts with the code
// archive_bucket_not_compliant and says what the bucket lacks, in the words of
// files.BucketNotCompliantError.Lacks. An object store that did not answer, and one that
// did not say how its bucket is set up, have sentences of their own: they say nothing
// about the bucket.
const (
	errArchiveAbandoned     = "the legal archive was given up: it was started as often as an archive may be and never finished"
	errArchiveRead          = "the data of the tenant could not be read; no archive was made"
	errArchiveWrite         = "the legal archive could not be written; no archive was made"
	errArchiveParams        = "the request of the archive could not be read; nothing was written"
	errArchiveNotCancelled  = "the tenant is not cancelled any more; nothing was written"
	errArchiveRetentionPast = "the date until which the archive was to be retained has passed; nothing was written"
	errArchiveUnreachable   = "the object store of the legal archive did not answer; nothing was written"
	errArchiveCheckRefused  = "the object store of the legal archive did not say how its bucket is set up; nothing was written"

	// ArchiveBucketNotCompliant is the code that the error of a job starts with when the
	// bucket of the legal archive is not as it must be.
	ArchiveBucketNotCompliant = "archive_bucket_not_compliant"
)

// bucketLacks are the words for what a bucket lacks that may be shown.
var bucketLacks = []string{
	files.BucketLacksExistence, files.BucketLacksObjectLock, files.BucketLacksRetention,
	files.BucketLacksGovernanceMode, files.BucketLacksEncryption,
}

// notCompliantError returns the error of a job whose bucket is not as it must be.
func notCompliantError(err error) string {
	lacks := "is not set up as a legal archive needs it"
	var notCompliant *files.BucketNotCompliantError
	if errors.As(err, &notCompliant) {
		for _, known := range bucketLacks {
			if notCompliant.Lacks == known {
				lacks = known
			}
		}
	}
	return ArchiveBucketNotCompliant + ": the bucket of the legal archive " + lacks + "; nothing was written"
}

// archiveParams are the parameters of an archive job.
type archiveParams struct {
	// RetainUntil is the instant until which the objects of the archive are locked.
	RetainUntil time.Time `json:"retain_until"`
	// DefaultRetention says that the request named no date: RetainUntil is the time of
	// the request and the configured retention.
	DefaultRetention bool `json:"default_retention,omitempty"`
	// Reason is why the archive is made, in the words of who asked. It is never logged.
	Reason string `json:"reason,omitempty"`
}

// ArchiveRequest is what an archive job was asked to be.
type ArchiveRequest struct {
	// RetainUntil is the instant until which the archive cannot be changed or deleted.
	RetainUntil time.Time
	// Reason is why the archive was asked for; it may be empty. It is shown to who may
	// read the job and written into the manifest, and never logged.
	Reason string
}

// ArchiveOf returns what the archive job was asked to be. It reports false for a job that
// is no archive job, and for one whose parameters cannot be read.
func ArchiveOf(job *store.TenantDataJob) (ArchiveRequest, bool) {
	var params archiveParams
	if job == nil || job.Kind != store.TenantDataJobArchive || json.Unmarshal(job.Params, &params) != nil || params.RetainUntil.IsZero() {
		return ArchiveRequest{}, false
	}
	return ArchiveRequest{RetainUntil: params.RetainUntil.UTC(), Reason: params.Reason}, true
}

func (s *Service) archiveRetention() time.Duration {
	if s.Config.ArchiveRetention > 0 {
		return s.Config.ArchiveRetention
	}
	return DefaultArchiveRetention
}

// archiveRetainUntil returns the instant until which an archive that is asked for now is
// retained. date is the retain_until of the request: a day as ArchiveDateLayout, or empty.
//
// The archive is retained through the whole of the named day in UTC, wherever the caller
// is: the instant is 00:00:00 UTC of the day after. It must be in the future, and it is
// MaxArchiveRetentionYears after now at most. Without a date the instant is now and the
// configured retention, as a whole second and never earlier than that.
func (s *Service) archiveRetainUntil(now time.Time, date string) (time.Time, bool, error) {
	if date == "" {
		until := now.UTC().Add(s.archiveRetention())
		if whole := until.Truncate(time.Second); !whole.Equal(until) {
			until = whole.Add(time.Second)
		}
		return until, true, nil
	}
	day, err := time.Parse(ArchiveDateLayout, date)
	if err != nil {
		return time.Time{}, false, &InvalidRequestError{Field: "retain_until", Message: "must be a date as YYYY-MM-DD"}
	}
	until := day.AddDate(0, 0, 1)
	switch {
	case !until.After(now):
		return time.Time{}, false, &InvalidRequestError{Field: "retain_until", Message: "must not be a day that is over in UTC"}
	case until.After(now.UTC().AddDate(MaxArchiveRetentionYears, 0, 0)):
		return time.Time{}, false, &InvalidRequestError{Field: "retain_until",
			Message: fmt.Sprintf("must not be more than %d years from now", MaxArchiveRetentionYears)}
	}
	return until, false, nil
}

// checkArchiveReason says why the reason of an archive request cannot be taken, or nil.
func checkArchiveReason(reason string) error {
	switch {
	case !utf8.ValidString(reason) || strings.ContainsRune(reason, 0):
		return &InvalidRequestError{Field: "reason", Message: "must be text"}
	case utf8.RuneCountInString(reason) > MaxArchiveReasonLength:
		return &InvalidRequestError{Field: "reason", Message: fmt.Sprintf("must have %d characters at most", MaxArchiveReasonLength)}
	}
	return nil
}

// RequestArchive asks for the legal archive of a cancelled tenant and returns its job,
// which a later run of the job writes to the object store of the legal archive.
// requestedBy is the subject of who asks. retainUntil is the day through which the archive
// must be kept, as YYYY-MM-DD, or empty for the configured retention (see
// archiveRetainUntil for the exact instant); reason is why, in at most
// MaxArchiveReasonLength characters, and may be empty. The reason is stored with the job
// and written into the manifest; it is never logged.
//
// The request is checked in this order, and the first that fails answers:
//
//  1. Without a legal archive the request is ErrArchiveNotConfigured, and no job is made.
//     An archive store that is configured and not ready yet does not refuse the request:
//     the job waits for it.
//  2. A date or a reason that cannot be taken is an *InvalidRequestError.
//  3. An org that is not a tenant is ErrTenantNotFound, and so is a tenant that is
//     purging or purged.
//  4. A tenant that is not cancelled is ErrTenantNotCancelled.
//  5. While an archive of the org is queued or running, a request that asks the same gets
//     that job: the same reason, and the same date or, as that job, no date. A request
//     that asks something else is ErrArchiveInProgress.
//
// After a job has ended, a request makes a new one, with objects of its own: an archive is
// never written over.
func (s *Service) RequestArchive(ctx context.Context, orgId, requestedBy, retainUntil, reason string) (*store.TenantDataJob, error) {
	if s.Archive == nil {
		return nil, ErrArchiveNotConfigured
	}
	now := s.Clock.Now()
	until, byDefault, err := s.archiveRetainUntil(now, retainUntil)
	if err != nil {
		return nil, err
	}
	if err := checkArchiveReason(reason); err != nil {
		return nil, err
	}
	id, tenant, err := s.servedTenant(ctx, orgId)
	if err != nil {
		return nil, err
	}
	if tenant.Status != store.TenantStatusCancelled {
		return nil, ErrTenantNotCancelled
	}

	asked := archiveParams{RetainUntil: until, DefaultRetention: byDefault, Reason: reason}
	params, err := json.Marshal(asked)
	if err != nil {
		return nil, fmt.Errorf("request archive: %w", err)
	}
	job, created, err := s.Jobs.CreateTenantDataJob(ctx, &store.TenantDataJob{
		OrgId:       id,
		Kind:        store.TenantDataJobArchive,
		Params:      params,
		RequestedBy: requestedBy,
		CreatedAt:   now,
	})
	if err != nil {
		return nil, fmt.Errorf("request archive of org %s: %w", id, err)
	}
	if !created {
		var running archiveParams
		if json.Unmarshal(job.Params, &running) != nil || running.Reason != asked.Reason ||
			running.DefaultRetention != asked.DefaultRetention ||
			(!asked.DefaultRetention && !running.RetainUntil.Equal(asked.RetainUntil)) {
			return nil, fmt.Errorf("%w: job %s", ErrArchiveInProgress, job.Id)
		}
	}
	return job, nil
}

// ArchiveManifest is the last object of a legal archive: what the archive is, until when
// and how it is retained, why and for whom it was made, and its files with the number of
// their rows and their SHA-256. An archive without its manifest is none: the manifest is
// written when every file is, and the job points to it.
type ArchiveManifest struct {
	Product     string    `json:"product"`
	AppVersion  string    `json:"app_version"`
	OrgId       string    `json:"org_id"`
	JobId       string    `json:"job_id"`
	GeneratedAt time.Time `json:"generated_at"`
	// RetainUntil is the instant until which every object of the archive is locked, and
	// RetentionMode the mode of the lock: files.ArchiveRetentionMode.
	RetainUntil   time.Time `json:"retain_until"`
	RetentionMode string    `json:"retention_mode"`
	// Reason is why the archive was asked for, and RequestedBy the subject of who asked.
	Reason      string `json:"reason"`
	RequestedBy string `json:"requested_by"`
	// Files are the objects of the archive beside the manifest. Sha256 is the SHA-256 of
	// the object as it is stored, compressed.
	Files []ManifestFile `json:"files"`
}

// ArchiveKeyPrefix returns what the keys of the objects of one attempt of an archive job
// start with:
//
//	{prefix}{org_id}/{job_id}/attempt-{n}/
//
// Every attempt writes under a prefix of its own: an object of the legal archive cannot
// be written again or deleted, so an attempt that follows one that did not finish must
// not meet its objects.
func ArchiveKeyPrefix(prefix string, job *store.TenantDataJob) string {
	return fmt.Sprintf("%s%s/%s/attempt-%d/", prefix, strings.ToLower(job.OrgId), strings.ToLower(job.Id), job.Attempts)
}

// errReadArchive marks an error of reading the data of the archive.
var errReadArchive = errors.New("read archive")

// archiveError returns the fixed words for why writing an archive failed.
func archiveError(err error) string {
	var failedWrite *writeError
	switch {
	case errors.As(err, &failedWrite):
		return errArchiveWrite
	case errors.Is(err, errReadArchive):
		return errArchiveRead
	}
	return errArchiveWrite
}

// refusal says that an archive job cannot be run, in the fixed words that the job ends
// with. Nothing was written.
type refusal struct {
	reason string
	cause  error
}

func (e *refusal) Error() string { return e.reason }
func (e *refusal) Unwrap() error { return e.cause }

// runArchive writes the objects of a claimed archive job and ends the job. It sends
// heartbeats while it works and stops when the job is not its job any more, as runExport
// does. Nothing is ever deleted: the objects of an attempt that did not end with its
// manifest stay in the bucket until their retention ends, and no job points to them.
func (s *Service) runArchive(ctx context.Context, archive files.ArchiveStore, job *store.TenantDataJob) error {
	runCtx, done := s.working(ctx, job)

	var (
		manifestKey string
		manifestSum string
		size        int64
		retainUntil time.Time
	)
	counts := map[string]int64{}
	writeErr := func() error {
		request, err := s.archiveAllowed(runCtx, archive, job)
		if err != nil {
			return err
		}
		retainUntil = request.RetainUntil
		manifestKey, manifestSum, size, err = s.writeArchive(runCtx, archive, job, request, counts)
		return err
	}()
	lost := done()

	switch {
	case lost:
		// another runner has the job: what this one wrote is not the archive of the job
		slog.Warn("tenant archive: the job was claimed again while it ran", "job", job.Id, "org", job.OrgId)
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("tenant archive %s: %w", job.Id, ctx.Err())
	}

	now := store.TenantDataTimestamp(s.Clock.Now())
	finished := *job
	finished.CompletedAt = &now
	var event events.Event
	if writeErr != nil {
		reason := archiveError(writeErr)
		var refused *refusal
		if errors.As(writeErr, &refused) {
			reason = refused.reason
		}
		slog.Error("tenant archive failed", "job", job.Id, "org", job.OrgId, "attempt", job.Attempts, "err", writeErr)
		finished.Status = store.TenantDataJobFailed
		finished.Error = &reason
		finished.Counts = nil
		event = failedEvent(job, reason)
	} else {
		finished.Status = store.TenantDataJobSucceeded
		finished.ObjectKey = &manifestKey
		finished.Sha256 = &manifestSum
		finished.SizeBytes = &size
		finished.Counts = counts
		event = events.Event{
			Type:         events.TypeTenantArchiveCompleted,
			OrgId:        job.OrgId,
			ResourceType: events.ResourceTenantDataJob,
			ResourceId:   job.Id,
			Actor:        job.RequestedBy,
			Data: events.TenantArchiveCompletedData{
				JobId: job.Id, OrgId: job.OrgId, ManifestKey: manifestKey, Sha256: manifestSum, SizeBytes: size,
				RetainUntil: retainUntil, Counts: counts,
			},
		}
	}

	err := s.finish(ctx, &finished, event)
	if err == nil {
		if writeErr == nil {
			slog.Info("tenant archive written", "job", job.Id, "org", job.OrgId, "manifest", manifestKey,
				"retain_until", retainUntil.Format(time.RFC3339), "cdrs", counts[string(store.TenantArchiveCdrs)])
		}
		return nil
	}
	if errors.Is(err, store.ErrInvalidState) || errors.Is(err, store.ErrNotFound) {
		slog.Warn("tenant archive: the job was claimed again while it ran", "job", job.Id, "org", job.OrgId)
		return nil
	}
	return fmt.Errorf("tenant archive %s: %w", job.Id, err)
}

// archiveAllowed checks, each time an archive job runs and before anything is written,
// that the job can be run: its request can be read, the tenant is still cancelled, the
// date of the retention has not passed, and the bucket is as a legal archive needs it
// (files.ArchiveStore.CheckBucket). What fails is a *refusal.
func (s *Service) archiveAllowed(ctx context.Context, archive files.ArchiveStore, job *store.TenantDataJob) (ArchiveRequest, error) {
	request, ok := ArchiveOf(job)
	if !ok {
		return request, &refusal{reason: errArchiveParams}
	}
	// the tenant can have been made active again since the archive was asked for
	tenant, err := s.Tenants.GetTenant(ctx, job.OrgId)
	if err != nil {
		return request, fmt.Errorf("%w: tenant %s: %w", errReadArchive, job.OrgId, err)
	}
	if tenant == nil || tenant.Status != store.TenantStatusCancelled {
		return request, &refusal{reason: errArchiveNotCancelled}
	}
	if !request.RetainUntil.After(s.Clock.Now()) {
		return request, &refusal{reason: errArchiveRetentionPast}
	}

	checkCtx, cancel := context.WithTimeout(ctx, archiveCheckTimeout)
	defer cancel()
	err = archive.CheckBucket(checkCtx)
	switch {
	case err == nil:
		return request, nil
	case ctx.Err() != nil:
		// the run was stopped, not the object store
		return request, ctx.Err()
	case errors.Is(err, files.ErrBucketNotCompliant):
		return request, &refusal{reason: notCompliantError(err), cause: err}
	case errors.Is(err, files.ErrObjectStoreUnreachable), errors.Is(err, context.DeadlineExceeded):
		return request, &refusal{reason: errArchiveUnreachable, cause: err}
	}
	return request, &refusal{reason: errArchiveCheckRefused, cause: err}
}

// writeArchive writes the objects of the archive: one per set of store.TenantArchiveSets,
// all read from one snapshot of the data, then the manifest. It returns the key of the
// manifest with its SHA-256 and its size; counts gets the number of rows per set.
func (s *Service) writeArchive(ctx context.Context, archive files.ArchiveStore, job *store.TenantDataJob, request ArchiveRequest, counts map[string]int64) (string, string, int64, error) {
	prefix := ArchiveKeyPrefix(s.Config.ArchivePrefix, job)
	manifest := ArchiveManifest{
		Product:       events.Product,
		AppVersion:    s.version(),
		OrgId:         job.OrgId,
		JobId:         job.Id,
		GeneratedAt:   s.Clock.Now().UTC().Truncate(time.Second),
		RetainUntil:   request.RetainUntil,
		RetentionMode: files.ArchiveRetentionMode,
		Reason:        request.Reason,
		RequestedBy:   job.RequestedBy,
		Files:         make([]ManifestFile, 0, len(store.TenantArchiveSets)),
	}

	err := s.Data.ReadTenantArchive(ctx, job.OrgId, func(snapshot store.TenantArchiveSnapshot) error {
		for i := range store.TenantArchiveSets {
			set := store.TenantArchiveSets[i].Name
			if err := ctx.Err(); err != nil {
				return err
			}
			name := string(set) + ArchiveFileSuffix
			rows, sum, err := writeArchiveSet(ctx, archive, snapshot, set, prefix+name, request.RetainUntil)
			if err != nil {
				return err
			}
			counts[string(set)] = rows
			manifest.Files = append(manifest.Files, ManifestFile{Name: name, Rows: rows, Sha256: sum})
		}
		return nil
	})
	if err != nil {
		var failedWrite *writeError
		if errors.As(err, &failedWrite) {
			return "", "", 0, err
		}
		return "", "", 0, fmt.Errorf("%w: %w", errReadArchive, err)
	}

	document, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", "", 0, &writeError{err}
	}
	document = append(document, '\n')
	key := prefix + ManifestName
	if _, err := archive.PutRetained(ctx, key, bytes.NewReader(document), int64(len(document)), ArchiveManifestContentType, request.RetainUntil); err != nil {
		return "", "", 0, &writeError{err}
	}
	sum := sha256.Sum256(document)
	return key, hex.EncodeToString(sum[:]), int64(len(document)), nil
}

// countingWriter counts the bytes that pass through it.
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// writeArchiveSet writes one set of the snapshot as one retained object: the rows go from
// the store through gzip to the object store one by one, and no set is held in memory. It
// returns the number of the rows and the SHA-256 of the object as it is stored.
func writeArchiveSet(ctx context.Context, archive files.ArchiveStore, snapshot store.TenantArchiveSnapshot, set store.TenantArchiveSet, key string, retainUntil time.Time) (int64, string, error) {
	reader, writer := io.Pipe()
	type stored struct {
		info files.ObjectInfo
		err  error
	}
	result := make(chan stored, 1)
	go func() {
		info, err := archive.PutRetained(ctx, key, reader, -1, ArchiveFileContentType, retainUntil)
		// a store that gave up stops the writer, which would wait for it for ever
		_ = reader.CloseWithError(errors.Join(errors.New("the object store took no more"), err))
		result <- stored{info: info, err: err}
	}()

	sum := sha256.New()
	sent := &countingWriter{}
	compressed := gzip.NewWriter(io.MultiWriter(writer, sum, sent))
	lines := bufio.NewWriterSize(compressed, 64<<10)
	rows, readErr := snapshot.ReadSet(ctx, set, func(row json.RawMessage) error {
		if _, err := lines.Write(row); err != nil {
			return &writeError{err}
		}
		if err := lines.WriteByte('\n'); err != nil {
			return &writeError{err}
		}
		return nil
	})
	var failedWrite *writeError
	if readErr != nil && !errors.As(readErr, &failedWrite) {
		readErr = fmt.Errorf("set %s: %w", set, readErr)
	}
	if readErr == nil {
		if err := lines.Flush(); err != nil {
			readErr = &writeError{err}
		} else if err := compressed.Close(); err != nil {
			readErr = &writeError{err}
		}
	}
	// the end of the stream, or why there is none: the store then writes no object
	_ = writer.CloseWithError(readErr)
	put := <-result

	switch {
	case readErr != nil && !errors.As(readErr, &failedWrite):
		return 0, "", readErr
	case put.err != nil:
		return 0, "", &writeError{put.err}
	case readErr != nil:
		return 0, "", readErr
	case put.info.Size != sent.n:
		return 0, "", &writeError{fmt.Errorf("the object %s has %d bytes and %d were sent", set, put.info.Size, sent.n)}
	}
	return rows, hex.EncodeToString(sum.Sum(nil)), nil
}
