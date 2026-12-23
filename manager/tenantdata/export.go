// SPDX-License-Identifier: Apache-2.0

package tenantdata

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/privacy"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// ManifestName is the name of the manifest in an export, and DatasetSuffix what follows
// the name of a dataset in the name of its file.
const (
	ManifestName  = "manifest.json"
	DatasetSuffix = ".ndjson"
)

// Manifest is the last file of an export: what the export is, and its files with the
// number of their rows and their SHA-256. A masked export cannot be read back as the data
// that it was made from: the identifiers of the tokens are not in it.
type Manifest struct {
	Product     string         `json:"product"`
	AppVersion  string         `json:"app_version"`
	OrgId       string         `json:"org_id"`
	JobId       string         `json:"job_id"`
	GeneratedAt time.Time      `json:"generated_at"`
	Masked      bool           `json:"masked"`
	Files       []ManifestFile `json:"files"`
}

// ManifestFile is one file of an export: one dataset, one JSON object per line.
type ManifestFile struct {
	Name   string `json:"name"`
	Rows   int64  `json:"rows"`
	Sha256 string `json:"sha256"`
}

// ExportFileName returns the name of the file of an export job.
func ExportFileName(jobId string) string {
	return "cpms-export-" + jobId + ".zip"
}

// The errors that a job is failed with. They say what went wrong in fixed words: the
// error of a job is shown to the caller of the control plane and sent in an event, so it
// never holds what a database or an object store said, which could be a secret or data of
// the tenant. The cause is logged.
const (
	errAbandoned = "the export was given up: it was started as often as an export may be and never finished"
	errRead      = "the data of the tenant could not be read"
	errWrite     = "the export file could not be written"
	errTooLarge  = "the export is larger than a file may be"
	// errExportPurged ends an export job whose tenant is purging or purged when the job
	// starts: no new file is written for a tenant whose files are being deleted.
	errExportPurged = "the tenant is being purged or is purged: nothing is exported"
)

// writeError marks an error of writing the file, to tell it from one of reading the data.
type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

// fail ends a claimed job failed with fixed words and emits its event.
func (s *Service) fail(ctx context.Context, job *store.TenantDataJob, reason string) error {
	now := store.TenantDataTimestamp(s.Clock.Now())
	finished := *job
	finished.CompletedAt = &now
	finished.Status = store.TenantDataJobFailed
	finished.Error = &reason
	finished.Counts = nil
	err := s.finish(ctx, &finished, failedEvent(job, reason))
	if errors.Is(err, store.ErrInvalidState) || errors.Is(err, store.ErrNotFound) {
		slog.Warn(jobLogNames[job.Kind]+": the job was claimed again before it could be ended", "job", job.Id, "org", job.OrgId)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w", jobLogNames[job.Kind], job.Id, err)
	}
	return nil
}

// errJobLost is the cause with which the work on a job is stopped when the job is not the
// job of this runner any more.
var errJobLost = errors.New("the job was claimed again or ended")

// publicError returns the fixed words for why an export failed.
func publicError(err error) string {
	var failedWrite *writeError
	switch {
	case errors.Is(err, files.ErrFileTooLarge):
		return errTooLarge
	case errors.As(err, &failedWrite):
		return errWrite
	case errors.Is(err, errReadDataset):
		return errRead
	}
	return errWrite
}

// errReadDataset marks an error of reading a dataset.
var errReadDataset = errors.New("read dataset")

// runExport writes the file of a claimed export job and ends the job. While it works it
// sends heartbeats; when a heartbeat says that the job is not its job any more, it stops
// and leaves the job alone. When ctx ends, the job stays running: its heartbeat grows
// old, and a later run claims it again.
func (s *Service) runExport(ctx context.Context, service *files.Service, job *store.TenantDataJob) error {
	masked := Masked(job)
	// an export that was asked for a moment before the purge of its tenant began writes
	// nothing
	tenant, err := s.Tenants.GetTenant(ctx, job.OrgId)
	if err != nil {
		return fmt.Errorf("tenant export %s: %w", job.Id, err)
	}
	if tenant != nil && tenant.Status.Purged() {
		slog.Error("tenant export failed", "job", job.Id, "org", job.OrgId, "attempt", job.Attempts, "err", errExportPurged)
		return s.fail(ctx, job, errExportPurged)
	}
	runCtx, done := s.working(ctx, job)

	counts := map[string]int64{}
	metadata, err := json.Marshal(map[string]any{"job_id": job.Id, "masked": masked})
	if err != nil {
		done()
		return fmt.Errorf("tenant export %s: %w", job.Id, err)
	}
	requestedBy := job.RequestedBy
	file, writeErr := service.WriteManagedFile(runCtx, files.ManagedFile{
		OrgId:       job.OrgId,
		Kind:        store.FileKindExport,
		FileName:    ExportFileName(job.Id),
		ContentType: ExportContentType,
		Metadata:    metadata,
		CreatedBy:   &requestedBy,
	}, func(ctx context.Context, w io.Writer) error {
		return s.writeBundle(ctx, w, job, masked, counts)
	})
	lost := done()

	switch {
	case lost:
		// another runner has the job: what this one wrote is not the file of the job
		if writeErr == nil {
			s.discard(ctx, service, file)
		}
		slog.Warn("tenant export: the job was claimed again while it ran", "job", job.Id, "org", job.OrgId)
		return nil
	case ctx.Err() != nil:
		if writeErr == nil {
			s.discard(ctx, service, file)
		}
		return fmt.Errorf("tenant export %s: %w", job.Id, ctx.Err())
	}

	now := store.TenantDataTimestamp(s.Clock.Now())
	finished := *job
	finished.CompletedAt = &now
	var event events.Event
	if writeErr != nil {
		reason := publicError(writeErr)
		slog.Error("tenant export failed", "job", job.Id, "org", job.OrgId, "attempt", job.Attempts, "err", writeErr)
		finished.Status = store.TenantDataJobFailed
		finished.Error = &reason
		finished.Counts = nil
		event = failedEvent(job, reason)
	} else {
		finished.Status = store.TenantDataJobSucceeded
		finished.FileId = &file.Id
		finished.ObjectKey = &file.ObjectKey
		finished.Sha256 = file.Sha256
		finished.SizeBytes = file.SizeBytes
		finished.Counts = counts
		data := events.TenantExportCompletedData{
			JobId: job.Id, OrgId: job.OrgId, FileId: file.Id, ObjectKey: file.ObjectKey,
			Counts: counts, Masked: masked, ExpiresAt: file.ExpiresAt,
		}
		if file.Sha256 != nil {
			data.Sha256 = *file.Sha256
		}
		if file.SizeBytes != nil {
			data.SizeBytes = *file.SizeBytes
		}
		event = events.Event{
			Type:         events.TypeTenantExportCompleted,
			OrgId:        job.OrgId,
			ResourceType: events.ResourceTenantDataJob,
			ResourceId:   job.Id,
			Actor:        job.RequestedBy,
			Data:         data,
		}
	}

	err = s.finish(ctx, &finished, event)
	if err == nil {
		if writeErr == nil {
			var size int64
			if finished.SizeBytes != nil {
				size = *finished.SizeBytes
			}
			slog.Info("tenant export written", "job", job.Id, "org", job.OrgId, "masked", masked, "bytes", size)
		}
		return nil
	}
	// the job did not end as this runner meant it to: its file is of no use
	if writeErr == nil {
		s.discard(ctx, service, file)
	}
	if errors.Is(err, store.ErrInvalidState) || errors.Is(err, store.ErrNotFound) {
		slog.Warn("tenant export: the job was claimed again while it ran", "job", job.Id, "org", job.OrgId)
		return nil
	}
	return fmt.Errorf("tenant export %s: %w", job.Id, err)
}

// discardTimeout is how long deleting a file that no job points to may take.
const discardTimeout = 30 * time.Second

// discard deletes a file that was written for a job that does not point to it. What
// cannot be deleted now is deleted by the retention of the file store.
func (s *Service) discard(ctx context.Context, service *files.Service, file *store.FileRecord) {
	if file == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	if err := service.Delete(cleanupCtx, file.Id); err != nil {
		slog.Warn("tenant export: a file that no job points to was not deleted; its retention deletes it", "file", file.Id, "err", err)
	}
}

// writeBundle writes the zip of an export to w: one file per dataset in the order of
// store.TenantDatasets, then the manifest. counts gets the number of rows per dataset.
// The rows go from the store to w one by one.
func (s *Service) writeBundle(ctx context.Context, w io.Writer, job *store.TenantDataJob, masked bool, counts map[string]int64) error {
	generatedAt := s.Clock.Now().UTC().Truncate(time.Second)
	manifest := Manifest{
		Product:     events.Product,
		AppVersion:  s.version(),
		OrgId:       job.OrgId,
		JobId:       job.Id,
		GeneratedAt: generatedAt,
		Masked:      masked,
		Files:       make([]ManifestFile, 0, len(store.TenantDatasets)),
	}
	archive := zip.NewWriter(w)
	entry := func(name string) (io.Writer, error) {
		return archive.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: generatedAt})
	}

	for i := range store.TenantDatasets {
		spec := &store.TenantDatasets[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		name := string(spec.Name) + DatasetSuffix
		file, err := entry(name)
		if err != nil {
			return &writeError{err}
		}
		sum := sha256.New()
		lines := bufio.NewWriterSize(io.MultiWriter(file, sum), 64<<10)
		mask := masked && spec.HasMasks()
		rows, err := s.Data.ExportTenantDataset(ctx, job.OrgId, spec.Name, func(row json.RawMessage) error {
			if mask {
				var err error
				if row, err = MaskRow(spec, row); err != nil {
					return err
				}
			}
			if _, err := lines.Write(row); err != nil {
				return &writeError{err}
			}
			if err := lines.WriteByte('\n'); err != nil {
				return &writeError{err}
			}
			return nil
		})
		if err != nil {
			var failedWrite *writeError
			if errors.As(err, &failedWrite) {
				return err
			}
			return fmt.Errorf("%w %s: %w", errReadDataset, spec.Name, err)
		}
		if err := lines.Flush(); err != nil {
			return &writeError{err}
		}
		counts[string(spec.Name)] = rows
		manifest.Files = append(manifest.Files, ManifestFile{Name: name, Rows: rows, Sha256: hex.EncodeToString(sum.Sum(nil))})
	}

	file, err := entry(ManifestName)
	if err != nil {
		return &writeError{err}
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(manifest); err != nil {
		return &writeError{err}
	}
	if err := archive.Close(); err != nil {
		return &writeError{err}
	}
	return nil
}

// maskedValue is what is left of a value that should identify a token and has a form that
// is not known: nothing of it is shown.
var maskedValue = json.RawMessage(`"****"`)

func isNull(value json.RawMessage) bool {
	return len(value) == 0 || string(value) == "null"
}

// maskToken masks a JSON string that is the identifier of a token.
func maskToken(value json.RawMessage) (json.RawMessage, error) {
	if isNull(value) {
		return value, nil
	}
	var text string
	if err := json.Unmarshal(value, &text); err != nil {
		return maskedValue, nil
	}
	return json.Marshal(privacy.MaskTokenValue(text))
}

// cdrTokenMembers are the members of a token (of a CDR, or an OCPI Token) that identify
// the token.
var cdrTokenMembers = []string{"uid", "contract_id", "visual_number", "group_id"}

// maskCdrToken masks the members of the token of a CDR that identify the token.
func maskCdrToken(value json.RawMessage) (json.RawMessage, error) {
	if isNull(value) {
		return value, nil
	}
	var token map[string]json.RawMessage
	if err := json.Unmarshal(value, &token); err != nil || token == nil {
		return maskedValue, nil
	}
	for _, member := range cdrTokenMembers {
		if v, found := token[member]; found {
			maskedMember, err := maskToken(v)
			if err != nil {
				return nil, err
			}
			token[member] = maskedMember
		}
	}
	return json.Marshal(token)
}

// maskOcpiObject masks the token of an OCPI Session or CDR (its member cdr_token).
func maskOcpiObject(value json.RawMessage) (json.RawMessage, error) {
	if isNull(value) {
		return value, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(value, &object); err != nil || object == nil {
		return maskedValue, nil
	}
	token, found := object["cdr_token"]
	if !found {
		return value, nil
	}
	masked, err := maskCdrToken(token)
	if err != nil {
		return nil, err
	}
	object["cdr_token"] = masked
	return json.Marshal(object)
}

// MaskRow returns a row of the dataset with the identifiers of tokens masked, as the
// columns of the dataset say (store.TenantDataColumn.Mask): all but the last 4 characters
// of an identifier are replaced, in the columns that hold one, in the token of a CDR or
// of an OCPI Session or CDR and in the members that OCPP has for them in a payload.
func MaskRow(spec *store.TenantDatasetSpec, row json.RawMessage) (json.RawMessage, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(row, &values); err != nil || values == nil {
		return nil, fmt.Errorf("dataset %s: a row is not a JSON object", spec.Name)
	}
	for i := range spec.Columns {
		c := &spec.Columns[i]
		value, found := values[c.Name]
		if c.Mask == "" || !found || isNull(value) {
			continue
		}
		if c.MaskWhen != nil {
			var condition string
			// what cannot be read is masked: the condition narrows only what is known
			if err := json.Unmarshal(values[c.MaskWhen.Column], &condition); err == nil && condition != c.MaskWhen.Equals {
				continue
			}
		}
		var err error
		switch c.Mask {
		case store.TenantDataMaskToken:
			value, err = maskToken(value)
		case store.TenantDataMaskCdrToken:
			value, err = maskCdrToken(value)
		case store.TenantDataMaskOcpiObject:
			value, err = maskOcpiObject(value)
		case store.TenantDataMaskOcpp:
			value = privacy.MaskReportedCustomerInformation(privacy.MaskTokenFields(value))
		default:
			err = fmt.Errorf("unknown mask %q", c.Mask)
		}
		if err != nil {
			return nil, fmt.Errorf("dataset %s: the column %s: %w", spec.Name, c.Name, err)
		}
		values[c.Name] = value
	}
	return spec.EncodeRow(values)
}
