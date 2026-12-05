// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestPresenceStore(t *testing.T) {
	storetest.TestPresenceStore(t, emptyTestStore)
}

var presenceTestDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// presenceConnectors are the two connectors of the station of the tests.
var presenceConnectors = []store.ConnectorRef{
	{EvseId: 1, ConnectorId: 1, SubjectKey: "k7f2.CS001#1"},
	{EvseId: 2, ConnectorId: 1, SubjectKey: "k7f2.CS001#2"},
}

// presenceRows returns the rows of the day of the tests of an org, as "subject key first
// seen-last seen".
func presenceRows(t *testing.T, ctx context.Context, orgId string) []string {
	t.Helper()
	days, err := testStore.ListConnectorPresence(ctx, orgId, presenceTestDay)
	require.NoError(t, err)
	rows := []string{}
	for _, d := range days {
		rows = append(rows, d.SubjectKey+" "+d.FirstSeen.Format("15:04")+"-"+d.LastSeen.Format("15:04"))
	}
	return rows
}

// A touch joins the transaction that its context carries: it is read in it, and rolled
// back with it. So do the removals, for the purge of a tenant.
func TestConnectorPresenceJoinsTheTransaction(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	at := presenceTestDay.Add(9 * time.Hour)

	err := testStore.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, testStore.TouchConnectorPresence(ctx, testOrgA, "k7f2.CS001", presenceConnectors, at))
		// the transaction reads what it wrote
		assert.Equal(t, []string{"k7f2.CS001#1 09:00-09:00", "k7f2.CS001#2 09:00-09:00"}, presenceRows(t, ctx, testOrgA))
		// outside of it nothing is there yet
		assert.Empty(t, presenceRows(t, context.Background(), testOrgA))
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	assert.Empty(t, presenceRows(t, ctx, testOrgA), "rolled back with the transaction")
	requireNoOpenTransaction(t)

	require.NoError(t, testStore.TouchConnectorPresence(ctx, testOrgA, "k7f2.CS001", presenceConnectors, at))
	err = testStore.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, testStore.TouchConnectorPresence(ctx, testOrgA, "k7f2.CS001", presenceConnectors, at.Add(time.Hour)))
		removed, err := testStore.DeleteConnectorPresenceForOrg(ctx, testOrgA)
		require.NoError(t, err)
		assert.Equal(t, int64(2), removed)
		assert.Empty(t, presenceRows(t, ctx, testOrgA))
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	assert.Equal(t, []string{"k7f2.CS001#1 09:00-09:00", "k7f2.CS001#2 09:00-09:00"}, presenceRows(t, ctx, testOrgA),
		"the later touch and the removal were rolled back")

	err = testStore.RunInTx(ctx, func(ctx context.Context) error {
		removed, err := testStore.PruneConnectorPresence(ctx, presenceTestDay.AddDate(0, 0, 1))
		require.NoError(t, err)
		assert.Equal(t, int64(2), removed)
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	assert.Len(t, presenceRows(t, ctx, testOrgA), 2, "the prune was rolled back")
	requireNoOpenTransaction(t)
}

// The day of a row is the UTC day of the time of its touch whatever the time zone of the
// session of the database, and the times are read back as they were written.
func TestConnectorPresenceDayDoesNotDependOnTheSessionTimeZone(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	// 23:30 UTC on the day: already the next day in Tokyo, where the session is
	at := presenceTestDay.Add(23*time.Hour + 30*time.Minute)
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL TIME ZONE 'Asia/Tokyo'`)
	require.NoError(t, err)
	queries := postgres.New(tx)
	require.NoError(t, queries.TouchConnectorPresence(ctx, postgres.TouchConnectorPresenceParams{
		OrgID:        pgtype.UUID{Bytes: uuid.MustParse(testOrgA), Valid: true},
		StationKey:   "k7f2.CS001",
		SeenAt:       pgtype.Timestamptz{Time: at, Valid: true},
		EvseIds:      []int32{1},
		ConnectorIds: []int32{1},
		SubjectKeys:  []string{"k7f2.CS001#1"},
	}))
	var day string
	require.NoError(t, tx.QueryRow(ctx, `SELECT day::text FROM connector_presence_days`).Scan(&day))
	assert.Equal(t, "2026-12-01", day)
	require.NoError(t, tx.Commit(ctx))

	days, err := testStore.ListConnectorPresence(ctx, testOrgA, presenceTestDay)
	require.NoError(t, err)
	require.Len(t, days, 1)
	assert.Equal(t, presenceTestDay, days[0].Day)
	assert.Equal(t, at, days[0].FirstSeen)
	assert.Equal(t, at, days[0].LastSeen)
}

// The queries of the presence ledger are answered from its indexes.
func TestConnectorPresenceQueriesUseTheIndexes(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	// 40 days of 500 connectors of one org and 20 of another: enough rows that reading the
	// whole table costs more than reading an index
	_, err := testPool.Exec(ctx, `
		INSERT INTO connector_presence_days (org_id, station_key, evse_id, connector_id, subject_key, day, first_seen, last_seen)
		SELECT o.org_id, 'k7f2.cs' || c, 1, 1, 'k7f2.cs' || c || '#1', $3::date + d, $3::timestamptz + d * interval '1 day', $3::timestamptz + d * interval '1 day'
		FROM (VALUES ($1::uuid, 500), ($2::uuid, 20)) AS o(org_id, connectors),
		     generate_series(0, 39) d,
		     generate_series(1, 500) c
		WHERE c <= o.connectors`, testOrgA, testOrgB, presenceTestDay)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, `ANALYZE connector_presence_days`)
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

	// one index serves the rows of an org for a day and the removal of the old days
	for _, orgId := range []string{testOrgA, testOrgB} {
		list := plan(`SELECT * FROM connector_presence_days WHERE org_id = $1 AND day = $2
			ORDER BY subject_key COLLATE "C", station_key COLLATE "C", evse_id, connector_id`, orgId, presenceTestDay.AddDate(0, 0, 7))
		assert.Contains(t, list, "idx_connector_presence_days_day_org", list)
		assert.Regexp(t, `Index Cond: .*day = .* AND .*org_id = `, list, "both columns are looked up in the index")
		assert.NotContains(t, list, "Seq Scan", list)
	}

	prune := plan(`DELETE FROM connector_presence_days WHERE day < $1`, presenceTestDay.AddDate(0, 0, 1))
	assert.Contains(t, prune, "idx_connector_presence_days_day_org", prune)
	assert.NotContains(t, prune, "Seq Scan", prune)

	// the rows of an org, for its purge, are found through the primary key
	purge := plan(`DELETE FROM connector_presence_days WHERE org_id = $1`, testOrgB)
	assert.Contains(t, purge, "connector_presence_days_pkey", purge)
	assert.NotContains(t, purge, "Seq Scan", purge)

	// and the store reads the same rows through them
	days, err := testStore.ListConnectorPresence(ctx, testOrgB, presenceTestDay.AddDate(0, 0, 7))
	require.NoError(t, err)
	require.Len(t, days, 20)
	assert.Equal(t, "k7f2.cs1#1", days[0].SubjectKey)
	assert.Equal(t, "k7f2.cs10#1", days[1].SubjectKey, "byte by byte: cs10 before cs2")
	removed, err := testStore.PruneConnectorPresence(ctx, presenceTestDay.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Equal(t, int64(520), removed)
}

// The connected stations are listed in the order of their keys also when the database
// compares texts by the rules of a language.
func TestListConnectedStationKeysIsOrderedByteByByte(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	for _, key := range []string{"k7f2.cs_b", "k7f2.CS-a", "k7f2.cs-c", "K7F2.cs", "k7f2.Cs"} {
		applied, err := testStore.RecordStationConnected(ctx, key, "conn-"+key, at)
		require.NoError(t, err)
		require.True(t, applied)
	}
	keys, err := testStore.ListConnectedStationKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"K7F2.cs", "k7f2.CS-a", "k7f2.Cs", "k7f2.cs-c", "k7f2.cs_b"}, keys)

	// in a transaction it lists what the transaction wrote
	err = testStore.RunInTx(ctx, func(ctx context.Context) error {
		applied, err := testStore.RecordStationDisconnected(ctx, "k7f2.Cs", "conn-k7f2.Cs", at.Add(time.Minute))
		require.NoError(t, err)
		require.True(t, applied)
		keys, err := testStore.ListConnectedStationKeys(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"K7F2.cs", "k7f2.CS-a", "k7f2.cs-c", "k7f2.cs_b"}, keys)
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	requireNoOpenTransaction(t)
}

func TestMigration_CreateConnectorPresenceDays(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 56
		versionAfter  = 57
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000057")

	tableExists := func() bool {
		var exists bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('connector_presence_days') IS NOT NULL`).Scan(&exists))
		return exists
	}
	indexes := func() []string {
		rows, err := pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'connector_presence_days' ORDER BY indexname`)
		require.NoError(t, err)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return names
	}
	rowCount := func() int {
		var count int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM connector_presence_days`).Scan(&count))
		return count
	}
	wantIndexes := []string{
		"connector_presence_days_pkey",
		"idx_connector_presence_days_day_org",
	}
	at := presenceTestDay.Add(9 * time.Hour)

	// 1. before: no ledger; a station is registered, connected and has a history
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists())
	_, err := pool.Exec(ctx, `INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('cs-kept', 0, $1)`, testOrgA)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO charge_station_status (charge_station_id, connected) VALUES ('cs-kept', true)`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO connector_status_history (org_id, station_key, connector_id, kind, status, effective_at) VALUES ($1, 'cs-kept', 1, 'connector', 'Available', $2)`, testOrgA, at)
	require.NoError(t, err)

	// 2. up: the table with its indexes, and empty: the ledger starts with the next
	// sighting
	migrateTo(t, migrationConnString, versionAfter)
	assert.True(t, tableExists())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, 0, rowCount())

	// the store writes to it and reads it
	migratedStore, err := postgres.NewStore(ctx, migrationConnString)
	require.NoError(t, err)
	connectors := []store.ConnectorRef{{EvseId: 1, ConnectorId: 1, SubjectKey: "cs-kept#1"}, {EvseId: 2, ConnectorId: 1, SubjectKey: "cs-kept#2"}}
	require.NoError(t, migratedStore.TouchConnectorPresence(ctx, testOrgA, "cs-kept", connectors, at))
	require.NoError(t, migratedStore.TouchConnectorPresence(ctx, testOrgA, "cs-kept", connectors, at.Add(time.Hour)))
	days, err := migratedStore.ListConnectorPresence(ctx, testOrgA, presenceTestDay)
	require.NoError(t, err)
	require.Len(t, days, 2)
	assert.Equal(t, at, days[0].FirstSeen)
	assert.Equal(t, at.Add(time.Hour), days[0].LastSeen)
	connected, err := migratedStore.ListConnectedStationKeys(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"cs-kept"}, connected)
	migratedStore.Close()
	assert.Equal(t, 2, rowCount())

	// what the manager never writes is refused by the table
	insert := `INSERT INTO connector_presence_days (org_id, station_key, evse_id, connector_id, subject_key, day, first_seen, last_seen) VALUES `
	for name, values := range map[string]string{
		"a second row of a connector and day": `('` + testOrgA + `', 'cs-kept', 1, 1, 'cs-kept#1', '2026-12-01', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z')`,
		"a negative EVSE":                     `('` + testOrgA + `', 'cs-kept', -1, 1, 'cs-kept#-1', '2026-12-01', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z')`,
		"a negative connector":                `('` + testOrgA + `', 'cs-kept', 3, -1, 'cs-kept#3', '2026-12-01', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z')`,
		"last seen before first seen":         `('` + testOrgA + `', 'cs-kept', 3, 1, 'cs-kept#3', '2026-12-01', '2026-12-01T10:00:00Z', '2026-12-01T09:00:00Z')`,
		"first seen on the day before":        `('` + testOrgA + `', 'cs-kept', 3, 1, 'cs-kept#3', '2026-12-01', '2026-11-30T23:59:59Z', '2026-12-01T09:00:00Z')`,
		"last seen on the day after":          `('` + testOrgA + `', 'cs-kept', 3, 1, 'cs-kept#3', '2026-12-01', '2026-12-01T10:00:00Z', '2026-12-02T00:00:00Z')`,
		"a day of another time zone":          `('` + testOrgA + `', 'cs-kept', 3, 1, 'cs-kept#3', '2026-12-02', '2026-12-02T08:00:00+09:00', '2026-12-02T08:00:00+09:00')`,
		"no org":                              `(NULL, 'cs-kept', 3, 1, 'cs-kept#3', '2026-12-01', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z')`,
		"no subject key":                      `('` + testOrgA + `', 'cs-kept', 3, 1, NULL, '2026-12-01', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z')`,
	} {
		_, err := pool.Exec(ctx, insert+values)
		assert.Error(t, err, name)
	}
	assert.Equal(t, 2, rowCount())
	// the edges of a day are on the day
	_, err = pool.Exec(ctx, insert+`('`+testOrgA+`', 'cs-kept', 3, 1, 'cs-kept#3', '2026-12-01', '2026-12-01T00:00:00Z', '2026-12-01T23:59:59.999999Z')`)
	require.NoError(t, err)
	assert.Equal(t, 3, rowCount())

	// 3. down with rows: the ledger goes, the station, its status and its history stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists())
	var stations, statuses, history int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charge_stations WHERE charge_station_id = 'cs-kept'`).Scan(&stations))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charge_station_status WHERE charge_station_id = 'cs-kept' AND connected`).Scan(&statuses))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM connector_status_history WHERE station_key = 'cs-kept'`).Scan(&history))
	assert.Equal(t, 1, stations)
	assert.Equal(t, 1, statuses)
	assert.Equal(t, 1, history)

	// 4. up again: empty, and the store works with it
	migrateUp(t, migrationConnString)
	assert.True(t, tableExists())
	assert.Equal(t, wantIndexes, indexes())
	assert.Equal(t, 0, rowCount())
	migratedStore, err = postgres.NewStore(ctx, migrationConnString)
	require.NoError(t, err)
	defer migratedStore.Close()
	require.NoError(t, migratedStore.TouchConnectorPresence(ctx, testOrgA, "cs-kept", connectors[:1], at))
	assert.Equal(t, 1, rowCount())

	// the up script run again keeps the table and its rows
	up, err := os.ReadFile("migrations/000057_create_connector_presence_days.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(up))
	require.NoError(t, err)
	assert.Equal(t, 1, rowCount())
	assert.Equal(t, wantIndexes, indexes())
}
