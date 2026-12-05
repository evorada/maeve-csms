// SPDX-License-Identifier: Apache-2.0

package ocpp16

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// StatusNotificationHandler gives the status that a charge station reports for a connector
// to the Recorder, which stores it and, when the status, the error code or the vendor
// error code changed, writes its entry in the status history and emits
// connector.status_changed, in one transaction. Once it is stored, the status is given to
// the CommandTracker (when there is one), which marks the changes of availability that it
// fulfils; nothing the tracker does changes the answer.
type StatusNotificationHandler struct {
	Recorder       *status.Recorder
	CommandTracker CommandTracker // nil: commands are not followed
}

func (h StatusNotificationHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	span := trace.SpanFromContext(ctx)

	req := request.(*types.StatusNotificationJson)

	span.SetAttributes(
		attribute.Int("status.connector_id", req.ConnectorId),
		attribute.String("status.connector_status", string(req.Status)))

	// Parse timestamp if provided
	var timestamp *time.Time
	if req.Timestamp != nil {
		if t, err := time.Parse(time.RFC3339, *req.Timestamp); err == nil {
			timestamp = &t
		}
	}

	// OCPP 1.6 has no EVSEs
	_, err := h.Recorder.RecordConnectorStatus(ctx, chargeStationId, status.ConnectorStatusUpdate{
		ConnectorId:      req.ConnectorId,
		Status:           mapStatusNotificationStatus(req.Status),
		ErrorCode:        mapStatusNotificationErrorCode(req.ErrorCode),
		Info:             req.Info,
		VendorId:         req.VendorId,
		VendorErrorCode:  req.VendorErrorCode,
		StationTimestamp: timestamp,
	})
	if err != nil {
		return nil, err
	}

	trackCommand(ctx, h.CommandTracker, chargeStationId, "StatusNotification", func(tracker CommandTracker) {
		tracker.OnConnectorStatus(ctx, chargeStationId, req.ConnectorId, string(req.Status))
	})

	return &types.StatusNotificationResponseJson{}, nil
}

func mapStatusNotificationStatus(status types.StatusNotificationJsonStatus) store.ConnectorStatusType {
	switch status {
	case types.StatusNotificationJsonStatusAvailable:
		return store.ConnectorStatusAvailable
	case types.StatusNotificationJsonStatusCharging:
		return store.ConnectorStatusCharging
	case types.StatusNotificationJsonStatusFaulted:
		return store.ConnectorStatusFaulted
	case types.StatusNotificationJsonStatusFinishing:
		return store.ConnectorStatusFinishing
	case types.StatusNotificationJsonStatusPreparing:
		return store.ConnectorStatusPreparing
	case types.StatusNotificationJsonStatusReserved:
		return store.ConnectorStatusReserved
	case types.StatusNotificationJsonStatusSuspendedEV:
		return store.ConnectorStatusSuspendedEV
	case types.StatusNotificationJsonStatusSuspendedEVSE:
		return store.ConnectorStatusSuspendedEVSE
	case types.StatusNotificationJsonStatusUnavailable:
		return store.ConnectorStatusUnavailable
	default:
		return store.ConnectorStatusUnavailable
	}
}

func mapStatusNotificationErrorCode(errorCode types.StatusNotificationJsonErrorCode) store.ConnectorErrorCode {
	return store.ConnectorErrorCode(string(errorCode))
}
