// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/render"
	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

const (
	// errorInheritedFileReadOnly answers a change of a firmware image that the org of the
	// caller inherits from an org above it: it may read and use the file, never change it.
	errorInheritedFileReadOnly = "inherited_file_read_only"
	// FileServiceRetryAfter is the Retry-After, in seconds, of the answer to a request that
	// needs the file service while it is not ready (it waits for a secret).
	FileServiceRetryAfter = "30"
	// maxFilePageReads is the most pages of the store that one page of the list of files
	// reads: the exports, which the list leaves out, are skipped page by page, and a page
	// of the list may be short when there are many of them.
	maxFilePageReads = 8
)

// errFilesNotAvailable answers a file operation of a manager that keeps no files.
var errFilesNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the manager keeps no files: [files] is not enabled",
}

// errFileServiceNotReady answers a file operation while the file service is not ready.
// Why it is not ready goes to the log, never into the answer.
var errFileServiceNotReady = &ErrResponse{
	HTTPStatusCode: http.StatusServiceUnavailable,
	StatusText:     http.StatusText(http.StatusServiceUnavailable),
	ErrorText:      "the file service is not ready",
}

// WithFiles sets the file service of the file operations. Without it, or with nil (the
// manager keeps no files), the file operations answer 501.
func WithFiles(provider *files.Provider) ServerOption {
	return func(s *Server) {
		s.files = provider
	}
}

// fileService returns the file service. It is asked for on every request and never kept:
// it can become ready after the manager started. Without one the request is answered
// (501, or 503 with Retry-After while it is not ready) and false is reported.
func (s *Server) fileService(w http.ResponseWriter, r *http.Request) (*files.Service, bool) {
	if s.files == nil {
		_ = render.Render(w, r, errFilesNotAvailable)
		return nil, false
	}
	svc, err := s.files.Service()
	if err != nil {
		slog.Warn("file operation while the file service is not ready", "method", r.Method, "path", r.URL.Path, "err", err)
		w.Header().Set("Retry-After", FileServiceRetryAfter)
		_ = render.Render(w, r, errFileServiceNotReady)
		return nil, false
	}
	return svc, true
}

// renderFileError answers a file operation that failed with err.
func renderFileError(w http.ResponseWriter, r *http.Request, err error) {
	var answer *assetAnswer
	switch {
	case errors.As(err, &answer):
		_ = render.Render(w, r, answer.answer)
	case errors.Is(err, store.ErrInvalidCursor):
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
	case errors.Is(err, store.ErrNotFound):
		// deleted by another request between the read and the write of this one
		_ = render.Render(w, r, ErrNotFound)
	default:
		slog.Error("file operation", "method", r.Method, "path", r.URL.Path, "err", err)
		_ = render.Render(w, r, errInternal)
	}
}

// visibleFile is a file that the caller may see.
type visibleFile struct {
	*store.FileRecord
	// inherited is true for a firmware image of an org above the org that reads it
	inherited bool
	// forOrgId is the org that reads the file: its owner when the caller reaches the
	// owner, otherwise the org below the owner that inherits it
	forOrgId string
}

// lookupFile returns the file when the caller may see it, read by the org readingOrgId,
// and otherwise the answer (404) as the error. The caller sees the files of the orgs that
// it reaches and the firmware that readingOrgId inherits (Server.inherits). An export is
// never seen: the exports of a tenant are for the platform.
func (s *Server) lookupFile(ctx context.Context, svc *files.Service, p *tenancy.Principal, fileId, readingOrgId string) (*visibleFile, error) {
	f, err := svc.Store.GetFile(ctx, fileId)
	if errors.Is(err, store.ErrNotFound) {
		return nil, answerWith(ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("read file %s: %w", fileId, err)
	}
	if f.Kind == store.FileKindExport {
		return nil, answerWith(ErrNotFound)
	}
	inScope, err := s.scoper.InScope(ctx, p, f.OrgId)
	if err != nil {
		return nil, fmt.Errorf("resolve the scope of the caller: %w", err)
	}
	if inScope {
		return &visibleFile{FileRecord: f, forOrgId: f.OrgId}, nil
	}
	inherits, err := s.inherits(ctx, svc, f, readingOrgId)
	if err != nil {
		return nil, err
	}
	if !inherits {
		return nil, answerWith(ErrNotFound)
	}
	return &visibleFile{FileRecord: f, inherited: true, forOrgId: readingOrgId}, nil
}

// inherits reports whether the org reads the file as a file of an org above it: only in
// multi mode, only for a kind that is inherited (firmware), only for an org below the
// owner (files.UsableBy), and only while neither the owner nor the org is being purged or
// purged. A caller without an org of its own here inherits nothing.
func (s *Server) inherits(ctx context.Context, svc *files.Service, f *store.FileRecord, orgId string) (bool, error) {
	if s.scoper.Mode != tenancy.ModeMulti || !f.Kind.Inherited() {
		return false, nil
	}
	if _, err := uuid.Parse(orgId); err != nil {
		return false, nil
	}
	for _, org := range []string{f.OrgId, orgId} {
		purged, err := s.orgPurged(ctx, org)
		if err != nil {
			return false, err
		}
		if purged {
			return false, nil
		}
	}
	usable, err := files.UsableBy(ctx, svc.Tenants, f, orgId)
	if errors.Is(err, files.ErrUnknownOrg) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("may org %s use file %s: %w", orgId, f.Id, err)
	}
	return usable, nil
}

// orgPurged reports whether the org is a tenant that is being purged or is purged.
func (s *Server) orgPurged(ctx context.Context, orgId string) (bool, error) {
	if s.scoper.Resolver == nil {
		return false, nil
	}
	purged, err := s.scoper.Resolver.OrgPurged(ctx, orgId)
	if err != nil {
		return false, fmt.Errorf("read the status of tenant %s: %w", orgId, err)
	}
	return purged, nil
}

// inheritedFromOrgIds returns the orgs whose firmware the org of the caller inherits: the
// orgs above it (tenancy.AncestorOrgIds) that are not being purged or purged. There are
// none in single mode, for a caller whose org is not a tenant here, and for an org that
// is being purged or is purged.
func (s *Server) inheritedFromOrgIds(ctx context.Context, svc *files.Service, p *tenancy.Principal) ([]string, error) {
	orgId := strings.ToLower(p.OrgId)
	if s.scoper.Mode != tenancy.ModeMulti {
		return nil, nil
	}
	if _, err := uuid.Parse(orgId); err != nil {
		return nil, nil
	}
	purged, err := s.orgPurged(ctx, orgId)
	if err != nil || purged {
		return nil, err
	}
	ancestors, err := tenancy.AncestorOrgIds(ctx, svc.Tenants, orgId)
	if err != nil {
		return nil, err
	}
	inheritedFrom := make([]string, 0, len(ancestors))
	for _, ancestor := range ancestors {
		purged, err := s.orgPurged(ctx, ancestor)
		if err != nil {
			return nil, err
		}
		if !purged {
			inheritedFrom = append(inheritedFrom, ancestor)
		}
	}
	return inheritedFrom, nil
}

// apiFile is the file as the API shows it, without a download URL.
func apiFile(f *store.FileRecord, inherited bool) File {
	metadata := f.Metadata
	if len(metadata) == 0 {
		metadata = json.RawMessage("{}")
	}
	out := File{
		Id:              f.Id,
		OwnerOrgId:      f.OrgId,
		Inherited:       inherited,
		Kind:            FileKind(f.Kind),
		Status:          FileStatus(f.Status),
		FileName:        f.FileName,
		ContentType:     f.ContentType,
		SizeBytes:       f.SizeBytes,
		Sha256:          f.Sha256,
		Metadata:        &metadata,
		ChargeStationId: f.StationKey,
		CommandId:       f.CommandId,
		CreatedAt:       f.CreatedAt,
		UploadedAt:      f.UploadedAt,
		ExpiresAt:       f.ExpiresAt,
	}
	if f.UploadProtocol != nil {
		protocol := string(*f.UploadProtocol)
		out.UploadProtocol = &protocol
	}
	return out
}

// ListFiles answers a page of the files of the orgs that the caller reaches and of the
// firmware that the org of the caller inherits, without the exports.
func (s *Server) ListFiles(w http.ResponseWriter, r *http.Request, params ListFilesParams) {
	svc, ok := s.fileService(w, r)
	if !ok {
		return
	}
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	ctx := r.Context()

	orgIds, err := s.scoper.OrgIds(ctx, p)
	if err != nil {
		renderFileError(w, r, fmt.Errorf("resolve the scope of the caller: %w", err))
		return
	}
	filter := store.FileFilter{OrgIds: orgIds, StationKey: params.ChargeStationId}
	if params.IncludeInherited == nil || *params.IncludeInherited {
		if filter.InheritedFromOrgIds, err = s.inheritedFromOrgIds(ctx, svc, p); err != nil {
			renderFileError(w, r, fmt.Errorf("the orgs above the org of the caller: %w", err))
			return
		}
	}
	if params.Kind != nil {
		kind := store.FileKind(*params.Kind)
		filter.Kind = &kind
	}
	if params.Status != nil {
		status := store.FileStatus(*params.Status)
		filter.Status = &status
	}

	var cursor string
	if params.Cursor != nil {
		cursor = *params.Cursor
	}
	page := FilePage{Items: []File{}}
	for reads := 0; reads < maxFilePageReads && len(page.Items) < limit; reads++ {
		filter.Page = store.PageRequest{Limit: limit - len(page.Items), Cursor: cursor}
		found, next, err := svc.Store.ListFiles(ctx, filter)
		if err != nil {
			renderFileError(w, r, fmt.Errorf("list files: %w", err))
			return
		}
		for _, f := range found {
			if f.Kind == store.FileKindExport {
				continue
			}
			page.Items = append(page.Items, apiFile(f, !slices.Contains(orgIds, strings.ToLower(f.OrgId))))
		}
		cursor = next
		if next == "" {
			break
		}
	}
	if cursor != "" {
		page.NextCursor = &cursor
	}
	render.JSON(w, r, page)
}

// CreateFileUpload creates a pending firmware image of the requested org, or of the org of
// the caller, and answers where to send its content.
func (s *Server) CreateFileUpload(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.fileService(w, r)
	if !ok {
		return
	}
	in := new(FileUploadRequest)
	if !decodeBody(w, r, in) {
		return
	}
	orgId, ok := s.targetOrg(w, r, in.OrgId)
	if !ok {
		return
	}
	if in.Kind != string(store.FileKindFirmware) {
		_ = render.Render(w, r, newValidationFailed(assets.ValidationErrors{{
			Field:  "kind",
			Reason: "must be firmware: the charge stations upload diagnostics and logs when a command asks them to",
		}}))
		return
	}

	p, _ := tenancy.FromContext(r.Context())
	newFile := files.NewFile{
		OrgId:       orgId,
		FileName:    in.FileName,
		ContentType: in.ContentType,
		SizeBytes:   in.SizeBytes,
		Sha256:      in.Sha256,
		CreatedBy:   commandActor(p),
	}
	if in.Metadata != nil {
		newFile.Metadata = *in.Metadata
	}
	if p.Jti != "" {
		jti := p.Jti
		newFile.Jti = &jti
	}
	f, target, err := svc.CreateFirmwareUpload(r.Context(), newFile)
	var refused *store.FileError
	switch {
	case errors.Is(err, files.ErrFileTooLarge):
		_ = render.Render(w, r, &ErrResponse{
			HTTPStatusCode: http.StatusRequestEntityTooLarge,
			StatusText:     http.StatusText(http.StatusRequestEntityTooLarge),
			ErrorText:      "file_too_large: sizeBytes is larger than a firmware image may be",
		})
		return
	case errors.As(err, &refused):
		_ = render.Render(w, r, newValidationFailed(assets.ValidationErrors{{Field: refused.Field, Reason: refused.Reason}}))
		return
	case errors.Is(err, files.ErrInvalidFile):
		// what the service checks itself: the size and the SHA-256 that are announced
		reason := strings.TrimPrefix(err.Error(), files.ErrInvalidFile.Error()+": ")
		_ = render.Render(w, r, newValidationFailed(assets.ValidationErrors{{Field: "file", Reason: reason}}))
		return
	case err != nil:
		renderFileError(w, r, fmt.Errorf("create a firmware upload of org %s: %w", orgId, err))
		return
	}

	headers := target.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	slog.Info("firmware upload created", "orgId", orgId, "fileId", f.Id, "actor", trustAnchorActor(r))
	w.Header().Set("Location", BasePath+"/files/"+f.Id)
	// the answer holds the upload URL, a secret
	w.Header().Set("Cache-Control", "no-store")
	render.Status(r, http.StatusCreated)
	render.JSON(w, r, FileUpload{
		File:   apiFile(f, false),
		Upload: UploadTarget{Method: target.Method, Url: target.URL, Headers: headers, ExpiresAt: target.ExpiresAt},
	})
}

// GetFile answers a file that the caller may see, with a download URL when it is
// available. A subtree caller names in orgId the org below it that reads an inherited
// firmware image.
func (s *Server) GetFile(w http.ResponseWriter, r *http.Request, fileId openapi_types.UUID, params GetFileParams) {
	svc, ok := s.fileService(w, r)
	if !ok {
		return
	}
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	readingOrgId := strings.ToLower(p.OrgId)
	if params.OrgId != nil {
		if readingOrgId, ok = s.scopedOrg(w, r, params.OrgId); !ok {
			return
		}
	}
	ctx := r.Context()

	f, err := s.lookupFile(ctx, svc, p, fileId.String(), readingOrgId)
	if err != nil {
		renderFileError(w, r, err)
		return
	}
	out := apiFile(f.FileRecord, f.inherited)
	if f.Status == store.FileStatusAvailable {
		downloadURL, err := svc.DownloadURL(ctx, f.FileRecord, files.DownloadOptions{
			Protocol: store.TransferProtocolHTTPS,
			TTL:      svc.Config.OperatorURLTTL,
			ForOrgId: f.forOrgId,
		})
		switch {
		case err == nil:
			out.DownloadUrl = &downloadURL
		case errors.Is(err, files.ErrFileNotUsable):
			// deleted meanwhile: the file without a URL
		default:
			renderFileError(w, r, err)
			return
		}
	}
	// the answer may hold the download URL, a secret
	w.Header().Set("Cache-Control", "no-store")
	render.JSON(w, r, out)
}

// manageableFile returns a file that the caller may change. Otherwise the request is
// answered and false is reported: a file that the caller may not see with 404, a firmware
// image that the org of the caller inherits with 403 inherited_file_read_only, and a file
// of a suspended tenant with 403 tenant_suspended.
func (s *Server) manageableFile(w http.ResponseWriter, r *http.Request, fileId openapi_types.UUID) (*files.Service, *visibleFile, bool) {
	svc, ok := s.fileService(w, r)
	if !ok {
		return nil, nil, false
	}
	p, ok := s.caller(w, r)
	if !ok {
		return nil, nil, false
	}
	ctx := r.Context()

	f, err := s.lookupFile(ctx, svc, p, fileId.String(), strings.ToLower(p.OrgId))
	if err == nil {
		var manageable bool
		manageable, err = files.Manageable(ctx, s.scoper, p, f.FileRecord)
		if err == nil && !manageable {
			err = answerWith(ErrForbidden(errorInheritedFileReadOnly))
		}
	}
	if err == nil {
		err = s.writable(ctx, f.OrgId)
	}
	if err != nil {
		renderFileError(w, r, err)
		return nil, nil, false
	}
	return svc, f, true
}

// CompleteFileUpload makes a pending firmware image available whose content was sent to
// its pre-signed upload URL.
func (s *Server) CompleteFileUpload(w http.ResponseWriter, r *http.Request, fileId openapi_types.UUID) {
	svc, f, ok := s.manageableFile(w, r, fileId)
	if !ok {
		return
	}

	completed, err := svc.CompleteUpload(r.Context(), f.Id)
	conflict := func(msg string) { _ = render.Render(w, r, ErrConflict(msg)) }
	switch {
	case err == nil:
	case errors.Is(err, files.ErrObjectNotFound):
		conflict("upload_missing: the content of the file has not arrived; the file stays pending")
		return
	case errors.Is(err, files.ErrUploadNotAccepted):
		conflict("upload_not_accepted: the file failed or was deleted; announce a new upload")
		return
	case errors.Is(err, files.ErrEmptyUpload):
		conflict("empty_upload: the content is empty; the file failed")
		return
	case errors.Is(err, files.ErrFileTooLarge):
		conflict("file_too_large: the content is larger than a firmware image may be; the file failed")
		return
	case errors.Is(err, files.ErrContentMismatch):
		conflict("content_mismatch: the content has another size or SHA-256 than was announced; the file failed")
		return
	case errors.Is(err, store.ErrInvalidState):
		conflict(errorInvalidState + ": the file was changed at the same time")
		return
	default:
		renderFileError(w, r, err)
		return
	}

	slog.Info("firmware upload completed", "orgId", completed.OrgId, "fileId", completed.Id, "actor", trustAnchorActor(r))
	render.JSON(w, r, apiFile(completed, false))
}

// DeleteFile deletes the content of a file that the caller may change.
func (s *Server) DeleteFile(w http.ResponseWriter, r *http.Request, fileId openapi_types.UUID) {
	svc, f, ok := s.manageableFile(w, r, fileId)
	if !ok {
		return
	}
	if err := svc.Delete(r.Context(), f.Id); err != nil {
		renderFileError(w, r, err)
		return
	}
	slog.Info("file deleted", "orgId", f.OrgId, "fileId", f.Id, "kind", string(f.Kind), "actor", trustAnchorActor(r))
	w.WriteHeader(http.StatusNoContent)
}
