// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestMessageLogStore(t *testing.T) {
	storetest.TestMessageLogStore(t, emptyTestStore)
}

// partitionDay is the first day of the partition tests, far from the days of the other
// tests.
var partitionDay = time.Date(2031, 3, 10, 0, 0, 0, 0, time.UTC)

// partitionName is the name of the partition of the day n days after partitionDay.
func partitionName(n int) string {
	return "ocpp_message_log_p" + partitionDay.AddDate(0, 0, n).Format("20060102")
}

// partitionBound is how PostgreSQL shows the bounds of the partition of the day n days
// after partitionDay (in UTC).
func partitionBound(n int) string {
	format := func(day time.Time) string { return "'" + day.Format("2006-01-02 15:04:05") + "+00'" }
	return "FOR VALUES FROM (" + format(partitionDay.AddDate(0, 0, n)) + ") TO (" + format(partitionDay.AddDate(0, 0, n+1)) + ")"
}

// emptyMessageLog drops every table of a day of the message log, so that a test starts
// with none, and empties the other tables.
func emptyMessageLog(t *testing.T) {
	t.Helper()
	truncateAll(t)
	_, err := testStore.PruneMessageLog(context.Background(), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Empty(t, messageLogTables(t))
	t.Cleanup(func() { truncateAll(t) })
}

// messageLogTables returns the tables of the message log in the public schema besides the
// parent: each name with the bounds of its partition, "" for a table that is no partition,
// and " (detach pending)" after the bounds of a partition whose detach was interrupted.
func messageLogTables(t *testing.T) map[string]string {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL TimeZone = 'UTC'`)
	require.NoError(t, err)
	rows, err := tx.Query(ctx, `
		SELECT c.relname, COALESCE(pg_get_expr(c.relpartbound, c.oid), ''), COALESCE(i.inhdetachpending, false)
		FROM pg_class c LEFT JOIN pg_inherits i ON i.inhrelid = c.oid
		WHERE c.relkind = 'r' AND c.relnamespace = 'public'::regnamespace AND c.relname LIKE 'ocpp\_message\_log\_%'`)
	require.NoError(t, err)
	tables := map[string]string{}
	for rows.Next() {
		var name, bound string
		var pending bool
		require.NoError(t, rows.Scan(&name, &bound, &pending))
		if pending {
			bound += " (detach pending)"
		}
		tables[name] = bound
	}
	require.NoError(t, rows.Err())
	return tables
}

// messageLogRows returns the message ids of the rows of the message log by the table
// that holds them.
func messageLogRows(t *testing.T) map[string][]string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT tableoid::regclass::text, message_id FROM ocpp_message_log ORDER BY ts, id`)
	require.NoError(t, err)
	tables := map[string][]string{}
	for rows.Next() {
		var table, messageId string
		require.NoError(t, rows.Scan(&table, &messageId))
		tables[table] = append(tables[table], messageId)
	}
	require.NoError(t, rows.Err())
	return tables
}

func partitionEntry(ts time.Time, messageId string) *store.MessageLogEntry {
	return &store.MessageLogEntry{
		Timestamp:    ts,
		OrgId:        testOrgA,
		StationKey:   "k7f2.cs001",
		OcppVersion:  "2.0.1",
		Direction:    store.MessageDirectionIn,
		MessageType:  store.MessageLogTypeCall,
		Action:       "Heartbeat",
		MessageId:    messageId,
		Payload:      json.RawMessage(`{}`),
		PayloadBytes: 2,
	}
}

// execSQL runs statements on the test database.
func execSQL(t *testing.T, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		_, err := testPool.Exec(context.Background(), statement)
		require.NoError(t, err, statement)
	}
}

// interruptDetach leaves the partition detach pending: a DETACH ... CONCURRENTLY waits for
// a transaction that read the message log before it, and is cancelled by its statement
// timeout while it waits.
func interruptDetach(t *testing.T, partition string) {
	t.Helper()
	ctx := context.Background()
	reader, err := pgx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() { _ = reader.Close(ctx) }()
	detacher, err := pgx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() { _ = detacher.Close(ctx) }()

	tx, err := reader.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT count(*) FROM ocpp_message_log`)
	require.NoError(t, err)
	_, err = detacher.Exec(ctx, `SET statement_timeout = '1500ms'`)
	require.NoError(t, err)
	_, err = detacher.Exec(ctx, `ALTER TABLE ocpp_message_log DETACH PARTITION `+partition+` CONCURRENTLY`)
	require.ErrorContains(t, err, "statement timeout")
	require.NoError(t, tx.Rollback(ctx))
	require.Contains(t, messageLogTables(t)[partition], "(detach pending)")
}

func TestMessageLogPartitions_Ensure(t *testing.T) {
	emptyMessageLog(t)
	ctx := context.Background()

	// any time of the first day gives its partition
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay.Add(13*time.Hour), 3))
	want := map[string]string{
		partitionName(0): partitionBound(0),
		partitionName(1): partitionBound(1),
		partitionName(2): partitionBound(2),
	}
	assert.Equal(t, want, messageLogTables(t))

	// each partition has the indexes of the table, attached to them
	for _, name := range []string{partitionName(0), partitionName(1), partitionName(2)} {
		var indexes, attached int
		require.NoError(t, testPool.QueryRow(ctx, `
			SELECT count(*), count(h.inhparent) FROM pg_index i LEFT JOIN pg_inherits h ON h.inhrelid = i.indexrelid
			WHERE i.indrelid = $1::regclass`, name).Scan(&indexes, &attached))
		assert.Equal(t, 3, indexes, name)
		assert.Equal(t, 3, attached, name)
	}

	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay, 3), "a second time does nothing")
	assert.Equal(t, want, messageLogTables(t))

	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay.AddDate(0, 0, 1), 3), "only the missing day is created")
	want[partitionName(3)] = partitionBound(3)
	assert.Equal(t, want, messageLogTables(t))

	// a row goes to the partition of its UTC day
	require.NoError(t, testStore.AppendMessageLog(ctx, []*store.MessageLogEntry{
		partitionEntry(partitionDay.Add(24*time.Hour-time.Microsecond), "last"),
		partitionEntry(partitionDay.AddDate(0, 0, 1), "first"),
	}))
	assert.Equal(t, map[string][]string{partitionName(0): {"last"}, partitionName(1): {"first"}}, messageLogRows(t))
}

func TestMessageLogPartitions_AppendCreatesTheMissingDays(t *testing.T) {
	emptyMessageLog(t)
	ctx := context.Background()
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay, 1))

	// one day has a partition, two have none
	entries := []*store.MessageLogEntry{
		partitionEntry(partitionDay.Add(time.Hour), "d0"),
		partitionEntry(partitionDay.AddDate(0, 0, 1).Add(time.Hour), "d1"),
		partitionEntry(partitionDay.AddDate(0, 0, 5).Add(time.Hour), "d5"),
	}
	require.NoError(t, testStore.AppendMessageLog(ctx, entries))
	for _, e := range entries {
		assert.Positive(t, e.Id)
	}
	assert.Equal(t, map[string]string{
		partitionName(0): partitionBound(0),
		partitionName(1): partitionBound(1),
		partitionName(5): partitionBound(5),
	}, messageLogTables(t))
	assert.Equal(t, map[string][]string{
		partitionName(0): {"d0"},
		partitionName(1): {"d1"},
		partitionName(5): {"d5"},
	}, messageLogRows(t))
}

func TestMessageLogPartitions_ATableOfADayThatIsNoPartition(t *testing.T) {
	emptyMessageLog(t)
	ctx := context.Background()
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay, 1))
	require.NoError(t, testStore.AppendMessageLog(ctx, []*store.MessageLogEntry{partitionEntry(partitionDay, "kept")}))
	execSQL(t, `ALTER TABLE ocpp_message_log DETACH PARTITION `+partitionName(0))

	// the day is not given a second table, and its data is not dropped
	err := testStore.EnsureMessageLogPartitions(ctx, partitionDay, 1)
	assert.ErrorContains(t, err, "is not a partition of ocpp_message_log")
	err = testStore.AppendMessageLog(ctx, []*store.MessageLogEntry{partitionEntry(partitionDay.Add(time.Hour), "refused")})
	assert.ErrorContains(t, err, "is not a partition of ocpp_message_log")
	assert.Equal(t, map[string]string{partitionName(0): ""}, messageLogTables(t))
	var count int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM `+partitionName(0)).Scan(&count))
	assert.Equal(t, 1, count)

	// a prune drops it once its day is old enough
	removed, err := testStore.PruneMessageLog(ctx, partitionDay)
	require.NoError(t, err)
	assert.Equal(t, 0, removed, "the day of the cutoff is kept")
	removed, err = testStore.PruneMessageLog(ctx, partitionDay.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.Empty(t, messageLogTables(t))
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay, 1))
}

func TestMessageLogPartitions_Prune(t *testing.T) {
	emptyMessageLog(t)
	ctx := context.Background()
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay.AddDate(0, 0, -3), 5))
	for n := -3; n <= 1; n++ {
		require.NoError(t, testStore.AppendMessageLog(ctx, []*store.MessageLogEntry{
			partitionEntry(partitionDay.AddDate(0, 0, n).Add(12*time.Hour), partitionName(n)),
		}))
	}
	// a table of a day that a prune detached and did not drop, and tables that are not
	// days of the message log
	execSQL(t,
		`CREATE TABLE `+partitionName(-10)+` (LIKE ocpp_message_log)`,
		`CREATE TABLE ocpp_message_log_archive PARTITION OF ocpp_message_log FOR VALUES FROM ('2020-01-01 00:00:00+00') TO ('2020-01-02 00:00:00+00')`,
		`CREATE TABLE ocpp_message_log_p20200231 (LIKE ocpp_message_log)`,
		`CREATE TABLE ocpp_message_log_parked (LIKE ocpp_message_log)`,
	)
	t.Cleanup(func() {
		execSQL(t, `DROP TABLE IF EXISTS ocpp_message_log_archive, ocpp_message_log_p20200231, ocpp_message_log_parked`)
	})

	removed, err := testStore.PruneMessageLog(ctx, partitionDay.Add(15*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 4, removed, "three partitions and the table that was left")
	assert.Equal(t, map[string]string{
		partitionName(0):             partitionBound(0),
		partitionName(1):             partitionBound(1),
		"ocpp_message_log_archive":   "FOR VALUES FROM ('2020-01-01 00:00:00+00') TO ('2020-01-02 00:00:00+00')",
		"ocpp_message_log_p20200231": "",
		"ocpp_message_log_parked":    "",
	}, messageLogTables(t))
	assert.Equal(t, map[string][]string{
		partitionName(0): {partitionName(0)},
		partitionName(1): {partitionName(1)},
	}, messageLogRows(t))

	removed, err = testStore.PruneMessageLog(ctx, partitionDay)
	require.NoError(t, err)
	assert.Equal(t, 0, removed, "nothing is left to prune")
}

func TestMessageLogPartitions_PruneFinishesAnInterruptedDetach(t *testing.T) {
	ctx := context.Background()

	t.Run("of a day that is old enough", func(t *testing.T) {
		emptyMessageLog(t)
		require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay.AddDate(0, 0, -3), 4))
		interruptDetach(t, partitionName(-2))

		// PostgreSQL refuses any other detach while one is pending
		_, err := testPool.Exec(ctx, `ALTER TABLE ocpp_message_log DETACH PARTITION `+partitionName(-3)+` CONCURRENTLY`)
		require.ErrorContains(t, err, "pending detach")

		removed, err := testStore.PruneMessageLog(ctx, partitionDay)
		require.NoError(t, err)
		assert.Equal(t, 3, removed)
		assert.Equal(t, map[string]string{partitionName(0): partitionBound(0)}, messageLogTables(t))
	})

	t.Run("of a day that is not old enough", func(t *testing.T) {
		emptyMessageLog(t)
		require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay.AddDate(0, 0, -1), 2))
		interruptDetach(t, partitionName(0))

		// the detach is finished, and the table stays until its day is old enough
		removed, err := testStore.PruneMessageLog(ctx, partitionDay)
		require.NoError(t, err)
		assert.Equal(t, 1, removed)
		assert.Equal(t, map[string]string{partitionName(0): ""}, messageLogTables(t))
		assert.ErrorContains(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay, 1), "is not a partition")

		removed, err = testStore.PruneMessageLog(ctx, partitionDay.AddDate(0, 0, 1))
		require.NoError(t, err)
		assert.Equal(t, 1, removed)
		assert.Empty(t, messageLogTables(t))
	})
}

func TestMessageLogPartitions_PruneLockedByAnotherInstance(t *testing.T) {
	emptyMessageLog(t)
	ctx := context.Background()
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay, 2))

	other, err := pgx.Connect(ctx, connString)
	require.NoError(t, err)
	defer func() { _ = other.Close(ctx) }()
	_, err = other.Exec(ctx, `SELECT pg_advisory_lock(hashtext('ocpp_message_log_prune'))`)
	require.NoError(t, err)

	removed, err := testStore.PruneMessageLog(ctx, partitionDay.AddDate(0, 0, 5))
	require.NoError(t, err)
	assert.Equal(t, 0, removed, "the other instance prunes")
	assert.Len(t, messageLogTables(t), 2)

	_, err = other.Exec(ctx, `SELECT pg_advisory_unlock(hashtext('ocpp_message_log_prune'))`)
	require.NoError(t, err)
	removed, err = testStore.PruneMessageLog(ctx, partitionDay.AddDate(0, 0, 5))
	require.NoError(t, err)
	assert.Equal(t, 2, removed)

	// the lock was given back: another session takes it at once
	var locked bool
	require.NoError(t, other.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext('ocpp_message_log_prune'))`).Scan(&locked))
	assert.True(t, locked)
}

func TestMessageLogPartitions_ConcurrentEnsurePruneAndAppend(t *testing.T) {
	emptyMessageLog(t)
	ctx := context.Background()
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay.AddDate(0, 0, -3), 3))

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		removed int
		errs    []error
	)
	run := func(f func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	for i := range 4 {
		run(func() error { return testStore.EnsureMessageLogPartitions(ctx, partitionDay, 3) })
		run(func() error {
			n, err := testStore.PruneMessageLog(ctx, partitionDay)
			mu.Lock()
			removed += n
			mu.Unlock()
			return err
		})
		run(func() error {
			return testStore.AppendMessageLog(ctx, []*store.MessageLogEntry{
				partitionEntry(partitionDay.AddDate(0, 0, i%3).Add(time.Hour), "m"),
			})
		})
	}
	wg.Wait()

	require.Empty(t, errs)
	assert.Equal(t, 3, removed, "each old partition is dropped once")
	assert.Equal(t, map[string]string{
		partitionName(0): partitionBound(0),
		partitionName(1): partitionBound(1),
		partitionName(2): partitionBound(2),
	}, messageLogTables(t))
	var count int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM ocpp_message_log`).Scan(&count))
	assert.Equal(t, 4, count)
}

func TestMessageLogPartitions_Maintain(t *testing.T) {
	emptyMessageLog(t)
	ctx := context.Background()
	require.NoError(t, testStore.EnsureMessageLogPartitions(ctx, partitionDay.AddDate(0, 0, -5), 3))

	clk := clockTest.NewFakePassiveClock(partitionDay.Add(10 * time.Hour))
	maintenance := &msglog.Maintenance{Store: testStore, Clock: clk, RetentionDays: 2, PrecreateDays: 3}
	require.NoError(t, maintenance.Run(ctx))

	// yesterday .. today+3 are created; the days before today-2 are dropped
	want := map[string]string{}
	for n := -1; n <= 3; n++ {
		want[partitionName(n)] = partitionBound(n)
	}
	assert.Equal(t, want, messageLogTables(t))
	require.NoError(t, maintenance.Run(ctx), "a second run changes nothing")
	assert.Equal(t, want, messageLogTables(t))

	// a day later
	clk.SetTime(partitionDay.AddDate(0, 0, 1).Add(10 * time.Hour))
	require.NoError(t, maintenance.Run(ctx))
	want[partitionName(4)] = partitionBound(4)
	assert.Equal(t, want, messageLogTables(t), "the day of the cutoff and the days after it are kept")
}

// Migration 000055 creates the partitioned message log. Down drops it with its partitions
// and the tables of its days that a prune left; up again creates it empty.
func TestMigration_CreateOcppMessageLog(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 54
		versionAfter  = 55
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000055")

	relkind := func(name string) string {
		var kind *string
		require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT relkind::text FROM pg_class WHERE oid = to_regclass($1))`, name).Scan(&kind))
		if kind == nil {
			return ""
		}
		return *kind
	}
	indexes := func() []string {
		rows, err := pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'ocpp_message_log' ORDER BY indexname`)
		require.NoError(t, err)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return names
	}
	rowCount := func() int {
		var count int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ocpp_message_log`).Scan(&count))
		return count
	}
	exec := func(statements ...string) {
		for _, statement := range statements {
			_, err := pool.Exec(ctx, statement)
			require.NoError(t, err, statement)
		}
	}

	// 1. before: no message log
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, "", relkind("ocpp_message_log"))

	// 2. up: a partitioned table with its indexes and no partition
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, "p", relkind("ocpp_message_log"))
	assert.Equal(t, []string{"idx_ocpp_message_log_station_msgid", "idx_ocpp_message_log_station_ts", "ocpp_message_log_pkey"}, indexes())

	// the store creates partitions and writes to them
	migratedStore, err := postgres.NewStore(ctx, migrationConnString)
	require.NoError(t, err)
	require.NoError(t, migratedStore.EnsureMessageLogPartitions(ctx, partitionDay, 2))
	require.NoError(t, migratedStore.AppendMessageLog(ctx, []*store.MessageLogEntry{
		partitionEntry(partitionDay.Add(time.Hour), "a"),
		partitionEntry(partitionDay.AddDate(0, 0, 3), "b"),
	}))
	migratedStore.Close()
	assert.Equal(t, 2, rowCount())
	assert.Equal(t, "r", relkind(partitionName(3)))
	// a table of a day that a prune left, and a table that is not a day of the log
	exec(
		`CREATE TABLE `+partitionName(-10)+` (LIKE ocpp_message_log)`,
		`CREATE TABLE ocpp_message_log_parked (LIKE ocpp_message_log)`,
		`INSERT INTO ocpp_message_log_parked SELECT * FROM ocpp_message_log`,
		`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('cs-kept', 0, '`+testOrgA+`')`,
	)

	// 3. down with rows: the log, its partitions and the tables of its days go
	migrateTo(t, migrationConnString, versionBefore)
	for _, name := range []string{"ocpp_message_log", partitionName(0), partitionName(1), partitionName(3), partitionName(-10)} {
		assert.Equal(t, "", relkind(name), name)
	}
	assert.Equal(t, "r", relkind("ocpp_message_log_parked"), "a table that is not a day of the log stays")
	var stations int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charge_stations WHERE charge_station_id = 'cs-kept'`).Scan(&stations))
	assert.Equal(t, 1, stations)

	// 4. up again: empty, and the store works with it
	migrateUp(t, migrationConnString)
	assert.Equal(t, "p", relkind("ocpp_message_log"))
	assert.Equal(t, 0, rowCount())
	migratedStore, err = postgres.NewStore(ctx, migrationConnString)
	require.NoError(t, err)
	defer migratedStore.Close()
	require.NoError(t, migratedStore.AppendMessageLog(ctx, []*store.MessageLogEntry{partitionEntry(partitionDay, "c")}))
	assert.Equal(t, 1, rowCount())

	// the up script run again keeps the table and its rows
	up, err := os.ReadFile("migrations/000055_create_ocpp_message_log.up.sql")
	require.NoError(t, err)
	exec(string(up))
	assert.Equal(t, 1, rowCount())
	assert.Equal(t, []string{"idx_ocpp_message_log_station_msgid", "idx_ocpp_message_log_station_ts", "ocpp_message_log_pkey"}, indexes())
}
