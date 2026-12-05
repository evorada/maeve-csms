// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestStatusHistoryStore(t *testing.T) {
	storetest.TestStatusHistoryStore(t, emptyTestStore)
}

var statusHistoryDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func statusHistoryEntry(at time.Time, status store.ConnectorStatusType) *store.StatusHistoryEntry {
	return &store.StatusHistoryEntry{
		OrgId:       testOrgA,
		StationKey:  "k7f2.cs001",
		ConnectorId: 1,
		Kind:        store.StatusHistoryKindConnector,
		Status:      string(status),
		EffectiveAt: at,
	}
}

// statusHistoryOf returns the statuses of connector 1 of the station of the tests, the
// oldest first.
func statusHistoryOf(t *testing.T, s store.StatusHistoryStore) []string {
	t.Helper()
	entries, err := s.ListStatusHistoryRange(context.Background(), testOrgA, "k7f2.cs001", store.StatusHistoryKindConnector, 0, 1,
		statusHistoryDay, statusHistoryDay.AddDate(0, 0, 1))
	require.NoError(t, err)
	statuses := []string{}
	for _, e := range entries {
		statuses = append(statuses, e.Status)
	}
	return statuses
}

// The status of a connector, its history entry and its domain event are written in one
// transaction: the entry is written with it, or not at all.
func TestStatusHistoryIsWrittenInTheTransaction(t *testing.T) {
	ctx := context.Background()
	truncateAll(t)
	t.Cleanup(func() { truncateAll(t) })

	errStop := errors.New("stop")
	err := testStore.RunInTx(ctx, func(ctx context.Context) error {
		entry := statusHistoryEntry(statusHistoryDay.Add(9*time.Hour), store.ConnectorStatusCharging)
		require.NoError(t, testStore.AppendStatusHistory(ctx, entry))
		assert.Positive(t, entry.Id)

		// the transaction reads what it wrote
		last, err := testStore.LastStatusBefore(ctx, testOrgA, "k7f2.cs001", store.StatusHistoryKindConnector, 0, 1, statusHistoryDay.Add(10*time.Hour))
		require.NoError(t, err)
		require.NotNil(t, last)
		assert.Equal(t, entry.Id, last.Id)
		assert.Equal(t, []string{"Charging"}, statusHistoryOf(t, storeInTx{ctx}))
		// outside of it nothing is there yet
		assert.Empty(t, statusHistoryOf(t, testStore))
		return errStop
	})
	require.ErrorIs(t, err, errStop)
	assert.Empty(t, statusHistoryOf(t, testStore), "rolled back with the transaction")

	require.NoError(t, testStore.RunInTx(ctx, func(ctx context.Context) error {
		return testStore.AppendStatusHistory(ctx, statusHistoryEntry(statusHistoryDay.Add(9*time.Hour), store.ConnectorStatusFinishing))
	}))
	assert.Equal(t, []string{"Finishing"}, statusHistoryOf(t, testStore))
}

// storeInTx is the status history as a transaction sees it: every call is made with the
// context of the transaction.
type storeInTx struct {
	ctx context.Context
}

func (s storeInTx) AppendStatusHistory(_ context.Context, entry *store.StatusHistoryEntry) error {
	return testStore.AppendStatusHistory(s.ctx, entry)
}

func (s storeInTx) ListStatusHistory(_ context.Context, q store.StatusHistoryQuery) (*store.StatusHistoryPage, error) {
	return testStore.ListStatusHistory(s.ctx, q)
}

func (s storeInTx) LastStatusBefore(_ context.Context, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, at time.Time) (*store.StatusHistoryEntry, error) {
	return testStore.LastStatusBefore(s.ctx, orgId, stationKey, kind, evseId, connectorId, at)
}

func (s storeInTx) ListStatusHistoryRange(_ context.Context, orgId, stationKey string, kind store.StatusHistoryKind, evseId, connectorId int, from, to time.Time) ([]*store.StatusHistoryEntry, error) {
	return testStore.ListStatusHistoryRange(s.ctx, orgId, stationKey, kind, evseId, connectorId, from, to)
}

func (s storeInTx) PruneStatusHistory(_ context.Context, before time.Time) (int64, error) {
	return testStore.PruneStatusHistory(s.ctx, before)
}

func (s storeInTx) DeleteStatusHistoryForOrg(_ context.Context, orgId string) (int64, error) {
	return testStore.DeleteStatusHistoryForOrg(s.ctx, orgId)
}

// Without a time of its own an entry is recorded at the time of the database.
func TestStatusHistoryIsRecordedByTheDatabase(t *testing.T) {
	ctx := context.Background()
	truncateAll(t)
	t.Cleanup(func() { truncateAll(t) })

	var before time.Time
	require.NoError(t, testPool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&before))
	entry := statusHistoryEntry(statusHistoryDay, store.ConnectorStatusAvailable)
	require.NoError(t, testStore.AppendStatusHistory(ctx, entry))
	var after time.Time
	require.NoError(t, testPool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&after))

	assert.False(t, entry.RecordedAt.Before(before.Truncate(time.Microsecond)), "%s is before %s", entry.RecordedAt, before)
	assert.False(t, entry.RecordedAt.After(after), "%s is after %s", entry.RecordedAt, after)
	assert.Equal(t, time.UTC, entry.RecordedAt.Location())
}

// The queries of the status history are answered from its indexes.
func TestStatusHistoryQueriesUseTheIndexes(t *testing.T) {
	ctx := context.Background()
	truncateAll(t)
	t.Cleanup(func() { truncateAll(t) })

	// 200 stations with 4 connectors each, 25 rows per connector: enough rows that reading
	// the whole table costs more than reading an index
	_, err := testPool.Exec(ctx, `
		INSERT INTO connector_status_history (org_id, station_key, evse_id, connector_id, kind, status, effective_at)
		SELECT $1, 'k7f2.cs' || (n % 200), 0, (n / 200) % 4, 'connector', 'Available', $2::timestamptz + n * interval '1 minute'
		FROM generate_series(1, 20000) n`, testOrgA, statusHistoryDay)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, `ANALYZE connector_status_history`)
	require.NoError(t, err)

	plan := func(query string, args ...any) string {
		t.Helper()
		rows, err := testPool.Query(ctx, `EXPLAIN `+query, args...)
		require.NoError(t, err)
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		text := ""
		for _, line := range lines {
			text += line + "\n"
		}
		return text
	}

	last := plan(`SELECT * FROM connector_status_history
		WHERE org_id = $1 AND station_key = 'k7f2.cs7' AND kind = 'connector' AND evse_id = 0 AND connector_id = 3 AND effective_at < $2
		ORDER BY effective_at DESC, id DESC LIMIT 1`, testOrgA, statusHistoryDay.AddDate(0, 0, 7))
	// an index of a station gives the rows in their order: nothing is read whole or sorted
	for name, text := range map[string]string{"the last status before a time": last} {
		assert.Contains(t, text, "idx_connector_status_history_s", name+"\n"+text)
		assert.NotContains(t, text, "Seq Scan", name+"\n"+text)
		assert.NotContains(t, text, "Sort", name+"\n"+text)
	}

	list := plan(`SELECT * FROM connector_status_history
		WHERE org_id = $1 AND station_key = 'k7f2.cs7' AND effective_at >= $2 AND effective_at < $3
		ORDER BY effective_at DESC, id DESC LIMIT 11`, testOrgA, statusHistoryDay, statusHistoryDay.AddDate(0, 0, 20))
	assert.Contains(t, list, "idx_connector_status_history_station", list)
	assert.NotContains(t, list, "Seq Scan", list)
	assert.NotContains(t, list, "Sort", list)

	prune := plan(`DELETE FROM connector_status_history WHERE effective_at < $1`, statusHistoryDay.Add(time.Hour))
	assert.Contains(t, prune, "idx_connector_status_history_effective_at", prune)
	assert.NotContains(t, prune, "Seq Scan", prune)
}

func TestMigration_CreateConnectorStatusHistory(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 55
		versionAfter  = 56
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000056")

	tableExists := func() bool {
		var exists bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('connector_status_history') IS NOT NULL`).Scan(&exists))
		return exists
	}
	indexes := func() []string {
		rows, err := pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'connector_status_history' ORDER BY indexname`)
		require.NoError(t, err)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return names
	}
	rowCount := func() int {
		var count int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM connector_status_history`).Scan(&count))
		return count
	}
	wantIndexes := []string{
		"connector_status_history_pkey",
		"idx_connector_status_history_effective_at",
		"idx_connector_status_history_station",
		"idx_connector_status_history_subject",
	}

	// 1. before: no status history; a station reports a status
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists())
	_, err := pool.Exec(ctx, `INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('cs-kept', 0, $1)`, testOrgA)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO connector_status (charge_station_id, connector_id, status, error_code) VALUES ('cs-kept', 1, 'Charging', 'NoError')`)
	require.NoError(t, err)

	// 2. up: the table with its indexes, and empty: the history starts with the next change
	migrateTo(t, migrationConnString, versionAfter)
	assert.True(t, tableExists())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, 0, rowCount())

	// the store writes to it
	migratedStore, err := postgres.NewStore(ctx, migrationConnString)
	require.NoError(t, err)
	entry := statusHistoryEntry(statusHistoryDay, store.ConnectorStatusAvailable)
	entry.StationKey = "cs-kept"
	require.NoError(t, migratedStore.AppendStatusHistory(ctx, entry))
	connectivity := &store.StatusHistoryEntry{
		OrgId: testOrgA, StationKey: "cs-kept", Kind: store.StatusHistoryKindConnectivity,
		Status: store.ConnectivityConnected, EffectiveAt: statusHistoryDay,
	}
	require.NoError(t, migratedStore.AppendStatusHistory(ctx, connectivity))
	migratedStore.Close()
	assert.Equal(t, 2, rowCount())

	// what the manager never writes is refused by the table
	for name, statement := range map[string]string{
		"an unknown kind":      `INSERT INTO connector_status_history (org_id, station_key, kind, status, effective_at) VALUES ('` + testOrgA + `', 'cs-kept', 'firmware', 'Idle', NOW())`,
		"a negative connector": `INSERT INTO connector_status_history (org_id, station_key, connector_id, kind, status, effective_at) VALUES ('` + testOrgA + `', 'cs-kept', -1, 'connector', 'Available', NOW())`,
		"no org":               `INSERT INTO connector_status_history (station_key, kind, status, effective_at) VALUES ('cs-kept', 'connector', 'Available', NOW())`,
	} {
		_, err := pool.Exec(ctx, statement)
		assert.Error(t, err, name)
	}
	assert.Equal(t, 2, rowCount())

	// 3. down with rows: the history goes, the station and its status stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists())
	var stations, statuses int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charge_stations WHERE charge_station_id = 'cs-kept'`).Scan(&stations))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM connector_status WHERE charge_station_id = 'cs-kept'`).Scan(&statuses))
	assert.Equal(t, 1, stations)
	assert.Equal(t, 1, statuses)

	// 4. up again: empty, and the store works with it
	migrateUp(t, migrationConnString)
	assert.True(t, tableExists())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, 0, rowCount())
	migratedStore, err = postgres.NewStore(ctx, migrationConnString)
	require.NoError(t, err)
	defer migratedStore.Close()
	again := statusHistoryEntry(statusHistoryDay, store.ConnectorStatusFaulted)
	again.StationKey = "cs-kept"
	require.NoError(t, migratedStore.AppendStatusHistory(ctx, again))
	assert.Equal(t, 1, rowCount())

	// the up script run again keeps the table and its rows
	up, err := os.ReadFile("migrations/000056_create_connector_status_history.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(up))
	require.NoError(t, err)
	assert.Equal(t, 1, rowCount())
	assert.Equal(t, wantIndexes, indexes())
}
