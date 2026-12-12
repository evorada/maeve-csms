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
	fieldUnmasked = "unmasked"
	fieldJobId    = "job_id"
)

// The values of Error.Error that only these requests answer with.
const (
	codeExportNotConfigured = "export_not_configured"
	codeExportInProgress    = "export_in_progress"
	codeJobNotFound         = "job_not_found"
)

// maxExportRequestBytes is the most bytes of the body of a request for an export.
const maxExportRequestBytes = 4096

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
	if job.Status == store.TenantDataJobSucceeded {
		counts := job.Counts
		if counts == nil {
			counts = map[string]int64{}
		}
		answer.Counts = &counts
		answer.Sha256 = job.Sha256
		answer.SizeBytes = job.SizeBytes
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

// GetTenantDataJob returns a job on the data of the org of a tenant as it is now. A
// succeeded export whose file is still kept gets a new URL to the file with every
// request. The URL is a secret: it is in the answer and nowhere else, never in a log.
// The URL to an unmasked export is only for a caller that may see the identifiers of
// tokens; another caller gets the job without it.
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
