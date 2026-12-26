// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// StatusNotificationHandler gives the status that a charge station reports for a connector
// of an EVSE to the Recorder, which stores it with the EVSE and, when the status changed,
// writes its entry in the status history and emits connector.status_changed, in one
// transaction. A status that cannot be stored is answered with an error.
type StatusNotificationHandler struct {
	Recorder *status.Recorder
}

func (h StatusNotificationHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	span := trace.SpanFromContext(ctx)

	req := request.(*types.StatusNotificationRequestJson)

	span.SetAttributes(
		attribute.Int("status.evse_id", req.EvseId),
		attribute.Int("status.connector_id", req.ConnectorId),
		attribute.String("status.connector_status", string(req.ConnectorStatus)))

	var timestamp *time.Time
	if t, err := time.Parse(time.RFC3339, req.Timestamp); err == nil {
		timestamp = &t
	}

	_, err := h.Recorder.RecordConnectorStatus(ctx, chargeStationId, status.ConnectorStatusUpdate{
		EvseId:           req.EvseId,
		ConnectorId:      req.ConnectorId,
		Status:           mapConnectorStatus(chargeStationId, req.ConnectorStatus),
		ErrorCode:        store.ConnectorErrorCodeNoError,
		StationTimestamp: timestamp,
	})
	if err != nil {
		return nil, err
	}

	return &types.StatusNotificationResponseJson{}, nil
}

// mapConnectorStatus returns the stored status of an OCPP 2.0.1 connector status. A status
// that OCPP 2.0.1 does not have (the schema lets none through) is stored as Unavailable.
func mapConnectorStatus(chargeStationId string, connectorStatus types.ConnectorStatusEnumType) store.ConnectorStatusType {
	switch connectorStatus {
	case types.ConnectorStatusEnumTypeAvailable:
		return store.ConnectorStatusAvailable
	case types.ConnectorStatusEnumTypeOccupied:
		return store.ConnectorStatusOccupied
	case types.ConnectorStatusEnumTypeReserved:
		return store.ConnectorStatusReserved
	case types.ConnectorStatusEnumTypeUnavailable:
		return store.ConnectorStatusUnavailable
	case types.ConnectorStatusEnumTypeFaulted:
		return store.ConnectorStatusFaulted
	default:
		slog.Warn("unknown connector status, stored as Unavailable", slog.String("chargeStationId", chargeStationId),
			slog.String("status", string(connectorStatus)))
		return store.ConnectorStatusUnavailable
	}
}
