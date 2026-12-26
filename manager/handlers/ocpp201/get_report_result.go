// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/utils/clock"
)

// GetReportResultHandler records the answer of a charge station to a GetReport on its
// report request, as GetBaseReportResultHandler does.
type GetReportResultHandler struct {
	// Store keeps the report requests; nil records nothing.
	Store store.DeviceModelStore
	Orgs  tenancy.StationOrgResolver
	Clock clock.PassiveClock
}

func (h GetReportResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.GetReportRequestJson)
	resp := response.(*types.GetReportResponseJson)

	span := trace.SpanFromContext(ctx)

	span.SetAttributes(
		attribute.Int("get_report.request_id", req.RequestId),
		attribute.String("get_report.status", string(resp.Status)))

	return reportAnswered(ctx, h.Store, h.Orgs, h.Clock, chargeStationId, req.RequestId, store.DeviceModelReportCustom, nil,
		string(resp.Status))
}
