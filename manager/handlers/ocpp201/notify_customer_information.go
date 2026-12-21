// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
)

// NotifyCustomerInformationHandler takes a part of what a station keeps on a customer,
// which it reports after a CustomerInformation: the CommandTracker appends it to the
// CustomerInformation command with its requestId. A part for no command is dropped. The
// data, personal data, is never logged or traced, and nowhere else stored.
type NotifyCustomerInformationHandler struct {
	// CommandTracker records the parts on their commands. Nil: every part is dropped.
	CommandTracker CommandTracker
}

func (h NotifyCustomerInformationHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (ocpp.Response, error) {
	req := request.(*ocpp201.NotifyCustomerInformationRequestJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("notify_customer_information.request_id", req.RequestId),
		attribute.Int("notify_customer_information.seq_no", req.SeqNo),
		attribute.Bool("notify_customer_information.tbc", req.Tbc),
		attribute.String("notify_customer_information.generated_at", req.GeneratedAt),
		attribute.Int("notify_customer_information.data_length", len(req.Data)),
	)

	if h.CommandTracker == nil {
		slog.Warn("a report on a customer is dropped: the commands are not followed", "chargeStationId", chargeStationId,
			"requestId", req.RequestId, "seqNo", req.SeqNo)
	}
	trackReport(ctx, h.CommandTracker, chargeStationId, "NotifyCustomerInformation", req)
	return &ocpp201.NotifyCustomerInformationResponseJson{}, nil
}
