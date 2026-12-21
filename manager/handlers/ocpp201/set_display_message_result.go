// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// SetDisplayMessageResultHandler handles responses to SetDisplayMessage requests. The
// message that the API stored as pending for the command (the id of the call is the id
// of the command) becomes accepted, or rejected with the answer of the charge station. A
// message accepted for a command that stored none (the command API) is stored as
// accepted, unless another message with its id waits for the answer to its own command;
// a refusal of such a message is not stored.
type SetDisplayMessageResultHandler struct {
	Store store.DisplayMessageStore
}

func (h SetDisplayMessageResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.SetDisplayMessageRequestJson)
	resp := response.(*types.SetDisplayMessageResponseJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("set_display_message.message_id", req.Message.Id),
		attribute.String("set_display_message.priority", string(req.Message.Priority)),
		attribute.String("set_display_message.status", string(resp.Status)),
	)

	if req.Message.Display != nil {
		span.SetAttributes(attribute.String("set_display_message.component", req.Message.Display.Name))
	}

	if h.Store == nil {
		return nil
	}
	commandId := callCommandId(ctx)
	row, err := h.Store.GetDisplayMessage(ctx, chargeStationId, req.Message.Id)
	if err != nil {
		return fmt.Errorf("looking up display message %d: %w", req.Message.Id, err)
	}
	accepted := resp.Status == types.DisplayMessageStatusEnumTypeAccepted
	switch {
	case ofCommand(row, commandId):
		row.SyncStatus, row.SyncError = store.DisplayMessageAccepted, nil
		if accepted {
			row.MissingOnStation = false
		} else {
			status := string(resp.Status)
			row.SyncStatus, row.SyncError = store.DisplayMessageRejected, &status
		}
	case !accepted:
		return nil
	case row != nil && (row.SyncStatus == store.DisplayMessagePending || row.SyncStatus == store.DisplayMessageClearing):
		slog.Warn("a display message waits for the answer to its own command, the accepted message of another command is not stored",
			"chargeStationId", chargeStationId, "messageId", req.Message.Id)
		return nil
	default:
		row = displayMessageOf(chargeStationId, req.Message)
		row.SyncStatus, row.Source, row.CommandId = store.DisplayMessageAccepted, store.DisplayMessageSourceCsms, commandId
	}
	if err := h.Store.SetDisplayMessage(ctx, row); err != nil {
		return fmt.Errorf("storing the answer %s for display message %d: %w", resp.Status, req.Message.Id, err)
	}
	return nil
}

// callCommandId returns the id of the command whose result is handled: the id of the
// call, when it is a command id (a UUID).
func callCommandId(ctx context.Context) *string {
	id := handlers.MessageId(ctx)
	if _, err := uuid.Parse(id); err != nil {
		return nil
	}
	return &id
}

// ofCommand reports whether the stored message (nil: none) is the one of the command.
func ofCommand(row *store.DisplayMessage, commandId *string) bool {
	return row != nil && commandId != nil && row.CommandId != nil && *row.CommandId == *commandId
}

// displayMessageOf is the display message of OCPP as the store keeps it. A start or an
// end that is not an RFC 3339 time is left out.
func displayMessageOf(stationKey string, info types.MessageInfoType) *store.DisplayMessage {
	m := &store.DisplayMessage{
		ChargeStationId: stationKey,
		Id:              info.Id,
		Priority:        store.MessagePriority(info.Priority),
		StartDateTime:   optionalTime(info.StartDateTime),
		EndDateTime:     optionalTime(info.EndDateTime),
		TransactionId:   info.TransactionId,
		Message: store.MessageContent{
			Content:  info.Message.Content,
			Language: info.Message.Language,
			Format:   store.MessageFormat(info.Message.Format),
		},
	}
	if info.State != nil {
		state := store.MessageState(*info.State)
		m.State = &state
	}
	if info.Display != nil {
		// a ComponentType always marshals
		m.Display, _ = json.Marshal(info.Display)
	}
	return m
}

// optionalTime is the time of an optional RFC 3339 time, nil when there is none or it
// does not parse.
func optionalTime(value *string) *time.Time {
	if value == nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339, *value)
	if err != nil {
		return nil
	}
	return &t
}
