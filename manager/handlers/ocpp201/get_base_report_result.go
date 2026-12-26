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

// GetBaseReportResultHandler records the answer of a charge station to a GetBaseReport on
// its report request: Accepted waits for the parts of the report, Rejected, NotSupported
// and EmptyResultSet end the request.
type GetBaseReportResultHandler struct {
	// Store keeps the report requests; nil records nothing.
	Store store.DeviceModelStore
	Orgs  tenancy.StationOrgResolver
	Clock clock.PassiveClock
}

func (h GetBaseReportResultHandler) HandleCallResult(ctx context.Context, chargeStationId string, request ocpp.Request, response ocpp.Response, state any) error {
	req := request.(*types.GetBaseReportRequestJson)
	resp := response.(*types.GetBaseReportResponseJson)

	span := trace.SpanFromContext(ctx)

	span.SetAttributes(
		attribute.Int("get_base_report.request_id", req.RequestId),
		attribute.String("get_base_report.report_base", string(req.ReportBase)),
		attribute.String("get_base_report.status", string(resp.Status)))

	reportBase := string(req.ReportBase)
	return reportAnswered(ctx, h.Store, h.Orgs, h.Clock, chargeStationId, req.RequestId, store.DeviceModelReportBase, &reportBase,
		string(resp.Status))
}
