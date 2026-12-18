// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestTenantDataJobStore(t *testing.T) {
	storetest.TestTenantDataJobStore(t, emptyTestStore)
}

func TestTenantDataStore(t *testing.T) {
	storetest.TestTenantDataStore(t, emptyTestStore)
}

func TestTenantPurgeStore(t *testing.T) {
	storetest.TestTenantPurgeStore(t, emptyTestStore)
}

func TestTenantArchiveStore(t *testing.T) {
	storetest.TestTenantArchiveStore(t, emptyTestStore)
}

// schemaTables returns the columns of every table of the schema by the name of the table.
// The partitions of a table are not tables of their own here: their rows are the rows of
// the table that they are a part of.
func schemaTables(t *testing.T) map[string][]string {
	t.Helper()
	ctx := context.Background()
	rows, err := testPool.Query(ctx, `
		SELECT c.relname::text, a.attname::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		ORDER BY c.relname, a.attnum`)
	require.NoError(t, err)
	defer rows.Close()
	tables := map[string][]string{}
	for rows.Next() {
		var table, column string
		require.NoError(t, rows.Scan(&table, &column))
		tables[table] = append(tables[table], column)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, tables)
	return tables
}

// The guard of the export: every table of the schema is in a dataset or is excluded with a
// reason, and every column of a table of a dataset is exported or omitted with a reason. A
// migration that adds a table or a column fails this test until somebody has decided
// whether the new data leaves the manager in an export. A dataset that names a table or a
// column that is not there fails it too.
func TestEveryTableAndColumnIsExportedOrLeftOutOnPurpose(t *testing.T) {
	require.NoError(t, store.CheckTenantDatasets(store.TenantDatasets, store.TenantDataExcludedTables))
	tables := schemaTables(t)

	datasetOf := map[string]*store.TenantDatasetSpec{}
	for i := range store.TenantDatasets {
		datasetOf[store.TenantDatasets[i].Table] = &store.TenantDatasets[i]
	}

	for table, columns := range tables {
		_, exported := datasetOf[table]
		_, excluded := store.TenantDataExcludedTables[table]
		assert.True(t, exported || excluded,
			"the table %s is in no dataset of store.TenantDatasets and not in store.TenantDataExcludedTables: decide whether its rows are exported", table)
		if slices.Contains(columns, "org_id") {
			assert.True(t, exported || excluded, "the table %s holds data of an org (org_id) and is neither exported nor excluded", table)
		}
	}
	for table := range store.TenantDataExcludedTables {
		assert.Contains(t, tables, table, "store.TenantDataExcludedTables names the table %s that the schema does not have", table)
	}

	for i := range store.TenantDatasets {
		spec := &store.TenantDatasets[i]
		columns, found := tables[spec.Table]
		if !assert.True(t, found, "the dataset %s names the table %s that the schema does not have", spec.Name, spec.Table) {
			continue
		}

		declared := map[string]bool{}
		for _, c := range spec.Columns {
			declared[c.Name] = true
			assert.Contains(t, columns, c.Name, "the dataset %s exports the column %s that %s does not have", spec.Name, c.Name, spec.Table)
		}
		for name := range spec.Omitted {
			declared[name] = true
			assert.Contains(t, columns, name, "the dataset %s omits the column %s that %s does not have", spec.Name, name, spec.Table)
		}
		for _, column := range columns {
			assert.True(t, declared[column],
				"the column %s.%s is neither exported nor omitted by the dataset %s: decide whether it leaves the manager in an export",
				spec.Table, column, spec.Name)
		}
		for _, name := range spec.OrderBy {
			assert.Contains(t, columns, name, "the dataset %s is ordered by the column %s that %s does not have", spec.Name, name, spec.Table)
		}

		// how the rows belong to an org is what the table says
		hasOrg := slices.Contains(columns, "org_id")
		switch spec.Owner {
		case store.TenantDataOwnerOrg:
			assert.True(t, hasOrg, "the dataset %s: %s has no org_id", spec.Name, spec.Table)
		case store.TenantDataOwnerStation:
			assert.Contains(t, columns, "charge_station_id", string(spec.Name))
		case store.TenantDataOwnerTransaction:
			assert.Contains(t, columns, "charge_station_id", string(spec.Name))
			assert.Contains(t, columns, "transaction_id", string(spec.Name))
		case store.TenantDataOwnerTariff:
			assert.Contains(t, columns, "tariff_id", string(spec.Name))
		}
		if hasOrg {
			assert.Equal(t, store.TenantDataOwnerOrg, spec.Owner,
				"the dataset %s: the rows of %s say which org they belong to, and stay with it", spec.Name, spec.Table)
		}
	}
}

// What a dataset leaves out is not read from the database at all: a row that held it could
// not be handed on by mistake.
func TestTenantDatasetStatementsReadOnlyWhatIsExported(t *testing.T) {
	ctx := context.Background()
	for i := range store.TenantDatasets {
		spec := &store.TenantDatasets[i]
		statement, err := postgres.TenantDatasetStatement(spec)
		require.NoError(t, err, string(spec.Name))

		// the statement is one that the database accepts, and gives one column: the row
		rows, err := testPool.Query(ctx, statement, testOrgA)
		require.NoError(t, err, string(spec.Name))
		fields := rows.FieldDescriptions()
		rows.Close()
		require.NoError(t, rows.Err(), string(spec.Name))
		require.Len(t, fields, 1, string(spec.Name))
	}
}

// The statements of the legal archive are ones that the database accepts, and give one
// column: the row.
func TestTenantArchiveStatementsAreAccepted(t *testing.T) {
	ctx := context.Background()
	for i := range store.TenantArchiveSets {
		set := &store.TenantArchiveSets[i]
		statement, err := postgres.TenantArchiveStatement(set)
		require.NoError(t, err, string(set.Name))

		rows, err := testPool.Query(ctx, statement, testOrgA)
		require.NoError(t, err, string(set.Name))
		fields := rows.FieldDescriptions()
		rows.Close()
		require.NoError(t, rows.Err(), string(set.Name))
		require.Len(t, fields, 1, string(set.Name))
	}
}

// The snapshot of the legal archive is a transaction of its own: it cannot be read inside
// a transaction of the caller, which would be another snapshot.
func TestReadTenantArchiveRefusesInsideATransaction(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)

	called := false
	err := s.RunInTx(ctx, func(ctx context.Context) error {
		return s.ReadTenantArchive(ctx, testOrgA, func(store.TenantArchiveSnapshot) error {
			called = true
			return nil
		})
	})
	require.ErrorContains(t, err, "cannot be read inside another")
	assert.False(t, called)
}

// The times of the legal archive are in UTC, whatever the time zone of the session and of
// the database is.
func TestReadTenantArchiveGivesTimesInUTC(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	cet := time.FixedZone("CET", 3600)
	cdr := &store.Cdr{
		OrgId: testOrgA, StationKey: "utc.CP001", TransactionId: "tx-utc", FinancialType: store.CdrFinancialTypeDebit,
		StartDateTime: time.Date(2026, 12, 12, 10, 30, 0, 0, cet), EndDateTime: time.Date(2026, 12, 12, 11, 30, 0, 123456000, cet),
		AuthMethod: store.CdrAuthMethodAuthRequest, Token: store.CdrToken{Uid: "UID1", Type: "RFID"}, Currency: "EUR",
		ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
	}
	require.NoError(t, s.CreateCdr(ctx, cdr))

	var row json.RawMessage
	require.NoError(t, s.ReadTenantArchive(ctx, testOrgA, func(snapshot store.TenantArchiveSnapshot) error {
		count, err := snapshot.ReadSet(ctx, store.TenantArchiveCdrs, func(r json.RawMessage) error {
			row = slices.Clone(r)
			return nil
		})
		require.EqualValues(t, 1, count)
		return err
	}))
	var archived struct {
		StartDateTime string `json:"start_date_time"`
		EndDateTime   string `json:"end_date_time"`
	}
	require.NoError(t, json.Unmarshal(row, &archived))
	assert.Equal(t, "2026-12-12T09:30:00+00:00", archived.StartDateTime)
	assert.Equal(t, "2026-12-12T10:30:00.123456+00:00", archived.EndDateTime)
}

// The times of an export are in UTC, whatever the time zone of the session and of the
// database is.
func TestExportTenantDatasetGivesTimesInUTC(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	_, err := testPool.Exec(ctx, `INSERT INTO tenants (org_id, path, slug, org_key, created_at, updated_at)
		VALUES ($1, 'o_a', 'tenant-a', 'aaaa', '2026-12-12 10:30:00+01', '2026-12-12 10:30:00.123456+01')`, testOrgA)
	require.NoError(t, err)

	var rows []json.RawMessage
	count, err := s.ExportTenantDataset(ctx, testOrgA, "tenant", func(row json.RawMessage) error {
		rows = append(rows, slices.Clone(row))
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	var tenant struct {
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	}
	require.NoError(t, json.Unmarshal(rows[0], &tenant))
	assert.Equal(t, "2026-12-12T09:30:00+00:00", tenant.CreatedAt)
	assert.Equal(t, "2026-12-12T09:30:00.123456+00:00", tenant.UpdatedAt)
}

// An export inside a transaction of the caller reads what that transaction wrote and
// leaves the transaction usable.
func TestExportTenantDatasetInsideATransaction(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)

	err := s.RunInTx(ctx, func(ctx context.Context) error {
		token := orgTestToken("TXUID0001", testOrgA)
		if err := s.SetToken(ctx, token); err != nil {
			return err
		}
		count, err := s.ExportTenantDataset(ctx, testOrgA, "tokens", func(json.RawMessage) error { return nil })
		if err != nil {
			return err
		}
		assert.Equal(t, int64(1), count)
		// the transaction still works after the export
		_, _, err = s.CreateTenantDataJob(ctx, &store.TenantDataJob{OrgId: testOrgA, Kind: store.TenantDataJobExport, RequestedBy: "svc:test"})
		return err
	})
	require.NoError(t, err)
	_, err = s.LatestTenantDataJob(ctx, testOrgA, store.TenantDataJobExport, nil)
	require.NoError(t, err)
}

// The CHECKs and the unique index of the table refuse what the store never writes,
// whoever writes it.
func TestTenantDataJobsTableRefusesWhatTheStoreNeverWrites(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t)
	_, created, err := s.CreateTenantDataJob(ctx, &store.TenantDataJob{OrgId: testOrgA, Kind: store.TenantDataJobExport, RequestedBy: "svc:test"})
	require.NoError(t, err)
	require.True(t, created)

	insert := `INSERT INTO tenant_data_jobs (id, org_id, kind, status, params, requested_by, sha256, size_bytes, counts, error, attempts,
			created_at, heartbeat_at, completed_at)
		VALUES (gen_random_uuid(), '` + testOrgB + `', `
	for name, tc := range map[string]struct{ values, constraint string }{
		"a kind that is none":         {`'delete', 'queued', '{}', 'svc', NULL, NULL, '{}', NULL, 0, NOW(), NULL, NULL`, "tenant_data_jobs_kind_check"},
		"a status that is none":       {`'export', 'done', '{}', 'svc', NULL, NULL, '{}', NULL, 0, NOW(), NULL, NULL`, "tenant_data_jobs_status_check"},
		"parameters in a list":        {`'export', 'queued', '[]', 'svc', NULL, NULL, '{}', NULL, 0, NOW(), NULL, NULL`, "tenant_data_jobs_params_check"},
		"counts in a list":            {`'export', 'queued', '{}', 'svc', NULL, NULL, '[]', NULL, 0, NOW(), NULL, NULL`, "tenant_data_jobs_counts_check"},
		"nobody asked":                {`'export', 'queued', '{}', '', NULL, NULL, '{}', NULL, 0, NOW(), NULL, NULL`, "tenant_data_jobs_requested_by_check"},
		"a hash in capitals":          {`'export', 'queued', '{}', 'svc', '` + strings.Repeat("AB", 32) + `', NULL, '{}', NULL, 0, NOW(), NULL, NULL`, "tenant_data_jobs_sha256_check"},
		"a negative size":             {`'export', 'queued', '{}', 'svc', NULL, -1, '{}', NULL, 0, NOW(), NULL, NULL`, "tenant_data_jobs_size_check"},
		"negative attempts":           {`'export', 'queued', '{}', 'svc', NULL, NULL, '{}', NULL, -1, NOW(), NULL, NULL`, "tenant_data_jobs_attempts_check"},
		"running without a heartbeat": {`'export', 'running', '{}', 'svc', NULL, NULL, '{}', NULL, 1, NOW(), NULL, NULL`, "tenant_data_jobs_running_check"},
		"ended without the time":      {`'export', 'succeeded', '{}', 'svc', NULL, NULL, '{}', NULL, 1, NOW(), NULL, NULL`, "tenant_data_jobs_completed_check"},
		"queued with a time of end":   {`'export', 'queued', '{}', 'svc', NULL, NULL, '{}', NULL, 0, NOW(), NULL, NOW()`, "tenant_data_jobs_completed_check"},
		"failed without an error":     {`'export', 'failed', '{}', 'svc', NULL, NULL, '{}', NULL, 1, NOW(), NULL, NOW()`, "tenant_data_jobs_failed_check"},
	} {
		_, err := testPool.Exec(ctx, insert+tc.values+`)`)
		requireConstraint(t, err, tc.constraint, name)
	}

	// a second active job of the kind for the org that has one
	_, err = testPool.Exec(ctx, `INSERT INTO tenant_data_jobs (id, org_id, kind, status, requested_by, created_at, heartbeat_at)
		VALUES (gen_random_uuid(), $1, 'export', 'running', 'svc', NOW(), NOW())`, testOrgA)
	requireConstraint(t, err, "idx_tenant_data_jobs_one_active", "two active jobs")

	var jobs int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM tenant_data_jobs`).Scan(&jobs))
	assert.Equal(t, 1, jobs)
}

// Migration 000061 creates the table of the jobs on the data of the tenants, and migration
// 000062 lets the file store keep the files of the kind export. The down migrations take
// both away again, with the jobs and the records of the export files, and nothing else.
func TestMigration_TenantDataJobsAndExportFileKind(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 60
		versionAfter  = 62
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000062")

	tableExists := func() bool {
		var exists bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('tenant_data_jobs') IS NOT NULL`).Scan(&exists))
		return exists
	}
	indexes := func() []string {
		rows, err := pool.Query(ctx, `SELECT indexname::text FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'tenant_data_jobs'`)
		require.NoError(t, err)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		slices.Sort(names)
		return names
	}
	wantIndexes := []string{
		"idx_tenant_data_jobs_one_active",
		"idx_tenant_data_jobs_org_kind",
		"idx_tenant_data_jobs_queue",
		"tenant_data_jobs_pkey",
	}
	filesOfKind := func() map[string]int {
		rows, err := pool.Query(ctx, `SELECT kind::text, count(*)::int FROM files GROUP BY kind`)
		require.NoError(t, err)
		defer rows.Close()
		counts := map[string]int{}
		for rows.Next() {
			var kind string
			var n int
			require.NoError(t, rows.Scan(&kind, &n))
			counts[kind] = n
		}
		require.NoError(t, rows.Err())
		return counts
	}
	insertFile := func(kind, name string) error {
		_, err := pool.Exec(ctx, `INSERT INTO files (id, org_id, kind, status, object_key, file_name)
			VALUES (gen_random_uuid(), $1, $2, 'pending', $3, $3)`, testOrgA, kind, name)
		return err
	}
	// fill asks for an export, runs the job to its end and stores the record of its file
	fill := func() {
		migratedStore, err := postgres.NewStore(ctx, migrationConnString)
		require.NoError(t, err)
		defer migratedStore.Close()
		job, created, err := migratedStore.CreateTenantDataJob(ctx, &store.TenantDataJob{
			OrgId: testOrgA, Kind: store.TenantDataJobExport, RequestedBy: "svc:test", Params: json.RawMessage(`{"unmasked":false}`),
		})
		require.NoError(t, err)
		require.True(t, created)
		claimed, err := migratedStore.ClaimTenantDataJob(ctx, []store.TenantDataJobKind{store.TenantDataJobExport}, fileTestDay, 0, 3)
		require.NoError(t, err)
		require.Equal(t, job.Id, claimed.Id)

		f := fileTestRecord(testOrgA, store.FileKindExport, "export-"+job.Id+".zip")
		require.NoError(t, migratedStore.CreateFile(ctx, f))
		claimed.Status = store.TenantDataJobSucceeded
		claimed.FileId = &f.Id
		claimed.CompletedAt = &fileTestDay
		require.NoError(t, migratedStore.FinishTenantDataJob(ctx, claimed))
	}

	// 1. before: no table of jobs, and no file of the kind export; a log file is there
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists())
	require.NoError(t, insertFile("log", "kept.log"))
	requireConstraint(t, insertFile("export", "early.zip"), "files_kind_check", "an export before the migration")

	// 2. up: the table with its indexes, empty, and the new kind of file
	migrateTo(t, migrationConnString, versionAfter)
	assert.True(t, tableExists())
	assert.Equal(t, wantIndexes, indexes())
	fill()
	assert.Equal(t, map[string]int{"log": 1, "export": 1}, filesOfKind())
	requireConstraint(t, insertFile("report", "no.bin"), "files_kind_check", "a kind that is still none")

	// 3. down: the jobs and the records of the exports are gone; the other files stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists())
	assert.Equal(t, map[string]int{"log": 1}, filesOfKind())
	requireConstraint(t, insertFile("export", "late.zip"), "files_kind_check", "an export after the down migration")

	// 4. up again: the table is back, empty, and works
	migrateTo(t, migrationConnString, versionAfter)
	assert.True(t, tableExists())
	assert.Equal(t, wantIndexes, indexes())
	var jobs int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM tenant_data_jobs`).Scan(&jobs))
	assert.Equal(t, 0, jobs)
	fill()

	// the migrations can run on a database that has what they make already, and the down
	// migrations on one that has it no more
	for _, name := range []string{"000061_create_tenant_data_jobs", "000062_add_export_file_kind"} {
		up, err := os.ReadFile("migrations/" + name + ".up.sql")
		require.NoError(t, err)
		_, err = pool.Exec(ctx, string(up))
		require.NoError(t, err, name)
	}
	assert.Equal(t, map[string]int{"log": 1, "export": 1}, filesOfKind())
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM tenant_data_jobs`).Scan(&jobs))
	assert.Equal(t, 1, jobs)
	for range 2 {
		for _, name := range []string{"000062_add_export_file_kind", "000061_create_tenant_data_jobs"} {
			down, err := os.ReadFile("migrations/" + name + ".down.sql")
			require.NoError(t, err)
			_, err = pool.Exec(ctx, string(down))
			require.NoError(t, err, name)
		}
	}
	assert.False(t, tableExists())
	assert.Equal(t, map[string]int{"log": 1}, filesOfKind())
}
