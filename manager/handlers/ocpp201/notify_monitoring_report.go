// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

// MonitoringReportType is the report type of the summaries of the parts of a
// NotifyMonitoringReport in the device reports.
const MonitoringReportType = "MonitoringReport"

// NotifyMonitoringReportHandler takes a part of a report of the monitors of a charge
// station: it stores the monitors by their monitor id (source report, Accepted) and adds
// a summary of the part to the device reports. The CommandTracker records the summary on
// the GetMonitoringReport command with its requestId; the last part completes it. A
// report that no command asked for still updates the monitors.
type NotifyMonitoringReportHandler struct {
	Monitoring store.VariableMonitoringStore
	Reports    store.DeviceReportStore
	Clock      clock.PassiveClock
	// CommandTracker records the parts on their commands. Nil: no command is told.
	CommandTracker CommandTracker
}

// monitoringReportSummary is what a part of a monitoring report adds to its command and
// to the device reports: the monitors themselves are in the monitors of the charge
// station.
type monitoringReportSummary struct {
	RequestId   int    `json:"requestId"`
	SeqNo       int    `json:"seqNo"`
	Tbc         bool   `json:"tbc"`
	GeneratedAt string `json:"generatedAt"`
	Monitors    int    `json:"monitors"`
}

func (h NotifyMonitoringReportHandler) HandleCall(ctx context.Context, chargeStationId string, request ocpp.Request) (response ocpp.Response, err error) {
	req := request.(*ocpp201.NotifyMonitoringReportRequestJson)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Int("notify_monitoring_report.request_id", req.RequestId),
		attribute.Int("notify_monitoring_report.seq_no", req.SeqNo),
		attribute.Bool("notify_monitoring_report.tbc", req.Tbc),
		attribute.String("notify_monitoring_report.generated_at", req.GeneratedAt),
		attribute.Int("notify_monitoring_report.monitor_count", len(req.Monitor)),
	)

	var monitors []*store.VariableMonitoringConfig
	for _, data := range req.Monitor {
		for _, vm := range data.VariableMonitoring {
			monitor := monitorOf(chargeStationId, data.Component, data.Variable)
			monitorId := vm.Id
			monitor.MonitorId = &monitorId
			monitor.MonitorType = store.MonitoringType(vm.Type)
			monitor.Value = vm.Value
			monitor.Severity = vm.Severity
			monitor.Transaction = vm.Transaction
			monitor.Status = store.VariableMonitoringAccepted
			monitor.Source = store.VariableMonitoringSourceReport
			monitors = append(monitors, monitor)
		}
	}
	summary := monitoringReportSummary{RequestId: req.RequestId, SeqNo: req.SeqNo, Tbc: req.Tbc, GeneratedAt: req.GeneratedAt,
		Monitors: len(monitors)}

	if h.Monitoring != nil && len(monitors) > 0 {
		err := h.Monitoring.UpsertReportedVariableMonitoring(ctx, chargeStationId, monitors)
		switch {
		case errors.Is(err, store.ErrNotImplemented):
			slog.Warn("the storage engine keeps no monitors of a charge station", "chargeStationId", chargeStationId)
		case err != nil:
			return nil, fmt.Errorf("storing the monitors of part %d of monitoring report %d: %w", req.SeqNo, req.RequestId, err)
		}
	}
	data, err := json.Marshal(summary)
	if err != nil {
		return nil, fmt.Errorf("summing up part %d of monitoring report %d: %w", req.SeqNo, req.RequestId, err)
	}
	if h.Reports != nil {
		h.addReport(ctx, chargeStationId, req, string(data))
	}
	trackCommand(ctx, h.CommandTracker, chargeStationId, "NotifyMonitoringReport", func(t CommandTracker) {
		t.OnReportNotification(ctx, chargeStationId, "NotifyMonitoringReport", data)
	})

	return &ocpp201.NotifyMonitoringReportResponseJson{}, nil
}

// addReport adds the summary of a part to the device reports. The monitors are stored: a
// summary that cannot be added is only logged.
func (h NotifyMonitoringReportHandler) addReport(ctx context.Context, stationKey string, req *ocpp201.NotifyMonitoringReportRequestJson,
	summary string) {
	now := h.Clock.Now()
	generatedAt, err := time.Parse(time.RFC3339, req.GeneratedAt)
	if err != nil {
		generatedAt = now
	}
	reportType := MonitoringReportType
	if err := h.Reports.AddDeviceReport(ctx, stationKey, &store.DeviceReport{
		ChargeStationId: stationKey, RequestId: req.RequestId, GeneratedAt: generatedAt, ReportType: &reportType,
		ReportData: &summary, CreatedAt: now,
	}); err != nil {
		slog.Warn("adding the summary of a part of a monitoring report", "chargeStationId", stationKey, "requestId", req.RequestId,
			"err", err)
	}
}
