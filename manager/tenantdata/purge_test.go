// SPDX-License-Identifier: Apache-2.0

package tenantdata_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

// purgeWait is the wait of a purge in these tests.
const purgeWait = 90 * time.Second

// purgeFixture is the fixture of a purge of org A.
type purgeFixture struct {
	*fixture
	archive    *files.MemoryArchiveStore
	archiveJob *store.TenantDataJob
	// waits are the waits of the purges, which pass at once on the clock of the fixture
	waits []time.Duration
	// invalidated are the orgs that the purges made the resolver forget
	invalidated []string
	// during is called while a purge waits for the other instances
	during func()
}

// endSession gives a session of the fixture its start and its end.
func endSession(t testing.TB, engine *inmemory.Store, station, transactionId string, startedAt, stoppedAt time.Time) {
	t.Helper()
	require.NoError(t, engine.UpdateTransactionDetails(context.Background(), station, transactionId,
		&store.TransactionDetails{StartedAt: &startedAt, StoppedAt: &stoppedAt}))
}

// startSession makes a session of the station that started at the time and has not ended.
func startSession(t testing.TB, engine *inmemory.Store, station, transactionId, uid string, startedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, engine.CreateTransaction(ctx, station, transactionId, uid, "ISO14443", nil, 0, false))
	require.NoError(t, engine.UpdateTransactionDetails(ctx, station, transactionId, &store.TransactionDetails{StartedAt: &startedAt}))
}

// cdrOf is a CDR of the org for a session of the station.
func cdrOf(orgId, station, transactionId, uid string) *store.Cdr {
	return &store.Cdr{
		OrgId: orgId, StationKey: station, TransactionId: transactionId, FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: start.Add(-2 * time.Hour), EndDateTime: start.Add(-time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
		Token:    store.CdrToken{Uid: uid, Type: "RFID", ContractId: "GBTWK" + uid, CountryCode: "GB", PartyId: "TWK"},
		Currency: "EUR", ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
		TotalEnergyWh: 1000, TotalTimeS: 600, TotalChargingS: 600,
		TotalCost: money.Price{ExclVat: 3000, InclVat: 3630}, TotalEnergyCost: money.Price{ExclVat: 3000, InclVat: 3630},
	}
}

// newPurgeFixture is the fixture with a legal archive, org A cancelled and its session
// ended. With archived, the archive of A is written: a purge of A is then allowed. The
// events until then are published.
func newPurgeFixture(t testing.TB, archived bool) *purgeFixture {
	t.Helper()
	f, archive := newArchiveFixture(t)
	endSession(t, f.engine, stationA, "tx-aaaa", start.Add(-2*time.Hour), start.Add(-time.Hour))
	p := &purgeFixture{fixture: f, archive: archive}
	if archived {
		job := f.requestArchive(t, orgA)
		f.run(t)
		p.archiveJob = f.job(t, orgA, job.Id)
		require.Equal(t, store.TenantDataJobSucceeded, p.archiveJob.Status)
		require.Equal(t, int64(1), p.archiveJob.Counts[string(store.TenantArchiveCdrs)])
	}
	f.PurgeWait = purgeWait
	f.Sleep = func(ctx context.Context, d time.Duration) error {
		p.waits = append(p.waits, d)
		f.clock.Step(d)
		if p.during != nil {
			p.during()
		}
		return ctx.Err()
	}
	f.Invalidate = func(orgId string) { p.invalidated = append(p.invalidated, orgId) }
	f.events.Take(t)
	return p
}

func (p *purgeFixture) requestPurge(t testing.TB, orgId string) *store.TenantDataJob {
	t.Helper()
	job, done, err := p.RequestPurge(context.Background(), orgId, requester)
	require.NoError(t, err)
	require.False(t, done)
	return job
}

// rows counts the rows of the org that a purge deletes, per table.
func (p *purgeFixture) rows(t testing.TB, orgId string) map[string]int64 {
	t.Helper()
	counts, err := p.engine.CountTenantRows(context.Background(), orgId)
	require.NoError(t, err)
	return counts
}

func (p *purgeFixture) tenant(t testing.TB, orgId string) *store.Tenant {
	t.Helper()
	tenant, err := p.engine.GetTenant(context.Background(), orgId)
	require.NoError(t, err)
	require.NotNil(t, tenant)
	return tenant
}

// noPurgeJob checks that the org has no purge job at all.
func (p *purgeFixture) noPurgeJob(t testing.TB, orgId string) {
	t.Helper()
	_, err := p.engine.LatestTenantDataJob(context.Background(), orgId, store.TenantDataJobPurge, nil)
	require.ErrorIs(t, err, store.ErrNotFound)
}

// assertNothingLeft checks that the org is purged and has no row that a purge deletes.
func (p *purgeFixture) assertNothingLeft(t testing.TB, orgId string) {
	t.Helper()
	assert.Equal(t, store.TenantStatusPurged, p.tenant(t, orgId).Status)
	for table, n := range p.rows(t, orgId) {
		assert.Zero(t, n, "rows of the purged org are left in %s", table)
	}
}

// some reports whether a count of rows is not zero.
func some(counts map[string]int64) bool {
	for _, n := range counts {
		if n > 0 {
			return true
		}
	}
	return false
}

// refusingArchive stands in for the store of the legal archive during a purge: a purge
// must not ask it anything.
type refusingArchive struct {
	calls atomic.Int32
}

var errArchiveAsked = errors.New("the purge asked the store of the legal archive")

func (a *refusingArchive) CheckBucket(context.Context) error {
	a.calls.Add(1)
	return errArchiveAsked
}

func (a *refusingArchive) PutRetained(context.Context, string, io.Reader, int64, string, time.Time) (files.ObjectInfo, error) {
	a.calls.Add(1)
	return files.ObjectInfo{}, errArchiveAsked
}

// suspend makes org A active and then suspended: a cancelled tenant is not suspended.
func suspend(t *testing.T, p *purgeFixture) {
	p.setStatus(t, orgA, store.TenantStatusActive)
	p.setStatus(t, orgA, store.TenantStatusSuspended)
}

func TestRequestPurgeRefuses(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		archived bool
		setup    func(t *testing.T, p *purgeFixture)
		code     string
		status   store.TenantStatus
	}{
		{name: "an active tenant", archived: true, code: tenantdata.PurgeTenantNotCancelled, status: store.TenantStatusActive,
			setup: func(t *testing.T, p *purgeFixture) { p.setStatus(t, orgA, store.TenantStatusActive) }},
		{name: "a suspended tenant", archived: true, code: tenantdata.PurgeTenantNotCancelled, status: store.TenantStatusSuspended,
			setup: func(t *testing.T, p *purgeFixture) { suspend(t, p) }},
		{name: "a tenant whose archive is being written", archived: true, code: tenantdata.PurgeArchiveInProgress,
			setup: func(t *testing.T, p *purgeFixture) { p.requestArchive(t, orgA) }},
		{name: "a tenant whose export is being written", archived: true, code: tenantdata.PurgeExportInProgress,
			setup: func(t *testing.T, p *purgeFixture) { p.request(t, orgA) }},
		{name: "a tenant without a legal archive", code: tenantdata.PurgeArchiveRequired},
		{name: "a tenant whose archive was not written", code: tenantdata.PurgeArchiveRequired,
			setup: func(t *testing.T, p *purgeFixture) {
				job := p.requestArchive(t, orgA)
				p.useArchive(t, &failingArchive{ArchiveStore: p.archive, part: "manifest", err: errors.New("the bucket is full")})
				p.run(t)
				require.Equal(t, store.TenantDataJobFailed, p.job(t, orgA, job.Id).Status)
			}},
		{name: "a tenant with a CDR that came after its archive", archived: true, code: tenantdata.PurgeArchiveStale,
			setup: func(t *testing.T, p *purgeFixture) {
				require.NoError(t, p.engine.CreateCdr(ctx, cdrOf(orgA, stationA, "tx-aaaa-late", uidA)))
			}},
		{name: "a tenant whose archive is not retained any more", archived: true, code: tenantdata.PurgeArchiveStale,
			setup: func(t *testing.T, p *purgeFixture) {
				p.clock.SetTime(defaultRetainUntil)
			}},
		{name: "a tenant with a session that waits for its CDR", archived: true, code: tenantdata.PurgeCdrsPending,
			setup: func(t *testing.T, p *purgeFixture) {
				require.NoError(t, p.engine.CreateTransaction(ctx, stationA, "tx-aaaa-3", uidA, "ISO14443", nil, 0, false))
				endSession(t, p.engine, stationA, "tx-aaaa-3", start.Add(-30*time.Minute), start.Add(-time.Minute))
			}},
		{name: "a tenant with a session that is charging", archived: true, code: tenantdata.PurgeSessionsActive,
			setup: func(t *testing.T, p *purgeFixture) {
				startSession(t, p.engine, stationA, "tx-aaaa-3", uidA, start.Add(-tenantdata.PurgeActivityWindow).Add(time.Minute))
			}},
		{name: "a tenant with a session that sent a meter value lately", archived: true, code: tenantdata.PurgeSessionsActive,
			setup: func(t *testing.T, p *purgeFixture) {
				startSession(t, p.engine, stationA, "tx-aaaa-3", uidA, start.Add(-3*tenantdata.PurgeActivityWindow))
				require.NoError(t, p.engine.UpdateTransaction(ctx, stationA, "tx-aaaa-3", []store.MeterValue{{
					Timestamp: start.Add(-time.Hour).Format(time.RFC3339), SampledValues: []store.SampledValue{{Value: 100}},
				}}))
			}},
		{name: "a tenant whose tariff another org refers to", archived: true, code: tenantdata.PurgeForeignReferences,
			setup: func(t *testing.T, p *purgeFixture) {
				tariff := &store.Tariff{OrgId: orgA, PartyRef: "party-a", Name: "Standard A"}
				require.NoError(t, p.engine.CreateTariff(ctx, tariff, &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
					Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 2500, StepSize: 1}}}}}))
				require.NoError(t, p.engine.CreateTokenGroup(ctx, &store.TokenGroup{OrgId: orgB, Name: "fleet", OverrideTariffRef: &tariff.Id}))
			}},
		// the order of the checks: the first one that fails is the answer
		{name: "a suspended tenant without a legal archive", code: tenantdata.PurgeTenantNotCancelled, status: store.TenantStatusSuspended,
			setup: func(t *testing.T, p *purgeFixture) { suspend(t, p) }},
		{name: "a tenant without a legal archive and with a session that is charging", code: tenantdata.PurgeArchiveRequired,
			setup: func(t *testing.T, p *purgeFixture) {
				startSession(t, p.engine, stationA, "tx-aaaa-3", uidA, start)
			}},
		{name: "a tenant with a session that waits for its CDR and one that is charging", archived: true, code: tenantdata.PurgeCdrsPending,
			setup: func(t *testing.T, p *purgeFixture) {
				require.NoError(t, p.engine.CreateTransaction(ctx, stationA, "tx-aaaa-3", uidA, "ISO14443", nil, 0, false))
				endSession(t, p.engine, stationA, "tx-aaaa-3", start.Add(-30*time.Minute), start.Add(-time.Minute))
				startSession(t, p.engine, stationA, "tx-aaaa-4", uidA, start)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPurgeFixture(t, tc.archived)
			if tc.setup != nil {
				tc.setup(t, p)
			}
			status := tc.status
			if status == "" {
				status = store.TenantStatusCancelled
			}
			before := p.rows(t, orgA)

			job, done, err := p.RequestPurge(ctx, orgA, requester)
			var refusal *tenantdata.PurgeRefusal
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, tc.code, refusal.Code)
			assert.Nil(t, job)
			assert.False(t, done)

			// nothing is queued and nothing is changed
			p.noPurgeJob(t, orgA)
			assert.Equal(t, status, p.tenant(t, orgA).Status)
			assert.Equal(t, before, p.rows(t, orgA))
			assert.Empty(t, p.invalidated)
		})
	}

	t.Run("an org that is not a tenant", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		for _, orgId := range []string{orgNone, "not-an-org", ""} {
			_, _, err := p.RequestPurge(ctx, orgId, requester)
			assert.ErrorIs(t, err, tenantdata.ErrTenantNotFound, orgId)
		}
	})
}

func TestRequestPurgeQueuesAJob(t *testing.T) {
	ctx := context.Background()

	t.Run("that changes nothing until it runs", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		before := p.rows(t, orgA)
		job, done, err := p.RequestPurge(ctx, strings.ToUpper(orgA), requester)
		require.NoError(t, err)
		assert.False(t, done)
		assert.Equal(t, orgA, job.OrgId)
		assert.Equal(t, store.TenantDataJobPurge, job.Kind)
		assert.Equal(t, store.TenantDataJobQueued, job.Status)
		assert.Equal(t, requester, job.RequestedBy)
		assert.Equal(t, start, job.CreatedAt)

		assert.Equal(t, store.TenantStatusCancelled, p.tenant(t, orgA).Status)
		assert.Equal(t, before, p.rows(t, orgA))
		assert.Empty(t, p.events.Take(t))
	})

	t.Run("a session that has shown no sign of life for a day does not keep the purge away", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		startSession(t, p.engine, stationA, "tx-aaaa-3", uidA, start.Add(-tenantdata.PurgeActivityWindow).Add(-time.Minute))
		p.requestPurge(t, orgA)
	})

	t.Run("a second request gets the job that is queued, whatever the checks say now", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		job := p.requestPurge(t, orgA)
		p.setStatus(t, orgA, store.TenantStatusActive)
		again, done, err := p.RequestPurge(ctx, orgA, "svc:other")
		require.NoError(t, err)
		assert.False(t, done)
		assert.Equal(t, job.Id, again.Id)
		assert.Equal(t, requester, again.RequestedBy)
	})

	t.Run("a request after the purge gets the purge job that succeeded", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		job := p.requestPurge(t, orgA)
		p.run(t)
		again, done, err := p.RequestPurge(ctx, orgA, "svc:other")
		require.NoError(t, err)
		assert.True(t, done)
		assert.Equal(t, job.Id, again.Id)
		assert.Equal(t, store.TenantDataJobSucceeded, again.Status)
		latest, err := p.engine.LatestTenantDataJob(ctx, orgA, store.TenantDataJobPurge, nil)
		require.NoError(t, err)
		assert.Equal(t, job.Id, latest.Id, "no job is made")
	})

	t.Run("a tenant that is purging gets a new job without the checks, and the job makes them", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		require.NoError(t, p.engine.BeginTenantPurge(ctx, orgA))
		// a session that waits for its CDR would refuse the request
		require.NoError(t, p.engine.CreateTransaction(ctx, stationA, "tx-aaaa-3", uidA, "ISO14443", nil, 0, false))
		endSession(t, p.engine, stationA, "tx-aaaa-3", start.Add(-30*time.Minute), start.Add(-time.Minute))
		before := p.rows(t, orgA)

		job := p.requestPurge(t, orgA)
		p.run(t)
		failed := p.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobFailed, failed.Status)
		assert.Equal(t, ptr(tenantdata.PurgeCdrsPending), failed.Error)
		assert.Equal(t, store.TenantStatusCancelled, p.tenant(t, orgA).Status, "the purge went back")
		assert.Equal(t, before, p.rows(t, orgA))
	})
}

func TestRunOncePurgesTheTenant(t *testing.T) {
	ctx := context.Background()
	p := newPurgeFixture(t, true)

	// a file of each org: its export
	exportA, exportB := p.request(t, orgA), p.request(t, orgB)
	p.run(t)
	p.run(t)
	fileA := p.job(t, orgA, exportA.Id).FileId
	fileB := p.job(t, orgB, exportB.Id).FileId
	require.NotNil(t, fileA)
	require.NotNil(t, fileB)
	objectA, objectB := p.filesOf(t, orgA)[0].ObjectKey, p.filesOf(t, orgB)[0].ObjectKey
	require.Contains(t, p.objects.Keys(), objectA)
	// the events until now are published: a purge deletes them
	require.NotEmpty(t, p.events.Take(t))
	// and one that is not published yet stays
	require.NoError(t, p.events.Tx.RunInTx(ctx, func(ctx context.Context) error {
		return p.events.Events.Emit(ctx, events.Event{Type: events.TypeTenantExportCompleted, OrgId: orgA,
			ResourceType: events.ResourceTenantDataJob, ResourceId: exportA.Id,
			Data: events.TenantExportCompletedData{JobId: exportA.Id, OrgId: orgA}})
	}))

	// the legal archive is not reached by a purge: a store that fails every call stands
	// in for it while the purge runs
	archived := map[string]files.RetainedObject{}
	for _, key := range p.archive.Keys() {
		archived[key], _ = p.archive.Object(key)
	}
	require.NotEmpty(t, archived)
	refusing := &refusingArchive{}
	var err error
	p.Archive, err = files.NewArchiveProvider(refusing)
	require.NoError(t, err)

	rowsA, rowsB := p.rows(t, orgA), p.rows(t, orgB)
	require.True(t, some(rowsA))
	tenantB := p.tenant(t, orgB)
	tenantA := p.tenant(t, orgA)

	job := p.requestPurge(t, orgA)
	p.run(t)

	done := p.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Nil(t, done.Error)
	assert.NotNil(t, done.CompletedAt)
	assert.Equal(t, int64(1), done.Counts[string(store.TenantArchiveCdrs)])
	assert.Equal(t, int64(1), done.Counts[tenantdata.PurgeCountFileObjects])
	assert.Equal(t, int64(1), done.Counts["tokens"])
	assert.Equal(t, int64(1), done.Counts["transactions"])
	for name, n := range done.Counts {
		assert.Positive(t, n, name)
	}
	for table, n := range rowsA {
		if table == string(store.TenantArchiveCdrs) || n == 0 {
			continue
		}
		// the rows of a table are counted by its dataset, when it has one
		name := table
		for _, d := range store.TenantDatasets {
			if d.Table == table {
				name = string(d.Name)
			}
		}
		assert.GreaterOrEqual(t, done.Counts[name], n, "the rows deleted from %s", table)
	}

	// nothing of A is left but what is kept
	p.assertNothingLeft(t, orgA)
	purged := p.tenant(t, orgA)
	assert.Equal(t, store.TenantStatusPurged, purged.Status)
	assert.Equal(t, tenantA.OrgId, purged.OrgId)
	assert.Equal(t, tenantA.Path, purged.Path)
	assert.Equal(t, tenantA.Slug, purged.Slug)
	assert.Equal(t, tenantA.OrgKey, purged.OrgKey)
	assert.Empty(t, purged.Hostnames)
	assert.Empty(t, purged.Parties)
	assert.JSONEq(t, `{}`, string(purged.Entitlements))
	assert.JSONEq(t, `{}`, string(purged.Config))
	assert.NotContains(t, p.objects.Keys(), objectA, "the content of the file is deleted")
	_, err = p.GetJob(ctx, orgA, exportA.Id)
	assert.ErrorIs(t, err, store.ErrNotFound, "the export job is deleted")
	kept := p.job(t, orgA, p.archiveJob.Id)
	assert.Equal(t, p.archiveJob.ObjectKey, kept.ObjectKey, "the archive job says where the legal archive is")
	assert.Equal(t, p.archiveJob.Counts, kept.Counts)

	// nothing of B changed
	assert.Equal(t, rowsB, p.rows(t, orgB))
	assert.Equal(t, tenantB, p.tenant(t, orgB))
	assert.Contains(t, p.objects.Keys(), objectB)
	assert.Equal(t, store.TenantDataJobSucceeded, p.job(t, orgB, exportB.Id).Status)

	// the legal archive was not asked anything, and all of it is still there
	assert.Zero(t, refusing.calls.Load())
	assert.Len(t, p.archive.Keys(), len(archived))
	for key, object := range archived {
		still, found := p.archive.Object(key)
		require.True(t, found, key)
		assert.Equal(t, object, still, key)
	}

	// the purge waited once for the other instances, and this instance forgot the tenant
	assert.Equal(t, []time.Duration{purgeWait}, p.waits)
	assert.Contains(t, p.invalidated, orgA)
	assert.NotContains(t, p.invalidated, orgB)

	// the event that was not published, and the end of the purge
	emitted := p.events.Take(t)
	require.Len(t, emitted, 2)
	assert.Equal(t, "tenant.export_completed", emitted[0].Type)
	assert.Equal(t, "tenant.purged", emitted[1].Type)
	assert.Equal(t, orgA, emitted[1].OrgId)
	data := eventstest.Data[events.TenantPurgedData](t, emitted[1])
	assert.Equal(t, events.TenantPurgedData{JobId: job.Id, OrgId: orgA, Counts: done.Counts}, data)
}

// A purge needs neither the file store nor the legal archive when the tenant has no
// files: the job runner takes it without them.
func TestRunOncePurgesWithoutAFileStoreAndALegalArchive(t *testing.T) {
	ctx := context.Background()
	p := newPurgeFixture(t, true)
	service, err := tenantdata.NewService(p.engine, nil, p.events.Events, p.clock, tenantdata.Config{})
	require.NoError(t, err)
	service.Tx = p.events.Tx
	service.Sleep, service.PurgeWait = p.Sleep, p.PurgeWait

	job, _, err := service.RequestPurge(ctx, orgA, requester)
	require.NoError(t, err)
	ran, err := service.RunOnce(ctx)
	require.NoError(t, err)
	require.True(t, ran)
	assert.Equal(t, store.TenantDataJobSucceeded, p.job(t, orgA, job.Id).Status)
	p.assertNothingLeft(t, orgA)
}

func TestRunOnceWithoutAFileStoreRefusesATenantWithFiles(t *testing.T) {
	ctx := context.Background()
	p := newPurgeFixture(t, true)
	p.request(t, orgA)
	p.run(t)
	require.Len(t, p.filesOf(t, orgA), 1)
	service, err := tenantdata.NewService(p.engine, nil, p.events.Events, p.clock, tenantdata.Config{})
	require.NoError(t, err)
	service.Tx = p.events.Tx
	before := p.rows(t, orgA)

	job, _, err := service.RequestPurge(ctx, orgA, requester)
	require.NoError(t, err)
	ran, err := service.RunOnce(ctx)
	require.NoError(t, err)
	require.True(t, ran)
	failed := p.job(t, orgA, job.Id)
	assert.Equal(t, store.TenantDataJobFailed, failed.Status)
	require.NotNil(t, failed.Error)
	assert.Contains(t, *failed.Error, "no file store")
	assert.Equal(t, store.TenantStatusCancelled, p.tenant(t, orgA).Status, "nothing changed")
	assert.Equal(t, before, p.rows(t, orgA))
}

// While the file store is configured and not ready, a purge stays queued, as an export
// does: the purge deletes the files of its tenant through it.
func TestRunOnceLeavesAPurgeQueuedWhileTheFileStoreIsNotReady(t *testing.T) {
	ctx := context.Background()
	p := newPurgeFixture(t, true)
	provider, err := files.NewDeferredProvider(func(context.Context) (*files.Service, error) {
		return nil, errors.New("Vault is sealed")
	}, errors.New("Vault is sealed"))
	require.NoError(t, err)
	p.Files = provider
	job := p.requestPurge(t, orgA)

	ran, err := p.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Equal(t, store.TenantDataJobQueued, p.job(t, orgA, job.Id).Status)
	assert.Equal(t, store.TenantStatusCancelled, p.tenant(t, orgA).Status)
}

func TestRunOnceTakesThePurgeBackBeforeTheFirstDelete(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		during func(t *testing.T, p *purgeFixture)
		code   string
	}{
		{"a CDR that came while the purge waited", func(t *testing.T, p *purgeFixture) {
			require.NoError(t, p.engine.CreateCdr(ctx, cdrOf(orgA, stationA, "tx-aaaa-late", uidA)))
		}, tenantdata.PurgeArchiveStale},
		{"a session that ended without its CDR while the purge waited", func(t *testing.T, p *purgeFixture) {
			require.NoError(t, p.engine.CreateTransaction(ctx, stationA, "tx-aaaa-3", uidA, "ISO14443", nil, 0, false))
			endSession(t, p.engine, stationA, "tx-aaaa-3", start.Add(-30*time.Minute), start)
		}, tenantdata.PurgeCdrsPending},
		{"an archive that ran out while the purge waited", func(t *testing.T, p *purgeFixture) {
			p.clock.SetTime(defaultRetainUntil)
		}, tenantdata.PurgeArchiveStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPurgeFixture(t, true)
			job := p.requestPurge(t, orgA)
			var before map[string]int64
			p.during = func() {
				assert.Equal(t, store.TenantStatusPurging, p.tenant(t, orgA).Status)
				tc.during(t, p)
				before = p.rows(t, orgA)
			}
			p.run(t)

			failed := p.job(t, orgA, job.Id)
			assert.Equal(t, store.TenantDataJobFailed, failed.Status)
			assert.Equal(t, ptr(tc.code), failed.Error)
			assert.Equal(t, store.TenantStatusCancelled, p.tenant(t, orgA).Status, "the tenant is cancelled again")
			assert.Equal(t, before, p.rows(t, orgA), "nothing was deleted")
			_, recorded, err := p.engine.TenantPurgeProgress(ctx, orgA)
			require.NoError(t, err)
			assert.False(t, recorded)
			assert.Equal(t, []string{orgA, orgA, orgA}, p.invalidated, "made purging, and cancelled again")

			emitted := p.events.Take(t)
			require.Len(t, emitted, 1)
			assert.Equal(t, "tenant.purge_failed", emitted[0].Type)
			assert.Equal(t, events.TenantPurgeFailedData{JobId: job.Id, OrgId: orgA, Error: tc.code},
				eventstest.Data[events.TenantPurgeFailedData](t, emitted[0]))

			// a new request is refused for the same reason
			_, _, err = p.RequestPurge(ctx, orgA, requester)
			var refusal *tenantdata.PurgeRefusal
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, tc.code, refusal.Code)
		})
	}
}

func TestResumeAndAPurge(t *testing.T) {
	ctx := context.Background()

	t.Run("a resume before the job starts makes the job fail, and nothing is deleted", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		job := p.requestPurge(t, orgA)
		before := p.rows(t, orgA)
		p.setStatus(t, orgA, store.TenantStatusActive)

		p.run(t)
		failed := p.job(t, orgA, job.Id)
		assert.Equal(t, store.TenantDataJobFailed, failed.Status)
		assert.Equal(t, ptr(tenantdata.PurgeTenantNotCancelled), failed.Error)
		assert.Equal(t, store.TenantStatusActive, p.tenant(t, orgA).Status)
		assert.Equal(t, before, p.rows(t, orgA))
		assert.Empty(t, p.waits)
	})

	t.Run("a tenant that is purging or purged is not resumed, suspended or cancelled", func(t *testing.T) {
		p := newPurgeFixture(t, true)
		job := p.requestPurge(t, orgA)
		statuses := []store.TenantStatus{store.TenantStatusActive, store.TenantStatusSuspended, store.TenantStatusCancelled}
		p.during = func() {
			for _, status := range statuses {
				changed, err := p.engine.SetTenantStatus(ctx, orgA, status)
				require.NoError(t, err)
				assert.False(t, changed, status)
			}
		}
		p.run(t)
		assert.Equal(t, store.TenantDataJobSucceeded, p.job(t, orgA, job.Id).Status)
		for _, status := range statuses {
			changed, err := p.engine.SetTenantStatus(ctx, orgA, status)
			require.NoError(t, err)
			assert.False(t, changed, status)
		}
		p.assertNothingLeft(t, orgA)
	})
}

// stoppingData stops a purge at one call to the store, as a manager that stops there
// would: what the call did is done, and the run ends with an error.
type stoppingData struct {
	store.TenantDataStore
	stopAt string
	// table is the table at which PurgeTenantTable stops
	table   string
	stopped bool
}

var errStopped = errors.New("the manager stopped here")

func (d *stoppingData) stop(at string) error {
	if d.stopped || d.stopAt != at {
		return nil
	}
	d.stopped = true
	return errStopped
}

func (d *stoppingData) DeleteTenantCdrs(ctx context.Context, job *store.TenantDataJob, archiveJobId string, want int64, now time.Time) (int64, error) {
	n, err := d.TenantDataStore.DeleteTenantCdrs(ctx, job, archiveJobId, want, now)
	if err != nil {
		return n, err
	}
	return n, d.stop("cdrs")
}

func (d *stoppingData) PurgeTenantTable(ctx context.Context, orgId, table string, limit int) (int64, error) {
	if table == d.table {
		// a part of the table, and then the stop
		if limit > 1 {
			limit = 1
		}
		n, err := d.TenantDataStore.PurgeTenantTable(ctx, orgId, table, limit)
		if err != nil {
			return n, err
		}
		return n, d.stop("table")
	}
	return d.TenantDataStore.PurgeTenantTable(ctx, orgId, table, limit)
}

func (d *stoppingData) CountTenantRows(ctx context.Context, orgId string) (map[string]int64, error) {
	if err := d.stop("count"); err != nil {
		return nil, err
	}
	return d.TenantDataStore.CountTenantRows(ctx, orgId)
}

// stoppingTenants stops a purge after a change of the status of the tenant.
type stoppingTenants struct {
	store.TenantStore
	data *stoppingData
}

func (s *stoppingTenants) BeginTenantPurge(ctx context.Context, orgId string) error {
	if err := s.TenantStore.BeginTenantPurge(ctx, orgId); err != nil {
		return err
	}
	return s.data.stop("purging")
}

func (s *stoppingTenants) FinishTenantPurge(ctx context.Context, orgId string) error {
	if err := s.TenantStore.FinishTenantPurge(ctx, orgId); err != nil {
		return err
	}
	return s.data.stop("purged")
}

// A purge that stops after any of its steps, or in the middle of one, is taken over by
// a later run when its heartbeat is old, and ends with the tenant purged.
func TestAPurgeThatStopsIsTakenOverAndEnds(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, stopAt, table string
	}{
		{name: "after the tenant is made purging", stopAt: "purging"},
		{name: "while it waits for the other instances", stopAt: "wait"},
		{name: "after the CDRs are deleted", stopAt: "cdrs"},
		{name: "after the files are deleted, in the first table", stopAt: "table", table: "file_credentials"},
		{name: "in the middle of the rows", stopAt: "table", table: "transactions"},
		{name: "in the middle of the rows of the charge stations", stopAt: "table", table: "charge_station_settings"},
		{name: "after the rows, before they are counted", stopAt: "count"},
		{name: "after the tenant is purged", stopAt: "purged"},
		{name: "before the job is ended", stopAt: "end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPurgeFixture(t, true)
			// a file, and settings of the charge station of A
			p.request(t, orgA)
			p.run(t)
			require.NoError(t, p.engine.UpdateChargeStationSettings(ctx, stationA, &store.ChargeStationSettings{
				Settings: map[string]*store.ChargeStationSetting{"HeartbeatInterval": {Value: "300", Status: store.ChargeStationSettingStatusPending}},
			}))
			rowsB := p.rows(t, orgB)
			p.events.Take(t)

			data := &stoppingData{TenantDataStore: p.Data, stopAt: tc.stopAt, table: tc.table}
			p.Data = data
			p.Tenants = &stoppingTenants{TenantStore: p.Tenants, data: data}
			sleep := p.Sleep
			p.Sleep = func(ctx context.Context, d time.Duration) error {
				if err := sleep(ctx, d); err != nil {
					return err
				}
				return data.stop("wait")
			}
			if tc.stopAt == "end" {
				p.events.Events.Err = errStopped
			}

			job := p.requestPurge(t, orgA)
			ran, err := p.RunOnce(ctx)
			assert.True(t, ran)
			require.ErrorIs(t, err, errStopped)
			if tc.stopAt == "end" {
				data.stopped = true
				p.events.Events.Err = nil
			}
			require.True(t, data.stopped, "the purge did not get to the stop")
			stopped := p.job(t, orgA, job.Id)
			assert.Equal(t, store.TenantDataJobRunning, stopped.Status, "the job of a runner that stopped stays running")
			assert.NotEqual(t, store.TenantStatusCancelled, p.tenant(t, orgA).Status)
			assert.Empty(t, p.events.Take(t))

			// the job is taken over when its heartbeat is old
			p.clock.Step(tenantdata.DefaultStaleAfter + time.Second)
			p.run(t)
			done := p.job(t, orgA, job.Id)
			assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
			assert.Equal(t, 2, done.Attempts)
			assert.Equal(t, int64(1), done.Counts[string(store.TenantArchiveCdrs)], "the CDRs of an earlier run are counted")
			p.assertNothingLeft(t, orgA)
			assert.Equal(t, rowsB, p.rows(t, orgB))
			assert.Empty(t, p.filesOf(t, orgA))
			// the second run waited only what was left of the wait
			assert.LessOrEqual(t, len(p.waits), 2)

			emitted := p.events.Take(t)
			require.Len(t, emitted, 1)
			assert.Equal(t, "tenant.purged", emitted[0].Type)
		})
	}
}

// A purge that a new request continues after its job failed, once its CDRs are deleted,
// does not go back and does not look at the legal archive again.
func TestANewRequestContinuesAPurgeAfterItsCdrs(t *testing.T) {
	ctx := context.Background()
	p := newPurgeFixture(t, true)
	data := &stoppingData{TenantDataStore: p.Data, stopAt: "cdrs"}
	p.Data = data
	job := p.requestPurge(t, orgA)
	_, err := p.RunOnce(ctx)
	require.ErrorIs(t, err, errStopped)
	// the job is given up: it was taken over as often as a job may be
	p.MaxAttempts = 1
	p.clock.Step(tenantdata.DefaultStaleAfter + time.Second)
	ran, err := p.RunOnce(ctx)
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Equal(t, store.TenantDataJobFailed, p.job(t, orgA, job.Id).Status)
	assert.Equal(t, store.TenantStatusPurging, p.tenant(t, orgA).Status, "a purge whose CDRs are deleted does not go back")

	// the archive is not complete any more by the count: the CDRs are gone
	p.MaxAttempts = 0
	again := p.requestPurge(t, orgA)
	assert.NotEqual(t, job.Id, again.Id)
	p.run(t)
	done := p.job(t, orgA, again.Id)
	assert.Equal(t, store.TenantDataJobSucceeded, done.Status)
	assert.Equal(t, int64(1), done.Counts[string(store.TenantArchiveCdrs)])
	p.assertNothingLeft(t, orgA)

	kinds := []string{}
	for _, ev := range p.events.Take(t) {
		kinds = append(kinds, ev.Type)
	}
	assert.Equal(t, []string{"tenant.purge_failed", "tenant.purged"}, kinds)
	assert.True(t, slices.Contains(p.invalidated, orgA))
}
