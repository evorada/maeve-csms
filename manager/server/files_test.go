// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The file endpoints of the tests: the tenant P with the tenant C1 below it, and the
// charge station of C1 that uploads its diagnostics.
const (
	filesBaseURL = "https://files.example.com"
	orgP         = "0193b2c4-0000-7000-8000-0000000000d1"
	orgC1        = "0193b2c4-0000-7000-8000-0000000000d2"
	stationOfC1  = "cc01.CP001"
	commandOfC1  = "0193b2c4-0000-7000-8000-00000000c0de"
	// stationLimit is the most bytes of a file that a charge station uploads
	stationLimit = 32
)

var filesSigningKey = files.Secret(strings.Repeat("s", files.MinSigningKeyLength))

func filesConfig(operatorUploadMode files.URLMode) files.Config {
	return files.Config{
		PublicBaseURL:         filesBaseURL,
		SigningKey:            filesSigningKey,
		MaxFirmwareBytes:      1 << 10,
		MaxStationUploadBytes: stationLimit,
		DownloadMode:          files.URLModePresigned,
		OperatorUploadMode:    operatorUploadMode,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Export: 720 * time.Hour, Pending: 48 * time.Hour},
	}
}

// fileEndpoints is the handler of the file endpoints on a file service in memory.
type fileEndpoints struct {
	engine  *inmemory.Store
	files   *files.Service
	handler http.Handler
}

func newFileEndpoints(t *testing.T) *fileEndpoints {
	t.Helper()
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	parent := orgP
	for _, tenant := range []*store.Tenant{
		{OrgId: orgP, Path: store.OrgPathLabel(orgP), Slug: "tenant-p", OrgKey: "pppp"},
		{OrgId: orgC1, ParentId: &parent, Path: store.OrgPathLabel(orgP) + "." + store.OrgPathLabel(orgC1), Slug: "tenant-c1", OrgKey: "cc01"},
	} {
		require.NoError(t, engine.PutTenant(ctx, tenant))
	}
	svc, err := files.NewService(engine, files.NewMemoryObjectStore(), engine, clock.RealClock{}, filesConfig(files.URLModeEndpoint))
	require.NoError(t, err)
	provider, err := files.NewProvider(svc)
	require.NoError(t, err)
	return &fileEndpoints{engine: engine, files: svc, handler: server.NewFilesHandler(provider)}
}

// pathOf returns the path of a URL of the file endpoints.
func pathOf(t *testing.T, endpointURL string) string {
	t.Helper()
	path, ok := strings.CutPrefix(endpointURL, filesBaseURL)
	require.True(t, ok, endpointURL)
	return path
}

// stationUpload returns a pending upload of the charge station of C1 and the path of its
// upload URL.
func (e *fileEndpoints) stationUpload(t *testing.T) (*store.FileRecord, string) {
	t.Helper()
	ctx := context.Background()
	f, err := e.files.CreateStationUpload(ctx, orgC1, stationOfC1, store.FileKindDiagnostics, commandOfC1)
	require.NoError(t, err)
	uploadURL, err := e.files.StationUploadURL(ctx, f, store.TransferProtocolHTTPS, time.Hour)
	require.NoError(t, err)
	return f, pathOf(t, uploadURL)
}

// available returns a file of C1 with the content and the path of its download URL.
func (e *fileEndpoints) available(t *testing.T, content string) (*store.FileRecord, string) {
	t.Helper()
	f, uploadPath := e.stationUpload(t)
	rr := e.send(http.MethodPut, uploadPath, content, nil)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	return e.downloadable(t, f)
}

// downloadable returns the file as it is stored and the path of its download URL.
func (e *fileEndpoints) downloadable(t *testing.T, f *store.FileRecord) (*store.FileRecord, string) {
	t.Helper()
	ctx := context.Background()
	stored, err := e.engine.GetFile(ctx, f.Id)
	require.NoError(t, err)
	downloadURL, err := e.files.DownloadURL(ctx, stored, files.DownloadOptions{TTL: time.Hour, ForOrgId: stored.OrgId})
	require.NoError(t, err)
	return stored, pathOf(t, downloadURL)
}

func (e *fileEndpoints) send(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for name, value := range header {
		req.Header.Set(name, value)
	}
	rr := httptest.NewRecorder()
	e.handler.ServeHTTP(rr, req)
	return rr
}

// multipartBody returns a multipart/form-data body with a field and then a file, and
// its content type.
func multipartBody(t *testing.T, fileName, content string) (string, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("comment", "diagnostics of today"))
	if fileName != "" {
		part, err := writer.CreateFormFile("file", fileName)
		require.NoError(t, err)
		_, err = io.WriteString(part, content)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return body.String(), writer.FormDataContentType()
}

func (e *fileEndpoints) status(t *testing.T, fileId string) store.FileStatus {
	t.Helper()
	f, err := e.engine.GetFile(context.Background(), fileId)
	require.NoError(t, err)
	return f.Status
}

func TestFileEndpointTakesAnUpload(t *testing.T) {
	e := newFileEndpoints(t)

	t.Run("a PUT of the content", func(t *testing.T) {
		f, path := e.stationUpload(t)
		rr := e.send(http.MethodPut, path, "the diagnostics", map[string]string{"Content-Type": "text/plain"})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Empty(t, rr.Body.String())
		assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))

		stored, err := e.engine.GetFile(context.Background(), f.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, stored.Status)
		assert.Equal(t, int64(len("the diagnostics")), *stored.SizeBytes)
		assert.Equal(t, "text/plain", *stored.ContentType)

		// the file takes one upload
		rr = e.send(http.MethodPut, path, "again", nil)
		assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	})

	t.Run("a multipart POST keeps the name of its file part", func(t *testing.T) {
		f, path := e.stationUpload(t)
		body, contentType := multipartBody(t, "station-diag.tar.gz", "the diagnostics")
		rr := e.send(http.MethodPost, path, body, map[string]string{"Content-Type": contentType})
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

		stored, err := e.engine.GetFile(context.Background(), f.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, stored.Status)
		assert.Equal(t, "station-diag.tar.gz", stored.FileName)
		assert.Equal(t, int64(len("the diagnostics")), *stored.SizeBytes)
	})

	t.Run("a multipart POST without a file part", func(t *testing.T) {
		f, path := e.stationUpload(t)
		body, contentType := multipartBody(t, "", "")
		rr := e.send(http.MethodPost, path, body, map[string]string{"Content-Type": contentType})
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Equal(t, store.FileStatusPending, e.status(t, f.Id), "the file still takes its upload")
	})

	t.Run("more than a file of the kind may have", func(t *testing.T) {
		f, path := e.stationUpload(t)
		rr := e.send(http.MethodPut, path, strings.Repeat("x", stationLimit+1), nil)
		require.Equal(t, http.StatusRequestEntityTooLarge, rr.Code, rr.Body.String())
		assert.Equal(t, store.FileStatusFailed, e.status(t, f.Id))

		f, path = e.stationUpload(t)
		body, contentType := multipartBody(t, "big.log", strings.Repeat("x", 128<<10))
		rr = e.send(http.MethodPost, path, body, map[string]string{"Content-Type": contentType})
		require.Equal(t, http.StatusRequestEntityTooLarge, rr.Code, rr.Body.String())
		assert.Equal(t, store.FileStatusFailed, e.status(t, f.Id))
	})

	t.Run("without content", func(t *testing.T) {
		f, path := e.stationUpload(t)
		rr := e.send(http.MethodPut, path, "", nil)
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Equal(t, store.FileStatusFailed, e.status(t, f.Id))
	})

	t.Run("content that is not what was announced", func(t *testing.T) {
		announced := int64(5)
		f, target, err := e.files.CreateFirmwareUpload(context.Background(), files.NewFile{OrgId: orgC1, FileName: "announced.bin", SizeBytes: &announced})
		require.NoError(t, err)
		rr := e.send(http.MethodPut, pathOf(t, target.URL), "six b.", nil)
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		assert.Equal(t, store.FileStatusFailed, e.status(t, f.Id))
	})

	t.Run("a token that is not one of an upload of this file", func(t *testing.T) {
		f, path := e.stationUpload(t)
		tampered := []byte(strings.TrimPrefix(path, "/u/"))
		if tampered[5] == 'A' {
			tampered[5] = 'B'
		} else {
			tampered[5] = 'A'
		}
		downloadToken, err := files.SignToken(filesSigningKey, f.Id, files.PurposeDownload, time.Now().Add(time.Hour))
		require.NoError(t, err)
		unknown, err := files.SignToken(filesSigningKey, "0193b2c4-0000-7000-8000-000000000404", files.PurposeUpload, time.Now().Add(time.Hour))
		require.NoError(t, err)
		for name, target := range map[string]string{
			"tampered":       "/u/" + string(tampered),
			"for a download": "/u/" + downloadToken,
			"unknown file":   "/u/" + unknown,
			"no token":       "/u/x",
		} {
			rr := e.send(http.MethodPut, target, "content", nil)
			assert.Equal(t, http.StatusNotFound, rr.Code, name)
		}
		assert.Equal(t, store.FileStatusPending, e.status(t, f.Id))
	})

	t.Run("an expired token", func(t *testing.T) {
		f, _ := e.stationUpload(t)
		token, err := files.SignToken(filesSigningKey, f.Id, files.PurposeUpload, time.Now().Add(-time.Second))
		require.NoError(t, err)
		rr := e.send(http.MethodPut, "/u/"+token, "content", nil)
		assert.Equal(t, http.StatusGone, rr.Code, rr.Body.String())
		assert.Equal(t, store.FileStatusPending, e.status(t, f.Id))
	})
}

func TestFileEndpointServesADownload(t *testing.T) {
	e := newFileEndpoints(t)
	content := "0123456789abcdefghij"
	sum := sha256.Sum256([]byte(content))
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	f, path := e.available(t, content)

	t.Run("the whole file", func(t *testing.T) {
		rr := e.send(http.MethodGet, path, "", nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, content, rr.Body.String())
		assert.True(t, strings.HasPrefix(rr.Header().Get("Content-Disposition"), "attachment; filename="), rr.Header().Get("Content-Disposition"))
		rr.Header().Del("Content-Disposition")
		assert.Equal(t, map[string]string{
			"Accept-Ranges":          "bytes",
			"Cache-Control":          "no-store",
			"Content-Length":         "20",
			"Content-Type":           "application/octet-stream",
			"Etag":                   etag,
			"X-Content-Type-Options": "nosniff",
		}, flatHeader(rr.Header()))
	})

	t.Run("its headers without the content", func(t *testing.T) {
		rr := e.send(http.MethodHead, path, "", nil)
		require.Equal(t, http.StatusOK, rr.Code)
		assert.Empty(t, rr.Body.String())
		assert.Equal(t, "20", rr.Header().Get("Content-Length"))
		assert.Equal(t, etag, rr.Header().Get("ETag"))
	})

	for name, tt := range map[string]struct {
		header       map[string]string
		wantCode     int
		wantBody     string
		wantRange    string
		wantLength   string
		wantNoLength bool
	}{
		"the first ten bytes":            {map[string]string{"Range": "bytes=0-9"}, http.StatusPartialContent, "0123456789", "bytes 0-9/20", "10", false},
		"from a byte to the end":         {map[string]string{"Range": "bytes=15-"}, http.StatusPartialContent, "fghij", "bytes 15-19/20", "5", false},
		"the last bytes":                 {map[string]string{"Range": "bytes=-3"}, http.StatusPartialContent, "hij", "bytes 17-19/20", "3", false},
		"to beyond the end":              {map[string]string{"Range": "bytes=18-99"}, http.StatusPartialContent, "ij", "bytes 18-19/20", "2", false},
		"more last bytes than there are": {map[string]string{"Range": "bytes=-99"}, http.StatusPartialContent, content, "bytes 0-19/20", "20", false},
		"after the end":                  {map[string]string{"Range": "bytes=20-"}, http.StatusRequestedRangeNotSatisfiable, "", "bytes */20", "", true},
		"several ranges":                 {map[string]string{"Range": "bytes=0-1,5-6"}, http.StatusOK, content, "", "20", false},
		"another unit":                   {map[string]string{"Range": "items=0-1"}, http.StatusOK, content, "", "20", false},
		"a range that is none":           {map[string]string{"Range": "bytes=9-1"}, http.StatusOK, content, "", "20", false},
		"of another version":             {map[string]string{"Range": "bytes=0-9", "If-Range": `"other"`}, http.StatusOK, content, "", "20", false},
		"of this version":                {map[string]string{"Range": "bytes=0-9", "If-Range": etag}, http.StatusPartialContent, "0123456789", "bytes 0-9/20", "10", false},
	} {
		t.Run(name, func(t *testing.T) {
			rr := e.send(http.MethodGet, path, "", tt.header)
			require.Equal(t, tt.wantCode, rr.Code, rr.Body.String())
			if !tt.wantNoLength {
				assert.Equal(t, tt.wantBody, rr.Body.String())
				assert.Equal(t, tt.wantLength, rr.Header().Get("Content-Length"))
			}
			assert.Equal(t, tt.wantRange, rr.Header().Get("Content-Range"))
		})
	}

	t.Run("an expired token", func(t *testing.T) {
		token, err := files.SignToken(filesSigningKey, f.Id, files.PurposeDownload, time.Now().Add(-time.Second))
		require.NoError(t, err)
		rr := e.send(http.MethodGet, "/d/"+token, "", nil)
		assert.Equal(t, http.StatusGone, rr.Code, rr.Body.String())
	})

	t.Run("a file that is not available", func(t *testing.T) {
		pending, _ := e.stationUpload(t)
		token, err := files.SignToken(filesSigningKey, pending.Id, files.PurposeDownload, time.Now().Add(time.Hour))
		require.NoError(t, err)
		rr := e.send(http.MethodGet, "/d/"+token, "", nil)
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

		deleted, deletedPath := e.available(t, "to be deleted")
		require.NoError(t, e.files.Delete(context.Background(), deleted.Id))
		rr = e.send(http.MethodGet, deletedPath, "", nil)
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	t.Run("an upload token", func(t *testing.T) {
		token, err := files.SignToken(filesSigningKey, f.Id, files.PurposeUpload, time.Now().Add(time.Hour))
		require.NoError(t, err)
		rr := e.send(http.MethodGet, "/d/"+token, "", nil)
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	})

	t.Run("an export", func(t *testing.T) {
		export, err := e.files.WriteManagedFile(context.Background(), files.ManagedFile{OrgId: orgC1, Kind: store.FileKindExport, FileName: "export.zip", ContentType: "application/zip"},
			func(_ context.Context, w io.Writer) error {
				_, err := io.WriteString(w, "the export")
				return err
			})
		require.NoError(t, err)
		_, exportPath := e.downloadable(t, export)
		rr := e.send(http.MethodGet, exportPath, "", nil)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "the export", rr.Body.String())
		assert.Equal(t, "application/zip", rr.Header().Get("Content-Type"))
	})
}

func flatHeader(header http.Header) map[string]string {
	out := make(map[string]string, len(header))
	for name := range header {
		out[name] = header.Get(name)
	}
	return out
}

// A suspended tenant keeps its charge stations working; the files of a tenant that is
// being purged are answered like files that do not exist.
func TestFileEndpointLooksOnlyAtThePurgeOfATenant(t *testing.T) {
	ctx := context.Background()
	e := newFileEndpoints(t)
	_, downloadPath := e.available(t, "content")
	_, uploadPath := e.stationUpload(t)
	_, laterUploadPath := e.stationUpload(t)

	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		found, err := e.engine.SetTenantStatus(ctx, orgC1, status)
		require.NoError(t, err)
		require.True(t, found)
		rr := e.send(http.MethodGet, downloadPath, "", nil)
		assert.Equal(t, http.StatusOK, rr.Code, "%s: %s", status, rr.Body.String())
	}
	rr := e.send(http.MethodPut, uploadPath, "diagnostics", nil)
	assert.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())

	require.NoError(t, e.engine.BeginTenantPurge(ctx, orgC1))
	rr = e.send(http.MethodGet, downloadPath, "", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	rr = e.send(http.MethodPut, laterUploadPath, "diagnostics", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	require.NoError(t, e.engine.FinishTenantPurge(ctx, orgC1))
	rr = e.send(http.MethodHead, downloadPath, "", nil)
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
}

// lockedBuffer is a log that the handler and the test share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog sends the log to a buffer until the test ends.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	logged := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logged
}

func TestFileEndpointWhileTheFileServiceIsNotReady(t *testing.T) {
	logged := captureLog(t)
	provider, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) {
		return nil, errors.New("vault has no secret files-signing-key")
	}, errors.New("vault has no secret files-signing-key"))
	require.NoError(t, err)
	handler := server.NewFilesHandler(provider)

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost} {
		target := "/d/sometoken"
		if method == http.MethodPut || method == http.MethodPost {
			target = "/u/sometoken"
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(method, target, strings.NewReader("content")))
		require.Equal(t, http.StatusServiceUnavailable, rr.Code, method)
		assert.Equal(t, api.FileServiceRetryAfter, rr.Header().Get("Retry-After"))
		assert.NotContains(t, rr.Body.String(), "vault")
	}
	assert.Contains(t, logged.String(), "vault has no secret files-signing-key")
	assert.NotContains(t, logged.String(), "sometoken")
}

// panickingFiles is a file store that panics when a file is read.
type panickingFiles struct {
	store.FileStore
}

func (panickingFiles) GetFile(context.Context, string) (*store.FileRecord, error) {
	panic("the file store broke")
}

func TestFileEndpointKeepsTheTokenOutOfTheLog(t *testing.T) {
	logged := captureLog(t)
	e := newFileEndpoints(t)
	f, downloadPath := e.available(t, "content")
	_, uploadPath := e.stationUpload(t)
	expired, err := files.SignToken(filesSigningKey, f.Id, files.PurposeDownload, time.Now().Add(-time.Second))
	require.NoError(t, err)
	paths := []string{downloadPath, uploadPath, "/d/" + expired}

	e.send(http.MethodGet, downloadPath+"?x=query-of-the-request", "", nil)
	e.send(http.MethodPut, uploadPath, strings.Repeat("x", stationLimit+1), nil)
	e.send(http.MethodGet, "/d/"+expired, "", nil)
	e.send(http.MethodGet, downloadPath+"/more", "", nil)

	// a request that panics is answered and logged without its token as well
	broken := *e.files
	broken.Store = panickingFiles{FileStore: e.engine}
	provider, err := files.NewProvider(&broken)
	require.NoError(t, err)
	rr := httptest.NewRecorder()
	server.NewFilesHandler(provider).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, downloadPath, nil))
	assert.Equal(t, http.StatusInternalServerError, rr.Code)

	log := logged.String()
	assert.Contains(t, log, "GET /d/{token}")
	assert.Contains(t, log, "PUT /u/{token}")
	assert.Contains(t, log, "the file store broke")
	assert.NotContains(t, log, "query-of-the-request")
	for _, path := range paths {
		token := path[len("/d/"):]
		assert.NotContains(t, log, token)
	}
}

// The way of a firmware image: an operator of P announces it and uploads it through the
// endpoint of the manager, completes it, and an operator of C1 below P gets it with a
// download URL, which serves the same bytes.
func TestFirmwareGoesFromTheOperatorToTheOrgBelowThroughTheFileEndpoints(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	parent := orgP
	for _, tenant := range []*store.Tenant{
		{OrgId: orgP, Path: store.OrgPathLabel(orgP), Slug: "tenant-p", OrgKey: "pppp"},
		{OrgId: orgC1, ParentId: &parent, Path: store.OrgPathLabel(orgP) + "." + store.OrgPathLabel(orgC1), Slug: "tenant-c1", OrgKey: "cc01"},
	} {
		require.NoError(t, engine.PutTenant(ctx, tenant))
	}
	svc, err := files.NewService(engine, files.NewMemoryObjectStore(), engine, clock.RealClock{}, filesConfig(files.URLModeEndpoint))
	require.NoError(t, err)
	provider, err := files.NewProvider(svc)
	require.NoError(t, err)
	platform, verifier := newPlatformVerifier(t)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	apiHandler := server.NewApiHandler(server.ApiDeps{
		Engine:   engine,
		Verifier: verifier,
		Scoper:   scoperOf(resolver),
		Events:   eventsOf(engine, resolver),
		Files:    provider,
	})
	filesHandler := server.NewFilesHandler(provider)
	operatorOfP := tokenOf(platform, orgP, tenancy.PermStationRead, tenancy.PermStationWrite)
	operatorOfC1 := tokenOf(platform, orgC1, tenancy.PermStationRead)

	content := strings.Repeat("firmware image ", 20)
	sum := sha256.Sum256([]byte(content))
	hexSum := hex.EncodeToString(sum[:])

	rr := request(apiHandler, http.MethodPost, "/api/v0/files", operatorOfP,
		`{"kind":"firmware","fileName":"charger-2.0.bin","sizeBytes":300,"sha256":"`+hexSum+`","metadata":{"version":"2.0"}}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var upload api.FileUpload
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &upload))
	require.Equal(t, http.MethodPut, upload.Upload.Method)

	req := httptest.NewRequest(upload.Upload.Method, pathOf(t, upload.Upload.Url), strings.NewReader(content))
	for name, value := range upload.Upload.Headers {
		req.Header.Set(name, value)
	}
	uploaded := httptest.NewRecorder()
	filesHandler.ServeHTTP(uploaded, req)
	require.Equal(t, http.StatusCreated, uploaded.Code, uploaded.Body.String())

	rr = request(apiHandler, http.MethodPost, "/api/v0/files/"+upload.File.Id+":complete", operatorOfP, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	rr = get(apiHandler, "/api/v0/files/"+upload.File.Id, operatorOfC1)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var inherited api.File
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &inherited))
	assert.True(t, inherited.Inherited)
	assert.Equal(t, api.FileStatusAvailable, inherited.Status)
	require.NotNil(t, inherited.DownloadUrl)

	downloaded := httptest.NewRecorder()
	filesHandler.ServeHTTP(downloaded, httptest.NewRequest(http.MethodGet, pathOf(t, *inherited.DownloadUrl), nil))
	require.Equal(t, http.StatusOK, downloaded.Code, downloaded.Body.String())
	assert.Equal(t, content, downloaded.Body.String())
	assert.Equal(t, `"`+hexSum+`"`, downloaded.Header().Get("ETag"))
	assert.Equal(t, `attachment; filename=charger-2.0.bin`, downloaded.Header().Get("Content-Disposition"))

	// the org below can neither complete nor delete it
	rr = request(apiHandler, http.MethodDelete, "/api/v0/files/"+upload.File.Id, tokenOf(platform, orgC1, tenancy.PermStationWrite), "")
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Forbidden","error":"inherited_file_read_only"}`, rr.Body.String())
}
