// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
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

func TestNotifyEventHandler(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 2, 16, 18, 10, 0, 0, time.UTC)
	clock := clockTest.NewFakePassiveClock(now)
	memStore := inmemory.NewStore(clock)
	handler := ocpp201.NotifyEventHandler{Events: memStore, Monitoring: memStore, Clock: clock}
	require.NoError(t, memStore.UpsertReportedVariableMonitoring(ctx, "cs001", []*store.VariableMonitoringConfig{{
		ChargeStationId: "cs001", MonitorId: makePtr(120), ComponentName: "Connector", VariableName: "Current",
		MonitorType: store.MonitoringTypeUpperThreshold, Value: 32, Severity: 2,
	}}))
	// the monitor with the same id of another station gives no severity
	require.NoError(t, memStore.UpsertReportedVariableMonitoring(ctx, "cs002", []*store.VariableMonitoringConfig{{
		ChargeStationId: "cs002", MonitorId: makePtr(121), ComponentName: "Connector", VariableName: "Current",
		MonitorType: store.MonitoringTypeUpperThreshold, Value: 32, Severity: 1,
	}}))

	tracer, exporter := testutil.GetTracer()
	req := &types.NotifyEventRequestJson{
		GeneratedAt: "2026-02-16T18:05:00Z",
		SeqNo:       3,
		EventData: []types.EventDataType{
			{
				EventId:               9001,
				Timestamp:             "2026-02-16T18:04:59Z",
				Trigger:               types.EventTriggerEnumTypeAlerting,
				ActualValue:           "OverCurrent",
				EventNotificationType: types.EventNotificationEnumTypeCustomMonitor,
				Component:             types.ComponentType{Name: "Connector", Evse: &types.EVSEType{Id: 1, ConnectorId: makePtr(2)}},
				Variable:              types.VariableType{Name: "Current"},
				VariableMonitoringId:  makePtr(120),
				TransactionId:         makePtr("tx-123"),
				TechCode:              makePtr("E42"),
				TechInfo:              makePtr("relay"),
				Cleared:               makePtr(true),
			},
			{
				EventId:               9002,
				Timestamp:             "not a time",
				Trigger:               types.EventTriggerEnumTypeDelta,
				ActualValue:           "Faulted",
				EventNotificationType: types.EventNotificationEnumTypeHardWiredNotification,
				Component:             types.ComponentType{Name: "EVSE", Instance: makePtr("main")},
				Variable:              types.VariableType{Name: "Problem", Instance: makePtr("ground")},
				VariableMonitoringId:  makePtr(121),
			},
			{
				EventId:               9003,
				Timestamp:             "2026-02-16T18:05:00+01:00",
				Trigger:               types.EventTriggerEnumTypePeriodic,
				ActualValue:           "230",
				EventNotificationType: types.EventNotificationEnumTypePreconfiguredMonitor,
				Component:             types.ComponentType{Name: "EVSE"},
				Variable:              types.VariableType{Name: "Voltage"},
			},
		},
	}
	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()
		resp, err := handler.HandleCall(ctx, "cs001", req)
		require.NoError(t, err)
		assert.Equal(t, &types.NotifyEventResponseJson{}, resp)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"notify_event.seq_no":       3,
		"notify_event.tbc":          false,
		"notify_event.generated_at": "2026-02-16T18:05:00Z",
		"notify_event.event_count":  3,
	})

	events, total, err := memStore.ListChargeStationEvents(ctx, "cs001", store.ChargeStationEventFilter{}, 0, 10)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	byEventId := map[int]*store.ChargeStationEvent{}
	for _, e := range events {
		require.NotNil(t, e.EventId)
		byEventId[*e.EventId] = e
	}

	alert := byEventId[9001]
	require.NotNil(t, alert)
	assert.Equal(t, time.Date(2026, 2, 16, 18, 4, 59, 0, time.UTC), alert.Timestamp.UTC())
	assert.Equal(t, "Alerting", alert.EventType)
	assert.Equal(t, makePtr("Alerting"), alert.Trigger)
	assert.Equal(t, makePtr("CustomMonitor"), alert.NotificationType)
	assert.Equal(t, makePtr("OverCurrent"), alert.ActualValue)
	assert.Equal(t, makePtr("Connector"), alert.ComponentId)
	assert.Equal(t, makePtr("Current"), alert.VariableId)
	assert.Equal(t, makePtr(1), alert.EvseId)
	assert.Equal(t, makePtr(2), alert.ConnectorId)
	assert.Equal(t, makePtr("tx-123"), alert.TransactionId)
	assert.Equal(t, makePtr(120), alert.VariableMonitoringId)
	assert.Equal(t, makePtr(2), alert.Severity, "the severity of the monitor of the station")
	assert.Equal(t, makePtr("E42"), alert.TechCode)
	assert.Equal(t, makePtr("relay"), alert.TechInfo)
	assert.True(t, alert.Cleared)
	assert.Equal(t, store.ChargeStationEventCategoryDevice, alert.Category)
	require.NotNil(t, alert.EventData)
	var data types.EventDataType
	require.NoError(t, json.Unmarshal([]byte(*alert.EventData), &data))
	assert.Equal(t, req.EventData[0], data, "the whole event is its event data")

	problem := byEventId[9002]
	require.NotNil(t, problem)
	assert.Equal(t, now, problem.Timestamp, "a timestamp that cannot be read is the time it was received")
	assert.Equal(t, makePtr("EVSE;main"), problem.ComponentId)
	assert.Equal(t, makePtr("Problem;ground"), problem.VariableId)
	assert.Nil(t, problem.Severity, "monitor 121 is one of another station")
	assert.Nil(t, problem.EvseId)

	periodic := byEventId[9003]
	require.NotNil(t, periodic)
	assert.Equal(t, time.Date(2026, 2, 16, 17, 5, 0, 0, time.UTC), periodic.Timestamp.UTC())
	assert.Nil(t, periodic.Severity)
	assert.Nil(t, periodic.VariableMonitoringId)

	settings, err := memStore.LookupChargeStationSettings(ctx, "cs001")
	require.NoError(t, err)
	assert.Nil(t, settings, "no setting is written")
}

// The events of the parts of a NotifyEvent are all kept: those of two parts with the same
// seqNo do not replace each other.
func TestNotifyEventHandlerKeepsTheEventsOfEveryPart(t *testing.T) {
	ctx := context.Background()
	clock := clockTest.NewFakePassiveClock(time.Date(2026, 2, 16, 18, 10, 0, 0, time.UTC))
	memStore := inmemory.NewStore(clock)
	handler := ocpp201.NotifyEventHandler{Events: memStore, Clock: clock}

	for i, tbc := range []bool{true, false, false} {
		_, err := handler.HandleCall(ctx, "cs001", &types.NotifyEventRequestJson{
			GeneratedAt: "2026-02-16T18:00:00Z",
			SeqNo:       min(i, 1),
			Tbc:         tbc,
			EventData: []types.EventDataType{{
				EventId:               i,
				Timestamp:             "2026-02-16T18:00:00Z",
				Trigger:               types.EventTriggerEnumTypePeriodic,
				ActualValue:           "12",
				EventNotificationType: types.EventNotificationEnumTypePreconfiguredMonitor,
				Component:             types.ComponentType{Name: "EVSE"},
				Variable:              types.VariableType{Name: "Voltage"},
				VariableMonitoringId:  makePtr(5),
			}},
		})
		require.NoError(t, err)
	}

	_, total, err := memStore.ListChargeStationEvents(ctx, "cs001", store.ChargeStationEventFilter{}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
}
