// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// CustomerInformationResultHandler handles the answer of a station to a
// CustomerInformation. The answer is kept on the command; when the station accepted a
// report, its parts follow in NotifyCustomerInformation messages. Nothing that names the
// customer is traced.
type CustomerInformationResultHandler struct{}

func (CustomerInformationResultHandler) HandleCallResult(ctx context.Context, _ string, request ocpp.Request, response ocpp.Response, _ any) error {
	req := request.(*types.CustomerInformationRequestJson)
	resp := response.(*types.CustomerInformationResponseJson)
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int("customer_information.request_id", req.RequestId),
		attribute.Bool("customer_information.report", req.Report),
		attribute.Bool("customer_information.clear", req.Clear),
		attribute.String("customer_information.status", string(resp.Status)),
	)
	return nil
}
