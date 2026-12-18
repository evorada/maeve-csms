// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

// The fields of the requests for the jobs on the data of a tenant, as named in the answer
// to a request that cannot be answered.
const (
	fieldUnmasked    = "unmasked"
	fieldJobId       = "job_id"
	fieldRetainUntil = "retain_until"
	// the reason of an archive is fieldReason, as that of a transfer
)

// The values of Error.Error that only these requests answer with.
const (
	codeExportNotConfigured  = "export_not_configured"
	codeExportInProgress     = "export_in_progress"
	codeJobNotFound          = "job_not_found"
	codeArchiveNotConfigured = "archive_not_configured"
	codeArchiveInProgress    = "archive_in_progress"
	codeTenantNotCancelled   = "tenant_not_cancelled"
	codeTenantPurged         = "tenant_purged"
	codeSingleMode           = "single_mode"
)

// fieldMode is the query parameter of a purge.
const fieldMode = "mode"

// purgeMessages say why a purge is refused, by the code of the refusal.
var purgeMessages = map[string]string{
	tenantdata.PurgeTenantNotCancelled: "only a cancelled tenant is purged: cancel the tenant first",
	tenantdata.PurgeArchiveInProgress:  "an archive of the tenant is queued or running: wait until it has ended",
	tenantdata.PurgeExportInProgress:   "an export of the tenant is queued or running: wait until it has ended",
	tenantdata.PurgeArchiveRequired:    "no legal archive of the tenant has succeeded: ask for one first",
	tenantdata.PurgeArchiveStale:       "the last legal archive of the tenant does not hold every CDR that it has now, or is not retained beyond now: ask for a new one",
	tenantdata.PurgeCdrsPending:        "a session of the tenant has ended and waits for its CDR",
	tenantdata.PurgeSessionsActive:     "a session of the tenant has not ended and had activity in the last 24 hours",
	tenantdata.PurgeForeignReferences:  "a row of another org refers to a row of the tenant",
}

// maxExportRequestBytes is the most bytes of the body of a request for an export, and
// maxArchiveRequestBytes of one for a legal archive: a reason of the longest length in
// the longest encoding, and the rest of the body.
const (
	maxExportRequestBytes  = 4096
	maxArchiveRequestBytes = 8192
)

// tenantDataJob returns a job as the control plane answers with it, without a URL.
func tenantDataJob(job *store.TenantDataJob) TenantDataJob {
	answer := TenantDataJob{
		Id:          job.Id,
		OrgId:       job.OrgId,
		Kind:        TenantDataJobKind(job.Kind),
		Status:      TenantDataJobStatus(job.Status),
		RequestedBy: job.RequestedBy,
		CreatedAt:   job.CreatedAt,
		StartedAt:   job.StartedAt,
		CompletedAt: job.CompletedAt,
		Error:       job.Error,
	}
	if job.Kind == store.TenantDataJobExport {
		masked := tenantdata.Masked(job)
		answer.Masked = &masked
	}
	if asked, ok := tenantdata.ArchiveOf(job); ok {
		answer.RetainUntil = &asked.RetainUntil
		if asked.Reason != "" {
			answer.Reason = &asked.Reason
		}
	}
	if job.Status == store.TenantDataJobSucceeded {
		counts := job.Counts
		if counts == nil {
			counts = map[string]int64{}
		}
		answer.Counts = &counts
		answer.Sha256 = job.Sha256
		answer.SizeBytes = job.SizeBytes
		if job.Kind == store.TenantDataJobArchive {
			// where the archive is: a key in the bucket of the legal archive, not a URL
			answer.ManifestKey = job.ObjectKey
		}
	}
	return answer
}

// readExportRequest reads the body of a request for an export, which may be left out,
// and returns whether the export is asked for unmasked. A body that is too large is a
// problem with the code codeTooLarge.
func readExportRequest(w http.ResponseWriter, r *http.Request) (bool, *invalidField) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxExportRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return false, &invalidField{code: codeTooLarge}
		}
		return false, invalid(fieldBody, "cannot be read")
	}
	if len(body) == 0 {
		return false, nil
	}
	var doc TenantExportRequest
	if err := json.Unmarshal(body, &doc); err != nil {
		return false, jsonProblem("", err)
	}
	return doc.Unmasked != nil && *doc.Unmasked, nil
}

// ExportTenant asks for an export of the data of the org of a tenant and answers with its
// job. The export is written later by a job of the manager; the request never waits for
// it. Every service that may manage tenants may ask, for every tenant, whatever the org
// of its token; an unmasked export needs the permission to see the identifiers of tokens
// on top.
//
// The status of the tenant is not looked at: a tenant that is suspended or cancelled is
// exported like an active one.
func (s *Server) ExportTenant(w http.ResponseWriter, r *http.Request, orgId OrgId) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}
	unmasked, problem := readExportRequest(w, r)
	if problem != nil {
		if problem.code == codeTooLarge {
			writeError(w, http.StatusRequestEntityTooLarge, codeTooLarge)
			return
		}
		writeInvalid(w, problem)
		return
	}
	if s.TenantData == nil {
		writeError(w, http.StatusNotImplemented, codeNotImplemented)
		return
	}
	ctx := r.Context()
	principal, ok := tenancy.FromContext(ctx)
	if !ok {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated)
		return
	}

	job, err := s.TenantData.RequestExport(ctx, id, principal.Subject, unmasked)
	switch {
	case errors.Is(err, tenantdata.ErrNotConfigured):
		writeProblem(w, http.StatusServiceUnavailable, codeExportNotConfigured, "", "the manager has no file store to write an export to")
	case errors.Is(err, tenantdata.ErrTenantNotFound):
		writeError(w, http.StatusNotFound, codeTenantNotFound)
	case errors.Is(err, tenantdata.ErrForbidden):
		writeProblem(w, http.StatusForbidden, codeForbidden, fieldUnmasked,
			"an unmasked export needs the permission "+tenancy.PermMessageLogReadSensitive)
	case errors.Is(err, tenantdata.ErrExportInProgress):
		writeProblem(w, http.StatusConflict, codeExportInProgress, fieldUnmasked,
			"an export of the tenant with the other choice of masking is queued or running")
	case err != nil:
		s.readError(w, "request the export of a tenant", err)
	default:
		writeJSON(w, http.StatusAccepted, tenantDataJob(job))
	}
}

// archiveRequest is the body of a request for a legal archive as it was sent.
type archiveRequest struct {
	retainUntil string
	reason      string
}

// readArchiveRequest reads the body of a request for a legal archive, which may be left
// out. A body that is too large is a problem with the code codeTooLarge.
//
// A field that the request does not have is refused and not skipped: a retain_until that
// is misspelled would otherwise give an archive with the default retention, and what is
// written to the legal archive cannot be taken back. For the same reason a retain_until
// that is there and empty is not read as one that was left out; that problem has the
// status 422 like the other rules of the field.
func readArchiveRequest(w http.ResponseWriter, r *http.Request) (archiveRequest, *invalidField, int) {
	var asked archiveRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxArchiveRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return asked, &invalidField{code: codeTooLarge}, http.StatusRequestEntityTooLarge
		}
		return asked, invalid(fieldBody, "cannot be read"), http.StatusBadRequest
	}
	if len(body) == 0 {
		return asked, nil, 0
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return asked, jsonProblem("", err), http.StatusBadRequest
	}
	for name := range fields {
		if name != fieldRetainUntil && name != fieldReason {
			// the name is not repeated: it is what the caller sent, of any length
			return asked, invalid(fieldBody, "has a field that a request for an archive does not have; it has "+fieldRetainUntil+" and "+fieldReason),
				http.StatusBadRequest
		}
	}
	var doc TenantArchiveRequest
	if err := json.Unmarshal(body, &doc); err != nil {
		return asked, jsonProblem("", err), http.StatusBadRequest
	}
	if doc.RetainUntil != nil {
		if *doc.RetainUntil == "" {
			return asked, invalid(fieldRetainUntil, "must be a date as YYYY-MM-DD; leave the field out for the default retention"),
				http.StatusUnprocessableEntity
		}
		asked.retainUntil = *doc.RetainUntil
	}
	if doc.Reason != nil {
		asked.reason = *doc.Reason
	}
	return asked, nil, 0
}

// ArchiveTenant asks for the legal archive of a cancelled tenant and answers with its job.
// The archive is written later by a job of the manager; the request never waits for it.
// Every service that may manage tenants may ask, for every tenant, whatever the org of
// its token.
//
// The order of what is checked: the org id, the body, whether the manager keeps jobs
// (501), whether it has a legal archive (503), the fields of the body (422), the tenant
// (404), its status (409), an archive in progress (409). The reason of the request is
// data of the caller: it is kept with the job and never logged, here or elsewhere.
func (s *Server) ArchiveTenant(w http.ResponseWriter, r *http.Request, orgId OrgId) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}
	asked, problem, status := readArchiveRequest(w, r)
	if problem != nil {
		switch status {
		case http.StatusRequestEntityTooLarge:
			writeError(w, status, codeTooLarge)
		case http.StatusUnprocessableEntity:
			writeProblem(w, status, codeInvalidField, problem.field, problem.message)
		default:
			writeInvalid(w, problem)
		}
		return
	}
	if s.TenantData == nil {
		writeError(w, http.StatusNotImplemented, codeNotImplemented)
		return
	}
	ctx := r.Context()
	principal, ok := tenancy.FromContext(ctx)
	if !ok {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated)
		return
	}

	job, err := s.TenantData.RequestArchive(ctx, id, principal.Subject, asked.retainUntil, asked.reason)
	var invalidRequest *tenantdata.InvalidRequestError
	switch {
	case errors.Is(err, tenantdata.ErrArchiveNotConfigured):
		writeProblem(w, http.StatusServiceUnavailable, codeArchiveNotConfigured, "", "the manager has no legal archive to write to")
	case errors.As(err, &invalidRequest):
		// the message names the rule, never what was sent
		writeProblem(w, http.StatusUnprocessableEntity, codeInvalidField, invalidRequest.Field, invalidRequest.Message)
	case errors.Is(err, tenantdata.ErrTenantNotFound):
		writeError(w, http.StatusNotFound, codeTenantNotFound)
	case errors.Is(err, tenantdata.ErrTenantNotCancelled):
		writeProblem(w, http.StatusConflict, codeTenantNotCancelled, "", "only a cancelled tenant is archived: cancel the tenant first")
	case errors.Is(err, tenantdata.ErrArchiveInProgress):
		writeProblem(w, http.StatusConflict, codeArchiveInProgress, "",
			"an archive of the tenant that was asked for with another "+fieldRetainUntil+" or another "+fieldReason+" is queued or running")
	case err != nil:
		s.readError(w, "request the legal archive of a tenant", err)
	default:
		// the answer holds the reason of the caller: nothing on the way keeps it
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusAccepted, tenantDataJob(job))
	}
}

// GetTenantDataJob returns a job on the data of the org of a tenant as it is now. A
// succeeded export whose file is still kept gets a new URL to the file with every
// request. The URL is a secret: it is in the answer and nowhere else, never in a log.
// The URL to an unmasked export is only for a caller that may see the identifiers of
// tokens; another caller gets the job without it.
//
// An archive job never gets a URL: it says until when its objects are retained and, when
// it has succeeded, the key of its manifest in the bucket of the legal archive.
func (s *Server) GetTenantDataJob(w http.ResponseWriter, r *http.Request, orgId OrgId, jobId string) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}
	job, ok := canonicalOrgId(jobId)
	if !ok {
		writeInvalid(w, invalid(fieldJobId, "must be a UUID"))
		return
	}
	if s.TenantData == nil {
		writeError(w, http.StatusNotImplemented, codeNotImplemented)
		return
	}
	ctx := r.Context()

	found, err := s.TenantData.GetJob(ctx, id, job)
	switch {
	case errors.Is(err, tenantdata.ErrTenantNotFound):
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, codeJobNotFound)
		return
	case err != nil:
		s.readError(w, "read a job on the data of a tenant", err)
		return
	}

	answer := tenantDataJob(found)
	downloadURL, expires, err := s.TenantData.DownloadURL(ctx, found)
	switch {
	case err == nil:
		answer.DownloadUrl = &downloadURL
		answer.DownloadExpiresAt = &expires
	case errors.Is(err, tenantdata.ErrNoDownload), errors.Is(err, tenantdata.ErrNotConfigured), errors.Is(err, files.ErrNotReady),
		errors.Is(err, tenantdata.ErrForbidden):
		// no file to hand out now, or none to this caller (an unmasked export, to a caller
		// that may not see the identifiers of tokens): the job is answered without a URL
	default:
		// the job is what was asked for; that no URL could be made is for the log
		slog.Error("control plane: no download URL for an export", "org", id, "job", job, "error", err)
	}
	// the answer can hold a URL that is a secret: nothing on the way keeps it
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, answer)
}

// PurgeTenant asks for the purge of the data of a cancelled tenant whose legal archive is
// complete, and answers with its job: 202 while it is to be done, 200 when the tenant is
// purged already. The data is deleted later by a job of the manager; the request never
// waits for it and changes nothing but the job. The order of what is checked is that of
// the spec.
func (s *Server) PurgeTenant(w http.ResponseWriter, r *http.Request, orgId OrgId, params PurgeTenantParams) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}
	if params.Mode != PurgeTenantParamsModePurge {
		writeInvalid(w, invalid(fieldMode, "must be "+string(PurgeTenantParamsModePurge)))
		return
	}
	if s.TenantData == nil {
		writeError(w, http.StatusNotImplemented, codeNotImplemented)
		return
	}
	if s.Mode != tenancy.ModeMulti {
		// the manager cannot tell the charge stations of one org from those of another
		writeProblem(w, http.StatusConflict, codeSingleMode, "",
			"the manager runs in tenancy mode single: it cannot refuse the charge stations of one org, so it purges none")
		return
	}
	ctx := r.Context()
	principal, ok := tenancy.FromContext(ctx)
	if !ok {
		writeError(w, http.StatusUnauthorized, codeUnauthenticated)
		return
	}

	job, done, err := s.TenantData.RequestPurge(ctx, id, principal.Subject)
	var refused *tenantdata.PurgeRefusal
	switch {
	case errors.Is(err, tenantdata.ErrTenantNotFound):
		writeError(w, http.StatusNotFound, codeTenantNotFound)
	case errors.As(err, &refused):
		writeProblem(w, http.StatusConflict, refused.Code, "", purgeMessages[refused.Code])
	case err != nil:
		s.readError(w, "request the purge of a tenant", err)
	case done:
		writeJSON(w, http.StatusOK, tenantDataJob(job))
	default:
		writeJSON(w, http.StatusAccepted, tenantDataJob(job))
	}
}
