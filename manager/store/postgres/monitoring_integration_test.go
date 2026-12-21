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

func TestVariableMonitoring_SetAndGet(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	config := &store.VariableMonitoringConfig{
		ChargeStationId: "cs001",
		ComponentName:   "Connector",
		VariableName:    "Temperature",
		MonitorType:     store.MonitoringTypeUpperThreshold,
		Value:           80.0,
		Severity:        5,
		Transaction:     false,
	}

	err = testStore.SetVariableMonitoring(ctx, "cs001", config)
	require.NoError(t, err)
}

func TestVariableMonitoring_List(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	for i := 0; i < 3; i++ {
		err := testStore.SetVariableMonitoring(ctx, "cs001", &store.VariableMonitoringConfig{
			ChargeStationId: "cs001",
			ComponentName:   "Connector",
			VariableName:    "Temperature",
			MonitorType:     store.MonitoringTypeUpperThreshold,
			Value:           float64(70 + i*10),
			Severity:        5,
		})
		require.NoError(t, err)
	}

	results, err := testStore.ListVariableMonitoring(ctx, "cs001", 0, 10)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(results), 3)
}

func TestChargeStationEvent_AddAndList(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	event := &store.ChargeStationEvent{
		ChargeStationId: "cs001",
		Timestamp:       time.Now().UTC().Truncate(time.Second),
		EventType:       "Alert",
		Cleared:         false,
	}

	err = testStore.AddChargeStationEvent(ctx, "cs001", event)
	require.NoError(t, err)

	results, total, err := testStore.ListChargeStationEvents(ctx, "cs001", store.ChargeStationEventFilter{}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Len(t, results, 1)
	assert.Equal(t, "Alert", results[0].EventType)
}

func TestChargeStationEvent_Category(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	for _, csId := range []string{"cs001", "cs002"} {
		require.NoError(t, testStore.SetChargeStationAuth(ctx, csId, &store.ChargeStationAuth{
			SecurityProfile: store.UnsecuredTransportWithBasicAuth,
		}))
	}

	timestamp := time.Now().UTC().Truncate(time.Second)
	for _, event := range []*store.ChargeStationEvent{
		{Timestamp: timestamp, EventType: "SecurityLogWasCleared", Category: store.ChargeStationEventCategorySecurity},
		{Timestamp: timestamp, EventType: "LogStatusNotification", Category: store.ChargeStationEventCategoryLogStatus},
		{Timestamp: timestamp, EventType: "Threshold", Category: store.ChargeStationEventCategoryDevice},
		{Timestamp: timestamp, EventType: "Alert"},
	} {
		require.NoError(t, testStore.AddChargeStationEvent(ctx, "cs001", event))
	}
	require.NoError(t, testStore.AddChargeStationEvent(ctx, "cs002", &store.ChargeStationEvent{
		Timestamp: timestamp, EventType: "FirmwareUpdated", Category: store.ChargeStationEventCategorySecurity,
	}))

	events, total, err := testStore.ListChargeStationEvents(ctx, "cs001", store.ChargeStationEventFilter{}, 0, 10)
	require.NoError(t, err)
	require.Equal(t, 4, total)
	got := map[string]store.ChargeStationEventCategory{}
	for _, event := range events {
		got[event.EventType] = event.Category
	}
	assert.Equal(t, map[string]store.ChargeStationEventCategory{
		"SecurityLogWasCleared": store.ChargeStationEventCategorySecurity,
		"LogStatusNotification": store.ChargeStationEventCategoryLogStatus,
		"Threshold":             store.ChargeStationEventCategoryDevice,
		// an event without a category is a device event
		"Alert": store.ChargeStationEventCategoryDevice,
	}, got)
}

func TestDeviceReport_AddAndList(t *testing.T) {
	defer truncateAll(t)
	ctx := context.Background()

	err := testStore.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{
		SecurityProfile: store.UnsecuredTransportWithBasicAuth,
	})
	require.NoError(t, err)

	reportData := `{"key": "value"}`
	report := &store.DeviceReport{
		ChargeStationId: "cs001",
		RequestId:       1,
		GeneratedAt:     time.Now().UTC().Truncate(time.Second),
		ReportData:      &reportData,
	}

	err = testStore.AddDeviceReport(ctx, "cs001", report)
	require.NoError(t, err)

	results, total, err := testStore.ListDeviceReports(ctx, "cs001", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Len(t, results, 1)
}

func TestMonitoringStore(t *testing.T) {
	storetest.TestMonitoringStore(t, emptyTestStore)
}

// The migration gives the monitors that are there their id as their monitor id and the org
// of their charge station, gives the events the org of their charge station, and removes the
// NotifyEvent and monitoring report settings, and nothing else.
func TestMigration_MonitoringStationIds(t *testing.T) {
	ctx := context.Background()
	const (
		versionBefore = 69
		versionAfter  = 70
		orgA          = "0193b2c4-0000-7000-8000-0000000000a1"
		orgB          = "0193b2c4-0000-7000-8000-0000000000b2"
	)
	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000070")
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
	const part = `{"Value": "[{\"eventId\":1}]", "Status": "Accepted"}`

	migrateTo(t, migrationConnString, versionBefore)
	exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('csa', 1, $1), ('csb', 1, $2),
		('cs16', 1, $1), ('csarray', 1, $1), ('csscalar', 1, $1)`, orgA, orgB)
	exec(`INSERT INTO variable_monitoring (id, charge_station_id, component_name, variable_name, monitor_type, value, severity)
		VALUES (101, 'csa', 'EVSE', 'Power', 'UpperThreshold', 22000, 2), (102, 'csb', 'EVSE', 'Current', 'Delta', 1, 5)`)
	exec(`INSERT INTO charge_station_event (charge_station_id, timestamp, event_type) VALUES ('csa', NOW(), 'PowerLoss'),
		('csb', NOW(), 'Alerting')`)
	exec(`INSERT INTO charge_station_settings (charge_station_id, settings) VALUES
		('csa', jsonb_build_object(
			'ocpp201.notify_event.0', $1::jsonb,
			'ocpp201.notify_event.17', $1::jsonb,
			'ocpp201.monitoring_report.42.0', $1::jsonb,
			'ocpp201.notify_eventX.1', $1::jsonb,
			'ocpp201.notify_report.request.7.seq.0', $1::jsonb,
			'OCPPCommCtrlr/HeartbeatInterval', '{"Value": "60", "Status": "Pending"}'::jsonb)),
		('csb', jsonb_build_object('ocpp201.monitoring_report.1.0', $1::jsonb)),
		('cs16', '{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}'),
		('csarray', '["ocpp201.notify_event.1"]'),
		('csscalar', '"ocpp201.monitoring_report.1.0"')`, part)

	migrateTo(t, migrationConnString, versionAfter)
	assert.JSONEq(t, `{
		"ocpp201.notify_eventX.1": `+part+`,
		"ocpp201.notify_report.request.7.seq.0": `+part+`,
		"OCPPCommCtrlr/HeartbeatInterval": {"Value": "60", "Status": "Pending"}}`, settings("csa"))
	assert.JSONEq(t, `{}`, settings("csb"))
	assert.JSONEq(t, `{"HeartbeatInterval": {"Value": "300", "Status": "Accepted"}}`, settings("cs16"))
	assert.JSONEq(t, `["ocpp201.notify_event.1"]`, settings("csarray"))
	assert.JSONEq(t, `"ocpp201.monitoring_report.1.0"`, settings("csscalar"))

	monitor := func(id int) (monitorId int, org, status, source string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT monitor_id, org_id::text, status, source FROM variable_monitoring WHERE id = $1`, id).
			Scan(&monitorId, &org, &status, &source))
		return
	}
	monitorId, org, status, source := monitor(101)
	assert.Equal(t, []any{101, orgA, "Accepted", "csms"}, []any{monitorId, org, status, source})
	monitorId, org, _, _ = monitor(102)
	assert.Equal(t, []any{102, orgB}, []any{monitorId, org})
	var eventOrgs []string
	rows, err := pool.Query(ctx, `SELECT org_id::text FROM charge_station_event ORDER BY charge_station_id`)
	require.NoError(t, err)
	for rows.Next() {
		var o string
		require.NoError(t, rows.Scan(&o))
		eventOrgs = append(eventOrgs, o)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{orgA, orgB}, eventOrgs)

	// a monitor id is the one of one monitor of its charge station; another charge station
	// can have it, and a pending monitor has none
	_, err = pool.Exec(ctx, `INSERT INTO variable_monitoring (org_id, charge_station_id, monitor_id, component_name, variable_name, monitor_type, value)
		VALUES ($1, 'csa', 101, 'EVSE', 'Current', 'Delta', 1)`, orgA)
	assert.ErrorContains(t, err, "idx_variable_monitoring_station_monitor")
	exec(`INSERT INTO variable_monitoring (org_id, charge_station_id, monitor_id, component_name, variable_name, monitor_type, value)
		VALUES ($1, 'csb', 101, 'EVSE', 'Current', 'Delta', 1)`, orgB)
	exec(`INSERT INTO variable_monitoring (org_id, charge_station_id, component_name, variable_name, monitor_type, value, status)
		VALUES ($1, 'csa', 'EVSE', 'Current', 'Delta', 1, 'Pending'), ($1, 'csa', 'EVSE', 'Voltage', 'Delta', 1, 'Pending')`, orgA)
	_, err = pool.Exec(ctx, `INSERT INTO variable_monitoring (org_id, charge_station_id, monitor_id, component_name, variable_name, monitor_type, value, source)
		VALUES ($1, 'csa', 9, 'EVSE', 'Current', 'Delta', 1, 'station')`, orgA)
	assert.ErrorContains(t, err, "variable_monitoring_source_check")
	exec(`DELETE FROM variable_monitoring WHERE id < 100`)

	// down keeps the rows and does not bring the settings back; up again finds nothing more
	// to remove
	migrateTo(t, migrationConnString, versionBefore)
	var monitors, events int
	require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM variable_monitoring), (SELECT count(*) FROM charge_station_event)`).
		Scan(&monitors, &events))
	assert.Equal(t, []int{2, 2}, []int{monitors, events})
	assert.JSONEq(t, `{}`, settings("csb"))
	exec(`UPDATE charge_station_settings SET settings = jsonb_build_object('ocpp201.notify_event.3', $1::jsonb) WHERE charge_station_id = 'csb'`, part)
	migrateTo(t, migrationConnString, versionAfter)
	assert.JSONEq(t, `{}`, settings("csb"))
	monitorId, org, _, _ = monitor(102)
	assert.Equal(t, []any{102, orgB}, []any{monitorId, org})
}
