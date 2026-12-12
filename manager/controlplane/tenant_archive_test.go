// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

const (
	archiveTestPrefix = "cpms/"
	archiveTestReason = "the contract ended on 30 November; ticket 4711"
)

// archiveFixture is the control plane of exportFixture with a legal archive in memory,
// at exportTime. The tenants orgA and orgB are cancelled; orgOther is active.
type archiveFixture struct {
	*exportFixture
	archive *files.MemoryArchiveStore
}

func newArchiveFixture(t *testing.T) *archiveFixture {
	t.Helper()
	f := &archiveFixture{exportFixture: newExportFixture(t), archive: files.NewMemoryArchiveStore()}
	provider, err := files.NewArchiveProvider(f.archive)
	require.NoError(t, err)
	f.service.Archive = provider
	f.service.Config.ArchivePrefix = archiveTestPrefix
	for _, orgId := range []string{orgA, orgB} {
		f.setStatus(t, orgId, store.TenantStatusCancelled)
	}
	return f
}

func (f *fixture) setStatus(t *testing.T, orgId string, status store.TenantStatus) {
	t.Helper()
	found, err := f.engine.SetTenantStatus(context.Background(), orgId, status)
	require.NoError(t, err)
	require.True(t, found)
}

func (f *fixture) postArchive(token, orgId, body string) *httptest.ResponseRecorder {
	return f.do(http.MethodPost, "/tenants/"+orgId+":archive", token, body)
}

// noArchiveJob checks that the org has no archive job at all.
func (f *fixture) noArchiveJob(t *testing.T, orgId string, why ...any) {
	t.Helper()
	_, err := f.engine.LatestTenantDataJob(context.Background(), orgId, store.TenantDataJobArchive, nil)
	require.ErrorIs(t, err, store.ErrNotFound, why...)
}

type archiveJobAnswer struct {
	jobAnswer
	RetainUntil *time.Time `json:"retain_until"`
	Reason      *string    `json:"reason"`
	ManifestKey *string    `json:"manifest_key"`
}

func archiveJobOf(t *testing.T, rr *httptest.ResponseRecorder, status int) archiveJobAnswer {
	t.Helper()
	require.Equal(t, status, rr.Code, rr.Body.String())
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	var answer archiveJobAnswer
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer))
	return answer
}

func TestArchiveTenantMakesAJob(t *testing.T) {
	f := newArchiveFixture(t)

	rr := f.postArchive(f.provisioner(), orgA, "")
	job := archiveJobOf(t, rr, http.StatusAccepted)
	assert.Len(t, job.Id, 36)
	assert.Equal(t, orgA, job.OrgId)
	assert.Equal(t, "archive", job.Kind)
	assert.Equal(t, "queued", job.Status)
	assert.Equal(t, "svc:provisioner", job.RequestedBy)
	assert.Equal(t, exportTime, job.CreatedAt)
	// no date was asked for: ten years from now on
	assert.Equal(t, ptr(exportTime.Add(87600*time.Hour)), job.RetainUntil)

	// the job as it is answered while it waits: nothing of a result, and nothing of an export
	body := decode(t, rr)
	for _, member := range []string{"started_at", "completed_at", "error", "counts", "sha256", "size_bytes", "manifest_key", "reason", "masked", "download_url", "download_expires_at"} {
		assert.NotContains(t, body, member)
	}
	assert.Empty(t, f.archive.Keys(), "the request does not wait for the archive")
	assert.Zero(t, f.archive.Checks(), "and does not ask the object store")

	t.Run("the same request again gets the same job", func(t *testing.T) {
		for name, again := range map[string]*httptest.ResponseRecorder{
			"no body":                     f.postArchive(f.provisioner(), orgA, ""),
			"an empty document":           f.postArchive(f.provisioner(), orgA, `{}`),
			"null":                        f.postArchive(f.provisioner(), orgA, `null`),
			"no date and no reason said":  f.postArchive(f.provisioner(), orgA, `{"retain_until":null,"reason":null}`),
			"an empty reason":             f.postArchive(f.provisioner(), orgA, `{"reason":""}`),
			"another service":             f.postArchive(f.sensitive(), orgA, ""),
			"the org id in upper case":    f.postArchive(f.provisioner(), strings.ToUpper(orgA), ""),
			"the org of the token is not": f.postArchive(f.token("svc:billing", tenancy.PermTenantManage), orgA, ""),
		} {
			same := archiveJobOf(t, again, http.StatusAccepted)
			assert.Equal(t, job.Id, same.Id, name)
			assert.Equal(t, "svc:provisioner", same.RequestedBy, name)
			assert.Equal(t, job.RetainUntil, same.RetainUntil, name)
		}
		// also later, when the default would give another moment
		f.clock.SetTime(exportTime.Add(time.Minute))
		defer f.clock.SetTime(exportTime)
		assert.Equal(t, job.Id, archiveJobOf(t, f.postArchive(f.provisioner(), orgA, ""), http.StatusAccepted).Id)
	})

	t.Run("a request that asks something else is refused while the archive waits", func(t *testing.T) {
		const inProgress = `{"status":"Conflict","error":"archive_in_progress","message":"an archive of the tenant that was asked for with another retain_until or another reason is queued or running"}`
		for name, body := range map[string]string{
			"a date":   `{"retain_until":"2036-12-31"}`,
			"a reason": `{"reason":"` + archiveTestReason + `"}`,
		} {
			rr := f.postArchive(f.provisioner(), orgA, body)
			assert.Equal(t, http.StatusConflict, rr.Code, name)
			assert.JSONEq(t, inProgress, rr.Body.String(), name)
		}
	})

	t.Run("each tenant has its own, with the date and the reason that were asked for", func(t *testing.T) {
		rr := f.postArchive(f.provisioner(), orgB, `{"retain_until":"2036-12-31","reason":"`+archiveTestReason+`"}`)
		other := archiveJobOf(t, rr, http.StatusAccepted)
		assert.NotEqual(t, job.Id, other.Id)
		assert.Equal(t, orgB, other.OrgId)
		// through the whole of the day that was named, in UTC
		assert.Equal(t, ptr(time.Date(2037, 1, 1, 0, 0, 0, 0, time.UTC)), other.RetainUntil)
		assert.Equal(t, "2037-01-01T00:00:00Z", decode(t, rr)["retain_until"])
		assert.Equal(t, ptr(archiveTestReason), other.Reason)
		assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"), "the reason is the caller's")

		same := archiveJobOf(t, f.postArchive(f.sensitive(), orgB, `{"reason":"`+archiveTestReason+`","retain_until":"2036-12-31"}`), http.StatusAccepted)
		assert.Equal(t, other.Id, same.Id)
		for name, body := range map[string]string{
			"another date":   `{"retain_until":"2037-01-01","reason":"` + archiveTestReason + `"}`,
			"no date":        `{"reason":"` + archiveTestReason + `"}`,
			"another reason": `{"retain_until":"2036-12-31","reason":"` + archiveTestReason + `."}`,
			"no reason":      `{"retain_until":"2036-12-31"}`,
			"no body":        ``,
		} {
			assert.Equal(t, http.StatusConflict, f.postArchive(f.provisioner(), orgB, body).Code, name)
		}
	})

	t.Run("after the archive has ended, a request makes a new job", func(t *testing.T) {
		f.run(t)
		f.run(t)
		next := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, `{"retain_until":"2040-06-30"}`), http.StatusAccepted)
		assert.NotEqual(t, job.Id, next.Id)
		assert.Equal(t, "queued", next.Status)
		assert.Equal(t, ptr(time.Date(2040, 7, 1, 0, 0, 0, 0, time.UTC)), next.RetainUntil)
	})
}

func TestArchiveTenantRefusesWhatItCannotDo(t *testing.T) {
	f := newArchiveFixture(t)
	f.setStatus(t, orgTop, store.TenantStatusSuspended)
	invalid := func(field, message string) string {
		return `{"status":"Bad Request","error":"invalid_field","field":"` + field + `","message":"` + message + `"}`
	}
	unprocessable := func(field, message string) string {
		return `{"status":"Unprocessable Entity","error":"invalid_field","field":"` + field + `","message":"` + message + `"}`
	}
	const (
		notFound      = `{"status":"Not Found","error":"tenant_not_found"}`
		notCancelled  = `{"status":"Conflict","error":"tenant_not_cancelled","message":"only a cancelled tenant is archived: cancel the tenant first"}`
		unknownMember = "has a field that a request for an archive does not have; it has retain_until and reason"
		notADate      = "must be a date as YYYY-MM-DD"
	)
	// exportTime is 12 December 2026, 09:00 UTC
	for name, test := range map[string]struct {
		orgId, body string
		status      int
		answer      string
	}{
		"an org id that is not a UUID":           {"acme", "", http.StatusBadRequest, invalid("org_id", "must be a UUID")},
		"an org id that is not valid first":      {"acme", `{"reason":1}`, http.StatusBadRequest, invalid("org_id", "must be a UUID")},
		"a body that is not JSON":                {orgA, `retain_until`, http.StatusBadRequest, invalid("body", "must be a JSON document")},
		"a body that ends early":                 {orgA, `{"reason":`, http.StatusBadRequest, invalid("body", "must be a JSON document")},
		"a list":                                 {orgA, `["2036-12-31"]`, http.StatusBadRequest, invalid("body", "has the wrong JSON type")},
		"a date as a number":                     {orgA, `{"retain_until":20361231}`, http.StatusBadRequest, invalid("retain_until", "has the wrong JSON type")},
		"a reason as a list":                     {orgA, `{"reason":["a"]}`, http.StatusBadRequest, invalid("reason", "has the wrong JSON type")},
		"a body that is not valid, first":        {unknownOrg, `{"reason":1}`, http.StatusBadRequest, invalid("reason", "has the wrong JSON type")},
		"a date under a name that is misspelled": {orgA, `{"retain_untill":"2036-12-31"}`, http.StatusBadRequest, invalid("body", unknownMember)},
		"a field of another request":             {orgA, `{"unmasked":true}`, http.StatusBadRequest, invalid("body", unknownMember)},
		"a field in other letters":               {orgA, `{"Retain_Until":"2036-12-31"}`, http.StatusBadRequest, invalid("body", unknownMember)},
		"a body that is too large":               {orgA, `{"reason":"` + strings.Repeat("x", 8192) + `"}`, http.StatusRequestEntityTooLarge, `{"status":"Request Entity Too Large","error":"too_large"}`},

		"an empty date":                        {orgA, `{"retain_until":""}`, http.StatusUnprocessableEntity, unprocessable("retain_until", notADate+"; leave the field out for the default retention")},
		"a date in another order":              {orgA, `{"retain_until":"31.12.2036"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", notADate)},
		"a date with a time":                   {orgA, `{"retain_until":"2036-12-31T00:00:00Z"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", notADate)},
		"a day that is not in the calendar":    {orgA, `{"retain_until":"2036-02-30"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", notADate)},
		"a year with two digits":               {orgA, `{"retain_until":"36-12-31"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", notADate)},
		"yesterday":                            {orgA, `{"retain_until":"2026-12-11"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", "must not be a day that is over in UTC")},
		"a year that was mistyped":             {orgA, `{"retain_until":"2206-12-31"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", "must not be more than 30 years from now")},
		"the day after 30 years":               {orgA, `{"retain_until":"2056-12-12"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", "must not be more than 30 years from now")},
		"a reason that is too long":            {orgA, `{"reason":"` + strings.Repeat("ä", 501) + `"}`, http.StatusUnprocessableEntity, unprocessable("reason", "must have 500 characters at most")},
		"a reason with a NUL":                  {orgA, `{"reason":"a\u0000b"}`, http.StatusUnprocessableEntity, unprocessable("reason", "must be text")},
		"a field that is not valid, of no one": {unknownOrg, `{"retain_until":"soon"}`, http.StatusUnprocessableEntity, unprocessable("retain_until", notADate)},

		"a tenant that does not exist":         {unknownOrg, "", http.StatusNotFound, notFound},
		"with a date, of a tenant that is not": {unknownOrg, `{"retain_until":"2036-12-31"}`, http.StatusNotFound, notFound},
		"a tenant that is active":              {orgOther, "", http.StatusConflict, notCancelled},
		"a tenant that is suspended":           {orgTop, `{"retain_until":"2036-12-31"}`, http.StatusConflict, notCancelled},
	} {
		rr := f.postArchive(f.provisioner(), test.orgId, test.body)
		assert.Equal(t, test.status, rr.Code, name)
		assert.JSONEq(t, test.answer, rr.Body.String(), name)
		assert.Equal(t, "application/json", rr.Header().Get("Content-Type"), name)
		// what was sent is not said again
		assert.NotContains(t, rr.Body.String(), "retain_untill", name)
		assert.NotContains(t, rr.Body.String(), "2206", name)
	}
	for _, orgId := range []string{orgA, orgB, orgTop, orgOther} {
		f.noArchiveJob(t, orgId, "no job for a request that is refused")
	}
	assert.Zero(t, f.archive.Checks())

	t.Run("what is allowed at the edges", func(t *testing.T) {
		for name, test := range map[string]struct {
			orgId, body string
			until       time.Time
		}{
			"today, which is not over": {orgA, `{"retain_until":"2026-12-12","reason":"` + strings.Repeat("ä", 500) + `"}`, time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)},
			"the last day of 30 years": {orgB, `{"retain_until":"2056-12-11"}`, time.Date(2056, 12, 12, 0, 0, 0, 0, time.UTC)},
		} {
			job := archiveJobOf(t, f.postArchive(f.provisioner(), test.orgId, test.body), http.StatusAccepted)
			assert.Equal(t, ptr(test.until), job.RetainUntil, name)
		}
	})
}

// A tenant that is active again is not archived, and one that is cancelled again is.
func TestArchiveNeedsATenantThatIsCancelled(t *testing.T) {
	f := newArchiveFixture(t)
	for _, status := range []store.TenantStatus{store.TenantStatusActive, store.TenantStatusSuspended} {
		f.setStatus(t, orgA, store.TenantStatusActive)
		f.setStatus(t, orgA, status)
		rr := f.postArchive(f.provisioner(), orgA, "")
		assert.Equal(t, http.StatusConflict, rr.Code, string(status))
		assert.Equal(t, "tenant_not_cancelled", decode(t, rr)["error"], string(status))
		assert.Equal(t, status, f.tenant(t, orgA).Status, "the request changes nothing of the tenant")
	}
	f.noArchiveJob(t, orgA)

	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/tenants/"+orgA+":cancel", f.provisioner(), "").Code)
	job := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, ""), http.StatusAccepted)
	f.run(t)
	assert.Equal(t, "succeeded", archiveJobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK).Status)
	assert.Equal(t, store.TenantStatusCancelled, f.tenant(t, orgA).Status, "the archive changes nothing of the tenant")
}

func TestArchiveIsForThePlatformServicesThatMayManageTenants(t *testing.T) {
	f := newArchiveFixture(t)
	job := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, ""), http.StatusAccepted)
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
			"archive":            f.postArchive(refused.token, orgA, ""),
			"archive of another": f.postArchive(refused.token, orgB, `{"retain_until":"2036-12-31"}`),
			"job":                f.getJob(refused.token, orgA, job.Id),
			"unknown tenant":     f.postArchive(refused.token, unknownOrg, ""),
			"invalid request":    f.postArchive(refused.token, "acme", `{`),
		} {
			assert.Equal(t, refused.status, rr.Code, name+": "+what)
			if refused.status == http.StatusForbidden {
				assert.JSONEq(t, `{"status":"Forbidden","error":"forbidden"}`, rr.Body.String(), name+": "+what)
			}
			assert.NotContains(t, rr.Body.String(), job.Id, name+": "+what)
		}
	}
	f.noArchiveJob(t, orgB)

	// the permission to manage tenants is enough, and the org of the token does not matter
	for name, token := range map[string]string{
		"a service of the platform":      f.provisioner(),
		"a service of another tenant":    ofOrg("svc:billing", orgB, tenancy.OrgScopeSelf, tenancy.PermTenantManage),
		"a service of the tenant itself": ofOrg("svc:billing", orgA, tenancy.OrgScopeSelf, tenancy.PermTenantManage),
	} {
		assert.Equal(t, job.Id, archiveJobOf(t, f.postArchive(token, orgA, ""), http.StatusAccepted).Id, name)
		assert.Equal(t, job.Id, archiveJobOf(t, f.getJob(token, orgA, job.Id), http.StatusOK).Id, name)
	}
}

func TestGetTenantDataJobOfAnArchive(t *testing.T) {
	f := newArchiveFixture(t)
	rr := f.postArchive(f.provisioner(), orgA, `{"retain_until":"2036-12-31","reason":"`+archiveTestReason+`"}`)
	job := archiveJobOf(t, rr, http.StatusAccepted)
	retainUntil := time.Date(2037, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("an archive that waits", func(t *testing.T) {
		rr := f.getJob(f.provisioner(), orgA, job.Id)
		assert.Equal(t, job, archiveJobOf(t, rr, http.StatusOK))
		assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
		assert.NotContains(t, decode(t, rr), "manifest_key")
	})

	f.clock.SetTime(exportTime.Add(time.Minute))
	f.run(t)
	f.clock.SetTime(exportTime.Add(time.Hour))

	t.Run("an archive that was written", func(t *testing.T) {
		rr := f.getJob(f.provisioner(), orgA, job.Id)
		done := archiveJobOf(t, rr, http.StatusOK)
		assert.Equal(t, "succeeded", done.Status)
		assert.Equal(t, "archive", done.Kind)
		assert.Equal(t, ptr(exportTime.Add(time.Minute)), done.CompletedAt)
		assert.Nil(t, done.Error)
		assert.Equal(t, ptr(retainUntil), done.RetainUntil)
		assert.Equal(t, ptr(archiveTestReason), done.Reason)
		assert.Equal(t, map[string]int64{"cdrs": 0, "sessions": 0, "tariff_versions": 0}, done.Counts)

		// where it is: the key of the manifest, whose hash and size the job says
		prefix := archiveTestPrefix + orgA + "/" + job.Id + "/attempt-1/"
		require.NotNil(t, done.ManifestKey)
		assert.Equal(t, prefix+"manifest.json", *done.ManifestKey)
		assert.Equal(t, []string{prefix + "cdrs.ndjson.gz", prefix + "manifest.json", prefix + "sessions.ndjson.gz", prefix + "tariff_versions.ndjson.gz"}, f.archive.Keys())
		manifest, found := f.archive.Object(*done.ManifestKey)
		require.True(t, found)
		digest := sha256.Sum256(manifest.Content)
		assert.Equal(t, ptr(hex.EncodeToString(digest[:])), done.Sha256)
		assert.Equal(t, ptr(int64(len(manifest.Content))), done.SizeBytes)
		for _, key := range f.archive.Keys() {
			object, found := f.archive.Object(key)
			require.True(t, found, key)
			assert.Equal(t, retainUntil, object.RetainUntil, key)
		}

		// an archive is read from its bucket by who may: there is no URL to it, for no caller
		for name, token := range map[string]string{"a provisioner": f.provisioner(), "who may see the identifiers of tokens": f.sensitive()} {
			rr := f.getJob(token, orgA, job.Id)
			body := decode(t, rr)
			for _, member := range []string{"download_url", "download_expires_at", "masked"} {
				assert.NotContains(t, body, member, name)
			}
			assert.NotContains(t, rr.Body.String(), "http", name)
		}
		assert.Empty(t, f.objects.Keys(), "nothing of an archive is in the file store")
	})

	t.Run("a job is the job of its tenant", func(t *testing.T) {
		for name, rr := range map[string]*httptest.ResponseRecorder{
			"the archive of another tenant": f.getJob(f.provisioner(), orgB, job.Id),
			"the archive of its parent":     f.getJob(f.provisioner(), orgTop, job.Id),
		} {
			assert.Equal(t, http.StatusNotFound, rr.Code, name)
			assert.JSONEq(t, `{"status":"Not Found","error":"job_not_found"}`, rr.Body.String(), name)
		}
	})

	t.Run("an export beside it says nothing of an archive", func(t *testing.T) {
		export := f.export(t, orgA)
		f.run(t)
		body := decode(t, f.getJob(f.provisioner(), orgA, export.Id))
		assert.Equal(t, "export", body["kind"])
		for _, member := range []string{"retain_until", "reason", "manifest_key"} {
			assert.NotContains(t, body, member)
		}
		assert.Contains(t, body, "download_url")
	})
}

func TestGetTenantDataJobOfAnArchiveThatFailed(t *testing.T) {
	for name, test := range map[string]struct {
		check error
		want  string
	}{
		"a bucket without an object lock": {&files.BucketNotCompliantError{Bucket: "internal-archive-bucket", Lacks: files.BucketLacksObjectLock},
			"archive_bucket_not_compliant: the bucket of the legal archive has no object lock; nothing was written"},
		"a bucket with another default retention": {&files.BucketNotCompliantError{Bucket: "internal-archive-bucket", Lacks: files.BucketLacksGovernanceMode},
			"archive_bucket_not_compliant: the bucket of the legal archive has a default retention whose mode is not GOVERNANCE; nothing was written"},
		"an object store that does not answer": {errors.Join(files.ErrObjectStoreUnreachable, errors.New("dial tcp minio.internal:9000: connection refused")),
			"the object store of the legal archive did not answer; nothing was written"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newArchiveFixture(t)
			f.archive.SetCheckError(test.check)
			job := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, `{"reason":"`+archiveTestReason+`"}`), http.StatusAccepted)
			f.run(t)

			rr := f.getJob(f.provisioner(), orgA, job.Id)
			failed := archiveJobOf(t, rr, http.StatusOK)
			assert.Equal(t, "failed", failed.Status)
			assert.Equal(t, ptr(test.want), failed.Error, "what went wrong in fixed words")
			assert.NotContains(t, rr.Body.String(), "internal")
			assert.NotNil(t, failed.CompletedAt)
			assert.NotNil(t, failed.RetainUntil, "what was asked for is still said")
			body := decode(t, rr)
			for _, member := range []string{"counts", "sha256", "size_bytes", "manifest_key", "download_url"} {
				assert.NotContains(t, body, member)
			}
			assert.Empty(t, f.archive.Keys())

			// once the bucket is right the tenant can be archived: a new job
			f.archive.SetCheckError(nil)
			next := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, ""), http.StatusAccepted)
			assert.NotEqual(t, job.Id, next.Id)
			f.run(t)
			assert.Equal(t, "succeeded", archiveJobOf(t, f.getJob(f.provisioner(), orgA, next.Id), http.StatusOK).Status)
		})
	}
}

func TestArchiveWhenTheManagerCannotServeIt(t *testing.T) {
	f := newArchiveFixture(t)
	const notImplemented = `{"status":"Not Implemented","error":"not_implemented"}`
	const notConfigured = `{"status":"Service Unavailable","error":"archive_not_configured","message":"the manager has no legal archive to write to"}`
	job := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, ""), http.StatusAccepted)
	f.run(t)
	service, provider := f.service, f.service.Archive

	t.Run("a manager without a legal archive", func(t *testing.T) {
		service.Archive = nil
		defer func() { service.Archive = provider }()

		for name, test := range map[string]struct{ orgId, body string }{
			"a cancelled tenant":           {orgB, ""},
			"a tenant that is active":      {orgOther, ""},
			"a tenant that does not exist": {unknownOrg, ""},
			"a date that is not valid":     {orgB, `{"retain_until":"soon"}`},
		} {
			rr := f.postArchive(f.provisioner(), test.orgId, test.body)
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code, name)
			assert.JSONEq(t, notConfigured, rr.Body.String(), name)
		}
		f.noArchiveJob(t, orgB, "no job that could never be run")
		// a request that cannot be read is still told so
		assert.Equal(t, http.StatusBadRequest, f.postArchive(f.provisioner(), "acme", "").Code)
		assert.Equal(t, http.StatusBadRequest, f.postArchive(f.provisioner(), orgB, `{`).Code)

		// an archive that was written before is answered, and an export is made as before
		assert.Equal(t, "succeeded", archiveJobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK).Status)
		assert.Equal(t, "queued", f.export(t, orgB).Status)
		f.run(t)
	})

	t.Run("a manager with a legal archive and without a file store", func(t *testing.T) {
		fileStore := service.Files
		service.Files = nil
		defer func() { service.Files = fileStore }()

		waiting := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, `{"retain_until":"2036-12-31"}`), http.StatusAccepted)
		f.run(t)
		assert.Equal(t, "succeeded", archiveJobOf(t, f.getJob(f.provisioner(), orgA, waiting.Id), http.StatusOK).Status)
		assert.Equal(t, http.StatusServiceUnavailable, f.postExport(f.provisioner(), orgA, "").Code)
	})

	t.Run("a legal archive whose store is not ready yet", func(t *testing.T) {
		notReady, err := files.NewDeferredArchiveProvider(func(context.Context) (files.ArchiveStore, error) {
			return nil, errors.New("no secret yet")
		}, errors.New("vault is sealed"))
		require.NoError(t, err)
		service.Archive = notReady
		defer func() { service.Archive = provider }()

		// the request is taken: the job waits for the store of the archive
		waiting := archiveJobOf(t, f.postArchive(f.provisioner(), orgB, ""), http.StatusAccepted)
		assert.Equal(t, "queued", waiting.Status)
		ran, err := service.RunOnce(context.Background())
		require.NoError(t, err)
		assert.False(t, ran)
		assert.Equal(t, "queued", archiveJobOf(t, f.getJob(f.provisioner(), orgB, waiting.Id), http.StatusOK).Status)

		service.Archive = provider
		f.run(t)
		assert.Equal(t, "succeeded", archiveJobOf(t, f.getJob(f.provisioner(), orgB, waiting.Id), http.StatusOK).Status)
	})

	t.Run("a manager without the service", func(t *testing.T) {
		f.server.TenantData = nil
		defer func() { f.server.TenantData = service }()

		rr := f.postArchive(f.provisioner(), orgA, "")
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, notImplemented, rr.Body.String())
		assert.Equal(t, http.StatusBadRequest, f.postArchive(f.provisioner(), orgA, `{`).Code)
		assert.Equal(t, http.StatusUnprocessableEntity, f.postArchive(f.provisioner(), orgA, `{"retain_until":""}`).Code)
	})

	t.Run("a storage engine that fails or has no tenants", func(t *testing.T) {
		tenants := service.Tenants
		defer func() { service.Tenants = tenants }()

		service.Tenants = failingTenants{err: store.ErrNotImplemented}
		rr := f.postArchive(f.provisioner(), orgA, "")
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, notImplemented, rr.Body.String())

		service.Tenants = failingTenants{err: errors.New(`pq: relation "tenants" does not exist on db.internal`)}
		rr = f.postArchive(f.provisioner(), orgA, "")
		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.JSONEq(t, `{"status":"Internal Server Error","error":"internal_error"}`, rr.Body.String())
	})
}

// The reason is data of the caller: it is in the job and in the manifest, and in no line
// of the log, whether the request is taken or refused and whether the archive is written
// or fails.
func TestArchiveNeverLogsTheReason(t *testing.T) {
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	f := newArchiveFixture(t)
	body := `{"retain_until":"2036-12-31","reason":"` + archiveTestReason + `"}`
	job := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, body), http.StatusAccepted)
	f.run(t)
	require.Equal(t, "succeeded", archiveJobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK).Status)

	// refused: for its status, for a field, and by a storage that fails
	require.Equal(t, http.StatusConflict, f.postArchive(f.provisioner(), orgOther, body).Code)
	require.Equal(t, http.StatusUnprocessableEntity, f.postArchive(f.provisioner(), orgB, `{"retain_until":"soon","reason":"`+archiveTestReason+`"}`).Code)
	tenants := f.service.Tenants
	f.service.Tenants = failingTenants{err: errors.New("the storage is down")}
	require.Equal(t, http.StatusInternalServerError, f.postArchive(f.provisioner(), orgB, body).Code)
	f.service.Tenants = tenants

	// an archive that fails
	f.archive.SetCheckError(&files.BucketNotCompliantError{Bucket: "b", Lacks: files.BucketLacksEncryption})
	failing := archiveJobOf(t, f.postArchive(f.provisioner(), orgB, body), http.StatusAccepted)
	f.run(t)
	require.Equal(t, "failed", archiveJobOf(t, f.getJob(f.provisioner(), orgB, failing.Id), http.StatusOK).Status)

	logged := out.String()
	assert.Contains(t, logged, "tenant archive written", "the log was read")
	assert.Contains(t, logged, "tenant archive failed")
	assert.Contains(t, logged, "the storage is down")
	assert.NotContains(t, logged, archiveTestReason)
	assert.NotContains(t, logged, "ticket 4711")

	// it is where it belongs
	manifest, found := f.archive.Object(archiveTestPrefix + orgA + "/" + job.Id + "/attempt-1/manifest.json")
	require.True(t, found)
	var document tenantdata.ArchiveManifest
	require.NoError(t, json.Unmarshal(manifest.Content, &document))
	assert.Equal(t, archiveTestReason, document.Reason)
}
