// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"k8s.io/utils/clock"
)

func TestClearVariableMonitoringResultHandler(t *testing.T) {
	handler := ocpp201.ClearVariableMonitoringResultHandler{}

	tracer, exporter := testutil.GetTracer()
	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		req := &types.ClearVariableMonitoringRequestJson{
			Id: []int{101, 102},
		}

		resp := &types.ClearVariableMonitoringResponseJson{
			ClearMonitoringResult: []types.ClearMonitoringResultType{
				{
					Id:     101,
					Status: types.ClearMonitoringStatusEnumTypeAccepted,
				},
				{
					Id:     102,
					Status: types.ClearMonitoringStatusEnumTypeNotFound,
				},
			},
		}

		err := handler.HandleCallResult(ctx, "cs001", req, resp, nil)
		require.NoError(t, err)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"clear_variable_monitoring.request_ids":         2,
		"clear_variable_monitoring.result_items":        2,
		"clear_variable_monitoring.first_result.status": "Accepted",
		"clear_variable_monitoring.first_result.id":     101,
	})
}

// A monitor that the station removed or does not have is removed; one that it refused to
// remove is Accepted again. The monitors of another station with the same ids stay.
func TestClearVariableMonitoringResultRemovesTheClearedMonitors(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.ClearVariableMonitoringResultHandler{Store: engine}
	for _, station := range []string{"cs001", "cs002"} {
		var monitors []*store.VariableMonitoringConfig
		for _, id := range []int{101, 102, 103} {
			monitors = append(monitors, &store.VariableMonitoringConfig{
				ChargeStationId: station, MonitorId: makePtr(id), ComponentName: "EVSE", VariableName: "Current",
				MonitorType: store.MonitoringTypeDelta, Value: 1, Severity: 5, Status: store.VariableMonitoringClearing,
			})
		}
		require.NoError(t, engine.UpsertReportedVariableMonitoring(ctx, station, monitors))
	}

	require.NoError(t, handler.HandleCallResult(ctx, "cs001", &types.ClearVariableMonitoringRequestJson{Id: []int{101, 102, 103, 104}},
		&types.ClearVariableMonitoringResponseJson{ClearMonitoringResult: []types.ClearMonitoringResultType{
			{Id: 101, Status: types.ClearMonitoringStatusEnumTypeAccepted},
			{Id: 102, Status: types.ClearMonitoringStatusEnumTypeNotFound},
			{Id: 103, Status: types.ClearMonitoringStatusEnumTypeRejected},
			{Id: 104, Status: types.ClearMonitoringStatusEnumTypeAccepted},
		}}, nil))

	monitors, err := engine.ListVariableMonitoring(ctx, "cs001", 0, 10)
	require.NoError(t, err)
	require.Len(t, monitors, 1)
	assert.Equal(t, makePtr(103), monitors[0].MonitorId)
	assert.Equal(t, store.VariableMonitoringAccepted, monitors[0].Status)
	others, err := engine.ListVariableMonitoring(ctx, "cs002", 0, 10)
	require.NoError(t, err)
	assert.Len(t, others, 3)
}
