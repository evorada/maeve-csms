// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Migration 000066 adds the request id of a command and its index: NULL for the commands
// that were stored before, which keep everything else. Down removes both and keeps the
// commands.
func TestMigration_CommandsRequestId(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 65
		versionAfter  = 66
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000066")
	exec := func(sql string) {
		t.Helper()
		_, err := pool.Exec(ctx, sql)
		require.NoError(t, err)
	}
	schema := func() (column, index bool) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'commands' AND column_name = 'request_id'),
			       EXISTS (SELECT 1 FROM pg_indexes WHERE tablename = 'commands' AND indexname = 'commands_station_action_request_id_idx')`).
			Scan(&column, &index))
		return column, index
	}

	migrateTo(t, migrationConnString, versionBefore)
	exec(`INSERT INTO commands (id, org_id, station_key, ocpp_version, action, payload, status, created_at, expires_at)
		VALUES ('0193b2c4-0000-7000-8000-000000000c01', '0193b2c4-0000-7000-8000-0000000000a1', 'k7f2.cs001',
		        'ocpp2.0.1', 'GetLog', '{"requestId":42}', 'queued', NOW(), NOW() + INTERVAL '1 hour')`)

	// up: the command stored before has no request id, and keeps its payload
	migrateTo(t, migrationConnString, versionAfter)
	column, index := schema()
	assert.True(t, column)
	assert.True(t, index)
	var requestId *int
	var payload string
	require.NoError(t, pool.QueryRow(ctx, `SELECT request_id, payload::text FROM commands`).Scan(&requestId, &payload))
	assert.Nil(t, requestId)
	assert.JSONEq(t, `{"requestId":42}`, payload)
	exec(`UPDATE commands SET request_id = 42`)

	// down: the column and the index go, the command stays
	migrateTo(t, migrationConnString, versionBefore)
	column, index = schema()
	assert.False(t, column)
	assert.False(t, index)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE action = 'GetLog'`).Scan(&count))
	assert.Equal(t, 1, count)

	// and up again
	migrateTo(t, migrationConnString, versionAfter)
	column, index = schema()
	assert.True(t, column)
	assert.True(t, index)
}
