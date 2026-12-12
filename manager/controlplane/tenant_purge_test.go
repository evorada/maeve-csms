// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
	"github.com/thoughtworks/maeve-csms/manager/usage"
)

// purgeFixture is the control plane of archiveFixture whose service purges without
// waiting: orgA and orgB are cancelled, and the legal archive of orgA is written.
type purgeFixture struct {
	*archiveFixture
	archiveJob archiveJobAnswer
}

func newPurgeFixture(t *testing.T) *purgeFixture {
	t.Helper()
	f := &purgeFixture{archiveFixture: newArchiveFixture(t)}
	f.service.PurgeWait = time.Nanosecond
	f.service.Sleep = func(context.Context, time.Duration) error { return nil }
	job := archiveJobOf(t, f.postArchive(f.provisioner(), orgA, ""), http.StatusAccepted)
	f.run(t)
	f.archiveJob = archiveJobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK)
	require.Equal(t, "succeeded", f.archiveJob.Status)
	return f
}

func (f *fixture) purge(token, orgId, mode string) *httptest.ResponseRecorder {
	target := "/tenants/" + orgId
	if mode != "" {
		target += "?mode=" + url.QueryEscape(mode)
	}
	return f.do(http.MethodDelete, target, token, "")
}

// noPurgeJob checks that the org has no purge job at all.
func (f *fixture) noPurgeJob(t *testing.T, orgId string) {
	t.Helper()
	_, err := f.engine.LatestTenantDataJob(context.Background(), orgId, store.TenantDataJobPurge, nil)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestPurgeTenantMakesAJob(t *testing.T) {
	f := newPurgeFixture(t)

	rr := f.purge(f.provisioner(), orgA, "purge")
	job := jobOf(t, rr, http.StatusAccepted)
	assert.Len(t, job.Id, 36)
	assert.Equal(t, orgA, job.OrgId)
	assert.Equal(t, "purge", job.Kind)
	assert.Equal(t, "queued", job.Status)
	assert.Equal(t, "svc:provisioner", job.RequestedBy)
	assert.Equal(t, exportTime, job.CreatedAt)
	body := decode(t, rr)
	for _, member := range []string{"started_at", "completed_at", "error", "counts", "masked", "download_url", "manifest_key", "retain_until"} {
		assert.NotContains(t, body, member)
	}
	assert.Equal(t, store.TenantStatusCancelled, f.tenant(t, orgA).Status, "the request changes nothing but the job")

	// the same request gets the same job while it waits, from anyone who may ask
	for name, again := range map[string]*httptest.ResponseRecorder{
		"again":                    f.purge(f.provisioner(), orgA, "purge"),
		"another service":          f.purge(f.sensitive(), orgA, "purge"),
		"the org id in upper case": f.purge(f.provisioner(), strings.ToUpper(orgA), "purge"),
	} {
		assert.Equal(t, job.Id, jobOf(t, again, http.StatusAccepted).Id, name)
	}

	f.run(t)
	done := jobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK)
	assert.Equal(t, "succeeded", done.Status)
	assert.NotNil(t, done.CompletedAt)
	assert.NotEmpty(t, done.Counts)
	assert.Equal(t, store.TenantStatusPurged, f.tenant(t, orgA).Status)

	// a request after the purge is answered with the job that did it
	for name, again := range map[string]*httptest.ResponseRecorder{
		"again":           f.purge(f.provisioner(), orgA, "purge"),
		"another service": f.purge(f.sensitive(), orgA, "purge"),
	} {
		same := jobOf(t, again, http.StatusOK)
		assert.Equal(t, done, same, name)
	}
}

func TestPurgeTenantRefusesARequestThatIsNotValid(t *testing.T) {
	f := newPurgeFixture(t)
	for name, tc := range map[string]struct {
		orgId, mode string
		body        string
	}{
		"no mode":           {orgA, "", `{"status":"Bad Request","error":"invalid_field","field":"mode","message":"cannot be read"}`},
		"an empty mode":     {orgA, "", ``},
		"another mode":      {orgA, "archive", `{"status":"Bad Request","error":"invalid_field","field":"mode","message":"must be purge"}`},
		"the mode in upper": {orgA, "PURGE", `{"status":"Bad Request","error":"invalid_field","field":"mode","message":"must be purge"}`},
		"no org id":         {"acme", "purge", `{"status":"Bad Request","error":"invalid_field","field":"org_id","message":"must be a UUID"}`},
	} {
		target := "/tenants/" + tc.orgId
		switch name {
		case "an empty mode":
			target += "?mode="
		default:
			if tc.mode != "" {
				target += "?mode=" + tc.mode
			}
		}
		rr := f.do(http.MethodDelete, target, f.provisioner(), "")
		assert.Equal(t, http.StatusBadRequest, rr.Code, name)
		if tc.body != "" {
			assert.JSONEq(t, tc.body, rr.Body.String(), name)
		}
	}
	f.noPurgeJob(t, orgA)
	assert.Equal(t, store.TenantStatusCancelled, f.tenant(t, orgA).Status)

	rr := f.purge(f.provisioner(), unknownOrg, "purge")
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.JSONEq(t, `{"status":"Not Found","error":"tenant_not_found"}`, rr.Body.String())
}

func TestPurgeTenantRefusals(t *testing.T) {
	ctx := context.Background()
	cdr := func(orgId, transactionId string) *store.Cdr {
		return &store.Cdr{
			OrgId: orgId, StationKey: "aaaa.CP001", TransactionId: transactionId, FinancialType: store.CdrFinancialTypeDebit,
			StartDateTime: exportTime.Add(-2 * time.Hour), EndDateTime: exportTime.Add(-time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
			Token:    store.CdrToken{Uid: "04A1B2C3D4E5F6", Type: "RFID", CountryCode: "GB", PartyId: "TWK"},
			Currency: "EUR", ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
			TotalCost: money.Price{ExclVat: 1000, InclVat: 1210}, TotalEnergyCost: money.Price{ExclVat: 1000, InclVat: 1210},
		}
	}
	session := func(t *testing.T, f *purgeFixture, transactionId string, startedAt time.Time, stoppedAt *time.Time) {
		require.NoError(t, f.engine.CreateTransaction(ctx, "aaaa.CP001", transactionId, "04A1B2C3D4E5F6", "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, "aaaa.CP001", transactionId,
			&store.TransactionDetails{StartedAt: &startedAt, StoppedAt: stoppedAt}))
	}

	for _, tc := range []struct {
		name   string
		orgId  string
		setup  func(t *testing.T, f *purgeFixture)
		code   string
		status store.TenantStatus
	}{
		{"an active tenant", orgOther, nil, tenantdata.PurgeTenantNotCancelled, store.TenantStatusActive},
		{"a suspended tenant", orgA, func(t *testing.T, f *purgeFixture) {
			f.setStatus(t, orgA, store.TenantStatusActive)
			f.setStatus(t, orgA, store.TenantStatusSuspended)
		}, tenantdata.PurgeTenantNotCancelled, store.TenantStatusSuspended},
		{"a tenant whose archive is being written", orgA, func(t *testing.T, f *purgeFixture) {
			archiveJobOf(t, f.postArchive(f.provisioner(), orgA, ""), http.StatusAccepted)
		}, tenantdata.PurgeArchiveInProgress, ""},
		{"a tenant whose export is being written", orgA, func(t *testing.T, f *purgeFixture) {
			f.export(t, orgA)
		}, tenantdata.PurgeExportInProgress, ""},
		{"a tenant without a legal archive", orgB, nil, tenantdata.PurgeArchiveRequired, ""},
		{"a tenant with a CDR that is not in its archive", orgA, func(t *testing.T, f *purgeFixture) {
			require.NoError(t, f.engine.CreateCdr(ctx, cdr(orgA, "late")))
		}, tenantdata.PurgeArchiveStale, ""},
		{"a tenant whose archive is not retained any more", orgA, func(t *testing.T, f *purgeFixture) {
			f.clock.SetTime(exportTime.Add(87600 * time.Hour))
		}, tenantdata.PurgeArchiveStale, ""},
		{"a tenant with a session that waits for its CDR", orgA, func(t *testing.T, f *purgeFixture) {
			session(t, f, "ended", exportTime.Add(-time.Hour), ptr(exportTime.Add(-time.Minute)))
		}, tenantdata.PurgeCdrsPending, ""},
		{"a tenant with a session that is charging", orgA, func(t *testing.T, f *purgeFixture) {
			session(t, f, "charging", exportTime.Add(-time.Hour), nil)
		}, tenantdata.PurgeSessionsActive, ""},
		{"a tenant whose tariff another org refers to", orgA, func(t *testing.T, f *purgeFixture) {
			tariff := &store.Tariff{OrgId: orgA, PartyRef: "cpo-a", Name: "Tariff of A"}
			require.NoError(t, f.engine.CreateTariff(ctx, tariff, &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
				Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 3000, StepSize: 1}}}}}))
			require.NoError(t, f.engine.CreateTokenGroup(ctx, &store.TokenGroup{OrgId: orgB, Name: "fleet", OverrideTariffRef: &tariff.Id}))
		}, tenantdata.PurgeForeignReferences, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPurgeFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			status := tc.status
			if status == "" {
				status = store.TenantStatusCancelled
			}

			rr := f.purge(f.provisioner(), tc.orgId, "purge")
			require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
			body := decode(t, rr)
			assert.Equal(t, "Conflict", body["status"])
			assert.Equal(t, tc.code, body["error"])
			assert.NotEmpty(t, body["message"])
			assert.NotContains(t, body, "field")

			f.noPurgeJob(t, tc.orgId)
			assert.Equal(t, status, f.tenant(t, tc.orgId).Status)
		})
	}
}

func TestPurgeTenantWhenTheManagerCannotServeIt(t *testing.T) {
	const notImplemented = `{"status":"Not Implemented","error":"not_implemented"}`
	f := newPurgeFixture(t)
	service := f.service

	t.Run("a manager without the service", func(t *testing.T) {
		f.server.TenantData = nil
		defer func() { f.server.TenantData = service }()
		rr := f.purge(f.provisioner(), orgA, "purge")
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, notImplemented, rr.Body.String())
		assert.Equal(t, http.StatusBadRequest, f.purge(f.provisioner(), orgA, "").Code, "a request that is not valid is still told so")
	})

	t.Run("a storage engine without tenants", func(t *testing.T) {
		tenants := service.Tenants
		defer func() { service.Tenants = tenants }()
		service.Tenants = failingTenants{err: store.ErrNotImplemented}
		rr := f.purge(f.provisioner(), orgA, "purge")
		assert.Equal(t, http.StatusNotImplemented, rr.Code)
		assert.JSONEq(t, notImplemented, rr.Body.String())

		service.Tenants = failingTenants{err: errors.New(`pq: relation "tenants" does not exist on db.internal`)}
		rr = f.purge(f.provisioner(), orgA, "purge")
		assert.Equal(t, http.StatusInternalServerError, rr.Code)
		assert.JSONEq(t, `{"status":"Internal Server Error","error":"internal_error"}`, rr.Body.String())
	})

	t.Run("a manager in tenancy mode single", func(t *testing.T) {
		f.server.Mode = tenancy.ModeSingle
		defer func() { f.server.Mode = tenancy.ModeMulti }()
		rr := f.purge(f.provisioner(), orgA, "purge")
		require.Equal(t, http.StatusConflict, rr.Code)
		assert.Equal(t, "single_mode", decode(t, rr)["error"])
	})

	f.noPurgeJob(t, orgA)
	assert.Equal(t, store.TenantStatusCancelled, f.tenant(t, orgA).Status)
}

// A tenant that is being purged or is purged is not a tenant for the control plane any
// more, except for its jobs and for the purge itself.
func TestATenantThatIsPurgingOrPurged(t *testing.T) {
	ctx := context.Background()
	for _, status := range []store.TenantStatus{store.TenantStatusPurging, store.TenantStatusPurged} {
		t.Run(string(status), func(t *testing.T) {
			f := newPurgeFixture(t)
			f.server.Inventory = f.engine
			f.server.Usage = &usage.Service{Presence: f.engine, Tx: f.engine, Clock: f.clock, CompletenessLag: 10 * time.Minute, RetentionDays: 400}
			require.NoError(t, f.engine.BeginTenantPurge(ctx, orgA))
			if status == store.TenantStatusPurged {
				job := jobOf(t, f.purge(f.provisioner(), orgA, "purge"), http.StatusAccepted)
				f.run(t)
				require.Equal(t, "succeeded", jobOf(t, f.getJob(f.provisioner(), orgA, job.Id), http.StatusOK).Status)
			}
			require.Equal(t, status, f.tenant(t, orgA).Status)
			before := f.tenant(t, orgA)

			notATenant := `{"status":"Not Found","error":"tenant_not_found"}`
			for name, rr := range map[string]*httptest.ResponseRecorder{
				"suspend":      f.do(http.MethodPost, "/tenants/"+orgA+":suspend", f.provisioner(), ""),
				"resume":       f.do(http.MethodPost, "/tenants/"+orgA+":resume", f.provisioner(), ""),
				"cancel":       f.do(http.MethodPost, "/tenants/"+orgA+":cancel", f.provisioner(), ""),
				"export":       f.postExport(f.provisioner(), orgA, ""),
				"archive":      f.postArchive(f.provisioner(), orgA, ""),
				"entitlements": f.do(http.MethodGet, "/tenants/"+orgA+"/entitlements", f.provisioner(), ""),
				"usage":        f.getUsage(f.provisioner(), orgA, usageQuery(usage.MeterActiveConnectors, exportTime.Format(time.DateOnly))),
				"inventory":    f.getInventory(f.inventoryReader(orgA, tenancy.OrgScopeSelf), orgA, url.Values{"type": {"station"}}),
			} {
				assert.Equal(t, http.StatusNotFound, rr.Code, "%s: %s", name, rr.Body.String())
				if name != "inventory" && name != "usage" {
					assert.JSONEq(t, notATenant, rr.Body.String(), name)
				}
			}

			// it is not provisioned again
			rr := f.put(orgA, tenantDocument(t, orgA, map[string]any{"slug": "tenant-a", "org_key": "aaaa"}))
			require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
			assert.Equal(t, "tenant_purged", decode(t, rr)["error"])

			// its archive job still answers
			kept := archiveJobOf(t, f.getJob(f.provisioner(), orgA, f.archiveJob.Id), http.StatusOK)
			assert.Equal(t, "succeeded", kept.Status)
			assert.Equal(t, f.archiveJob.ManifestKey, kept.ManifestKey)

			after := f.tenant(t, orgA)
			assert.Equal(t, before, after, "nothing changed the tenant")
			f.noArchiveJobBut(t, orgA, f.archiveJob.Id)
		})
	}
}

// noArchiveJobBut checks that the only archive job of the org is the one with the id.
func (f *fixture) noArchiveJobBut(t *testing.T, orgId, jobId string) {
	t.Helper()
	latest, err := f.engine.LatestTenantDataJob(context.Background(), orgId, store.TenantDataJobArchive, nil)
	require.NoError(t, err)
	assert.Equal(t, jobId, latest.Id)
}
