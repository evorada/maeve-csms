// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/render"
	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"golang.org/x/exp/slog"
)

// errMonitorsNotKept answers an operation on the monitors of a charge station on a manager
// whose storage engine does not keep them.
var errMonitorsNotKept = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep the monitors of a charge station",
}

// errEventsNotFiltered answers a list of events with a filter on a manager whose storage
// engine cannot filter them.
var errEventsNotFiltered = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager cannot filter the events of a charge station",
}

// The default and the most monitors of a page.
const (
	defaultMonitorPage = 200
	maxMonitorPage     = 1000
)

// ListVariableMonitoring answers a page of the monitors that the manager knows of an OCPP
// 2.0.1 charge station. A charge station that booted as OCPP 1.6 has none (400).
func (s *Server) ListVariableMonitoring(w http.ResponseWriter, r *http.Request, csId string, params ListVariableMonitoringParams) {
	auth, err := s.store.LookupChargeStationAuth(r.Context(), csId)
	if err != nil {
		renderInternalError(w, r, "looking up a charge station", err)
		return
	}
	if auth == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}
	if s.refusedUnlessOcpp201(w, r, csId) {
		return
	}
	limit, offset := defaultMonitorPage, 0
	if params.Limit != nil {
		limit = min(max(*params.Limit, 1), maxMonitorPage)
	}
	if params.Offset != nil && *params.Offset > 0 {
		offset = *params.Offset
	}
	monitors, err := s.store.ListVariableMonitoring(r.Context(), csId, offset, limit)
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errMonitorsNotKept)
		return
	case err != nil:
		renderInternalError(w, r, "listing the monitors of a charge station", err)
		return
	}
	resp := MonitorsResponse{Monitors: make([]VariableMonitor, 0, len(monitors))}
	for _, m := range monitors {
		resp.Monitors = append(resp.Monitors, apiVariableMonitor(m))
	}
	render.Status(r, http.StatusOK)
	render.JSON(w, r, resp)
}

// apiVariableMonitor is the monitor as the API shows it.
func apiVariableMonitor(m *store.VariableMonitoringConfig) VariableMonitor {
	n := m.Normalized()
	out := VariableMonitor{
		MonitorId:   m.MonitorId,
		Component:   Component{Name: m.ComponentName, Instance: m.ComponentInstance},
		Variable:    Variable{Name: m.VariableName, Instance: m.VariableInstance},
		Type:        VariableMonitorType(m.MonitorType),
		Value:       m.Value,
		Severity:    m.Severity,
		Transaction: m.Transaction,
		Status:      n.Status,
		Source:      VariableMonitorSource(n.Source),
		UpdatedAt:   m.UpdatedAt,
	}
	if m.EvseId != nil {
		out.Component.Evse = &struct {
			ConnectorId *int `json:"connectorId,omitempty"`
			Id          *int `json:"id,omitempty"`
		}{ConnectorId: m.ConnectorId, Id: m.EvseId}
	}
	if m.CommandId != nil {
		if id, err := uuid.Parse(*m.CommandId); err == nil {
			out.CommandId = &id
		}
	}
	return out
}

// SetVariableMonitoring queues SetVariableMonitoring commands for an OCPP 2.0.1 charge
// station, as many monitors in each as the charge station takes
// (devicemodel.ItemsPerMessage). The monitors of a command are stored as pending, with
// the command, before it is queued: the result handler gives them the answer of the
// charge station. When a command cannot be queued its monitors are removed; those of the
// commands queued before it stay.
func (s *Server) SetVariableMonitoring(w http.ResponseWriter, r *http.Request, csId string) {
	var req SetVariableMonitoringRequest
	if !decodeBody(w, r, &req) {
		return
	}
	var items []ocpp201.SetMonitoringDataType
	for _, data := range req.MonitoringData {
		component, err := ocppMonitoringComponent(data.Component)
		if err != nil {
			_ = render.Render(w, r, ErrInvalidRequest(err))
			return
		}
		for _, mon := range data.VariableMonitoring {
			if mon.Severity < 0 || mon.Severity > 9 {
				_ = render.Render(w, r, ErrInvalidRequest(errors.New("severity must be between 0 and 9")))
				return
			}
			items = append(items, ocpp201.SetMonitoringDataType{
				Id:          mon.Id,
				Transaction: mon.Transaction,
				Value:       mon.Value,
				Type:        ocpp201.MonitorEnumType(mon.Type),
				Severity:    mon.Severity,
				Component:   component,
				Variable:    ocpp201.VariableType{Name: data.Variable.Name, Instance: data.Variable.Instance},
			})
		}
	}
	if len(items) == 0 {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("no monitors")))
		return
	}
	version, ok := s.deviceModelQueue(w, r, csId)
	if !ok {
		return
	}

	const action = "SetVariableMonitoring"
	per := devicemodel.ItemsPerMessage(r.Context(), s.store, csId, action)
	var payloads []*ocpp201.SetVariableMonitoringRequestJson
	for from := 0; from < len(items); from += per {
		payload := &ocpp201.SetVariableMonitoringRequestJson{SetMonitoringData: items[from:min(from+per, len(items))]}
		if err := s.checkCommandPayload(version, action, payload); err != nil {
			renderEnqueueError(w, r, err)
			return
		}
		payloads = append(payloads, payload)
	}

	resp := SetVariableMonitoringResponse{Commands: make([]MonitoringQueuedCommand, 0, len(payloads))}
	for _, payload := range payloads {
		cmd := s.newCommand(w, r, csId, tenancy.PermStationWrite, action, payload)
		if cmd == nil {
			return
		}
		cmd.Id = uuid.Must(uuid.NewV7()).String()
		pending, err := s.storePendingMonitors(r.Context(), csId, cmd.Id, payload.SetMonitoringData)
		switch {
		case errors.Is(err, store.ErrNotImplemented):
			_ = render.Render(w, r, errMonitorsNotKept)
			return
		case err != nil:
			renderInternalError(w, r, "storing the monitors of a command", err)
			return
		}
		queued, err := s.commands.Enqueue(r.Context(), cmd)
		if err != nil {
			s.removePendingMonitors(r.Context(), csId, pending)
			renderEnqueueError(w, r, err)
			return
		}
		id, ok := commandUUID(w, r, queued)
		if !ok {
			return
		}
		resp.Commands = append(resp.Commands, MonitoringQueuedCommand{Id: id, Monitors: len(payload.SetMonitoringData)})
	}
	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, resp)
}

// storePendingMonitors stores the monitors of a SetVariableMonitoring command as pending,
// in their order, and returns them. When one cannot be stored those stored before it are
// removed.
func (s *Server) storePendingMonitors(ctx context.Context, csId, commandId string, items []ocpp201.SetMonitoringDataType) ([]*store.VariableMonitoringConfig, error) {
	pending := make([]*store.VariableMonitoringConfig, 0, len(items))
	for _, item := range items {
		monitor := &store.VariableMonitoringConfig{
			ChargeStationId:   csId,
			ComponentName:     item.Component.Name,
			ComponentInstance: item.Component.Instance,
			VariableName:      item.Variable.Name,
			VariableInstance:  item.Variable.Instance,
			MonitorType:       store.MonitoringType(item.Type),
			Value:             item.Value,
			Severity:          item.Severity,
			Transaction:       item.Transaction != nil && *item.Transaction,
			Status:            store.VariableMonitoringPending,
			Source:            store.VariableMonitoringSourceCsms,
			CommandId:         &commandId,
		}
		if item.Component.Evse != nil {
			evseId := item.Component.Evse.Id
			monitor.EvseId = &evseId
			monitor.ConnectorId = item.Component.Evse.ConnectorId
		}
		if err := s.store.SetVariableMonitoring(ctx, csId, monitor); err != nil {
			s.removePendingMonitors(ctx, csId, pending)
			return nil, err
		}
		pending = append(pending, monitor)
	}
	return pending, nil
}

// removePendingMonitors removes the pending monitors of a command that was not queued. A
// monitor that cannot be removed stays pending: it is logged.
func (s *Server) removePendingMonitors(ctx context.Context, csId string, pending []*store.VariableMonitoringConfig) {
	ctx = context.WithoutCancel(ctx)
	for _, m := range pending {
		if err := s.store.DeleteVariableMonitoring(ctx, csId, m.Id); err != nil {
			slog.Error("removing a monitor whose command was not queued", "chargeStationId", csId, "id", m.Id, "err", err)
		}
	}
}

// ClearVariableMonitoring queues a ClearVariableMonitoring command for the monitor of an
// OCPP 2.0.1 charge station with the monitor id, which is Clearing until the charge
// station answers (or as it was when the command cannot be queued).
func (s *Server) ClearVariableMonitoring(w http.ResponseWriter, r *http.Request, csId string, monitorId int) {
	version, ok := s.deviceModelQueue(w, r, csId)
	if !ok {
		return
	}
	monitor, err := s.store.GetVariableMonitoringByMonitorId(r.Context(), csId, monitorId)
	switch {
	case errors.Is(err, store.ErrNotFound):
		_ = render.Render(w, r, ErrNotFound)
		return
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errMonitorsNotKept)
		return
	case err != nil:
		renderInternalError(w, r, "looking up a monitor", err)
		return
	}
	const action = "ClearVariableMonitoring"
	payload := &ocpp201.ClearVariableMonitoringRequestJson{Id: []int{monitorId}}
	if err := s.checkCommandPayload(version, action, payload); err != nil {
		renderEnqueueError(w, r, err)
		return
	}
	cmd := s.newCommand(w, r, csId, tenancy.PermStationWrite, action, payload)
	if cmd == nil {
		return
	}
	status := monitor.Status
	monitor.Status = store.VariableMonitoringClearing
	if err := s.store.SetVariableMonitoring(r.Context(), csId, monitor); err != nil {
		renderInternalError(w, r, "marking a monitor as clearing", err)
		return
	}
	queued, err := s.commands.Enqueue(r.Context(), cmd)
	if err != nil {
		monitor.Status = status
		if err := s.store.SetVariableMonitoring(context.WithoutCancel(r.Context()), csId, monitor); err != nil {
			slog.Error("restoring a monitor whose clearing was not queued", "chargeStationId", csId, "monitorId", monitorId, "err", err)
		}
		renderEnqueueError(w, r, err)
		return
	}
	renderMonitoringCommand(w, r, queued)
}

// SetMonitoringBase queues a SetMonitoringBase command for an OCPP 2.0.1 charge station.
func (s *Server) SetMonitoringBase(w http.ResponseWriter, r *http.Request, csId string) {
	var req SetMonitoringBaseRequest
	if !decodeBody(w, r, &req) {
		return
	}
	s.enqueueMonitoringCommand(w, r, csId, tenancy.PermStationWrite, "SetMonitoringBase",
		&ocpp201.SetMonitoringBaseRequestJson{MonitoringBase: ocpp201.MonitoringBaseEnumType(req.MonitoringBase)})
}

// SetMonitoringLevel queues a SetMonitoringLevel command for an OCPP 2.0.1 charge station.
func (s *Server) SetMonitoringLevel(w http.ResponseWriter, r *http.Request, csId string) {
	var req SetMonitoringLevelRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Severity < 0 || req.Severity > 9 {
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("severity must be between 0 and 9")))
		return
	}
	s.enqueueMonitoringCommand(w, r, csId, tenancy.PermStationWrite, "SetMonitoringLevel",
		&ocpp201.SetMonitoringLevelRequestJson{Severity: req.Severity})
}

// GetMonitoringReport queues a GetMonitoringReport command for an OCPP 2.0.1 charge
// station, with the request id of the caller or, without one, one that the manager gives
// it. The parts of the report land on the command (NotifyMonitoringReport).
func (s *Server) GetMonitoringReport(w http.ResponseWriter, r *http.Request, csId string) {
	var req GetMonitoringReportRequest
	if !decodeBody(w, r, &req) {
		return
	}
	payload := &ocpp201.GetMonitoringReportRequestJson{}
	if req.RequestId != nil {
		payload.RequestId = *req.RequestId
	}
	if req.MonitoringCriteria != nil {
		for _, c := range *req.MonitoringCriteria {
			payload.MonitoringCriteria = append(payload.MonitoringCriteria, ocpp201.MonitoringCriterionEnumType(c))
		}
	}
	if req.ComponentVariable != nil {
		for _, cv := range *req.ComponentVariable {
			component, err := ocppMonitoringComponent(cv.Component)
			if err != nil {
				_ = render.Render(w, r, ErrInvalidRequest(err))
				return
			}
			payload.ComponentVariable = append(payload.ComponentVariable, ocpp201.ComponentVariableType{
				Component: component,
				Variable:  &ocpp201.VariableType{Name: cv.Variable.Name, Instance: cv.Variable.Instance},
			})
		}
	}
	s.enqueueMonitoringCommand(w, r, csId, tenancy.PermConnectorCommand, "GetMonitoringReport", payload)
}

// enqueueMonitoringCommand queues a command on the monitoring of an OCPP 2.0.1 charge
// station and answers it (202).
func (s *Server) enqueueMonitoringCommand(w http.ResponseWriter, r *http.Request, csId, permission, action string, payload any) {
	if _, ok := s.deviceModelQueue(w, r, csId); !ok {
		return
	}
	if cmd := s.enqueueWithPermission(w, r, csId, permission, action, payload); cmd != nil {
		renderMonitoringCommand(w, r, cmd)
	}
}

// renderMonitoringCommand answers a command on the monitoring of a charge station (202):
// Location names it.
func renderMonitoringCommand(w http.ResponseWriter, r *http.Request, cmd *store.Command) {
	id, ok := commandUUID(w, r, cmd)
	if !ok {
		return
	}
	setCommandLocation(w, cmd)
	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, MonitoringCommandResponse{CommandId: id, RequestId: cmd.RequestId})
}

// ocppMonitoringComponent is the component of a monitoring request as OCPP 2.0.1 names
// it: an EVSE needs its id.
func ocppMonitoringComponent(c Component) (ocpp201.ComponentType, error) {
	out := ocpp201.ComponentType{Name: c.Name, Instance: c.Instance}
	if c.Evse != nil {
		if c.Evse.Id == nil {
			return out, fmt.Errorf("the evse of component %s has no id", c.Name)
		}
		out.Evse = &ocpp201.EVSEType{Id: *c.Evse.Id, ConnectorId: c.Evse.ConnectorId}
	}
	return out, nil
}

// GetChargeStationEvents answers a page of the events of the charge station that the
// filters take, the newest first.
func (s *Server) GetChargeStationEvents(w http.ResponseWriter, r *http.Request, csId string, params GetChargeStationEventsParams) {
	// Check if charge station exists
	auth, err := s.store.LookupChargeStationAuth(r.Context(), csId)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}
	if auth == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	filter := store.ChargeStationEventFilter{EventType: params.EventType, From: params.StartTime, To: params.EndTime,
		MaxSeverity: params.MinSeverity}
	if params.Trigger != nil {
		switch *params.Trigger {
		case Alerting, Delta, Periodic:
		default:
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("unknown trigger %q", *params.Trigger)))
			return
		}
		trigger := string(*params.Trigger)
		filter.Trigger = &trigger
	}
	if params.MinSeverity != nil && (*params.MinSeverity < 0 || *params.MinSeverity > 9) {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("minSeverity must be between 0 and 9")))
		return
	}

	limit := 50
	if params.Limit != nil && *params.Limit > 0 {
		limit = *params.Limit
		if limit > 200 {
			limit = 200
		}
	}
	offset := 0
	if params.Offset != nil && *params.Offset >= 0 {
		offset = *params.Offset
	}

	events, total, err := s.store.ListChargeStationEvents(r.Context(), csId, filter, offset, limit)
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errEventsNotFiltered)
		return
	case err != nil:
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	apiEvents := make([]ChargeStationEvent, len(events))
	for i, e := range events {
		apiEvents[i] = ChargeStationEvent{
			Timestamp:            e.Timestamp,
			EventType:            e.EventType,
			TechCode:             e.TechCode,
			TechInfo:             e.TechInfo,
			EventData:            e.EventData,
			ComponentId:          e.ComponentId,
			VariableId:           e.VariableId,
			Severity:             e.Severity,
			EventId:              e.EventId,
			Trigger:              e.Trigger,
			NotificationType:     e.NotificationType,
			ActualValue:          e.ActualValue,
			EvseId:               e.EvseId,
			ConnectorId:          e.ConnectorId,
			TransactionId:        e.TransactionId,
			VariableMonitoringId: e.VariableMonitoringId,
		}
		if e.Category != "" {
			category := ChargeStationEventCategory(e.Category)
			apiEvents[i].Category = &category
		}
		if e.EventId != nil || e.Cleared {
			cleared := e.Cleared
			apiEvents[i].Cleared = &cleared
		}
	}

	resp := EventsResponse{
		Events: apiEvents,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	}

	render.Status(r, http.StatusOK)
	render.JSON(w, r, resp)
}

func (s *Server) GetDeviceReports(w http.ResponseWriter, r *http.Request, csId string, params GetDeviceReportsParams) {
	// Check if charge station exists
	auth, err := s.store.LookupChargeStationAuth(r.Context(), csId)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}
	if auth == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	limit := 50
	if params.Limit != nil && *params.Limit > 0 {
		limit = *params.Limit
		if limit > 200 {
			limit = 200
		}
	}
	offset := 0
	if params.Offset != nil && *params.Offset >= 0 {
		offset = *params.Offset
	}

	reports, total, err := s.store.ListDeviceReports(r.Context(), csId, offset, limit)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	apiReports := make([]DeviceReport, len(reports))
	for i, rpt := range reports {
		apiReports[i] = DeviceReport{
			RequestId:   rpt.RequestId,
			GeneratedAt: rpt.GeneratedAt,
			ReportType:  rpt.ReportType,
		}
	}

	resp := ReportsResponse{
		Reports: apiReports,
		Total:   total,
		Limit:   limit,
		Offset:  offset,
	}

	render.Status(r, http.StatusOK)
	render.JSON(w, r, resp)
}
