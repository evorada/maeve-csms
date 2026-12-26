// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestConnectorStatusStore(t *testing.T) {
	storetest.TestConnectorStatusStore(t, emptyTestStore)
}

func TestConnectorStatus_SetAndGet(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	status := &store.ConnectorStatus{
		ChargeStationId: "cs001",
		ConnectorId:     1,
		Status:          store.ConnectorStatusAvailable,
		ErrorCode:       store.ConnectorErrorCodeNoError,
		UpdatedAt:       time.Now().UTC().Truncate(time.Second),
	}

	err = testStore.SetConnectorStatus(ctx, "cs001", 1, status)
	require.NoError(t, err)

	got, err := testStore.GetConnectorStatus(ctx, "cs001", 1)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, store.ConnectorStatusAvailable, got.Status)
}

func TestConnectorStatus_List(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	for i := 1; i <= 3; i++ {
		err := testStore.SetConnectorStatus(ctx, "cs001", i, &store.ConnectorStatus{
			ChargeStationId: "cs001",
			ConnectorId:     i,
			Status:          store.ConnectorStatusAvailable,
			ErrorCode:       store.ConnectorErrorCodeNoError,
		})
		require.NoError(t, err)
	}

	results, err := testStore.ListConnectorStatuses(ctx, "cs001")
	require.NoError(t, err)
	assert.Len(t, results, 3)
}

func TestChargeStationStatus_SetAndGet(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	status := &store.ChargeStationStatus{
		ChargeStationId: "cs001",
		Connected:       true,
		UpdatedAt:       time.Now().UTC().Truncate(time.Second),
	}

	err = testStore.SetChargeStationStatus(ctx, "cs001", status)
	require.NoError(t, err)

	got, err := testStore.GetChargeStationStatus(ctx, "cs001")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.True(t, got.Connected)
}

func TestUpdateHeartbeat(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	err = testStore.SetChargeStationStatus(ctx, "cs001", &store.ChargeStationStatus{
		ChargeStationId: "cs001",
		Connected:       true,
	})
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)
	err = testStore.UpdateHeartbeat(ctx, "cs001", now)
	require.NoError(t, err)

	got, err := testStore.GetChargeStationStatus(ctx, "cs001")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.LastHeartbeat)
	assert.Equal(t, now, got.LastHeartbeat.Truncate(time.Second))
}

// Migration 000064 keeps the status of a connector per EVSE, and carries the statuses of
// the 2.0.1 connectors over from the settings of their charge station, where the manager
// kept them before. What it cannot read stays in the settings. Down deletes the 2.0.1
// statuses and keeps those of 1.6; the settings keys it removed do not come back.
func TestMigration_ConnectorStatusEvse(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 63
		versionAfter  = 64
		orgId         = "0193b2c4-0000-7000-8000-0000000000a1"
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000064")
	exec := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx, sql, args...)
		return err
	}
	type row struct {
		station             string
		evseId, connectorId int
		status, errorCode   string
	}
	rows := func() []row {
		t.Helper()
		result, err := pool.Query(ctx, `SELECT charge_station_id, evse_id, connector_id, status, error_code
			FROM connector_status ORDER BY charge_station_id, evse_id, connector_id`)
		require.NoError(t, err)
		defer result.Close()
		var out []row
		for result.Next() {
			var r row
			require.NoError(t, result.Scan(&r.station, &r.evseId, &r.connectorId, &r.status, &r.errorCode))
			out = append(out, r)
		}
		require.NoError(t, result.Err())
		return out
	}
	settingKeys := func(station string) []string {
		t.Helper()
		var keys []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(k ORDER BY k), '{}')
			FROM charge_station_settings s, jsonb_object_keys(s.settings) k WHERE s.charge_station_id = $1`, station).Scan(&keys))
		return keys
	}
	setting := func(value string) string { return `{"Value": "` + value + `", "Status": "Accepted"}` }

	// before: cs16 is a 1.6 station with the status of two connectors; cs201 is a 2.0.1
	// station that has the statuses of its connectors in its settings, with keys and values
	// that cannot be read and a setting of its own; cs201b has a status of EVSE 0 for a
	// connector that has a status already; csarray has settings that are no object
	migrateTo(t, migrationConnString, versionBefore)
	for _, station := range []string{"cs16", "cs201", "cs201b", "csarray"} {
		require.NoError(t, exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ($1, 1, $2)`, station, orgId))
	}
	require.NoError(t, exec(`INSERT INTO connector_status (charge_station_id, connector_id, status, error_code)
		VALUES ('cs16', 1, 'Charging', 'NoError'), ('cs16', 2, 'Faulted', 'GroundFailure'), ('cs201b', 1, 'Available', 'NoError')`))
	require.NoError(t, exec(`INSERT INTO charge_station_settings (charge_station_id, settings) VALUES
		('cs201', jsonb_build_object(
			'ocpp201.connector_status.1.1', $1::jsonb,
			'ocpp201.connector_status.2.1', $2::jsonb,
			'ocpp201.connector_status.2.2', $3::jsonb,
			'ocpp201.connector_status.3.1', $4::jsonb,
			'ocpp201.connector_status.x.1', $2::jsonb,
			'ocpp201.connector_status.01.1', $2::jsonb,
			'ocpp201.connector_status.4.1', '"Available"'::jsonb,
			'ocpp201.connector_status.99999999999.1', $2::jsonb,
			'HeartbeatInterval', '{"Value": "60", "Status": "Accepted"}'::jsonb)),
		('cs201b', jsonb_build_object('ocpp201.connector_status.0.1', $1::jsonb, 'ocpp201.connector_status.1.1', $2::jsonb)),
		('csarray', '["ocpp201.connector_status.1.1"]'::jsonb)`,
		setting("Occupied"), setting("Available"), setting("Faulted"), setting("Charging")))

	// up: what can be read is carried over and removed from the settings
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, []row{
		{"cs16", 0, 1, "Charging", "NoError"},
		{"cs16", 0, 2, "Faulted", "GroundFailure"},
		{"cs201", 1, 1, "Occupied", "NoError"},
		{"cs201", 2, 1, "Available", "NoError"},
		{"cs201", 2, 2, "Faulted", "NoError"},
		{"cs201b", 0, 1, "Available", "NoError"},
		{"cs201b", 1, 1, "Available", "NoError"},
	}, rows())
	assert.Equal(t, []string{
		"HeartbeatInterval",
		"ocpp201.connector_status.01.1",
		"ocpp201.connector_status.3.1",
		"ocpp201.connector_status.4.1",
		"ocpp201.connector_status.99999999999.1",
		"ocpp201.connector_status.x.1",
	}, settingKeys("cs201"))
	assert.Equal(t, []string{"ocpp201.connector_status.0.1"}, settingKeys("cs201b"), "the connector kept its status")
	var array string
	require.NoError(t, pool.QueryRow(ctx, `SELECT settings::text FROM charge_station_settings WHERE charge_station_id = 'csarray'`).Scan(&array))
	assert.Equal(t, `["ocpp201.connector_status.1.1"]`, array)
	// connector 1 of EVSE 1 and of EVSE 2 are two connectors; the same one twice is refused
	requireConstraint(t, exec(`INSERT INTO connector_status (charge_station_id, evse_id, connector_id, status) VALUES ('cs201', 1, 1, 'Available')`),
		"connector_status_pkey", "a connector of an EVSE twice")

	// down: the statuses of 1.6 stay, those of 2.0.1 are deleted; the keys stay removed
	migrateTo(t, migrationConnString, versionBefore)
	assert.Equal(t, []row{
		{"cs16", 0, 1, "Charging", "NoError"},
		{"cs16", 0, 2, "Faulted", "GroundFailure"},
		{"cs201b", 0, 1, "Available", "NoError"},
	}, func() []row {
		result, err := pool.Query(ctx, `SELECT charge_station_id, 0, connector_id, status, error_code
			FROM connector_status ORDER BY charge_station_id, connector_id`)
		require.NoError(t, err)
		defer result.Close()
		var out []row
		for result.Next() {
			var r row
			require.NoError(t, result.Scan(&r.station, &r.evseId, &r.connectorId, &r.status, &r.errorCode))
			out = append(out, r)
		}
		require.NoError(t, result.Err())
		return out
	}())
	assert.NotContains(t, settingKeys("cs201"), "ocpp201.connector_status.1.1")
	requireConstraint(t, exec(`INSERT INTO connector_status (charge_station_id, connector_id, status) VALUES ('cs16', 1, 'Available')`),
		"connector_status_pkey", "a connector twice after the down migration")

	// and up again
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, []row{
		{"cs16", 0, 1, "Charging", "NoError"},
		{"cs16", 0, 2, "Faulted", "GroundFailure"},
		{"cs201b", 0, 1, "Available", "NoError"},
	}, rows())
}
