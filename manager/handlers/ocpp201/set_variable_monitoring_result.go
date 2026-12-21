// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// SetVariableMonitoringResultHandler handles the call result of SetVariableMonitoring (CSMS -> CS).
// The results come in the order of the monitors of the request. A monitor that the
// charge station accepted is stored by the monitor id that the charge station gave it;
// one that it did not accept keeps the status of its answer. The monitors that the API
// stored as pending for the command (the id of the call is the id of the command) are
// paired with the results by their order: an accepted one takes the place of its pending
// monitor. Without pending monitors (a command queued through the command API) only the
// accepted monitors are stored.
type SetVariableMonitoringResultHandler struct {
	Store store.VariableMonitoringStore
}

func (h SetVariableMonitoringResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.SetVariableMonitoringRequestJson)
	resp := response.(*types.SetVariableMonitoringResponseJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("set_variable_monitoring.request_items", len(req.SetMonitoringData)),
		attribute.Int("set_variable_monitoring.result_items", len(resp.SetMonitoringResult)),
	)

	if len(resp.SetMonitoringResult) > 0 {
		span.SetAttributes(
			attribute.String("set_variable_monitoring.first_result.status", string(resp.SetMonitoringResult[0].Status)),
			attribute.String("set_variable_monitoring.first_result.type", string(resp.SetMonitoringResult[0].Type)),
			attribute.String("set_variable_monitoring.first_result.component", resp.SetMonitoringResult[0].Component.Name),
			attribute.String("set_variable_monitoring.first_result.variable", resp.SetMonitoringResult[0].Variable.Name),
			attribute.Int("set_variable_monitoring.first_result.severity", resp.SetMonitoringResult[0].Severity),
		)
	}

	if h.Store == nil {
		return nil
	}
	err := h.store(ctx, chargeStationId, req, resp)
	if errors.Is(err, store.ErrNotImplemented) {
		slog.Warn("the storage engine keeps no monitors of a charge station", "chargeStationId", chargeStationId)
		return nil
	}
	return err
}

func (h SetVariableMonitoringResultHandler) store(ctx context.Context, stationKey string, req *types.SetVariableMonitoringRequestJson,
	resp *types.SetVariableMonitoringResponseJson) error {
	var commandId *string
	if id := handlers.MessageId(ctx); id != "" {
		if _, err := uuid.Parse(id); err == nil {
			commandId = &id
		}
	}
	var pending []*store.VariableMonitoringConfig
	if commandId != nil {
		rows, err := h.Store.ListVariableMonitoringByCommand(ctx, stationKey, *commandId)
		if err != nil {
			return fmt.Errorf("listing the monitors of command %s: %w", *commandId, err)
		}
		for _, row := range rows {
			if row.Status == store.VariableMonitoringPending && row.MonitorId == nil {
				pending = append(pending, row)
			}
		}
		// the results are paired with the monitors by their order: without one pending
		// monitor for each monitor of the request they cannot be
		if len(pending) > 0 && len(pending) != len(req.SetMonitoringData) {
			slog.Warn("the pending monitors of a command are not those of its request, they stay pending",
				"chargeStationId", stationKey, "commandId", *commandId, "pending", len(pending), "requested", len(req.SetMonitoringData))
			pending = nil
		}
	}

	var accepted []*store.VariableMonitoringConfig
	for i, result := range resp.SetMonitoringResult {
		if i >= len(req.SetMonitoringData) {
			break
		}
		var row *store.VariableMonitoringConfig
		if pending != nil {
			row = pending[i]
		}
		if result.Status == types.SetMonitoringStatusEnumTypeAccepted && result.Id != nil {
			monitor := monitorOfRequest(stationKey, req.SetMonitoringData[i])
			monitor.MonitorId = result.Id
			monitor.Status = store.VariableMonitoringAccepted
			monitor.Source = store.VariableMonitoringSourceCsms
			monitor.CommandId = commandId
			if row != nil {
				monitor.Id = row.Id
			}
			accepted = append(accepted, monitor)
			continue
		}
		if row == nil {
			continue
		}
		row.Status = string(result.Status)
		if err := h.Store.SetVariableMonitoring(ctx, stationKey, row); err != nil {
			return fmt.Errorf("storing the answer %s for monitor %d: %w", result.Status, row.Id, err)
		}
	}
	if len(accepted) > 0 {
		if err := h.Store.UpsertReportedVariableMonitoring(ctx, stationKey, accepted); err != nil {
			return fmt.Errorf("storing the accepted monitors: %w", err)
		}
	}
	return nil
}

// monitorOfRequest is a monitor of a SetVariableMonitoring request, as the store keeps it.
func monitorOfRequest(stationKey string, data types.SetMonitoringDataType) *store.VariableMonitoringConfig {
	monitor := monitorOf(stationKey, data.Component, data.Variable)
	monitor.MonitorType = store.MonitoringType(data.Type)
	monitor.Value = data.Value
	monitor.Severity = data.Severity
	monitor.Transaction = data.Transaction != nil && *data.Transaction
	return monitor
}

// monitorOf is a monitor of the component and the variable, without its settings.
func monitorOf(stationKey string, component types.ComponentType, variable types.VariableType) *store.VariableMonitoringConfig {
	monitor := &store.VariableMonitoringConfig{
		ChargeStationId:   stationKey,
		ComponentName:     component.Name,
		ComponentInstance: component.Instance,
		VariableName:      variable.Name,
		VariableInstance:  variable.Instance,
	}
	if component.Evse != nil {
		evseId := component.Evse.Id
		monitor.EvseId = &evseId
		monitor.ConnectorId = component.Evse.ConnectorId
	}
	return monitor
}
