// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// purgeTestOrgC is an org that is no tenant.
const purgeTestOrgC = "0193b2c4-0000-7000-8000-0000000000c3"

// purgeTestArchiveJob is the archive job that the CDRs are compared with. The store does
// not read it: the job of the purge found it.
const purgeTestArchiveJob = "0193b2c4-0000-7000-8000-00000000a7c1"

// beginTestPurge cancels the tenant and makes it purging.
func beginTestPurge(t *testing.T, s store.Engine, orgId string) {
	t.Helper()
	ctx := context.Background()
	found, err := s.SetTenantStatus(ctx, orgId, store.TenantStatusCancelled)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, s.BeginTenantPurge(ctx, orgId))
}

// runningPurgeJob creates a purge job of the org and claims it.
func runningPurgeJob(t *testing.T, s store.Engine, orgId string) *store.TenantDataJob {
	t.Helper()
	createTenantDataJob(t, s, &store.TenantDataJob{
		OrgId: orgId, Kind: store.TenantDataJobPurge, RequestedBy: "svc:provisioner", Params: json.RawMessage(`{}`), CreatedAt: tenantDataT0,
	})
	job, err := s.ClaimTenantDataJob(context.Background(), []store.TenantDataJobKind{store.TenantDataJobPurge},
		tenantDataT0.Add(time.Minute), tenantDataStale, tenantDataMaxAttempts)
	require.NoError(t, err)
	require.Equal(t, orgId, job.OrgId)
	return job
}

func countTenantRows(t *testing.T, s store.Engine, orgId string) map[string]int64 {
	t.Helper()
	counts, err := s.CountTenantRows(context.Background(), orgId)
	require.NoError(t, err)
	return counts
}

// purgeTenantTables deletes from every table of the purge, in batches of limit rows, until
// a whole pass deletes nothing, and returns how many rows it deleted from each table.
func purgeTenantTables(t *testing.T, s store.Engine, orgId string, limit int) map[string]int64 {
	t.Helper()
	deleted := map[string]int64{}
	for {
		var pass int64
		for _, table := range store.TenantPurgeTables() {
			n, err := s.PurgeTenantTable(context.Background(), orgId, table.Table, limit)
			require.NoError(t, err, table.Table)
			if table.Rule != store.TenantPurgeMessageLog {
				require.LessOrEqual(t, n, int64(limit), "a batch of %s", table.Table)
			}
			deleted[table.Table] += n
			pass += n
		}
		if pass == 0 {
			return deleted
		}
	}
}

// exportTenant returns the text of every dataset of the org.
func exportTenant(t *testing.T, s store.Engine, orgId string) map[store.TenantDataset]string {
	t.Helper()
	texts := map[store.TenantDataset]string{}
	for i := range store.TenantDatasets {
		name := store.TenantDatasets[i].Name
		texts[name] = exportTenantDataset(t, s, orgId, name).text
	}
	return texts
}

func findPurgeTransaction(t *testing.T, s store.Engine, stationKey, transactionId string) *store.Transaction {
	t.Helper()
	transaction, err := s.FindTransactionSummary(context.Background(), stationKey, transactionId)
	require.NoError(t, err)
	return transaction
}

// TestTenantPurgeStore is the contract of store.TenantPurgeStore and of the statuses of a
// purge in store.TenantStore, for the backends that can purge a tenant.
func TestTenantPurgeStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("a cancelled tenant becomes purging, goes back to cancelled and ends purged", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		newTenantDataFixture(t, s, pki, orgB, "MARKB", 2)
		tenantB := getTenant(t, s, orgB)
		status := func() store.TenantStatus { return getTenant(t, s, orgA).Status }

		// only a cancelled tenant becomes purging, and only a purging one goes on
		for _, org := range []string{orgA, purgeTestOrgC, "not-an-org"} {
			want := store.ErrInvalidState
			if org != orgA {
				want = store.ErrNotFound
			}
			assert.ErrorIs(t, s.BeginTenantPurge(ctx, org), want, org)
			assert.ErrorIs(t, s.RevertTenantPurge(ctx, org), want, org)
			assert.ErrorIs(t, s.FinishTenantPurge(ctx, org), want, org)
		}
		assert.Equal(t, store.TenantStatusActive, status())

		beginTestPurge(t, s, orgA)
		assert.Equal(t, store.TenantStatusPurging, status())
		assert.ErrorIs(t, s.BeginTenantPurge(ctx, orgA), store.ErrInvalidState)

		// a purging tenant is not changed by anything else, and is no tenant to reach
		for _, to := range []store.TenantStatus{store.TenantStatusActive, store.TenantStatusSuspended, store.TenantStatusCancelled} {
			found, err := s.SetTenantStatus(ctx, orgA, to)
			require.NoError(t, err)
			assert.False(t, found, "set %s", to)
		}
		changed := getTenant(t, s, orgA)
		changed.Hostnames = []string{"other.example.com"}
		assert.ErrorIs(t, s.PutTenant(ctx, changed), store.ErrTenantPurged)
		subtree, err := s.ListSubtreeOrgIds(ctx, orgA)
		require.NoError(t, err)
		assert.NotContains(t, subtree, orgA)
		assert.Equal(t, store.TenantStatusPurging, status())

		// back, as long as nothing was deleted
		require.NoError(t, s.RevertTenantPurge(ctx, orgA))
		assert.Equal(t, store.TenantStatusCancelled, status())
		assert.ErrorIs(t, s.RevertTenantPurge(ctx, orgA), store.ErrInvalidState)
		assert.ErrorIs(t, s.FinishTenantPurge(ctx, orgA), store.ErrInvalidState)

		before := getTenant(t, s, orgA)
		require.NoError(t, s.BeginTenantPurge(ctx, orgA))
		require.NoError(t, s.FinishTenantPurge(ctx, orgA))

		// the tombstone: who the tenant was, nothing of what it had
		purged := getTenant(t, s, orgA)
		assert.Equal(t, store.TenantStatusPurged, purged.Status)
		assert.Equal(t, before.OrgId, purged.OrgId)
		assert.Equal(t, before.ParentId, purged.ParentId)
		assert.Equal(t, before.Path, purged.Path)
		assert.Equal(t, before.Slug, purged.Slug)
		assert.Equal(t, before.OrgKey, purged.OrgKey)
		assert.Empty(t, purged.Hostnames)
		assert.Empty(t, purged.Parties)
		assert.JSONEq(t, `{}`, string(purged.Entitlements))
		assert.JSONEq(t, `{}`, string(purged.Config))
		byHost, err := s.GetTenantByHost(ctx, "marka.ocpp.example.com")
		require.NoError(t, err)
		assert.Nil(t, byHost, "the hostname is free")
		byKey, err := s.GetTenantByOrgKey(ctx, "marka")
		require.NoError(t, err)
		require.NotNil(t, byKey, "the org key stays with the tenant")
		assert.Equal(t, orgA, byKey.OrgId)

		// purged is the end
		require.NoError(t, s.FinishTenantPurge(ctx, orgA))
		assert.ErrorIs(t, s.BeginTenantPurge(ctx, orgA), store.ErrInvalidState)
		assert.ErrorIs(t, s.RevertTenantPurge(ctx, orgA), store.ErrInvalidState)
		found, err := s.SetTenantStatus(ctx, orgA, store.TenantStatusActive)
		require.NoError(t, err)
		assert.False(t, found)
		assert.ErrorIs(t, s.PutTenant(ctx, minimalTenant(orgA, before.Slug, before.OrgKey)), store.ErrTenantPurged)
		assert.Equal(t, store.TenantStatusPurged, status())

		assertSameTenant(t, tenantB, getTenant(t, s, orgB))
	})

	t.Run("a purged tenant keeps its hostnames while a charge station with its org key is in another org", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		newTenantDataFixture(t, s, pki, orgB, "MARKB", 2)
		require.NoError(t, s.SetChargeStationAuth(ctx, "marka.MOVED", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgB}))

		beginTestPurge(t, s, orgA)
		require.NoError(t, s.FinishTenantPurge(ctx, orgA))
		purged := getTenant(t, s, orgA)
		assert.Equal(t, store.TenantStatusPurged, purged.Status)
		assert.Equal(t, []string{"marka.ocpp.example.com"}, purged.Hostnames)
		assert.Empty(t, purged.Parties)
		byHost, err := s.GetTenantByHost(ctx, "marka.ocpp.example.com")
		require.NoError(t, err)
		require.NotNil(t, byHost)
		assert.Equal(t, orgA, byHost.OrgId)
	})

	t.Run("the CDRs go in one step that compares their number with the archive", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		a := newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		newTenantDataFixture(t, s, pki, orgB, "MARKB", 2)
		// sessions of charge stations that are not registered: their rows have the org of no
		// tenant, and their CDRs the org of the tenant that has the org key
		for _, legacy := range []struct{ org, station, transaction string }{
			{orgA, "marka.GONE", "tx-legacy-a"},
			{orgB, "markb.GONE", "tx-legacy-b"},
		} {
			require.NoError(t, s.CreateTransaction(ctx, legacy.station, legacy.transaction, "LEGACY", "ISO14443", nil, 0, false))
			cdr := testCdr(legacy.station, legacy.transaction)
			cdr.OrgId = legacy.org
			createCdr(t, s, cdr)
			require.Equal(t, store.LegacyOrgId, findPurgeTransaction(t, s, legacy.station, legacy.transaction).OrgId)
		}
		job := runningPurgeJob(t, s, orgA)
		now := tenantDataT0.Add(2 * time.Minute)

		nothingDeleted := func(msg string) {
			t.Helper()
			assert.Equal(t, int64(2), countTenantRows(t, s, orgA)["cdrs"], msg)
			assert.NotNil(t, findPurgeTransaction(t, s, "marka.GONE", "tx-legacy-a"), msg)
			_, recorded, err := s.TenantPurgeProgress(ctx, orgA)
			require.NoError(t, err)
			assert.False(t, recorded, msg)
		}

		// not while the tenant is cancelled
		found, err := s.SetTenantStatus(ctx, orgA, store.TenantStatusCancelled)
		require.NoError(t, err)
		require.True(t, found)
		_, err = s.DeleteTenantCdrs(ctx, job, purgeTestArchiveJob, 2, now)
		assert.ErrorIs(t, err, store.ErrInvalidState)
		nothingDeleted("cancelled")
		require.NoError(t, s.BeginTenantPurge(ctx, orgA))

		// not another number than the archive holds
		for _, want := range []int64{0, 1, 3} {
			_, err := s.DeleteTenantCdrs(ctx, job, purgeTestArchiveJob, want, now)
			assert.ErrorIs(t, err, store.ErrTenantCdrsDiffer, "want %d", want)
			nothingDeleted("a number that differs")
		}
		// not for a job that is not this attempt of a running purge job of the org
		stale := *job
		stale.Attempts++
		_, err = s.DeleteTenantCdrs(ctx, &stale, purgeTestArchiveJob, 2, now)
		assert.ErrorIs(t, err, store.ErrInvalidState)
		nothingDeleted("a stale attempt")
		export := *job
		export.Kind = store.TenantDataJobExport
		_, err = s.DeleteTenantCdrs(ctx, &export, purgeTestArchiveJob, 2, now)
		assert.ErrorIs(t, err, store.ErrInvalidState)
		nothingDeleted("an export job")
		unknown := *job
		unknown.Id = "0193b2c4-0000-7000-8000-00000000dead"
		_, err = s.DeleteTenantCdrs(ctx, &unknown, purgeTestArchiveJob, 2, now)
		assert.ErrorIs(t, err, store.ErrNotFound)
		nothingDeleted("a job that is not there")
		_, err = s.DeleteTenantCdrs(ctx, job, "not-a-job", 2, now)
		assert.Error(t, err)
		nothingDeleted("an archive job that is no id")
		_, err = s.DeleteTenantCdrs(ctx, job, purgeTestArchiveJob, -1, now)
		assert.Error(t, err)
		nothingDeleted("a negative number")

		deleted, err := s.DeleteTenantCdrs(ctx, job, purgeTestArchiveJob, 2, now)
		require.NoError(t, err)
		assert.Equal(t, int64(2), deleted)

		assert.Zero(t, countTenantRows(t, s, orgA)["cdrs"])
		assert.Nil(t, findPurgeTransaction(t, s, "marka.GONE", "tx-legacy-a"), "the session that only a CDR of the org named")
		assert.NotNil(t, findPurgeTransaction(t, s, a.station, "tx-marka-1"), "a session of the org goes with the rows, not with the CDRs")
		assert.Equal(t, int64(2), countTenantRows(t, s, orgB)["cdrs"])
		assert.NotNil(t, findPurgeTransaction(t, s, "markb.GONE", "tx-legacy-b"))

		at := store.TenantDataTimestamp(now)
		want := store.TenantPurgeProgress{CdrsDeleted: true, ArchiveJobId: purgeTestArchiveJob, Cdrs: 2, LegacySessions: 1, At: &at}
		progress, recorded, err := s.TenantPurgeProgress(ctx, orgA)
		require.NoError(t, err)
		require.True(t, recorded)
		require.NotNil(t, progress.At)
		assert.True(t, at.Equal(*progress.At))
		progress.At = &at
		assert.Equal(t, want, progress)
		ofJob, recorded := store.TenantPurgeProgressOf(getTenantDataJob(t, s, orgA, job.Id))
		require.True(t, recorded)
		ofJob.At = &at
		assert.Equal(t, want, ofJob)
		_, recorded, err = s.TenantPurgeProgress(ctx, orgB)
		require.NoError(t, err)
		assert.False(t, recorded)

		// from here on the purge does not go back
		assert.ErrorIs(t, s.RevertTenantPurge(ctx, orgA), store.ErrInvalidState)
		assert.Equal(t, store.TenantStatusPurging, getTenant(t, s, orgA).Status)
	})

	t.Run("the rows of the org go in batches and no row of another org goes", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		a := newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		newTenantDataFixture(t, s, pki, orgB, "MARKB", 2)
		// more rows than one batch in a table
		for _, uid := range []string{"MARKAUID0002", "MARKAUID0003"} {
			require.NoError(t, s.SetToken(ctx, testToken(orgA, "TWK", uid)))
		}
		countsB := countTenantRows(t, s, orgB)
		exportB := exportTenant(t, s, orgB)
		tenantB := getTenant(t, s, orgB)
		countsA := countTenantRows(t, s, orgA)
		for _, table := range []string{"cdrs", "tokens", "token_groups", "tariffs", "tariff_versions", "transactions", "charge_stations",
			"charge_station_settings", "asset_locations", "asset_evses", "asset_connectors", "files", "file_credentials",
			"tenant_trust_anchors", "commands", "session_rules", "reservations", "charging_profiles",
			"device_model_variables", "device_model_report_requests"} {
			assert.Positive(t, countsA[table], table)
		}
		assert.Equal(t, int64(3), countsA["tokens"])
		for _, table := range store.TenantPurgeTables() {
			assert.Contains(t, countsA, table.Table, "every table of the purge is counted")
		}

		// nothing while the tenant is not purging
		_, err := s.PurgeTenantTable(ctx, orgA, "tokens", 10)
		assert.ErrorIs(t, err, store.ErrInvalidState)
		_, err = s.PurgeTenantDataset(ctx, orgA, "tokens", 10)
		assert.ErrorIs(t, err, store.ErrInvalidState)
		assert.Equal(t, countsA, countTenantRows(t, s, orgA))

		job := runningPurgeJob(t, s, orgA)
		beginTestPurge(t, s, orgA)
		_, err = s.DeleteTenantCdrs(ctx, job, purgeTestArchiveJob, countsA["cdrs"], tenantDataT0.Add(2*time.Minute))
		require.NoError(t, err)

		deleted := purgeTenantTables(t, s, orgA, 1)
		for table, n := range countsA {
			if table != "cdrs" {
				assert.Equal(t, n, deleted[table], "the rows of %s that were counted are the rows that went", table)
			}
		}
		for table, n := range countTenantRows(t, s, orgA) {
			assert.Zero(t, n, "rows of the org left in %s", table)
		}
		assert.Nil(t, findPurgeTransaction(t, s, a.station, "tx-marka-1"))
		// the purge job stays: it says what was deleted
		assert.Equal(t, store.TenantDataJobRunning, getTenantDataJob(t, s, orgA, job.Id).Status)

		assert.Equal(t, countsB, countTenantRows(t, s, orgB))
		assert.Equal(t, exportB, exportTenant(t, s, orgB))
		assertSameTenant(t, tenantB, getTenant(t, s, orgB))

		require.NoError(t, s.FinishTenantPurge(ctx, orgA))
		assert.Equal(t, store.TenantStatusPurged, getTenant(t, s, orgA).Status)
		_, err = s.PurgeTenantTable(ctx, orgA, "tokens", 10)
		assert.ErrorIs(t, err, store.ErrInvalidState, "a purged tenant has nothing left to purge")
	})

	t.Run("a credential of another org to a file of the org goes with the file", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		newTenantDataFixture(t, s, pki, orgB, "MARKB", 2)
		inherited := createFile(t, s, testFile(orgA, store.FileKindFirmware))
		credential := testFileCredential(inherited, store.FileCredentialDownload, nil)
		credential.OrgId, credential.StationKey = orgB, ptr("markb.CP001")
		createFileCredential(t, s, credential)
		countsB := countTenantRows(t, s, orgB)
		exportB := exportTenant(t, s, orgB)

		job := runningPurgeJob(t, s, orgA)
		beginTestPurge(t, s, orgA)
		_, err := s.DeleteTenantCdrs(ctx, job, purgeTestArchiveJob, 1, tenantDataT0.Add(2*time.Minute))
		require.NoError(t, err)
		purgeTenantTables(t, s, orgA, store.TenantPurgeBatchSize)

		for table, n := range countTenantRows(t, s, orgA) {
			assert.Zero(t, n, table)
		}
		_, err = s.GetFileCredentialByUsername(ctx, credential.Username)
		assert.ErrorIs(t, err, store.ErrNotFound, "the credential of B to the file of A is gone with the file")
		countsB["file_credentials"]--
		assert.Equal(t, countsB, countTenantRows(t, s, orgB), "nothing else of B changed")
		assert.Equal(t, exportB, exportTenant(t, s, orgB))
	})

	t.Run("a purge deletes from the tables it names only, in batches it allows", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		beginTestPurge(t, s, orgA)
		before := countTenantRows(t, s, orgA)

		for _, table := range []string{"cdrs", "tenant_hostnames", "tenants", "certificates", "platform_issuing_cas", "schema_migrations",
			"no_such_table", "tokens; DELETE FROM tokens", ""} {
			_, err := s.PurgeTenantTable(ctx, orgA, table, 10)
			assert.Error(t, err, table)
		}
		for _, dataset := range []store.TenantDataset{"cdrs", "tenant", "tenant_hostnames", "no_such_dataset", ""} {
			_, err := s.PurgeTenantDataset(ctx, orgA, dataset, 10)
			assert.Error(t, err, string(dataset))
		}
		for _, limit := range []int{0, -1, store.TenantPurgeBatchSize + 1} {
			_, err := s.PurgeTenantTable(ctx, orgA, "tokens", limit)
			assert.Error(t, err, "limit %d", limit)
		}
		_, err := s.PurgeTenantTable(ctx, purgeTestOrgC, "tokens", 10)
		assert.ErrorIs(t, err, store.ErrNotFound)
		assert.Equal(t, before, countTenantRows(t, s, orgA))

		n, err := s.PurgeTenantDataset(ctx, orgA, "tokens", 10)
		require.NoError(t, err)
		assert.Equal(t, int64(1), n)
		assert.Zero(t, countTenantRows(t, s, orgA)["tokens"])
	})

	t.Run("the checks count what a purge looks at", func(t *testing.T) {
		s := newStore(t)
		pki := newTrustPKI(t, s)
		a := newTenantDataFixture(t, s, pki, orgA, "MARKA", 1)
		newTenantDataFixture(t, s, pki, orgB, "MARKB", 2)
		checks := func(orgId string, activeSince time.Time) store.TenantPurgeChecks {
			t.Helper()
			c, err := s.TenantPurgeChecks(ctx, orgId, activeSince)
			require.NoError(t, err)
			require.NotNil(t, c)
			return *c
		}
		hourAgo, inAnHour := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		// the session of the fixture has its CDR, started half an hour ago and has not ended
		startedAt := time.Now().Add(-30 * time.Minute).UTC()
		require.NoError(t, s.UpdateTransactionDetails(ctx, a.station, "tx-marka-1", &store.TransactionDetails{StartedAt: &startedAt}))
		require.NoError(t, s.UpdateTransactionDetails(ctx, "markb.CP001", "tx-markb-1", &store.TransactionDetails{StartedAt: &startedAt}))

		assert.Equal(t, store.TenantPurgeChecks{Cdrs: 1, SessionsActive: 1, Files: 1}, checks(orgA, hourAgo))
		assert.Equal(t, store.TenantPurgeChecks{Cdrs: 1, Files: 1}, checks(orgA, inAnHour))

		// a session that ended without its CDR
		endedStart, endedStop := time.Now().Add(-3*time.Hour).UTC(), time.Now().Add(-2*time.Hour).UTC()
		require.NoError(t, s.CreateTransaction(ctx, a.station, "tx-ended", "MARKAUID0001", "ISO14443", nil, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, a.station, "tx-ended", &store.TransactionDetails{StartedAt: &endedStart, StoppedAt: &endedStop}))
		// a row of another org that refers to a row of the org
		tariff := testTariff("Shared")
		tariff.OrgId = orgA
		createTariff(t, s, tariff, testTariffVersion(2000))
		createTokenGroup(t, s, &store.TokenGroup{OrgId: orgB, Name: "Borrowed", OverrideTariffRef: &tariff.Id})

		assert.Equal(t, store.TenantPurgeChecks{Cdrs: 1, CdrsPending: 1, SessionsActive: 0, ForeignReferences: 1, Files: 1}, checks(orgA, inAnHour))

		// a charge station of another org has a credential to a file of the org (a firmware
		// that an org below inherits)
		inherited := createFile(t, s, testFile(orgA, store.FileKindFirmware))
		credential := testFileCredential(inherited, store.FileCredentialDownload, nil)
		credential.OrgId, credential.StationKey = orgB, ptr("markb.CP001")
		createFileCredential(t, s, credential)
		assert.Equal(t, store.TenantPurgeChecks{Cdrs: 1, CdrsPending: 1, ForeignReferences: 1, Files: 2}, checks(orgA, inAnHour),
			"a credential of another org to a file of the org refuses nothing: it goes with the file")
		assert.Equal(t, store.TenantPurgeChecks{Cdrs: 1, SessionsActive: 1, Files: 1}, checks(orgB, hourAgo),
			"a reference to another org is not a reference to the org")
		assert.Equal(t, store.TenantPurgeChecks{}, checks(purgeTestOrgC, hourAgo))
	})
}

// TenantFixture is one org that FillTenants stores data for.
type TenantFixture struct {
	OrgId string
	// Mark is in the values of the org; the org key of the tenant is the mark in lower
	// case.
	Mark string
	// Station is the charge station of the org, registered in it: set by FillTenants.
	Station string
}

// FillTenants stores, for each org, data of every kind that the store API can write, as
// the contract of the export does, and returns the orgs with their charge stations. It is
// for the tests of a backend that add to it what only the backend holds.
func FillTenants(t *testing.T, s store.Engine, orgs ...TenantFixture) []TenantFixture {
	t.Helper()
	pki := newTrustPKI(t, s)
	filled := make([]TenantFixture, len(orgs))
	for i, org := range orgs {
		org.Station = newTenantDataFixture(t, s, pki, org.OrgId, org.Mark, i+1).station
		filled[i] = org
	}
	return filled
}
