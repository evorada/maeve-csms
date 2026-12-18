// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// multipartSlack is what a multipart upload may have on top of the largest file of its
// kind: the boundaries and the headers of its parts.
const multipartSlack = 64 << 10

// errNoFilePart is the error of a multipart upload without a part that is a file.
var errNoFilePart = errors.New("the multipart body has no file part")

// NewFilesHandler creates the handler of the file endpoints, which the charge stations
// reach at the public base URL of the files through an ingress that ends TLS:
//
//   - GET and HEAD /d/{token} serve the content of an available file. One range of bytes
//     (Range: bytes=...) is answered with 206; a header with several ranges, or one that
//     cannot be read, with the whole file (200); a range that starts after the end of
//     the file with 416.
//   - PUT and POST /u/{token} take the content of a pending file: the body itself, or
//     the first file part of a multipart/form-data body, whose file name becomes the
//     name of the file. 201 when it is taken.
//
// A token whose signature is wrong, a file that does not exist, a download of a file
// that is not available and a file of a tenant that is being purged or is purged are
// answered with 404, an expired token with 410. The status of a tenant is not looked at
// otherwise: a suspended tenant keeps its charge stations working. There is no other
// authentication: the token is the credential.
//
// The file service is asked for on every request: while it is not ready the answer is
// 503 with Retry-After. The token works like a password until it expires, so the log
// line of a request names its route (/d/{token}, /u/{token}), never its path or query.
func NewFilesHandler(provider *files.Provider) http.Handler {
	h := &fileEndpoints{provider: provider}
	r := chi.NewRouter()
	// the logger first, so that the line of a request that panics is written without
	// its token as well
	r.Use(middleware.RequestLogger(fileLogFormatter{}), middleware.Recoverer, noStore)
	r.Get("/d/{token}", h.download)
	r.Head("/d/{token}", h.download)
	r.Put("/u/{token}", h.upload)
	r.Post("/u/{token}", h.upload)
	return r
}

// fileLogFormatter writes the log line of a request to the file endpoints with its route
// in place of its path.
type fileLogFormatter struct{}

func (fileLogFormatter) NewLogEntry(r *http.Request) middleware.LogEntry {
	return &logEntry{method: r.Method, path: fileRoute(r.URL.Path), remoteAddr: r.RemoteAddr}
}

// fileRoute returns the route of a path of the file endpoints, without the token.
func fileRoute(path string) string {
	switch {
	case strings.HasPrefix(path, "/d/"):
		return "/d/{token}"
	case strings.HasPrefix(path, "/u/"):
		return "/u/{token}"
	}
	return "/{other}"
}

// noStore keeps the answers out of every cache: they are reached with a secret.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type fileEndpoints struct {
	provider *files.Provider
}

// service returns the file service. While it is not ready the request is answered with
// 503 and false is reported; why it is not ready goes to the log only.
func (h *fileEndpoints) service(w http.ResponseWriter, r *http.Request) (*files.Service, bool) {
	svc, err := h.provider.Service()
	if err != nil {
		slog.Warn("file endpoint request while the file service is not ready", "route", fileRoute(r.URL.Path), "err", err)
		w.Header().Set("Retry-After", api.FileServiceRetryAfter)
		http.Error(w, "the file service is not ready", http.StatusServiceUnavailable)
		return nil, false
	}
	return svc, true
}

// file returns the file of the token of the request, for the purpose. Otherwise the
// request is answered and false is reported.
func (h *fileEndpoints) file(w http.ResponseWriter, r *http.Request, svc *files.Service, purpose files.Purpose) (*store.FileRecord, bool) {
	fileId, err := files.VerifyToken(svc.Config.SigningKey, chi.URLParam(r, "token"), purpose, svc.Clock.Now())
	switch {
	case errors.Is(err, files.ErrTokenExpired):
		http.Error(w, "the URL has expired", http.StatusGone)
		return nil, false
	case err != nil:
		http.NotFound(w, r)
		return nil, false
	}

	ctx := r.Context()
	f, err := svc.Store.GetFile(ctx, fileId)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return nil, false
	}
	if err != nil {
		fileEndpointFailed(w, fileId, fmt.Errorf("read the file: %w", err))
		return nil, false
	}
	purged, err := orgPurged(ctx, svc, f.OrgId)
	if err != nil {
		fileEndpointFailed(w, fileId, err)
		return nil, false
	}
	if purged {
		http.NotFound(w, r)
		return nil, false
	}
	return f, true
}

// orgPurged reports whether the org is a tenant that is being purged or is purged. Its
// files are answered like files that do not exist.
func orgPurged(ctx context.Context, svc *files.Service, orgId string) (bool, error) {
	tenant, err := svc.Tenants.GetTenant(ctx, orgId)
	if err != nil {
		return false, fmt.Errorf("read the tenant of the file: %w", err)
	}
	return tenant != nil && tenant.Status.Purged(), nil
}

// fileEndpointFailed answers a request that failed with 500, and logs why with the file
// but without the token.
func fileEndpointFailed(w http.ResponseWriter, fileId string, err error) {
	slog.Error("file endpoint", "fileId", fileId, "err", err)
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// byteRange is the part of a file that a download serves, both ends included.
type byteRange struct {
	start, end int64
}

// requestedRange returns the one range of bytes that the request asks for in a file of
// size bytes. partial is false for the whole file: without a Range header, with a header
// that cannot be read or that has several ranges (served whole, as RFC 9110 allows), and
// with an If-Range that is not the ETag of the file. satisfiable is false for a range that
// starts after the end of the file (416).
func requestedRange(r *http.Request, size int64, etag string) (rng byteRange, partial, satisfiable bool) {
	whole := byteRange{start: 0, end: size - 1}
	header := r.Header.Get("Range")
	if header == "" {
		return whole, false, true
	}
	if ifRange := r.Header.Get("If-Range"); ifRange != "" && ifRange != etag {
		return whole, false, true
	}
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return whole, false, true
	}
	first, last, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok {
		return whole, false, true
	}
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)

	if first == "" {
		// the last bytes of the file
		suffix, err := strconv.ParseInt(last, 10, 64)
		if err != nil || suffix < 0 {
			return whole, false, true
		}
		if suffix == 0 || size == 0 {
			return byteRange{}, true, false
		}
		return byteRange{start: max(size-suffix, 0), end: size - 1}, true, true
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 {
		return whole, false, true
	}
	end := size - 1
	if last != "" {
		if end, err = strconv.ParseInt(last, 10, 64); err != nil || end < start {
			return whole, false, true
		}
	}
	if start >= size {
		return byteRange{}, true, false
	}
	return byteRange{start: start, end: min(end, size-1)}, true, true
}

// download serves the content of an available file, or one range of it.
func (h *fileEndpoints) download(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.service(w, r)
	if !ok {
		return
	}
	f, ok := h.file(w, r, svc, files.PurposeDownload)
	if !ok {
		return
	}
	if f.Status != store.FileStatusAvailable || f.SizeBytes == nil {
		http.NotFound(w, r)
		return
	}

	size := *f.SizeBytes
	var etag string
	if f.Sha256 != nil {
		// the hash of the content: the same for every object store, and strong
		etag = `"` + *f.Sha256 + `"`
	}
	rng, partial, satisfiable := requestedRange(r, size, etag)
	header := w.Header()
	header.Set("Accept-Ranges", "bytes")
	if !satisfiable {
		header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		http.Error(w, http.StatusText(http.StatusRequestedRangeNotSatisfiable), http.StatusRequestedRangeNotSatisfiable)
		return
	}

	var content io.ReadCloser
	if r.Method != http.MethodHead {
		start, end := int64(-1), int64(-1)
		if partial {
			start, end = rng.start, rng.end
		}
		var err error
		content, _, err = svc.Objects.Get(r.Context(), f.ObjectKey, start, end)
		switch {
		case errors.Is(err, files.ErrObjectNotFound):
			http.NotFound(w, r)
			return
		case errors.Is(err, files.ErrInvalidRange):
			header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			http.Error(w, http.StatusText(http.StatusRequestedRangeNotSatisfiable), http.StatusRequestedRangeNotSatisfiable)
			return
		case err != nil:
			fileEndpointFailed(w, f.Id, fmt.Errorf("read the content: %w", err))
			return
		}
		defer func() { _ = content.Close() }()
	}

	contentType := "application/octet-stream"
	if f.ContentType != nil && *f.ContentType != "" {
		contentType = *f.ContentType
	}
	header.Set("Content-Type", contentType)
	// never shown as a page by a browser that follows a download URL
	header.Set("X-Content-Type-Options", "nosniff")
	if disposition := mime.FormatMediaType("attachment", map[string]string{"filename": f.FileName}); disposition != "" {
		header.Set("Content-Disposition", disposition)
	}
	if etag != "" {
		header.Set("ETag", etag)
	}
	status := http.StatusOK
	if partial {
		status = http.StatusPartialContent
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, size))
	}
	header.Set("Content-Length", strconv.FormatInt(rng.end-rng.start+1, 10))
	w.WriteHeader(status)
	if content == nil {
		return
	}
	if _, err := io.Copy(w, content); err != nil {
		slog.Warn("file download interrupted", "fileId", f.Id, "err", err)
	}
}

// upload takes the content of a pending file.
func (h *fileEndpoints) upload(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.service(w, r)
	if !ok {
		return
	}
	f, ok := h.file(w, r, svc, files.PurposeUpload)
	if !ok {
		return
	}
	limit, err := svc.Config.MaxBytes(f.Kind)
	if err != nil {
		fileEndpointFailed(w, f.Id, err)
		return
	}

	body := http.MaxBytesReader(w, r.Body, limit+multipartSlack)
	content, contentType, fileName, err := uploadedContent(r, body)
	if err == nil {
		_, err = svc.ReceiveUpload(r.Context(), f.Id, content, contentType, fileName)
	}
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil:
		slog.Info("file uploaded", "fileId", f.Id, "orgId", f.OrgId, "kind", string(f.Kind))
		w.WriteHeader(http.StatusCreated)
	case errors.Is(err, files.ErrUploadNotAccepted):
		http.Error(w, "the file takes no upload", http.StatusConflict)
	case errors.Is(err, files.ErrFileTooLarge), errors.As(err, &tooLarge):
		http.Error(w, fmt.Sprintf("the file may have %d bytes at most", limit), http.StatusRequestEntityTooLarge)
	case errors.Is(err, files.ErrEmptyUpload):
		http.Error(w, "the upload has no content", http.StatusBadRequest)
	case errors.Is(err, errNoFilePart), errors.Is(err, errBadMultipart):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, files.ErrContentMismatch):
		http.Error(w, "the content is not the content that was announced", http.StatusUnprocessableEntity)
	case errors.Is(err, store.ErrNotFound):
		http.NotFound(w, r)
	default:
		fileEndpointFailed(w, f.Id, err)
	}
}

// errBadMultipart is the error of a multipart body that cannot be read.
var errBadMultipart = errors.New("the multipart body cannot be read")

// uploadedContent returns the content of an upload, its media type and the file name
// that the charge station gave it: the body itself, or the first file part of a
// multipart/form-data body. Other parts before it are skipped.
func uploadedContent(r *http.Request, body io.Reader) (io.Reader, string, string, error) {
	contentType := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" {
		return body, contentType, "", nil
	}
	parts := multipart.NewReader(body, params["boundary"])
	for {
		part, err := parts.NextPart()
		var tooLarge *http.MaxBytesError
		switch {
		case errors.Is(err, io.EOF):
			return nil, "", "", errNoFilePart
		case errors.As(err, &tooLarge):
			return nil, "", "", err
		case err != nil:
			return nil, "", "", fmt.Errorf("%w: %w", errBadMultipart, err)
		}
		if part.FileName() != "" {
			return part, part.Header.Get("Content-Type"), part.FileName(), nil
		}
	}
}
