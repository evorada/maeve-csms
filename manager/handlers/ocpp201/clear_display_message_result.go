// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ClearDisplayMessageResultHandler handles responses to ClearDisplayMessage requests.
// Both answers (Accepted, Unknown) say that the charge station has no message with the
// id: the stored message is removed, unless it waits for the answer to the
// SetDisplayMessage of another command. A CallError puts a message that the command was
// clearing back to accepted.
type ClearDisplayMessageResultHandler struct {
	Store store.DisplayMessageStore
}

func (h ClearDisplayMessageResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.ClearDisplayMessageRequestJson)
	resp := response.(*types.ClearDisplayMessageResponseJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("clear_display_message.id", req.Id),
		attribute.String("clear_display_message.status", string(resp.Status)),
	)

	if h.Store == nil {
		return nil
	}
	row, err := h.Store.GetDisplayMessage(ctx, chargeStationId, req.Id)
	if err != nil {
		return fmt.Errorf("looking up display message %d: %w", req.Id, err)
	}
	if row == nil || (row.SyncStatus == store.DisplayMessagePending && !ofCommand(row, callCommandId(ctx))) {
		return nil
	}
	if err := h.Store.DeleteDisplayMessage(ctx, chargeStationId, req.Id); err != nil {
		return fmt.Errorf("removing display message %d: %w", req.Id, err)
	}
	return nil
}

func (h ClearDisplayMessageResultHandler) HandleCallError(ctx context.Context, chargeStationId string, request ocpp.Request, callError *handlers.CallError, state any) error {
	req, ok := request.(*types.ClearDisplayMessageRequestJson)
	if !ok || req == nil || h.Store == nil {
		return nil
	}
	row, err := h.Store.GetDisplayMessage(ctx, chargeStationId, req.Id)
	if err != nil {
		return fmt.Errorf("looking up display message %d: %w", req.Id, err)
	}
	commandId := callError.MessageId
	if row == nil || row.SyncStatus != store.DisplayMessageClearing || !ofCommand(row, &commandId) {
		return nil
	}
	row.SyncStatus = store.DisplayMessageAccepted
	if row.Source == store.DisplayMessageSourceStation {
		row.SyncStatus = store.DisplayMessageReported
	}
	if err := h.Store.SetDisplayMessage(ctx, row); err != nil {
		return fmt.Errorf("restoring display message %d: %w", req.Id, err)
	}
	return nil
}
