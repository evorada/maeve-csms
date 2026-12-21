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

func TestDeviceModelStore(t *testing.T) {
	storetest.TestDeviceModelStore(t, emptyTestStore)
}

func TestChargeStationSettingKeyDeletion(t *testing.T) {
	storetest.TestChargeStationSettingKeyDeletion(t, emptyTestStore)
}

// The migration makes the tables of the device model and removes the parts of reports that
// were kept as settings, and nothing else.
func TestMigration_CreateDeviceModel(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 68
		versionAfter  = 69
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000069")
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
	tableExists := func(name string) bool {
		t.Helper()
		var exists bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+name).Scan(&exists))
		return exists
	}
	const part = `{"Value": "[{\"component\":{\"name\":\"OCPPCommCtrlr\"}}]", "Status": "Accepted"}`

	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists("device_model_variables"))
	for _, station := range []string{"cs201", "cs201b", "cs16", "csarray", "csscalar"} {
		exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ($1, 1, '0193b2c4-0000-7000-8000-0000000000a1')`,
			station)
	}
	exec(`INSERT INTO charge_station_settings (charge_station_id, settings) VALUES
		('cs201', jsonb_build_object(
			'ocpp201.notify_report.request.7.seq.0', $1::jsonb,
			'ocpp201.notify_report.request.7.seq.1', $1::jsonb,
			'ocpp201.notify_report', $1::jsonb,
			'ocpp201.notify_reportX.request.1.seq.0', $1::jsonb,
			'OCPPCommCtrlr/HeartbeatInterval', '{"Value": "60", "Status": "Pending"}'::jsonb)),
		('cs201b', jsonb_build_object('ocpp201.notify_report.request.8.seq.0', $1::jsonb)),
		('cs16', '{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}'),
		('csarray', '["ocpp201.notify_report.request.1.seq.0"]'),
		('csscalar', '"ocpp201.notify_report.request.1.seq.0"')`, part)

	migrateTo(t, migrationConnString, versionAfter)
	assert.JSONEq(t, `{
		"ocpp201.notify_report": `+part+`,
		"ocpp201.notify_reportX.request.1.seq.0": `+part+`,
		"OCPPCommCtrlr/HeartbeatInterval": {"Value": "60", "Status": "Pending"}}`, settings("cs201"))
	assert.JSONEq(t, `{}`, settings("cs201b"))
	assert.JSONEq(t, `{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}`, settings("cs16"))
	assert.JSONEq(t, `["ocpp201.notify_report.request.1.seq.0"]`, settings("csarray"))
	assert.JSONEq(t, `"ocpp201.notify_report.request.1.seq.0"`, settings("csscalar"))
	assert.True(t, tableExists("device_model_variables"))
	assert.True(t, tableExists("device_model_report_requests"))

	// a WriteOnly attribute cannot hold a value, and NULLs are the same key
	exec(`INSERT INTO device_model_variables (org_id, station_key, component_name, variable_name, source)
		VALUES ('0193b2c4-0000-7000-8000-0000000000a1', 'cs201', 'OCPPCommCtrlr', 'HeartbeatInterval', 'report')`)
	_, err := pool.Exec(ctx, `INSERT INTO device_model_variables (org_id, station_key, component_name, variable_name, source)
		VALUES ('0193b2c4-0000-7000-8000-0000000000a1', 'cs201', 'OCPPCommCtrlr', 'HeartbeatInterval', 'get')`)
	assert.ErrorContains(t, err, "device_model_variables_key")
	_, err = pool.Exec(ctx, `INSERT INTO device_model_variables (org_id, station_key, component_name, variable_name, source, mutability, value)
		VALUES ('0193b2c4-0000-7000-8000-0000000000a1', 'cs201', 'SecurityCtrlr', 'BasicAuthPassword', 'set', 'WriteOnly', 'secret')`)
	assert.ErrorContains(t, err, "device_model_variables_write_only_check")

	// down drops the tables and does not bring the parts back; up again finds nothing more
	// to remove
	migrateTo(t, migrationConnString, versionBefore)
	assert.False(t, tableExists("device_model_variables"))
	assert.False(t, tableExists("device_model_report_requests"))
	assert.JSONEq(t, `{}`, settings("cs201b"))
	exec(`UPDATE charge_station_settings SET settings = jsonb_build_object('ocpp201.notify_report.request.9.seq.0', $1::jsonb)
		WHERE charge_station_id = 'cs201b'`, part)
	migrateTo(t, migrationConnString, versionAfter)
	assert.JSONEq(t, `{}`, settings("cs201b"))
	assert.JSONEq(t, `{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}`, settings("cs16"))
	assert.True(t, tableExists("device_model_variables"))
}
