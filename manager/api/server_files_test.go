// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// filesBaseURL is the public base URL of the file endpoints of the tests.
const filesBaseURL = "https://files.example.com"

// newFilesService creates a file service on the store with its content in memory. The
// memory store cannot pre-sign: every URL is one of the file endpoints.
func newFilesService(t *testing.T, engine store.Engine, c clock.PassiveClock) *files.Service {
	t.Helper()
	svc, err := files.NewService(engine, files.NewMemoryObjectStore(), engine, c, files.Config{
		PublicBaseURL:         filesBaseURL,
		SigningKey:            files.Secret(strings.Repeat("k", files.MinSigningKeyLength)),
		MaxFirmwareBytes:      64,
		MaxStationUploadBytes: 32,
		DownloadMode:          files.URLModePresigned,
		OperatorUploadMode:    files.URLModePresigned,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Diagnostics: 720 * time.Hour, Log: 720 * time.Hour, Export: 720 * time.Hour, Pending: 48 * time.Hour},
	})
	require.NoError(t, err)
	return svc
}

// newFilesProvider hands out a file service of newFilesService.
func newFilesProvider(t *testing.T, engine store.Engine, c clock.PassiveClock) *files.Provider {
	t.Helper()
	provider, err := files.NewProvider(newFilesService(t, engine, c))
	require.NoError(t, err)
	return provider
}

// The orgs of the file tests: P is a tenant with the tenants C1 and C2 below it, X a
// tenant on its own.
const (
	orgP  = "0193b2c4-0000-7000-8000-0000000000d1"
	orgC1 = "0193b2c4-0000-7000-8000-0000000000d2"
	orgC2 = "0193b2c4-0000-7000-8000-0000000000d3"
	orgX  = "0193b2c4-0000-7000-8000-0000000000d4"

	stationOfC1 = "cc01.CP001"
)

// fileTenants is a multi mode manager with the tenants P, C1, C2 and X and a file
// service in memory.
type fileTenants struct {
	engine *inmemory.Store
	clock  *clockTest.FakePassiveClock
	scoper *tenancy.Scoper
	files  *files.Service
	router *chi.Mux
}

func newFileTenants(t *testing.T) *fileTenants {
	t.Helper()
	ctx := context.Background()
	c := clockTest.NewFakePassiveClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	engine := inmemory.NewStore(c)
	parent := orgP
	for _, tenant := range []*store.Tenant{
		{OrgId: orgP, Path: store.OrgPathLabel(orgP), Slug: "tenant-p", OrgKey: "pppp"},
		{OrgId: orgC1, ParentId: &parent, Path: store.OrgPathLabel(orgP) + "." + store.OrgPathLabel(orgC1), Slug: "tenant-c1", OrgKey: "cc01"},
		{OrgId: orgC2, ParentId: &parent, Path: store.OrgPathLabel(orgP) + "." + store.OrgPathLabel(orgC2), Slug: "tenant-c2", OrgKey: "cc02"},
		{OrgId: orgX, Path: store.OrgPathLabel(orgX), Slug: "tenant-x", OrgKey: "xxxx"},
	} {
		require.NoError(t, engine.PutTenant(ctx, tenant))
	}
	require.NoError(t, engine.SetChargeStationAuth(ctx, stationOfC1, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgC1}))

	f := &fileTenants{
		engine: engine,
		clock:  c,
		scoper: &tenancy.Scoper{
			Mode:         tenancy.ModeMulti,
			Tenants:      engine,
			Resolver:     &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: testOrgId},
			DefaultOrgId: testOrgId,
		},
		files: newFilesService(t, engine, c),
	}
	provider, err := files.NewProvider(f.files)
	require.NoError(t, err)
	f.router = f.routerWith(t, provider)
	return f
}

// routerWith creates the router of an API server with the file service of the provider.
func (f *fileTenants) routerWith(t *testing.T, provider *files.Provider) *chi.Mux {
	t.Helper()
	domainEvents := &events.OutboxEmitter{Store: f.engine, Orgs: f.scoper.Resolver, Clock: f.clock, Product: events.Product}
	srv, err := api.NewServer(f.engine, f.clock, ocpi.NewOCPI(f.engine, nil, "GB", "TWK", testOrgId), domainEvents,
		api.WithScoper(f.scoper), api.WithFiles(provider))
	require.NoError(t, err)
	return routerOf(t, srv, f.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
}

func (f *fileTenants) serve(p *tenancy.Principal, method, target, body string) *fileAnswer {
	rr := serve(f.router, as(p, method, target, body))
	return &fileAnswer{Code: rr.Code, Body: rr.Body.String(), Header: rr.Header()}
}

// fileAnswer is what a file test reads of an answer.
type fileAnswer struct {
	Code   int
	Body   string
	Header http.Header
}

func (r *fileAnswer) file(t *testing.T) api.File {
	t.Helper()
	var out api.File
	require.NoError(t, json.Unmarshal([]byte(r.Body), &out), r.Body)
	return out
}

func (r *fileAnswer) page(t *testing.T) api.FilePage {
	t.Helper()
	var out api.FilePage
	require.NoError(t, json.Unmarshal([]byte(r.Body), &out), r.Body)
	return out
}

// createFirmware announces a firmware image of the org of the caller.
func (f *fileTenants) createFirmware(t *testing.T, p *tenancy.Principal, body string) api.FileUpload {
	t.Helper()
	rr := f.serve(p, http.MethodPost, "/files", body)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body)
	var out api.FileUpload
	require.NoError(t, json.Unmarshal([]byte(rr.Body), &out), rr.Body)
	assert.Equal(t, "/api/v0/files/"+out.File.Id, rr.Header.Get("Location"))
	assert.Equal(t, "no-store", rr.Header.Get("Cache-Control"))
	return out
}

// availableFirmware is a firmware image of the org of the caller with the content.
func (f *fileTenants) availableFirmware(t *testing.T, p *tenancy.Principal, content string) api.File {
	t.Helper()
	upload := f.createFirmware(t, p, `{"kind":"firmware","fileName":"fw-1.2.bin","metadata":{"version":"1.2"}}`)
	available, err := f.files.ReceiveUpload(context.Background(), upload.File.Id, strings.NewReader(content), "", "")
	require.NoError(t, err)
	require.Equal(t, store.FileStatusAvailable, available.Status)
	return upload.File
}

// stationUpload is an available upload of the kind of a charge station of C1.
func (f *fileTenants) stationUpload(t *testing.T, kind store.FileKind) *store.FileRecord {
	t.Helper()
	ctx := context.Background()
	pending, err := f.files.CreateStationUpload(ctx, orgC1, stationOfC1, kind, "0193b2c4-0000-7000-8000-00000000c0de")
	require.NoError(t, err)
	available, err := f.files.ReceiveUpload(ctx, pending.Id, strings.NewReader("diagnostics"), "text/plain", "diag.txt")
	require.NoError(t, err)
	return available
}

// export is an export of the data of C1.
func (f *fileTenants) export(t *testing.T) *store.FileRecord {
	t.Helper()
	export, err := f.files.WriteManagedFile(context.Background(), files.ManagedFile{OrgId: orgC1, Kind: store.FileKindExport, FileName: "export.zip"},
		func(_ context.Context, w io.Writer) error {
			_, err := io.WriteString(w, "exported")
			return err
		})
	require.NoError(t, err)
	return export
}

func fileIds(page api.FilePage) []string {
	out := make([]string, len(page.Items))
	for i, item := range page.Items {
		out[i] = item.Id
	}
	return out
}

func TestFirmwareIsInheritedByTheOrgsBelowItsOwner(t *testing.T) {
	f := newFileTenants(t)
	callerOfP := callerOf(orgP, tenancy.OrgScopeSubtree)
	callerOfC1 := callerOf(orgC1, tenancy.OrgScopeSelf)
	callerOfC2 := callerOf(orgC2, tenancy.OrgScopeSelf)
	callerOfX := callerOf(orgX, tenancy.OrgScopeSelf)

	firmwareOfP := f.availableFirmware(t, callerOfP, "firmware of P")
	firmwareOfC1 := f.availableFirmware(t, callerOfC1, "firmware of C1")

	t.Run("an org below lists and reads the firmware of P as inherited", func(t *testing.T) {
		for _, caller := range []*tenancy.Principal{callerOfC1, callerOfC2} {
			rr := f.serve(caller, http.MethodGet, "/files", "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body)
			page := rr.page(t)
			require.Contains(t, fileIds(page), firmwareOfP.Id)
			for _, item := range page.Items {
				assert.Equal(t, item.OwnerOrgId != caller.OrgId, item.Inherited, item.Id)
				assert.Nil(t, item.DownloadUrl, "a list hands out no URL")
			}

			rr = f.serve(caller, http.MethodGet, "/files/"+firmwareOfP.Id, "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body)
			got := rr.file(t)
			assert.True(t, got.Inherited)
			assert.Equal(t, orgP, got.OwnerOrgId)
			assert.Equal(t, api.FileStatusAvailable, got.Status)
			require.NotNil(t, got.DownloadUrl)
			assert.True(t, strings.HasPrefix(*got.DownloadUrl, filesBaseURL+"/d/"), *got.DownloadUrl)
			assert.Equal(t, "no-store", rr.Header.Get("Cache-Control"))
			assert.JSONEq(t, `{"version":"1.2"}`, string(*got.Metadata))
		}
	})

	t.Run("includeInherited=false leaves it out", func(t *testing.T) {
		rr := f.serve(callerOfC1, http.MethodGet, "/files?includeInherited=false", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.Equal(t, []string{firmwareOfC1.Id}, fileIds(rr.page(t)))
	})

	t.Run("an org below can neither complete nor delete it", func(t *testing.T) {
		for _, target := range []struct{ method, path string }{
			{http.MethodDelete, "/files/" + firmwareOfP.Id},
			{http.MethodPost, "/files/" + firmwareOfP.Id + ":complete"},
		} {
			rr := f.serve(callerOfC1, target.method, target.path, "")
			require.Equal(t, http.StatusForbidden, rr.Code, rr.Body)
			assert.JSONEq(t, `{"status":"Forbidden","error":"inherited_file_read_only"}`, rr.Body)
		}
		stored, err := f.engine.GetFile(context.Background(), firmwareOfP.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, stored.Status)
	})

	t.Run("an org next to the owner or on its own never sees it", func(t *testing.T) {
		rr := f.serve(callerOfX, http.MethodGet, "/files/"+firmwareOfP.Id, "")
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
		rr = f.serve(callerOfX, http.MethodGet, "/files", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.Empty(t, rr.page(t).Items)

		rr = f.serve(callerOfC2, http.MethodGet, "/files/"+firmwareOfC1.Id, "")
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
		rr = f.serve(callerOfC2, http.MethodDelete, "/files/"+firmwareOfC1.Id, "")
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
	})

	t.Run("the subtree caller of P manages the firmware of C1 as its own", func(t *testing.T) {
		rr := f.serve(callerOfP, http.MethodGet, "/files", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		page := rr.page(t)
		assert.ElementsMatch(t, []string{firmwareOfP.Id, firmwareOfC1.Id}, fileIds(page))
		for _, item := range page.Items {
			assert.False(t, item.Inherited)
		}
		rr = f.serve(callerOfP, http.MethodGet, "/files/"+firmwareOfC1.Id+"?orgId="+orgC1, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.NotNil(t, rr.file(t).DownloadUrl)
		// an org outside its scope is answered like one that does not exist
		rr = f.serve(callerOfP, http.MethodGet, "/files/"+firmwareOfC1.Id+"?orgId="+orgX, "")
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)

		rr = f.serve(callerOfP, http.MethodDelete, "/files/"+firmwareOfC1.Id, "")
		require.Equal(t, http.StatusNoContent, rr.Code, rr.Body)
		rr = f.serve(callerOfC1, http.MethodGet, "/files/"+firmwareOfC1.Id, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		deleted := rr.file(t)
		assert.Equal(t, api.FileStatusDeleted, deleted.Status)
		assert.Nil(t, deleted.DownloadUrl, "no URL for a deleted file")
		// deleting it again does nothing
		rr = f.serve(callerOfC1, http.MethodDelete, "/files/"+firmwareOfC1.Id, "")
		assert.Equal(t, http.StatusNoContent, rr.Code, rr.Body)
	})
}

func TestDiagnosticsAndLogsStayWithTheirOrg(t *testing.T) {
	f := newFileTenants(t)
	diagnostics := f.stationUpload(t, store.FileKindDiagnostics)

	t.Run("C1 and the subtree caller of P see them", func(t *testing.T) {
		for _, caller := range []*tenancy.Principal{callerOf(orgC1, tenancy.OrgScopeSelf), callerOf(orgP, tenancy.OrgScopeSubtree)} {
			rr := f.serve(caller, http.MethodGet, "/files?kind=diagnostics&chargeStationId="+stationOfC1, "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body)
			page := rr.page(t)
			require.Equal(t, []string{diagnostics.Id}, fileIds(page))
			item := page.Items[0]
			assert.Equal(t, api.FileKindDiagnostics, item.Kind)
			assert.False(t, item.Inherited)
			assert.Equal(t, stationOfC1, *item.ChargeStationId)
			assert.Equal(t, "0193b2c4-0000-7000-8000-00000000c0de", *item.CommandId)
			assert.Equal(t, "diag.txt", item.FileName)

			rr = f.serve(caller, http.MethodGet, "/files?chargeStationId=cc01.OTHER", "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body)
			assert.Empty(t, rr.page(t).Items)
		}
	})

	t.Run("an org next to it never sees them, also not as inherited", func(t *testing.T) {
		callerOfC2 := callerOf(orgC2, tenancy.OrgScopeSelf)
		rr := f.serve(callerOfC2, http.MethodGet, "/files", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.Empty(t, rr.page(t).Items)
		rr = f.serve(callerOfC2, http.MethodGet, "/files?chargeStationId="+stationOfC1, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.Empty(t, rr.page(t).Items)
		rr = f.serve(callerOfC2, http.MethodGet, "/files/"+diagnostics.Id, "")
		assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
	})

	t.Run("an operator does not upload them", func(t *testing.T) {
		for _, kind := range []string{"diagnostics", "log", "export"} {
			rr := f.serve(callerOf(orgC1, tenancy.OrgScopeSelf), http.MethodPost, "/files", `{"kind":"`+kind+`","fileName":"x.txt"}`)
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body)
			assert.Contains(t, rr.Body, `"field":"kind"`)
		}
	})
}

func TestExportsAreNotReachedThroughTheFileOperations(t *testing.T) {
	f := newFileTenants(t)
	export := f.export(t)
	firmware := f.availableFirmware(t, callerOf(orgC1, tenancy.OrgScopeSelf), "firmware")

	sensitive := callerOf(orgC1, tenancy.OrgScopeSelf)
	require.True(t, sensitive.Has(tenancy.PermMessageLogReadSensitive))
	for _, caller := range []*tenancy.Principal{sensitive, callerOf(orgP, tenancy.OrgScopeSubtree)} {
		rr := f.serve(caller, http.MethodGet, "/files", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.Equal(t, []string{firmware.Id}, fileIds(rr.page(t)))

		for _, target := range []struct{ method, path string }{
			{http.MethodGet, "/files/" + export.Id},
			{http.MethodPost, "/files/" + export.Id + ":complete"},
			{http.MethodDelete, "/files/" + export.Id},
		} {
			rr := f.serve(caller, target.method, target.path, "")
			assert.Equal(t, http.StatusNotFound, rr.Code, "%s %s: %s", target.method, target.path, rr.Body)
			assert.JSONEq(t, notFoundBody, rr.Body)
		}
	}
	stored, err := f.engine.GetFile(context.Background(), export.Id)
	require.NoError(t, err)
	assert.Equal(t, store.FileStatusAvailable, stored.Status, "the export is not deleted")
}

func TestListOfFilesIsPagedWithoutTheExports(t *testing.T) {
	f := newFileTenants(t)
	caller := callerOf(orgC1, tenancy.OrgScopeSelf)
	var want []string
	for i := 0; i < 3; i++ {
		want = append([]string{f.availableFirmware(t, caller, "firmware").Id}, want...)
		f.clock.SetTime(f.clock.Now().Add(time.Second))
		// exports between the files, which the pages skip
		f.export(t)
		f.clock.SetTime(f.clock.Now().Add(time.Second))
	}

	rr := f.serve(caller, http.MethodGet, "/files?limit=2", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body)
	first := rr.page(t)
	assert.Equal(t, want[:2], fileIds(first))
	require.NotNil(t, first.NextCursor)

	rr = f.serve(caller, http.MethodGet, "/files?limit=2&cursor="+*first.NextCursor, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body)
	second := rr.page(t)
	assert.Equal(t, want[2:], fileIds(second))
	assert.Nil(t, second.NextCursor)
	assert.Contains(t, rr.Body, `"nextCursor":null`)

	rr = f.serve(caller, http.MethodGet, "/files?cursor=not-a-cursor", "")
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body)
}

func TestFirmwareUploadIsCompletedAfterAPutToItsURL(t *testing.T) {
	ctx := context.Background()
	f := newFileTenants(t)
	caller := callerOf(orgC1, tenancy.OrgScopeSelf)
	content := "the firmware image"
	sum := sha256.Sum256([]byte(content))
	hexSum := hex.EncodeToString(sum[:])

	upload := f.createFirmware(t, caller, `{"kind":"firmware","fileName":"fw.bin","contentType":"application/octet-stream","sizeBytes":18,"sha256":"`+strings.ToUpper(hexSum)+`"}`)
	assert.Equal(t, http.MethodPut, upload.Upload.Method)
	assert.True(t, strings.HasPrefix(upload.Upload.Url, filesBaseURL+"/u/"), upload.Upload.Url)
	assert.Equal(t, map[string]string{}, upload.Upload.Headers)
	assert.Equal(t, f.clock.Now().Add(15*time.Minute), upload.Upload.ExpiresAt.UTC())
	assert.Equal(t, api.FileStatusPending, upload.File.Status)
	assert.Equal(t, orgC1, upload.File.OwnerOrgId)
	assert.Equal(t, hexSum, *upload.File.Sha256)

	t.Run("the content has not arrived", func(t *testing.T) {
		rr := f.serve(caller, http.MethodPost, "/files/"+upload.File.Id+":complete", "")
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body)
		assert.Contains(t, rr.Body, "upload_missing")
	})

	// the PUT to a pre-signed URL stores the object
	stored, err := f.engine.GetFile(ctx, upload.File.Id)
	require.NoError(t, err)
	_, err = f.files.Objects.Put(ctx, stored.ObjectKey, strings.NewReader(content), int64(len(content)), "application/octet-stream")
	require.NoError(t, err)

	rr := f.serve(caller, http.MethodPost, "/files/"+upload.File.Id+":complete", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body)
	completed := rr.file(t)
	assert.Equal(t, api.FileStatusAvailable, completed.Status)
	assert.Equal(t, int64(len(content)), *completed.SizeBytes)
	assert.NotNil(t, completed.UploadedAt)
	assert.Nil(t, completed.DownloadUrl)

	// once more: the file as it is
	rr = f.serve(caller, http.MethodPost, "/files/"+upload.File.Id+":complete", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body)

	t.Run("other content fails the file", func(t *testing.T) {
		other := f.createFirmware(t, caller, `{"kind":"firmware","fileName":"fw.bin","sha256":"`+hexSum+`"}`)
		stored, err := f.engine.GetFile(ctx, other.File.Id)
		require.NoError(t, err)
		_, err = f.files.Objects.Put(ctx, stored.ObjectKey, strings.NewReader("other content"), -1, "")
		require.NoError(t, err)
		rr := f.serve(caller, http.MethodPost, "/files/"+other.File.Id+":complete", "")
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body)
		assert.Contains(t, rr.Body, "content_mismatch")
		rr = f.serve(caller, http.MethodPost, "/files/"+other.File.Id+":complete", "")
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body)
		assert.Contains(t, rr.Body, "upload_not_accepted")
	})
}

func TestFirmwareUploadIsRefused(t *testing.T) {
	f := newFileTenants(t)
	caller := callerOf(orgC1, tenancy.OrgScopeSelf)
	for name, tt := range map[string]struct {
		body     string
		wantCode int
		want     string
	}{
		"larger than firmware may be":     {`{"kind":"firmware","fileName":"fw.bin","sizeBytes":65}`, http.StatusRequestEntityTooLarge, `{"status":"Request Entity Too Large","error":"file_too_large: sizeBytes is larger than a firmware image may be"}`},
		"without a file name":             {`{"kind":"firmware","fileName":""}`, http.StatusBadRequest, ""},
		"with a SHA-256 that is none":     {`{"kind":"firmware","fileName":"fw.bin","sha256":"abc"}`, http.StatusUnprocessableEntity, `{"status":"invalid","errors":[{"field":"file","reason":"the SHA-256 is not 64 hex digits"}]}`},
		"with metadata that is no object": {`{"kind":"firmware","fileName":"fw.bin","metadata":[1]}`, http.StatusBadRequest, ""},
		"for an org outside the scope":    {`{"kind":"firmware","fileName":"fw.bin","orgId":"` + orgX + `"}`, http.StatusNotFound, notFoundBody},
	} {
		t.Run(name, func(t *testing.T) {
			rr := f.serve(caller, http.MethodPost, "/files", tt.body)
			require.Equal(t, tt.wantCode, rr.Code, rr.Body)
			if tt.want != "" {
				assert.JSONEq(t, tt.want, rr.Body)
			}
		})
	}
	page, _, err := f.engine.ListFiles(context.Background(), store.FileFilter{OrgIds: []string{orgC1, orgX}})
	require.NoError(t, err)
	assert.Empty(t, page, "no file was created")
}

func TestFilesOfASuspendedTenant(t *testing.T) {
	f := newFileTenants(t)
	caller := callerOf(orgC1, tenancy.OrgScopeSelf)
	firmware := f.availableFirmware(t, caller, "firmware")
	pending := f.createFirmware(t, caller, `{"kind":"firmware","fileName":"fw.bin"}`)
	setStatus(t, f.engine, f.scoper, orgC1, store.TenantStatusSuspended)

	t.Run("its files are read, with a download URL", func(t *testing.T) {
		rr := f.serve(caller, http.MethodGet, "/files/"+firmware.Id, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.NotNil(t, rr.file(t).DownloadUrl)
		rr = f.serve(caller, http.MethodGet, "/files", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body)
		assert.Len(t, rr.page(t).Items, 2)
	})

	t.Run("nothing is created, completed or deleted", func(t *testing.T) {
		for _, target := range []struct{ method, path, body string }{
			{http.MethodPost, "/files", `{"kind":"firmware","fileName":"fw.bin"}`},
			{http.MethodPost, "/files/" + pending.File.Id + ":complete", ""},
			{http.MethodDelete, "/files/" + firmware.Id, ""},
		} {
			for _, p := range []*tenancy.Principal{caller, callerOf(orgP, tenancy.OrgScopeSubtree)} {
				body := target.body
				if body != "" && p.OrgId == orgP {
					body = `{"kind":"firmware","fileName":"fw.bin","orgId":"` + orgC1 + `"}`
				}
				rr := f.serve(p, target.method, target.path, body)
				require.Equal(t, http.StatusForbidden, rr.Code, "%s %s: %s", target.method, target.path, rr.Body)
				assert.JSONEq(t, suspendedBody, rr.Body)
			}
		}
		stored, err := f.engine.GetFile(context.Background(), firmware.Id)
		require.NoError(t, err)
		assert.Equal(t, store.FileStatusAvailable, stored.Status)
	})
}

// setStatus changes the status of a tenant like the control plane does: a tenant is
// cancelled before its purge begins.
func setStatus(t *testing.T, engine *inmemory.Store, scoper *tenancy.Scoper, orgId string, status store.TenantStatus) {
	t.Helper()
	ctx := context.Background()
	defer scoper.Resolver.Invalidate(orgId)
	if !status.Purged() {
		found, err := engine.SetTenantStatus(ctx, orgId, status)
		require.NoError(t, err)
		require.True(t, found)
		return
	}
	_, err := engine.SetTenantStatus(ctx, orgId, store.TenantStatusCancelled)
	require.NoError(t, err)
	require.NoError(t, engine.BeginTenantPurge(ctx, orgId))
	if status == store.TenantStatusPurged {
		require.NoError(t, engine.FinishTenantPurge(ctx, orgId))
	}
}

func TestFilesOfATenantThatIsPurgedAreNotReached(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusPurging, store.TenantStatusPurged} {
		t.Run(string(status), func(t *testing.T) {
			f := newFileTenants(t)
			firmwareOfP := f.availableFirmware(t, callerOf(orgP, tenancy.OrgScopeSubtree), "firmware of P")
			firmwareOfC1 := f.availableFirmware(t, callerOf(orgC1, tenancy.OrgScopeSelf), "firmware of C1")

			// C1 is purged: nobody reaches its files, and it reaches nothing
			setStatus(t, f.engine, f.scoper, orgC1, status)
			for _, caller := range []*tenancy.Principal{callerOf(orgC1, tenancy.OrgScopeSelf), callerOf(orgP, tenancy.OrgScopeSubtree)} {
				rr := f.serve(caller, http.MethodGet, "/files/"+firmwareOfC1.Id, "")
				assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
				rr = f.serve(caller, http.MethodDelete, "/files/"+firmwareOfC1.Id, "")
				assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
			}
			rr := f.serve(callerOf(orgC1, tenancy.OrgScopeSelf), http.MethodGet, "/files/"+firmwareOfP.Id, "")
			assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
			rr = f.serve(callerOf(orgC1, tenancy.OrgScopeSelf), http.MethodGet, "/files", "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body)
			assert.Empty(t, rr.page(t).Items)

			// P is purged: the orgs below it inherit nothing from it any more
			setStatus(t, f.engine, f.scoper, orgP, status)
			callerOfC2 := callerOf(orgC2, tenancy.OrgScopeSelf)
			rr = f.serve(callerOfC2, http.MethodGet, "/files/"+firmwareOfP.Id, "")
			assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body)
			rr = f.serve(callerOfC2, http.MethodGet, "/files", "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body)
			assert.Empty(t, rr.page(t).Items)
		})
	}
}

func TestFileOperationsWithoutAFileService(t *testing.T) {
	f := newFileTenants(t)
	caller := callerOf(orgC1, tenancy.OrgScopeSelf)
	fileId := "0193b2c4-0000-7000-8000-000000000001"
	operations := []struct{ method, path, body string }{
		{http.MethodGet, "/files", ""},
		{http.MethodPost, "/files", `{"kind":"firmware","fileName":"fw.bin"}`},
		{http.MethodGet, "/files/" + fileId, ""},
		{http.MethodPost, "/files/" + fileId + ":complete", ""},
		{http.MethodDelete, "/files/" + fileId, ""},
	}

	t.Run("files are not enabled", func(t *testing.T) {
		router := f.routerWith(t, nil)
		for _, op := range operations {
			rr := serve(router, as(caller, op.method, op.path, op.body))
			require.Equal(t, http.StatusNotImplemented, rr.Code, "%s %s: %s", op.method, op.path, rr.Body.String())
			assert.Empty(t, rr.Header().Get("Retry-After"))
		}
	})

	t.Run("the file service waits for a secret", func(t *testing.T) {
		provider, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) {
			return nil, errors.New("vault has no secret signing-key")
		}, errors.New("vault has no secret signing-key"))
		require.NoError(t, err)
		router := f.routerWith(t, provider)
		for _, op := range operations {
			rr := serve(router, as(caller, op.method, op.path, op.body))
			require.Equal(t, http.StatusServiceUnavailable, rr.Code, "%s %s: %s", op.method, op.path, rr.Body.String())
			assert.Equal(t, api.FileServiceRetryAfter, rr.Header().Get("Retry-After"))
			assert.JSONEq(t, `{"status":"Service Unavailable","error":"the file service is not ready"}`, rr.Body.String())
		}
	})
}

// pendingFirmware announces a firmware image of the org through the router and returns
// its id.
func (m *multiTenant) pendingFirmware(t *testing.T, r http.Handler, orgId string) string {
	t.Helper()
	rr := serve(r, as(callerOf(orgId, tenancy.OrgScopeSelf), http.MethodPost, "/files", `{"kind":"firmware","fileName":"fw.bin"}`))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var out api.FileUpload
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out.File.Id
}
