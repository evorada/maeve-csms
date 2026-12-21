// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"errors"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// ClearVariableMonitoringResultHandler handles the call result of ClearVariableMonitoring (CSMS -> CS).
// A monitor that the charge station removed, or does not have (NotFound), is removed from
// the store; one that it refused to remove is Accepted again.
type ClearVariableMonitoringResultHandler struct {
	Store store.VariableMonitoringStore
}

func (h ClearVariableMonitoringResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.ClearVariableMonitoringRequestJson)
	resp := response.(*types.ClearVariableMonitoringResponseJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("clear_variable_monitoring.request_ids", len(req.Id)),
		attribute.Int("clear_variable_monitoring.result_items", len(resp.ClearMonitoringResult)),
	)

	if len(resp.ClearMonitoringResult) > 0 {
		span.SetAttributes(
			attribute.String("clear_variable_monitoring.first_result.status", string(resp.ClearMonitoringResult[0].Status)),
			attribute.Int("clear_variable_monitoring.first_result.id", resp.ClearMonitoringResult[0].Id),
		)
	}

	if h.Store == nil {
		return nil
	}
	for _, result := range resp.ClearMonitoringResult {
		err := h.clear(ctx, chargeStationId, result)
		switch {
		case errors.Is(err, store.ErrNotImplemented):
			slog.Warn("the storage engine keeps no monitors of a charge station", "chargeStationId", chargeStationId)
			return nil
		case err != nil:
			return err
		}
	}
	return nil
}

func (h ClearVariableMonitoringResultHandler) clear(ctx context.Context, stationKey string, result types.ClearMonitoringResultType) error {
	monitor, err := h.Store.GetVariableMonitoringByMonitorId(ctx, stationKey, result.Id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("looking up monitor %d: %w", result.Id, err)
	}
	switch result.Status {
	case types.ClearMonitoringStatusEnumTypeAccepted, types.ClearMonitoringStatusEnumTypeNotFound:
		if err := h.Store.DeleteVariableMonitoring(ctx, stationKey, monitor.Id); err != nil {
			return fmt.Errorf("removing monitor %d: %w", result.Id, err)
		}
	case types.ClearMonitoringStatusEnumTypeRejected:
		if monitor.Status != store.VariableMonitoringClearing {
			return nil
		}
		monitor.Status = store.VariableMonitoringAccepted
		if err := h.Store.SetVariableMonitoring(ctx, stationKey, monitor); err != nil {
			return fmt.Errorf("keeping monitor %d: %w", result.Id, err)
		}
	}
	return nil
}
