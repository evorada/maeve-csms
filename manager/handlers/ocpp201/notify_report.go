// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// NotifyReportStore keeps the device model of the charge stations and the summaries of
// their reports.
type NotifyReportStore interface {
	store.DeviceModelStore
	store.DeviceReportStore
}

// NotifyReportHandler takes a part of a report of the device model of a charge station:
// it stores the attributes of its variables in the device model, records the part on the
// report request (Receiving, then Complete after the last part) and adds a summary of the
// part to the device reports. After the last part of a FullInventory of which no part was
// lost, the variables that the report did not have are removed. The CommandTracker records
// the summary on the GetBaseReport or GetReport command with its requestId.
type NotifyReportHandler struct {
	Store NotifyReportStore
	// Orgs gives the org of the charge station, which its device model is stored for.
	Orgs  tenancy.StationOrgResolver
	Clock clock.PassiveClock
	// CommandTracker records the parts on their commands. Nil: no command is told.
	CommandTracker CommandTracker
	// TariffSync, when set, configures the TariffCostCtrlr of the station after the last
	// part of a base report.
	TariffSync TariffSync
}

// reportPartSummary is what a part of a report adds to its command and to the device
// reports: the attributes themselves are in the device model.
type reportPartSummary struct {
	RequestId   int    `json:"requestId"`
	SeqNo       int    `json:"seqNo"`
	Tbc         bool   `json:"tbc"`
	GeneratedAt string `json:"generatedAt"`
	Items       int    `json:"items"`
}

func (h NotifyReportHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (response ocpp.Response, err error) {
	req := request.(*ocpp201.NotifyReportRequestJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.String("notify_report.generated_at", req.GeneratedAt),
		attribute.Int("notify_report.request_id", req.RequestId),
		attribute.Int("notify_report.seq_no", req.SeqNo),
		attribute.Bool("notify_report.tbc", req.Tbc),
		attribute.Int("notify_report.items", len(req.ReportData)))

	summary := reportPartSummary{RequestId: req.RequestId, SeqNo: req.SeqNo, Tbc: req.Tbc, GeneratedAt: req.GeneratedAt,
		Items: len(req.ReportData)}
	if h.Store != nil {
		if err := h.store(ctx, chargeStationId, req, summary); err != nil {
			return nil, err
		}
	}
	trackCommand(ctx, h.CommandTracker, chargeStationId, "NotifyReport", func(t CommandTracker) {
		payload, err := json.Marshal(summary)
		if err != nil {
			slog.Error("summing up a part of a report", "chargeStationId", chargeStationId, "err", err)
			return
		}
		t.OnReportNotification(ctx, chargeStationId, "NotifyReport", payload)
	})
	return &ocpp201.NotifyReportResponseJson{}, nil
}

func (h NotifyReportHandler) store(ctx context.Context, stationKey string, req *ocpp201.NotifyReportRequestJson, summary reportPartSummary) error {
	var rows []*store.DeviceModelVariable
	for _, d := range req.ReportData {
		rows = append(rows, devicemodel.FromReportData(d, req.RequestId)...)
	}
	orgId, err := deviceModelOrg(ctx, h.Orgs, stationKey)
	if err != nil {
		return deviceModelFailed(ctx, stationKey, "finding the org of a report", err)
	}
	if len(rows) > 0 {
		if err := h.Store.UpsertDeviceModelVariables(ctx, orgId, stationKey, rows); err != nil {
			if err = deviceModelFailed(ctx, stationKey, "storing a part of a report", err); err != nil {
				return fmt.Errorf("storing a part of report %d: %w", req.RequestId, err)
			}
			return nil
		}
	}

	now := h.Clock.Now()
	reportRequest, err := devicemodel.LoadReportRequest(ctx, h.Store, orgId, stationKey, req.RequestId, store.DeviceModelReportBase, now)
	if err != nil {
		return deviceModelFailed(ctx, stationKey, "reading the request of a report", err)
	}
	reportRequest.Frames++
	seqNo := req.SeqNo
	reportRequest.LastSeqNo = &seqNo
	if generatedAt, err := time.Parse(time.RFC3339, req.GeneratedAt); err == nil {
		reportRequest.GeneratedAt = &generatedAt
	}
	complete := !req.Tbc
	switch {
	case complete:
		reportRequest.Status, reportRequest.CompletedAt = store.DeviceModelReportComplete, &now
	case store.DeviceModelReportOpen(reportRequest.Status):
		reportRequest.Status = store.DeviceModelReportReceiving
	}
	if err := h.Store.PutDeviceModelReportRequest(ctx, reportRequest); err != nil {
		return deviceModelFailed(ctx, stationKey, "storing the request of a report", err)
	}

	// a lost part would remove the variables that it had
	whole := reportRequest.Frames == req.SeqNo+1
	if complete && whole && reportRequest.ReportBase != nil && *reportRequest.ReportBase == store.DeviceModelFullInventory {
		removed, err := h.Store.DeleteDeviceModelVariablesNotInReport(ctx, stationKey, req.RequestId)
		if err != nil {
			return deviceModelFailed(ctx, stationKey, "removing the variables that a full inventory did not have", err)
		}
		trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("notify_report.removed", removed))
	}

	reportType := reportRequest.ReportBase
	if reportType == nil && reportRequest.Kind == store.DeviceModelReportCustom {
		custom := "Custom"
		reportType = &custom
	}
	data, err := json.Marshal(summary)
	if err != nil {
		return fmt.Errorf("summing up a part of report %d: %w", req.RequestId, err)
	}
	reportData := string(data)
	generatedAt := now
	if reportRequest.GeneratedAt != nil {
		generatedAt = *reportRequest.GeneratedAt
	}
	if err := h.Store.AddDeviceReport(ctx, stationKey, &store.DeviceReport{
		ChargeStationId: stationKey, RequestId: req.RequestId, GeneratedAt: generatedAt, ReportType: reportType,
		ReportData: &reportData, CreatedAt: now,
	}); err != nil {
		// the device model is stored: the summary is only for the list of reports
		slog.Warn("adding the summary of a part of a report", "chargeStationId", stationKey, "requestId", req.RequestId, "err", err)
	}
	if complete && reportRequest.Kind == store.DeviceModelReportBase && h.TariffSync != nil {
		h.TariffSync.SyncStationInBackground(ctx, stationKey)
	}
	return nil
}
