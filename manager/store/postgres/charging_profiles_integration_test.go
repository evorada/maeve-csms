// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestChargingProfileTransactions(t *testing.T) {
	storetest.TestChargingProfileTransactions(t, emptyTestStore)
}

// Migration 000067 adds the OCPP 2.0.1 transaction of a charging profile: NULL for the
// profiles that were stored before, which keep their OCPP 1.6 transaction. Down removes
// the column and keeps the profiles.
func TestMigration_ChargingProfilesOcpp201Transaction(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 66
		versionAfter  = 67
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000067")
	exec := func(sql string) {
		t.Helper()
		_, err := pool.Exec(ctx, sql)
		require.NoError(t, err)
	}
	hasColumn := func() bool {
		t.Helper()
		var found bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_name = 'charging_profiles' AND column_name = 'ocpp201_transaction_id')`).Scan(&found))
		return found
	}

	migrateTo(t, migrationConnString, versionBefore)
	exec(`INSERT INTO charging_profiles (charge_station_id, charging_profile_id, transaction_id, charging_profile_purpose,
		charging_profile_kind, charging_rate_unit, org_id)
		VALUES ('k7f2.cs001', 7, 7, 'TxProfile', 'Absolute', 'A', '0193b2c4-0000-7000-8000-0000000000a1')`)

	// up: the profile stored before has no OCPP 2.0.1 transaction and keeps its own
	migrateTo(t, migrationConnString, versionAfter)
	assert.True(t, hasColumn())
	var transactionId *int
	var ocpp201TransactionId *string
	require.NoError(t, pool.QueryRow(ctx, `SELECT transaction_id, ocpp201_transaction_id FROM charging_profiles`).
		Scan(&transactionId, &ocpp201TransactionId))
	require.NotNil(t, transactionId)
	assert.Equal(t, 7, *transactionId)
	assert.Nil(t, ocpp201TransactionId)
	exec(`INSERT INTO charging_profiles (charge_station_id, charging_profile_id, ocpp201_transaction_id, charging_profile_purpose,
		charging_profile_kind, charging_rate_unit, org_id)
		VALUES ('k7f2.cs201', 8, 'tx-201', 'TxProfile', 'Absolute', 'W', '0193b2c4-0000-7000-8000-0000000000a1')`)

	// down: the column goes, the profiles stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, hasColumn())
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charging_profiles`).Scan(&count))
	assert.Equal(t, 2, count)

	// and up again
	migrateTo(t, migrationConnString, versionAfter)
	assert.True(t, hasColumn())
}

// Migration 000068 removes the reports on customers that the manager kept as settings of
// the charge stations (ocpp201.customer_information.<requestId>.<seqNo>), and nothing
// else; settings that are not an object are left alone. Down brings nothing back.
func TestMigration_RemoveCustomerInformationSettings(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 67
		versionAfter  = 68
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000068")
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	settings := func(station string) string {
		t.Helper()
		var value string
		require.NoError(t, pool.QueryRow(ctx, `SELECT settings::text FROM charge_station_settings WHERE charge_station_id = $1`, station).
			Scan(&value))
		return value
	}
	const fragment = `{"Value": "{\"data\":\"name: A. Customer\",\"tbc\":false}", "Status": "Accepted"}`

	migrateTo(t, migrationConnString, versionBefore)
	for _, station := range []string{"cs201", "cs201b", "cs16", "csarray"} {
		exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ($1, 1, '0193b2c4-0000-7000-8000-0000000000a1')`,
			station)
	}
	exec(`INSERT INTO charge_station_settings (charge_station_id, settings) VALUES
		('cs201', jsonb_build_object(
			'ocpp201.customer_information.55.0', $1::jsonb,
			'ocpp201.customer_information.55.1', $1::jsonb,
			'ocpp201.customer_information', $1::jsonb,
			'ocpp201.customerXinformation.1.0', $1::jsonb,
			'HeartbeatInterval', '{"Value": "60", "Status": "Accepted"}'::jsonb)),
		('cs201b', jsonb_build_object('ocpp201.customer_information.8.0', $1::jsonb)),
		('cs16', '{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}'),
		('csarray', '["ocpp201.customer_information.1.0"]')`, fragment)

	migrateTo(t, migrationConnString, versionAfter)
	assert.JSONEq(t, `{
		"ocpp201.customer_information": `+fragment+`,
		"ocpp201.customerXinformation.1.0": `+fragment+`,
		"HeartbeatInterval": {"Value": "60", "Status": "Accepted"}}`, settings("cs201"))
	assert.JSONEq(t, `{}`, settings("cs201b"))
	assert.JSONEq(t, `{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}`, settings("cs16"))
	assert.JSONEq(t, `["ocpp201.customer_information.1.0"]`, settings("csarray"))

	// down changes nothing, and up again finds nothing more to remove
	migrateTo(t, migrationConnString, versionBefore)
	assert.JSONEq(t, `{}`, settings("cs201b"))
	exec(`UPDATE charge_station_settings SET settings = jsonb_build_object('ocpp201.customer_information.9.0', $1::jsonb)
		WHERE charge_station_id = 'cs201b'`, fragment)
	migrateTo(t, migrationConnString, versionAfter)
	assert.JSONEq(t, `{}`, settings("cs201b"))
	assert.JSONEq(t, `{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}`, settings("cs16"))
}
