// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
	clocktesting "k8s.io/utils/clock/testing"
)

const (
	exportBaseURL = "https://files.example.com"
	unknownOrg    = "0193b2c4-0000-7000-8000-0000000000d4"
	unknownJob    = "0193b2c4-0000-7000-8000-00000000f0f0"
)

// exportTime is when the tests of the exports ask.
var exportTime = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

// exportFixture is a control plane with the tenants of addTenants, a file store in
// memory and the service that writes the exports to it, at exportTime.
type exportFixture struct {
	*fixture
	service *tenantdata.Service
	files   *files.Service
	objects *files.MemoryObjectStore
	clock   *clocktesting.FakeClock
}

func newExportFixture(t *testing.T) *exportFixture {
	t.Helper()
	f := &exportFixture{fixture: newFixture(t), clock: clocktesting.NewFakeClock(exportTime), objects: files.NewMemoryObjectStore()}
	f.addTenants(t)
	require.NoError(t, f.engine.SetChargeStationAuth(context.Background(), "aaaa.CP001", &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth, Base64SHA256Password: "SECRET-PASSWORD-HASH", OrgId: orgA,
	}))

	var err error
	f.files, err = files.NewService(f.engine, f.objects, f.engine, f.clock, files.Config{
		PublicBaseURL:         exportBaseURL,
		SigningKey:            files.Secret(strings.Repeat("k", files.MinSigningKeyLength)),
		MaxFirmwareBytes:      1 << 20,
		MaxStationUploadBytes: 1 << 20,
		DownloadMode:          files.URLModeEndpoint,
		OperatorUploadMode:    files.URLModeEndpoint,
		OperatorURLTTL:        15 * time.Minute,
		Retention:             files.Retention{Export: 720 * time.Hour, Pending: 48 * time.Hour},
	})
	require.NoError(t, err)
	provider, err := files.NewProvider(f.files)
	require.NoError(t, err)
	f.service, err = tenantdata.NewService(f.engine, provider, events.NopEmitter{}, f.clock, tenantdata.Config{})
	require.NoError(t, err)
	f.server.TenantData = f.service
	return f
}

// sensitive returns the token of a platform service that may manage tenants and see the
// identifiers of tokens.
func (f *fixture) sensitive() string {
	return f.token("svc:support", tenancy.PermTenantManage, tenancy.PermMessageLogReadSensitive)
}

func (f *fixture) postExport(token, orgId, body string) *httptest.ResponseRecorder {
	return f.do(http.MethodPost, "/tenants/"+orgId+":export", token, body)
}

func (f *fixture) getJob(token, orgId, jobId string) *httptest.ResponseRecorder {
	return f.do(http.MethodGet, "/tenants/"+orgId+"/jobs/"+jobId, token, "")
}

type jobAnswer struct {
	Id                string           `json:"id"`
	OrgId             string           `json:"org_id"`
	Kind              string           `json:"kind"`
	Status            string           `json:"status"`
	RequestedBy       string           `json:"requested_by"`
	Masked            *bool            `json:"masked"`
	CreatedAt         time.Time        `json:"created_at"`
	StartedAt         *time.Time       `json:"started_at"`
	CompletedAt       *time.Time       `json:"completed_at"`
	Error             *string          `json:"error"`
	Counts            map[string]int64 `json:"counts"`
	Sha256            *string          `json:"sha256"`
	SizeBytes         *int64           `json:"size_bytes"`
	DownloadUrl       *string          `json:"download_url"`
	DownloadExpiresAt *time.Time       `json:"download_expires_at"`
}

func jobOf(t *testing.T, rr *httptest.ResponseRecorder, status int) jobAnswer {
	t.Helper()
	require.Equal(t, status, rr.Code, rr.Body.String())
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	var answer jobAnswer
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
	return answer
}

// export asks for a masked export of the org as the provisioner and returns its job.
func (f *exportFixture) export(t *testing.T, orgId string) jobAnswer {
	t.Helper()
	return jobOf(t, f.postExport(f.provisioner(), orgId, ""), http.StatusAccepted)
}

// run runs the job of the manager once: one export is written.
func (f *exportFixture) run(t *testing.T) {
	t.Helper()
	ran, err := f.service.RunOnce(context.Background())
	require.NoError(t, err)
	require.True(t, ran)
}

func TestExportTenantMakesAJob(t *testing.T) {
	f := newExportFixture(t)

	rr := f.postExport(f.provisioner(), orgA, "")
	job := jobOf(t, rr, http.StatusAccepted)
	assert.Len(t, job.Id, 36)
	assert.Equal(t, orgA, job.OrgId)
	assert.Equal(t, "export", job.Kind)
	assert.Equal(t, "queued", job.Status)
	assert.Equal(t, "svc:provisioner", job.RequestedBy)
	assert.Equal(t, ptr(true), job.Masked)
	assert.Equal(t, exportTime, job.CreatedAt)

	// the job as it is answered while it waits: nothing of a result
	body := decode(t, rr)
	for _, member := range []string{"started_at", "completed_at", "error", "counts", "sha256", "size_bytes", "download_url", "download_expires_at"} {
		assert.NotContains(t, body, member)
	}
	assert.Empty(t, f.objects.Keys(), "the request does not wait for the export")

	t.Run("the same request again gets the same job", func(t *testing.T) {
		for name, again := range map[string]*httptest.ResponseRecorder{
			"no body":                     f.postExport(f.provisioner(), orgA, ""),
			"an empty document":           f.postExport(f.provisioner(), orgA, `{}`),
			"masked said":                 f.postExport(f.provisioner(), orgA, `{"unmasked":false}`),
			"masked as null":              f.postExport(f.provisioner(), orgA, `{"unmasked":null}`),
			"another service":             f.postExport(f.sensitive(), orgA, ""),
			"the org id in upper case":    f.postExport(f.provisioner(), strings.ToUpper(orgA), ""),
			"a member that is not known":  f.postExport(f.provisioner(), orgA, `{"format":"zip"}`),
			"the org of the token is not": f.postExport(f.token("svc:billing", tenancy.PermTenantManage), orgA, ""),
		} {
			same := jobOf(t, again, http.StatusAccepted)
			assert.Equal(t, job.Id, same.Id, name)
			assert.Equal(t, "svc:provisioner", same.RequestedBy, name)
		}
	})

	t.Run("each tenant has its own", func(t *testing.T) {
		other := f.export(t, orgB)
		assert.NotEqual(t, job.Id, other.Id)
		assert.Equal(t, orgB, other.OrgId)
	})

	t.Run("after the export has ended, a request makes a new job", func(t *testing.T) {
		f.run(t)
		next := f.export(t, orgA)
		assert.NotEqual(t, job.Id, next.Id)
		assert.Equal(t, "queued", next.Status)
	})
}

func TestExportTenantUnmasked(t *testing.T) {
	f := newExportFixture(t)
	const forbidden = `{"status":"Forbidden","error":"forbidden","field":"unmasked","message":"an unmasked export needs the permission cpms.message_log.read_sensitive"}`
	const inProgress = `{"status":"Conflict","error":"export_in_progress","field":"unmasked","message":"an export of the tenant with the other choice of masking is queued or running"}`

	// who may manage tenants may not see the identifiers of tokens for that alone
	rr := f.postExport(f.provisioner(), orgA, `{"unmasked":true}`)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.JSONEq(t, forbidden, rr.Body.String())
	_, err := f.engine.LatestTenantDataJob(context.Background(), orgA, store.TenantDataJobExport, nil)
	require.ErrorIs(t, err, store.ErrNotFound, "no job for a request that is refused")

	job := jobOf(t, f.postExport(f.sensitive(), orgA, `{"unmasked":true}`), http.StatusAccepted)
	assert.Equal(t, ptr(false), job.Masked)
	assert.Equal(t, "svc:support", job.RequestedBy)
	assert.Equal(t, job.Id, jobOf(t, f.postExport(f.sensitive(), orgA, `{"unmasked":true}`), http.StatusAccepted).Id)

	// while it waits, a masked export of the same tenant is another export
	for name, body := range map[string]string{"no body": "", "masked": `{"unmasked":false}`} {
		rr = f.postExport(f.provisioner(), orgA, body)
		assert.Equal(t, http.StatusConflict, rr.Code, name)
		assert.JSONEq(t, inProgress, rr.Body.String(), name)
	}
	// and the other way round
	masked := f.export(t, orgB)
	rr = f.postExport(f.sensitive(), orgB, `{"unmasked":true}`)
	assert.Equal(t, http.StatusConflict, rr.Code)
	assert.JSONEq(t, inProgress, rr.Body.String())
	// without the permission the caller does not learn that there is one
	rr = f.postExport(f.provisioner(), orgB, `{"unmasked":true}`)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	// the job says what it is, to whoever reads it
	assert.Equal(t, ptr(false), jobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK).Masked)
	assert.Equal(t, ptr(true), jobOf(t, f.getJob(f.provisioner(), orgB, masked.Id), http.StatusOK).Masked)

	// the file of the unmasked export is for those who may see the identifiers of tokens:
	// another caller gets the job, and no URL
	f.run(t)
	f.run(t)
	rr = f.getJob(f.provisioner(), orgA, job.Id)
	withoutURL := jobOf(t, rr, http.StatusOK)
	assert.Equal(t, "succeeded", withoutURL.Status)
	assert.NotNil(t, withoutURL.Sha256)
	assert.NotContains(t, decode(t, rr), "download_url")
	assert.NotContains(t, decode(t, rr), "download_expires_at")
	assert.NotNil(t, jobOf(t, f.getJob(f.sensitive(), orgA, job.Id), http.StatusOK).DownloadUrl)
	// a masked export is handed to every caller of the control plane
	assert.NotNil(t, jobOf(t, f.getJob(f.provisioner(), orgB, masked.Id), http.StatusOK).DownloadUrl)
	assert.NotNil(t, jobOf(t, f.getJob(f.sensitive(), orgB, masked.Id), http.StatusOK).DownloadUrl)
}

func TestExportTenantRefusesWhatItCannotDo(t *testing.T) {
	f := newExportFixture(t)
	invalid := func(field, message string) string {
		return `{"status":"Bad Request","error":"invalid_field","field":"` + field + `","message":"` + message + `"}`
	}
	const notFound = `{"status":"Not Found","error":"tenant_not_found"}`

	for name, test := range map[string]struct {
		orgId, body string
		status      int
		answer      string
	}{
		"an org id that is not a UUID":       {"acme", "", http.StatusBadRequest, invalid("org_id", "must be a UUID")},
		"an org id that is not valid first":  {"acme", `{"unmasked":"yes"}`, http.StatusBadRequest, invalid("org_id", "must be a UUID")},
		"a body that is not JSON":            {orgA, `unmasked`, http.StatusBadRequest, invalid("body", "must be a JSON document")},
		"a body that ends early":             {orgA, `{"unmasked":`, http.StatusBadRequest, invalid("body", "must be a JSON document")},
		"a list":                             {orgA, `[true]`, http.StatusBadRequest, invalid("body", "has the wrong JSON type")},
		"unmasked as a word":                 {orgA, `{"unmasked":"yes"}`, http.StatusBadRequest, invalid("unmasked", "has the wrong JSON type")},
		"unmasked as a number":               {orgA, `{"unmasked":1}`, http.StatusBadRequest, invalid("unmasked", "has the wrong JSON type")},
		"a body that is not valid, first":    {unknownOrg, `{"unmasked":1}`, http.StatusBadRequest, invalid("unmasked", "has the wrong JSON type")},
		"a body that is too large":           {orgA, `{"note":"` + strings.Repeat("x", 4096) + `"}`, http.StatusRequestEntityTooLarge, `{"status":"Request Entity Too Large","error":"too_large"}`},
		"a tenant that does not exist":       {unknownOrg, "", http.StatusNotFound, notFound},
		"unmasked, of a tenant that is not":  {unknownOrg, `{"unmasked":true}`, http.StatusNotFound, notFound},
		"an org that is above the tenants":   {orgTop, "", http.StatusAccepted, ""},
		"a tenant that is not of the caller": {orgOther, "", http.StatusAccepted, ""},
	} {
		rr := f.postExport(f.provisioner(), test.orgId, test.body)
		assert.Equal(t, test.status, rr.Code, name)
		if test.answer != "" {
			assert.JSONEq(t, test.answer, rr.Body.String(), name)
		}
		assert.Equal(t, "application/json", rr.Header().Get("Content-Type"), name)
	}
}

// Never block charging, and never keep the data of a tenant from it: the status of the
// tenant is not looked at.
func TestExportOfATenantThatIsSuspendedOrCancelled(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		f := newExportFixture(t)
		changed, err := f.engine.SetTenantStatus(context.Background(), orgA, status)
		require.NoError(t, err)
		require.True(t, changed)

		job := f.export(t, orgA)
		f.run(t)
		done := jobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK)
		assert.Equal(t, "succeeded", done.Status, string(status))
		assert.NotNil(t, done.DownloadUrl, string(status))
		assert.Equal(t, status, f.tenant(t, orgA).Status, "the export changes nothing of the tenant")
	}
}

func TestExportIsForThePlatformServicesThatMayManageTenants(t *testing.T) {
	f := newExportFixture(t)
	job := f.export(t, orgA)
	ofOrg := func(subject, orgId string, scope tenancy.OrgScope, perms ...string) string {
		claims := f.platform.Claims(time.Now())
		claims["sub"] = subject
		claims["org"] = orgId
		claims["org_scope"] = string(scope)
		claims["perms"] = append([]string{}, perms...)
		return f.platform.Sign(claims)
	}

	for name, refused := range map[string]struct {
		token  string
		status int
	}{
		"no token":                              {"", http.StatusUnauthorized},
		"not a token":                           {"garbage", http.StatusUnauthorized},
		"a person of the org":                   {ofOrg("user:alice", orgA, tenancy.OrgScopeSelf, tenancy.AllPermissions...), http.StatusForbidden},
		"a machine of the org":                  {ofOrg("machine:ci", orgA, tenancy.OrgScopeSelf, tenancy.AllPermissions...), http.StatusForbidden},
		"a service without the permission":      {f.token("svc:support", tenancy.PermMessageLogReadSensitive), http.StatusForbidden},
		"a service with every other permission": {ofOrg("svc:billing", orgA, tenancy.OrgScopeSubtree, tenancy.ManifestPermissions...), http.StatusForbidden},
	} {
		for what, rr := range map[string]*httptest.ResponseRecorder{
			"export":           f.postExport(refused.token, orgA, ""),
			"unmasked export":  f.postExport(refused.token, orgA, `{"unmasked":true}`),
			"job":              f.getJob(refused.token, orgA, job.Id),
			"unknown tenant":   f.postExport(refused.token, unknownOrg, ""),
			"invalid request":  f.postExport(refused.token, "acme", `{`),
			"job of no tenant": f.getJob(refused.token, unknownOrg, "x"),
		} {
			assert.Equal(t, refused.status, rr.Code, name+": "+what)
			if refused.status == http.StatusForbidden {
				assert.JSONEq(t, `{"status":"Forbidden","error":"forbidden"}`, rr.Body.String(), name+": "+what)
			}
			assert.NotContains(t, rr.Body.String(), job.Id, name+": "+what)
		}
	}

	// the permission to manage tenants is enough, and the org of the token does not matter
	for name, token := range map[string]string{
		"a service of the platform":      f.provisioner(),
		"a service of another tenant":    ofOrg("svc:billing", orgB, tenancy.OrgScopeSelf, tenancy.PermTenantManage),
		"a service of the tenant itself": ofOrg("svc:billing", orgA, tenancy.OrgScopeSelf, tenancy.PermTenantManage),
	} {
		assert.Equal(t, job.Id, jobOf(t, f.postExport(token, orgA, ""), http.StatusAccepted).Id, name)
		assert.Equal(t, job.Id, jobOf(t, f.getJob(token, orgA, job.Id), http.StatusOK).Id, name)
	}
}

func TestGetTenantDataJob(t *testing.T) {
	f := newExportFixture(t)
	job := f.export(t, orgA)

	t.Run("a job that waits", func(t *testing.T) {
		rr := f.getJob(f.provisioner(), orgA, job.Id)
		assert.Equal(t, job, jobOf(t, rr, http.StatusOK))
		assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
		assert.NotContains(t, decode(t, rr), "download_url")
		// the id of the org and of the job in upper case are the same
		assert.Equal(t, job.Id, jobOf(t, f.getJob(f.provisioner(), strings.ToUpper(orgA), strings.ToUpper(job.Id)), http.StatusOK).Id)
	})

	f.clock.SetTime(exportTime.Add(time.Minute))
	f.run(t)
	f.clock.SetTime(exportTime.Add(time.Hour))

	var done jobAnswer
	t.Run("an export that was written", func(t *testing.T) {
		rr := f.getJob(f.provisioner(), orgA, job.Id)
		done = jobOf(t, rr, http.StatusOK)
		assert.Equal(t, "succeeded", done.Status)
		assert.Equal(t, ptr(exportTime.Add(time.Minute)), done.StartedAt)
		assert.Equal(t, ptr(exportTime.Add(time.Minute)), done.CompletedAt)
		assert.Nil(t, done.Error)
		assert.Equal(t, ptr(true), done.Masked)

		// what was written: the rows per dataset, and the hash and size of the file
		assert.Equal(t, int64(1), done.Counts["tenant"])
		assert.Equal(t, int64(1), done.Counts["stations"])
		assert.Equal(t, int64(0), done.Counts["cdrs"])
		assert.Len(t, done.Counts, len(store.TenantDatasets))
		keys := f.objects.Keys()
		require.Len(t, keys, 1)
		object, info, err := f.objects.Get(context.Background(), keys[0], 0, -1)
		require.NoError(t, err)
		require.NoError(t, object.Close())
		assert.Equal(t, ptr(info.Size), done.SizeBytes)
		require.NotNil(t, done.Sha256)
		assert.Regexp(t, `^[0-9a-f]{64}$`, *done.Sha256)

		// and where to get it, for a day
		require.NotNil(t, done.DownloadUrl)
		assert.True(t, strings.HasPrefix(*done.DownloadUrl, exportBaseURL+"/"), *done.DownloadUrl)
		assert.Equal(t, ptr(exportTime.Add(25*time.Hour)), done.DownloadExpiresAt)
		assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"), "the URL is a secret")
		assert.NotContains(t, rr.Body.String(), keys[0], "the key of the object is not shown")
		assert.NotContains(t, rr.Body.String(), "SECRET")
	})

	t.Run("the URL is made for the answer and kept nowhere", func(t *testing.T) {
		stored, err := f.engine.GetTenantDataJob(context.Background(), orgA, job.Id)
		require.NoError(t, err)
		row, err := json.Marshal(stored)
		require.NoError(t, err)
		assert.NotContains(t, string(row), "http")
		assert.NotContains(t, string(row), strings.TrimPrefix(*done.DownloadUrl, exportBaseURL))

		// a later request gets a URL that works for a day from then
		f.clock.SetTime(exportTime.Add(48 * time.Hour))
		later := jobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK)
		require.NotNil(t, later.DownloadUrl)
		assert.NotEqual(t, *done.DownloadUrl, *later.DownloadUrl)
		assert.Equal(t, ptr(exportTime.Add(72*time.Hour)), later.DownloadExpiresAt)
	})

	t.Run("a job is the job of its tenant", func(t *testing.T) {
		const notFound = `{"status":"Not Found","error":"job_not_found"}`
		for name, rr := range map[string]*httptest.ResponseRecorder{
			"the job of another tenant": f.getJob(f.provisioner(), orgB, job.Id),
			"the job of its parent":     f.getJob(f.provisioner(), orgTop, job.Id),
			"a job that is not there":   f.getJob(f.provisioner(), orgA, unknownJob),
		} {
			assert.Equal(t, http.StatusNotFound, rr.Code, name)
			assert.JSONEq(t, notFound, rr.Body.String(), name)
			assert.Empty(t, rr.Header().Get("Cache-Control"), name)
		}

		rr := f.getJob(f.provisioner(), unknownOrg, job.Id)
		assert.Equal(t, http.StatusNotFound, rr.Code)
		assert.JSONEq(t, `{"status":"Not Found","error":"tenant_not_found"}`, rr.Body.String())

		for name, test := range map[string]struct{ orgId, jobId, field string }{
			"a job id that is not a UUID":  {orgA, "latest", "job_id"},
			"a job id without hyphens":     {orgA, strings.ReplaceAll(job.Id, "-", "") + "0", "job_id"},
			"an org id that is not a UUID": {"acme", job.Id, "org_id"},
			"neither":                      {"acme", "latest", "org_id"},
		} {
			rr := f.getJob(f.provisioner(), test.orgId, test.jobId)
			assert.Equal(t, http.StatusBadRequest, rr.Code, name)
			assert.JSONEq(t, `{"status":"Bad Request","error":"invalid_field","field":"`+test.field+`","message":"must be a UUID"}`, rr.Body.String(), name)
		}
	})

	t.Run("an export whose file is gone has no URL", func(t *testing.T) {
		stored, err := f.engine.GetTenantDataJob(context.Background(), orgA, job.Id)
		require.NoError(t, err)
		require.NoError(t, f.files.Delete(context.Background(), *stored.FileId))

		rr := f.getJob(f.provisioner(), orgA, job.Id)
		gone := jobOf(t, rr, http.StatusOK)
		assert.Equal(t, "succeeded", gone.Status, "the job is what happened")
		assert.Equal(t, done.Sha256, gone.Sha256)
		assert.Equal(t, done.Counts, gone.Counts)
		body := decode(t, rr)
		assert.NotContains(t, body, "download_url")
		assert.NotContains(t, body, "download_expires_at")
	})
}

// failingTenantData is the data of the tenants when it cannot be read.
type failingTenantData struct {
	store.TenantDataStore
	err error
}

func (d failingTenantData) ExportTenantDataset(context.Context, string, store.TenantDataset, func(json.RawMessage) error) (int64, error) {
	return 0, d.err
}

func TestGetTenantDataJobOfAnExportThatFailed(t *testing.T) {
	f := newExportFixture(t)
	f.service.Data = failingTenantData{err: errors.New(`pq: connection to db.internal:5432 refused for user manager`)}
	job := f.export(t, orgA)
	f.run(t)

	rr := f.getJob(f.provisioner(), orgA, job.Id)
	failed := jobOf(t, rr, http.StatusOK)
	assert.Equal(t, "failed", failed.Status)
	assert.Equal(t, ptr("the data of the tenant could not be read"), failed.Error, "what went wrong in fixed words")
	assert.NotContains(t, rr.Body.String(), "db.internal")
	assert.NotNil(t, failed.CompletedAt)
	body := decode(t, rr)
	for _, member := range []string{"counts", "sha256", "size_bytes", "download_url", "download_expires_at"} {
		assert.NotContains(t, body, member)
	}
	assert.Empty(t, f.objects.Keys())

	// the tenant can ask again
	f.service.Data = f.engine
	next := f.export(t, orgA)
	assert.NotEqual(t, job.Id, next.Id)
}

func TestExportWhenTheManagerCannotServeIt(t *testing.T) {
	f := newExportFixture(t)
	const notImplemented = `{"status":"Not Implemented","error":"not_implemented"}`
	const internal = `{"status":"Internal Server Error","error":"internal_error"}`
	const notConfigured = `{"status":"Service Unavailable","error":"export_not_configured","message":"the manager has no file store to write an export to"}`
	job := f.export(t, orgA)
	f.run(t)
	service, provider := f.service, f.service.Files

	t.Run("a manager without a file store", func(t *testing.T) {
		service.Files = nil
		defer func() { service.Files = provider }()

		for name, orgId := range map[string]string{"a tenant": orgB, "a tenant that does not exist": unknownOrg} {
			rr := f.postExport(f.provisioner(), orgId, "")
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code, name)
			assert.JSONEq(t, notConfigured, rr.Body.String(), name)
		}
		_, err := f.engine.LatestTenantDataJob(context.Background(), orgB, store.TenantDataJobExport, nil)
		require.ErrorIs(t, err, store.ErrNotFound, "no job that could never be run")
		// a request that is not valid is still told so
		assert.Equal(t, http.StatusBadRequest, f.postExport(f.provisioner(), "acme", "").Code)

		// a job that was written before is answered, without a URL
		rr := f.getJob(f.provisioner(), orgA, job.Id)
		assert.Equal(t, "succeeded", jobOf(t, rr, http.StatusOK).Status)
		assert.NotContains(t, decode(t, rr), "download_url")
	})

	t.Run("a file store that is not ready yet", func(t *testing.T) {
		notReady, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) {
			return nil, errors.New("no secret yet")
		}, errors.New("vault is sealed"))
		require.NoError(t, err)
		service.Files = notReady
		defer func() { service.Files = provider }()

		// the request is taken: the job waits for the file store
		waiting := jobOf(t, f.postExport(f.provisioner(), orgB, ""), http.StatusAccepted)
		assert.Equal(t, "queued", waiting.Status)
		ran, err := service.RunOnce(context.Background())
		require.NoError(t, err)
		assert.False(t, ran)
		assert.Equal(t, "queued", jobOf(t, f.getJob(f.provisioner(), orgB, waiting.Id), http.StatusOK).Status)

		rr := f.getJob(f.provisioner(), orgA, job.Id)
		assert.Equal(t, "succeeded", jobOf(t, rr, http.StatusOK).Status)
		assert.NotContains(t, decode(t, rr), "download_url")
	})

	t.Run("a manager without the service", func(t *testing.T) {
		f.server.TenantData = nil
		defer func() { f.server.TenantData = service }()

		for name, rr := range map[string]*httptest.ResponseRecorder{
			"export": f.postExport(f.provisioner(), orgA, ""),
			"job":    f.getJob(f.provisioner(), orgA, job.Id),
		} {
			assert.Equal(t, http.StatusNotImplemented, rr.Code, name)
			assert.JSONEq(t, notImplemented, rr.Body.String(), name)
		}
		assert.Equal(t, http.StatusBadRequest, f.postExport(f.provisioner(), orgA, `{`).Code)
		assert.Equal(t, http.StatusBadRequest, f.getJob(f.provisioner(), orgA, "latest").Code)
	})

	t.Run("a storage engine that fails or has no tenants", func(t *testing.T) {
		tenants := service.Tenants
		defer func() { service.Tenants = tenants }()

		service.Tenants = failingTenants{err: store.ErrNotImplemented}
		for name, rr := range map[string]*httptest.ResponseRecorder{
			"export": f.postExport(f.provisioner(), orgA, ""),
			"job":    f.getJob(f.provisioner(), orgA, job.Id),
		} {
			assert.Equal(t, http.StatusNotImplemented, rr.Code, name)
			assert.JSONEq(t, notImplemented, rr.Body.String(), name)
		}

		service.Tenants = failingTenants{err: errors.New(`pq: relation "tenants" does not exist on db.internal`)}
		for name, rr := range map[string]*httptest.ResponseRecorder{
			"export": f.postExport(f.provisioner(), orgA, ""),
			"job":    f.getJob(f.provisioner(), orgA, job.Id),
		} {
			assert.Equal(t, http.StatusInternalServerError, rr.Code, name)
			assert.JSONEq(t, internal, rr.Body.String(), name+": nothing of what the store said")
		}
	})

	// and with everything back in place
	assert.NotNil(t, jobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK).DownloadUrl)
}
