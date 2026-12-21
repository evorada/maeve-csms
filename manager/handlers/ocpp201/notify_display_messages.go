// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// NotifyDisplayMessagesHandler takes a part of the answer of a charge station to a
// GetDisplayMessages: its messages are stored, each marked with the request id
// (UpsertStationReportedDisplayMessages), and the last part (tbc false or left out) of the
// answer to a GetDisplayMessages without a filter reconciles the stored messages with the
// report (ReplaceStationReportedDisplayMessages). A part for no GetDisplayMessages that the
// manager knows is stored, never as the last part of an unfiltered report. The
// CommandTracker records the part on the command with its requestId; the last part
// completes it.
type NotifyDisplayMessagesHandler struct {
	Store store.DisplayMessageStore
	// Commands finds the GetDisplayMessages of a report. Nil: no part ends a report.
	Commands store.CommandStore
	// CommandTracker records the parts on their commands. Nil: no command is told.
	CommandTracker CommandTracker
}

func (h NotifyDisplayMessagesHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	req := request.(*types.NotifyDisplayMessagesRequestJson)
	span := trace.SpanFromContext(ctx)

	span.SetAttributes(
		attribute.Int("notify_display_messages.request_id", req.RequestId),
		attribute.Int("notify_display_messages.message_count", len(req.MessageInfo)),
	)

	if req.Tbc != nil {
		span.SetAttributes(attribute.Bool("notify_display_messages.tbc", *req.Tbc))
	}

	if h.Store != nil {
		if err := h.store(ctx, chargeStationId, req); err != nil {
			return nil, err
		}
	}
	trackReport(ctx, h.CommandTracker, chargeStationId, "NotifyDisplayMessages", req)

	return &types.NotifyDisplayMessagesResponseJson{}, nil
}

func (h NotifyDisplayMessagesHandler) store(ctx context.Context, stationKey string, req *types.NotifyDisplayMessagesRequestJson) error {
	messages := make([]*store.DisplayMessage, 0, len(req.MessageInfo))
	for _, info := range req.MessageInfo {
		messages = append(messages, displayMessageOf(stationKey, info))
	}
	var err error
	if h.endsUnfilteredReport(ctx, stationKey, req) {
		err = h.Store.ReplaceStationReportedDisplayMessages(ctx, stationKey, messages, req.RequestId)
	} else {
		err = h.Store.UpsertStationReportedDisplayMessages(ctx, stationKey, req.RequestId, messages)
	}
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		slog.Warn("the storage engine does not keep the display messages that a charge station reports", "chargeStationId", stationKey)
	case err != nil:
		return fmt.Errorf("storing the display messages of report %d: %w", req.RequestId, err)
	}
	return nil
}

// endsUnfilteredReport reports whether the part is the last of the answer to a
// GetDisplayMessages of the charge station without a filter. When the command cannot be
// found, or its payload cannot be read, the part is not: a report removes nothing that it
// might have left out.
func (h NotifyDisplayMessagesHandler) endsUnfilteredReport(ctx context.Context, stationKey string, req *types.NotifyDisplayMessagesRequestJson) bool {
	if (req.Tbc != nil && *req.Tbc) || h.Commands == nil {
		return false
	}
	cmd, err := h.Commands.FindCommandByRequestId(ctx, stationKey, "GetDisplayMessages", req.RequestId)
	if err != nil && !errors.Is(err, store.ErrNotImplemented) {
		slog.Warn("finding the GetDisplayMessages of a report, its messages are stored as a part", "chargeStationId", stationKey,
			"requestId", req.RequestId, "err", err)
	}
	if err != nil || cmd == nil {
		return false
	}
	var asked types.GetDisplayMessagesRequestJson
	if err := json.Unmarshal(cmd.Payload, &asked); err != nil {
		return false
	}
	return !displayMessagesFiltered(&asked)
}
