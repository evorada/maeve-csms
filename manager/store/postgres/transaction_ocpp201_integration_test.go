// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 000065 adds the remote start, the charging state and the last seqNo of a
// transaction: NULL for the transactions that were stored before, which keep everything
// else. A last seqNo below 0 is refused. Down removes the three columns and keeps the
// transactions.
func TestMigration_TransactionOcpp201(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 64
		versionAfter  = 65
		orgId         = "0193b2c4-0000-7000-8000-0000000000a1"
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000065")
	exec := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx, sql, args...)
		return err
	}
	columns := func() []string {
		t.Helper()
		var names []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(column_name::text ORDER BY column_name), '{}')
			FROM information_schema.columns
			WHERE table_name = 'transactions' AND column_name IN ('remote_start_id', 'charging_state', 'last_seq_no')`).Scan(&names))
		return names
	}

	migrateTo(t, migrationConnString, versionBefore)
	require.NoError(t, exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('cs201', 1, $1)`, orgId))
	require.NoError(t, exec(`INSERT INTO transactions (id, charge_station_id, token_uid, token_type, meter_start, start_timestamp, org_id)
		VALUES ('tx-before', 'cs201', 'TAG1', 'ISO14443', 1000, '2026-11-28T10:00:00Z', $1)`, orgId))

	// up: the transaction stored before has none of the three
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, []string{"charging_state", "last_seq_no", "remote_start_id"}, columns())
	var remoteStartId, lastSeqNo *int
	var chargingState, tokenUid *string
	var meterStart *int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT remote_start_id, charging_state, last_seq_no, token_uid, meter_start
		FROM transactions WHERE id = 'tx-before'`).Scan(&remoteStartId, &chargingState, &lastSeqNo, &tokenUid, &meterStart))
	assert.Nil(t, remoteStartId)
	assert.Nil(t, chargingState)
	assert.Nil(t, lastSeqNo)
	require.NotNil(t, tokenUid)
	assert.Equal(t, "TAG1", *tokenUid)
	require.NotNil(t, meterStart)
	assert.Equal(t, int64(1000), *meterStart)

	require.NoError(t, exec(`UPDATE transactions SET remote_start_id = 7, charging_state = 'Charging', last_seq_no = 0 WHERE id = 'tx-before'`))
	requireConstraint(t, exec(`UPDATE transactions SET last_seq_no = -1 WHERE id = 'tx-before'`),
		"transactions_last_seq_no_check", "a last seqNo below 0")

	// down: the columns go, the transaction stays
	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, columns())
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM transactions WHERE id = 'tx-before' AND token_uid = 'TAG1'`).Scan(&count))
	assert.Equal(t, 1, count)

	// and up again
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, []string{"charging_state", "last_seq_no", "remote_start_id"}, columns())
}
