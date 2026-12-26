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

// GetDisplayMessagesResultHandler handles responses to GetDisplayMessages requests. An
// Accepted request is answered by NotifyDisplayMessages. Unknown to a request without a
// filter says that the charge station has no message: the stored messages are reconciled
// with an empty report (ReplaceStationReportedDisplayMessages).
type GetDisplayMessagesResultHandler struct {
	Store store.DisplayMessageStore
}

func (h GetDisplayMessagesResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.GetDisplayMessagesRequestJson)
	resp := response.(*types.GetDisplayMessagesResponseJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("get_display_messages.request_id", req.RequestId),
		attribute.String("get_display_messages.status", string(resp.Status)),
	)

	if req.Priority != nil {
		span.SetAttributes(attribute.String("get_display_messages.priority", string(*req.Priority)))
	}
	if req.State != nil {
		span.SetAttributes(attribute.String("get_display_messages.state", string(*req.State)))
	}
	if len(req.Id) > 0 {
		span.SetAttributes(attribute.Int("get_display_messages.id_count", len(req.Id)))
	}

	if h.Store == nil || resp.Status != types.GetDisplayMessagesStatusEnumTypeUnknown || displayMessagesFiltered(req) {
		return nil
	}
	err := h.Store.ReplaceStationReportedDisplayMessages(ctx, chargeStationId, nil, req.RequestId)
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		slog.Warn("the storage engine does not reconcile the display messages of a charge station", "chargeStationId", chargeStationId)
	case err != nil:
		return fmt.Errorf("reconciling the display messages with the empty report %d: %w", req.RequestId, err)
	}
	return nil
}

// displayMessagesFiltered reports whether a GetDisplayMessages asks for only some of the
// messages of the charge station.
func displayMessagesFiltered(req *types.GetDisplayMessagesRequestJson) bool {
	return len(req.Id) > 0 || req.Priority != nil || req.State != nil
}
