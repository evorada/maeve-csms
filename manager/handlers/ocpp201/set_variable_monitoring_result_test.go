// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"k8s.io/utils/clock"
)

func TestSetVariableMonitoringResultHandler(t *testing.T) {
	handler := ocpp201.SetVariableMonitoringResultHandler{}

	tracer, exporter := testutil.GetTracer()
	ctx := context.Background()

	func() {
		ctx, span := tracer.Start(ctx, "test")
		defer span.End()

		req := &types.SetVariableMonitoringRequestJson{
			SetMonitoringData: []types.SetMonitoringDataType{
				{
					Type:     types.MonitorEnumTypeUpperThreshold,
					Value:    32.5,
					Severity: 3,
					Component: types.ComponentType{
						Name: "EVSE",
					},
					Variable: types.VariableType{
						Name: "Current",
					},
				},
			},
		}

		id := 101
		resp := &types.SetVariableMonitoringResponseJson{
			SetMonitoringResult: []types.SetMonitoringResultType{
				{
					Id:       &id,
					Status:   types.SetMonitoringStatusEnumTypeAccepted,
					Type:     types.MonitorEnumTypeUpperThreshold,
					Severity: 3,
					Component: types.ComponentType{
						Name: "EVSE",
					},
					Variable: types.VariableType{
						Name: "Current",
					},
				},
			},
		}

		err := handler.HandleCallResult(ctx, "cs001", req, resp, nil)
		require.NoError(t, err)
	}()

	testutil.AssertSpan(t, &exporter.GetSpans()[0], "test", map[string]any{
		"set_variable_monitoring.request_items":          1,
		"set_variable_monitoring.result_items":           1,
		"set_variable_monitoring.first_result.status":    "Accepted",
		"set_variable_monitoring.first_result.type":      "UpperThreshold",
		"set_variable_monitoring.first_result.component": "EVSE",
		"set_variable_monitoring.first_result.variable":  "Current",
		"set_variable_monitoring.first_result.severity":  3,
	})
}

const monitoringCommandId = "0193b2c4-0000-7000-8000-00000000d001"

// setMonitoringData is a monitor of a SetVariableMonitoring request.
func setMonitoringData(component, variable string, severity int) types.SetMonitoringDataType {
	return types.SetMonitoringDataType{
		Type: types.MonitorEnumTypeUpperThreshold, Value: 32, Severity: severity, Transaction: makePtr(true),
		Component: types.ComponentType{Name: component, Evse: &types.EVSEType{Id: 1, ConnectorId: makePtr(2)}},
		Variable:  types.VariableType{Name: variable},
	}
}

// setMonitoringResult is the answer of the station on a monitor.
func setMonitoringResult(status types.SetMonitoringStatusEnumType, id *int) types.SetMonitoringResultType {
	return types.SetMonitoringResultType{Id: id, Status: status, Type: types.MonitorEnumTypeUpperThreshold,
		Component: types.ComponentType{Name: "EVSE"}, Variable: types.VariableType{Name: "Current"}}
}

// storePending stores the monitors of the request as pending for the command, as the API does.
func storePending(t *testing.T, engine *inmemory.Store, station, commandId string, req *types.SetVariableMonitoringRequestJson) {
	t.Helper()
	for _, data := range req.SetMonitoringData {
		require.NoError(t, engine.SetVariableMonitoring(context.Background(), station, &store.VariableMonitoringConfig{
			ChargeStationId: station, ComponentName: data.Component.Name, VariableName: data.Variable.Name,
			MonitorType: store.MonitoringType(data.Type), Value: data.Value, Severity: data.Severity,
			Status: store.VariableMonitoringPending, CommandId: makePtr(commandId),
		}))
	}
}

// The results pair with the pending monitors of the command by their order: an accepted
// monitor gets the id that the station gave it, one that the station did not accept
// keeps the status of its answer.
func TestSetVariableMonitoringResultPairsThePendingMonitorsOfTheCommand(t *testing.T) {
	ctx := handlers.WithMessageId(context.Background(), monitoringCommandId)
	engine := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.SetVariableMonitoringResultHandler{Store: engine}
	req := &types.SetVariableMonitoringRequestJson{SetMonitoringData: []types.SetMonitoringDataType{
		setMonitoringData("EVSE", "Current", 2), setMonitoringData("EVSE", "Power", 3), setMonitoringData("EVSE", "Voltage", 4),
	}}
	storePending(t, engine, "cs001", monitoringCommandId, req)

	require.NoError(t, handler.HandleCallResult(ctx, "cs001", req, &types.SetVariableMonitoringResponseJson{
		SetMonitoringResult: []types.SetMonitoringResultType{
			setMonitoringResult(types.SetMonitoringStatusEnumTypeAccepted, makePtr(1)),
			setMonitoringResult(types.SetMonitoringStatusEnumTypeRejected, nil),
			setMonitoringResult(types.SetMonitoringStatusEnumTypeUnknownVariable, nil),
		},
	}, nil))

	monitors, err := engine.ListVariableMonitoringByCommand(ctx, "cs001", monitoringCommandId)
	require.NoError(t, err)
	require.Len(t, monitors, 3, "the accepted monitor takes the place of its pending one")
	byVariable := map[string]*store.VariableMonitoringConfig{}
	for _, m := range monitors {
		byVariable[m.VariableName] = m
	}
	accepted := byVariable["Current"]
	assert.Equal(t, makePtr(1), accepted.MonitorId)
	assert.Equal(t, store.VariableMonitoringAccepted, accepted.Status)
	assert.Equal(t, store.VariableMonitoringSourceCsms, accepted.Source)
	assert.Equal(t, 2, accepted.Severity)
	assert.True(t, accepted.Transaction)
	assert.Equal(t, makePtr(1), accepted.EvseId)
	assert.Equal(t, makePtr(2), accepted.ConnectorId)
	assert.Equal(t, "Rejected", byVariable["Power"].Status)
	assert.Nil(t, byVariable["Power"].MonitorId)
	assert.Equal(t, "UnknownVariable", byVariable["Voltage"].Status)

	// the same answer again changes nothing
	require.NoError(t, handler.HandleCallResult(ctx, "cs001", req, &types.SetVariableMonitoringResponseJson{
		SetMonitoringResult: []types.SetMonitoringResultType{
			setMonitoringResult(types.SetMonitoringStatusEnumTypeAccepted, makePtr(1)),
			setMonitoringResult(types.SetMonitoringStatusEnumTypeRejected, nil),
			setMonitoringResult(types.SetMonitoringStatusEnumTypeUnknownVariable, nil),
		},
	}, nil))
	again, err := engine.ListVariableMonitoring(ctx, "cs001", 0, 10)
	require.NoError(t, err)
	assert.Len(t, again, 3)
}

// Two stations that give a monitor the same id have a monitor each, and a monitor that
// the station replaces (the request names its id) is stored once.
func TestSetVariableMonitoringResultKeepsTheMonitorsOfEachStation(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.SetVariableMonitoringResultHandler{Store: engine}
	set := func(station string, severity int) {
		t.Helper()
		req := &types.SetVariableMonitoringRequestJson{SetMonitoringData: []types.SetMonitoringDataType{setMonitoringData("EVSE", "Current", severity)}}
		require.NoError(t, handler.HandleCallResult(ctx, station, req, &types.SetVariableMonitoringResponseJson{
			SetMonitoringResult: []types.SetMonitoringResultType{setMonitoringResult(types.SetMonitoringStatusEnumTypeAccepted, makePtr(1))},
		}, nil))
	}
	set("cs001", 2)
	set("cs002", 5)
	set("cs001", 3)

	for station, severity := range map[string]int{"cs001": 3, "cs002": 5} {
		monitors, err := engine.ListVariableMonitoring(ctx, station, 0, 10)
		require.NoError(t, err)
		require.Len(t, monitors, 1, station)
		assert.Equal(t, makePtr(1), monitors[0].MonitorId, station)
		assert.Equal(t, severity, monitors[0].Severity, station)
		assert.Nil(t, monitors[0].CommandId, "the call was not one of a command")
	}
}

// Pending monitors that are not those of the request (another count) stay pending: the
// accepted monitors are stored on their own.
func TestSetVariableMonitoringResultLeavesPendingMonitorsThatDoNotPair(t *testing.T) {
	ctx := handlers.WithMessageId(context.Background(), monitoringCommandId)
	engine := inmemory.NewStore(clock.RealClock{})
	handler := ocpp201.SetVariableMonitoringResultHandler{Store: engine}
	req := &types.SetVariableMonitoringRequestJson{SetMonitoringData: []types.SetMonitoringDataType{
		setMonitoringData("EVSE", "Current", 2), setMonitoringData("EVSE", "Power", 3),
	}}
	storePending(t, engine, "cs001", monitoringCommandId,
		&types.SetVariableMonitoringRequestJson{SetMonitoringData: req.SetMonitoringData[:1]})

	require.NoError(t, handler.HandleCallResult(ctx, "cs001", req, &types.SetVariableMonitoringResponseJson{
		SetMonitoringResult: []types.SetMonitoringResultType{
			setMonitoringResult(types.SetMonitoringStatusEnumTypeAccepted, makePtr(4)),
			setMonitoringResult(types.SetMonitoringStatusEnumTypeAccepted, makePtr(5)),
		},
	}, nil))
	monitors, err := engine.ListVariableMonitoringByCommand(ctx, "cs001", monitoringCommandId)
	require.NoError(t, err)
	require.Len(t, monitors, 3)
	assert.Equal(t, store.VariableMonitoringPending, monitors[0].Status)
	assert.Equal(t, makePtr(4), monitors[1].MonitorId)
	assert.Equal(t, makePtr(5), monitors[2].MonitorId)
}
