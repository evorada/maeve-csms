// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestOcpp16SecurityExtension(t *testing.T) {
	storetest.TestOcpp16SecurityExtension(t, emptyTestStore)
}

// SetOcpp16SecurityExtension joins the transaction of the ctx: its write rolls back with
// it.
func TestOcpp16SecurityExtension_JoinsTheTransaction(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	const station = "k7f2.CP001"
	require.NoError(t, testStore.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{
		SecurityProfile: store.TLSWithBasicAuth, OrgId: "0193b2c4-0000-7000-8000-0000000000a1",
	}))
	supported := true

	err := testStore.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, testStore.SetOcpp16SecurityExtension(ctx, station, &supported))
		auth, err := testStore.LookupChargeStationAuth(ctx, station)
		require.NoError(t, err)
		require.NotNil(t, auth.Ocpp16SecurityExtension, "the transaction sees its own write")
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	requireNoOpenTransaction(t)

	auth, err := testStore.LookupChargeStationAuth(ctx, station)
	require.NoError(t, err)
	require.NotNil(t, auth)
	assert.Nil(t, auth.Ocpp16SecurityExtension, "the write was rolled back")
}

// Migration 000059 adds the column of the OCPP 1.6 security extension to
// charge_stations. The charge stations that are there are not known to support it; down
// removes the column again and keeps the charge stations.
func TestMigration_AddOcpp16SecurityExtension(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 58
		versionAfter  = 59
		column        = "ocpp16_security_extension"
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000059")
	columnType := func() string {
		var dataType string
		err := pool.QueryRow(ctx, `
			SELECT COALESCE(max(data_type || CASE WHEN is_nullable = 'YES' THEN ' null' ELSE ' not null' END), '')
			FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'charge_stations' AND column_name = $1`, column).Scan(&dataType)
		require.NoError(t, err)
		return dataType
	}
	type station struct {
		profile  int
		password string
	}
	stationRow := func(id string) station {
		var s station
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT security_profile, COALESCE(base64_sha256_password, '') FROM charge_stations WHERE charge_station_id = $1`, id).
			Scan(&s.profile, &s.password))
		return s
	}

	migrateTo(t, migrationConnString, versionBefore)
	require.Empty(t, columnType())
	_, err := pool.Exec(ctx, `
		INSERT INTO charge_stations (charge_station_id, security_profile, base64_sha256_password, org_id)
		VALUES ('k7f2.cs001', 1, 'DEADBEEF', '0193b2c4-0000-7000-8000-0000000000a1'),
		       ('k7f2.cs002', 2, NULL, '0193b2c4-0000-7000-8000-0000000000a1')`)
	require.NoError(t, err)

	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, "boolean null", columnType())
	var unknown, stations int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE ocpp16_security_extension IS NULL), count(*) FROM charge_stations`).Scan(&unknown, &stations))
	assert.Equal(t, 2, stations)
	assert.Equal(t, 2, unknown, "nothing is known about the charge stations that were there")
	assert.Equal(t, station{profile: 1, password: "DEADBEEF"}, stationRow("k7f2.cs001"))

	// true, false and not known are three values
	_, err = pool.Exec(ctx, `UPDATE charge_stations SET ocpp16_security_extension = true WHERE charge_station_id = 'k7f2.cs001'`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE charge_stations SET ocpp16_security_extension = false WHERE charge_station_id = 'k7f2.cs002'`)
	require.NoError(t, err)
	var yes, no int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE ocpp16_security_extension), count(*) FILTER (WHERE NOT ocpp16_security_extension)
		FROM charge_stations`).Scan(&yes, &no))
	assert.Equal(t, 1, yes)
	assert.Equal(t, 1, no)

	// up again changes nothing
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, "boolean null", columnType())

	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, columnType())
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM charge_stations`).Scan(&stations))
	assert.Equal(t, 2, stations, "rolling back keeps the charge stations")
	assert.Equal(t, station{profile: 1, password: "DEADBEEF"}, stationRow("k7f2.cs001"))
	assert.Equal(t, station{profile: 2}, stationRow("k7f2.cs002"))

	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, "boolean null", columnType())
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE ocpp16_security_extension IS NULL) FROM charge_stations`).Scan(&unknown))
	assert.Equal(t, 2, unknown, "what was recorded is gone after down and up")
}
