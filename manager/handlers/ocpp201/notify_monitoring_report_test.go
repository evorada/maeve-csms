// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	clockTest "k8s.io/utils/clock/testing"
)

func TestNotifyMonitoringReportHandler(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 2, 16, 18, 0, 0, 0, time.UTC)
	clock := clockTest.NewFakePassiveClock(now)
	memStore := inmemory.NewStore(clock)
	tracker := &recordingTracker{}
	handler := ocpp201.NotifyMonitoringReportHandler{Monitoring: memStore, Reports: memStore, Clock: clock, CommandTracker: tracker}

	tracer, exporter := testutil.GetTracer()
	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		req := &types.NotifyMonitoringReportRequestJson{
			RequestId:   42,
			SeqNo:       0,
			GeneratedAt: "2026-02-16T17:50:00Z",
			Monitor: []types.MonitoringDataType{
				{
					Component: types.ComponentType{Name: "EVSE"},
					Variable:  types.VariableType{Name: "Voltage"},
					VariableMonitoring: []types.VariableMonitoringType{
						{Id: 1001, Transaction: false, Value: 400, Type: types.MonitorEnumTypeUpperThreshold, Severity: 5},
					},
				},
			},
		}

		resp, err := handler.HandleCall(ctx, "cs001", req)
		require.NoError(t, err)
		assert.Equal(t, &types.NotifyMonitoringReportResponseJson{}, resp)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"notify_monitoring_report.request_id":    42,
		"notify_monitoring_report.seq_no":        0,
		"notify_monitoring_report.tbc":           false,
		"notify_monitoring_report.generated_at":  "2026-02-16T17:50:00Z",
		"notify_monitoring_report.monitor_count": 1,
	})

	monitor, err := memStore.GetVariableMonitoringByMonitorId(ctx, "cs001", 1001)
	require.NoError(t, err)
	assert.Equal(t, "EVSE", monitor.ComponentName)
	assert.Equal(t, "Voltage", monitor.VariableName)
	assert.Equal(t, store.MonitoringTypeUpperThreshold, monitor.MonitorType)
	assert.Equal(t, 400.0, monitor.Value)
	assert.Equal(t, 5, monitor.Severity)
	assert.Equal(t, store.VariableMonitoringAccepted, monitor.Status)
	assert.Equal(t, store.VariableMonitoringSourceReport, monitor.Source)

	settings, err := memStore.LookupChargeStationSettings(ctx, "cs001")
	require.NoError(t, err)
	assert.Nil(t, settings, "no setting is written")
	assert.Equal(t, []string{`report NotifyMonitoringReport cs001 {"requestId":42,"seqNo":0,"tbc":false,"generatedAt":"2026-02-16T17:50:00Z","monitors":1}`},
		tracker.told)
}

// The parts of a report update the monitors that the station has, add a summary each to
// the device reports and land on the command; a report that no command asked for still
// updates the monitors.
func TestNotifyMonitoringReportHandlerTakesEveryPart(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 2, 16, 18, 0, 0, 0, time.UTC)
	clock := clockTest.NewFakePassiveClock(now)
	memStore := inmemory.NewStore(clock)
	tracker := &recordingTracker{}
	handler := ocpp201.NotifyMonitoringReportHandler{Monitoring: memStore, Reports: memStore, Clock: clock, CommandTracker: tracker}
	require.NoError(t, memStore.UpsertReportedVariableMonitoring(ctx, "cs001", []*store.VariableMonitoringConfig{{
		ChargeStationId: "cs001", MonitorId: makePtr(2002), ComponentName: "Connector", VariableName: "Current",
		MonitorType: store.MonitoringTypeUpperThreshold, Value: 16, Severity: 2, CommandId: makePtr(monitoringCommandId),
	}}))

	_, err := handler.HandleCall(ctx, "cs001", &types.NotifyMonitoringReportRequestJson{
		RequestId:   7,
		SeqNo:       0,
		Tbc:         true,
		GeneratedAt: "2026-02-16T17:00:00Z",
		Monitor:     []types.MonitoringDataType{},
	})
	require.NoError(t, err)

	_, err = handler.HandleCall(ctx, "cs001", &types.NotifyMonitoringReportRequestJson{
		RequestId:   7,
		SeqNo:       1,
		GeneratedAt: "not a time",
		Monitor: []types.MonitoringDataType{
			{
				Component: types.ComponentType{Name: "Connector", Instance: makePtr("1"), Evse: &types.EVSEType{Id: 1, ConnectorId: makePtr(1)}},
				Variable:  types.VariableType{Name: "Current"},
				VariableMonitoring: []types.VariableMonitoringType{
					{Id: 2002, Transaction: true, Value: 32, Type: types.MonitorEnumTypePeriodic, Severity: 7},
					{Id: 2003, Value: 1, Type: types.MonitorEnumTypeDelta, Severity: 8},
				},
			},
		},
	})
	require.NoError(t, err)

	monitors, err := memStore.ListVariableMonitoring(ctx, "cs001", 0, 10)
	require.NoError(t, err)
	require.Len(t, monitors, 2)
	replaced, err := memStore.GetVariableMonitoringByMonitorId(ctx, "cs001", 2002)
	require.NoError(t, err)
	assert.Equal(t, store.MonitoringTypePeriodic, replaced.MonitorType)
	assert.Equal(t, 7, replaced.Severity)
	assert.True(t, replaced.Transaction)
	assert.Equal(t, makePtr("1"), replaced.ComponentInstance)
	assert.Equal(t, makePtr(1), replaced.EvseId)
	assert.Equal(t, makePtr(1), replaced.ConnectorId)
	assert.Equal(t, store.VariableMonitoringSourceReport, replaced.Source)
	assert.Equal(t, makePtr(monitoringCommandId), replaced.CommandId, "it keeps the command that asked for it")

	reports, total, err := memStore.ListDeviceReports(ctx, "cs001", 0, 10)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	var data []string
	for _, r := range reports {
		assert.Equal(t, makePtr(ocpp201.MonitoringReportType), r.ReportType)
		assert.Equal(t, 7, r.RequestId)
		require.NotNil(t, r.ReportData)
		data = append(data, *r.ReportData)
		if *r.ReportData == `{"requestId":7,"seqNo":1,"tbc":false,"generatedAt":"not a time","monitors":2}` {
			assert.Equal(t, now, r.GeneratedAt, "a time that cannot be read is the time it was received")
		}
	}
	assert.ElementsMatch(t, []string{
		`{"requestId":7,"seqNo":0,"tbc":true,"generatedAt":"2026-02-16T17:00:00Z","monitors":0}`,
		`{"requestId":7,"seqNo":1,"tbc":false,"generatedAt":"not a time","monitors":2}`,
	}, data)
	assert.Len(t, tracker.told, 2)
}
