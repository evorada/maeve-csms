// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/go-chi/render"
	"github.com/google/uuid"
	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

func (s *Server) ReconfigureChargeStation(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(ChargeStationSettings)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	chargeStationSettings := make(map[string]*store.ChargeStationSetting)
	for k, v := range *req {
		chargeStationSettings[k] = &store.ChargeStationSetting{
			Value:  v,
			Status: store.ChargeStationSettingStatusPending,
		}
	}

	err := s.store.UpdateChargeStationSettings(r.Context(), csId, &store.ChargeStationSettings{
		Settings: chargeStationSettings,
	})
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}
}

// GetChargeStationConfiguration answers the configuration of the charge station that the
// manager knows. With refresh, an OCPP 1.6 charge station is asked for its
// configuration instead: a GetConfiguration command is queued and answered (202), and
// the result handler of GetConfiguration keeps the values that the charge station
// answers. Refreshing sends a command, so it needs the permission of the commands as
// well.
func (s *Server) GetChargeStationConfiguration(w http.ResponseWriter, r *http.Request, csId string, params GetChargeStationConfigurationParams) {
	if params.Refresh != nil && *params.Refresh {
		queue, ok := s.useQueue(w, r, csId)
		if !ok {
			return
		}
		if queue {
			payload := &ocpp16.GetConfigurationJson{}
			if params.Key != nil {
				payload.Key = splitKeys(*params.Key)
			}
			if cmd := s.enqueueFor(w, r, csId, "GetConfiguration", payload); cmd != nil {
				s.renderQueued(w, r, http.StatusAccepted, cmd)
			}
			return
		}
	}

	settings, err := s.store.LookupChargeStationSettings(r.Context(), csId)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	if settings == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	// Build response
	resp := &ConfigurationResponse{
		UnknownKey: &[]string{},
	}

	// Filter by keys if specified
	var requestedKeys map[string]bool
	if params.Key != nil && *params.Key != "" {
		requestedKeys = make(map[string]bool)
		for _, key := range splitKeys(*params.Key) {
			requestedKeys[key] = true
		}
	}

	for key, setting := range settings.Settings {
		// Skip if filtering and key not requested
		if requestedKeys != nil && !requestedKeys[key] {
			continue
		}

		valueCopy := setting.Value
		resp.ConfigurationKey = append(resp.ConfigurationKey, struct {
			Key      string  `json:"key"`
			Readonly bool    `json:"readonly"`
			Value    *string `json:"value,omitempty"`
		}{
			Key:      key,
			Readonly: false, // TODO: Track readonly status in store
			Value:    &valueCopy,
		})
	}

	render.Status(r, http.StatusOK)
	render.JSON(w, r, resp)
}

// ChangeChargeStationConfiguration changes configuration keys of the charge station. For
// an OCPP 1.6 charge station each key is queued as a ChangeConfiguration command (see
// changeConfigurationThroughQueue). Other charge stations get the keys as pending
// settings in the store, which the settings sync sends.
func (s *Server) ChangeChargeStationConfiguration(w http.ResponseWriter, r *http.Request, csId string) {
	var req ConfigurationChangeRequest
	if err := render.DecodeJSON(r.Body, &req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	queue, ok := s.useQueue(w, r, csId)
	if !ok {
		return
	}
	if queue {
		s.changeConfigurationThroughQueue(w, r, csId, req)
		return
	}

	// Convert request map to ChargeStationSettings
	settings := &store.ChargeStationSettings{
		ChargeStationId: csId,
		Settings:        make(map[string]*store.ChargeStationSetting),
	}

	for key, value := range req {
		settings.Settings[key] = &store.ChargeStationSetting{
			Value:     value,
			Status:    store.ChargeStationSettingStatusPending,
			SendAfter: s.clock.Now(),
		}
	}

	err := s.store.UpdateChargeStationSettings(r.Context(), csId, settings)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	// Build response with pending status for all keys
	var resp ConfigurationChangeResponse

	for key := range req {
		resp.Results = append(resp.Results, ConfigurationChangeResult{
			Key:    key,
			Status: ConfigurationChangeResultStatusAccepted, // Will be updated when ChangeConfigurationResult is received
		})
	}

	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, resp)
}

// changeConfigurationThroughQueue queues one ChangeConfiguration command per key, in the
// order of the keys, and answers each key as Pending with its command. Nothing is
// written to the settings store, so the settings sync does not send the change a second
// time: the result handler of ChangeConfiguration stores the value with the status that
// the charge station answers. Every key is checked against the OCPP schema before the
// first command is queued, so a request with one key that cannot be sent changes none.
// The caller needs the permission of the operation (cpms.station.write), as for other
// charge stations.
func (s *Server) changeConfigurationThroughQueue(w http.ResponseWriter, r *http.Request, csId string, req ConfigurationChangeRequest) {
	keys := make([]string, 0, len(req))
	for key := range req {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	payloads := make([]*ocpp16.ChangeConfigurationJson, 0, len(keys))
	for _, key := range keys {
		payload := &ocpp16.ChangeConfigurationJson{Key: key, Value: req[key]}
		if err := s.checkCommandPayload(transport.OcppVersion16, "ChangeConfiguration", payload); err != nil {
			renderEnqueueError(w, r, fmt.Errorf("key %q: %w", key, err))
			return
		}
		payloads = append(payloads, payload)
	}

	resp := ConfigurationChangeResponse{Results: make([]ConfigurationChangeResult, 0, len(payloads))}
	for _, payload := range payloads {
		cmd := s.enqueueWithPermission(w, r, csId, tenancy.PermStationWrite, "ChangeConfiguration", payload)
		if cmd == nil {
			return
		}
		id, ok := commandUUID(w, r, cmd)
		if !ok {
			return
		}
		resp.Results = append(resp.Results, ConfigurationChangeResult{
			Key:       payload.Key,
			Status:    ConfigurationChangeResultStatusPending,
			CommandId: &id,
		})
	}

	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, resp)
}

// errDeviceModelNotKept answers an operation on the device model of a charge station on a
// manager whose storage engine does not keep it.
var errDeviceModelNotKept = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep the device model of a charge station",
}

// The default and the most items of a page of the device model.
const (
	defaultDeviceModelPage = 200
	maxDeviceModelPage     = 1000
)

// GetChargeStationVariables answers a page of the device model that the manager keeps of
// an OCPP 2.0.1 charge station: one item for each attribute. A charge station that booted
// as OCPP 1.6 has no device model (400).
func (s *Server) GetChargeStationVariables(w http.ResponseWriter, r *http.Request, csId string, params GetChargeStationVariablesParams) {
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

	f := store.DeviceModelFilter{
		ComponentName: params.Component,
		VariableName:  params.Variable,
		EvseId:        params.EvseId,
		Limit:         defaultDeviceModelPage,
	}
	if params.Limit != nil {
		f.Limit = min(max(*params.Limit, 1), maxDeviceModelPage)
	}
	if params.Offset != nil && *params.Offset > 0 {
		f.Offset = *params.Offset
	}
	vars, total, err := s.store.ListDeviceModelVariables(r.Context(), csId, f)
	switch {
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errDeviceModelNotKept)
		return
	case err != nil:
		renderInternalError(w, r, "listing the device model of a charge station", err)
		return
	}

	resp := VariablesResponse{Variables: make([]DeviceModelVariable, 0, len(vars)), Total: total, Limit: f.Limit, Offset: f.Offset}
	for _, v := range vars {
		resp.Variables = append(resp.Variables, apiDeviceModelVariable(v))
	}
	render.Status(r, http.StatusOK)
	render.JSON(w, r, resp)
}

// apiDeviceModelVariable is the attribute as the API shows it. The value of a secret is
// never shown, even if one was stored.
func apiDeviceModelVariable(v *store.DeviceModelVariable) DeviceModelVariable {
	attributeType := DeviceModelAttributeType(v.Normalized().AttributeType)
	attribute := DeviceModelVariableAttribute{Type: &attributeType, Value: v.Value, Persistent: v.Persistent, Constant: v.Constant}
	if v.Mutability != nil {
		mutability := DeviceModelVariableAttributeMutability(*v.Mutability)
		attribute.Mutability = &mutability
		if *v.Mutability == store.DeviceModelWriteOnly {
			attribute.Value = nil
		}
	}
	if devicemodel.SecretVariable(v.VariableName) {
		attribute.Value = nil
	}
	out := DeviceModelVariable{
		Component:          DeviceModelComponent{Name: v.ComponentName, Instance: v.ComponentInstance},
		Variable:           DeviceModelVariableName{Name: v.VariableName, Instance: v.VariableInstance},
		AttributeType:      attributeType,
		VariableAttribute:  []DeviceModelVariableAttribute{attribute},
		DataType:           v.DataType,
		Unit:               v.Unit,
		MinLimit:           v.MinLimit,
		MaxLimit:           v.MaxLimit,
		ValuesList:         v.ValuesList,
		SupportsMonitoring: v.SupportsMonitoring,
		Source:             DeviceModelVariableSource(v.Source),
		ValueStatus:        v.ValueStatus,
		UpdatedAt:          v.UpdatedAt,
	}
	if v.EvseId != nil {
		out.Component.Evse = &DeviceModelEvse{Id: *v.EvseId, ConnectorId: v.ConnectorId}
	}
	return out
}

// SetChargeStationVariables queues SetVariables commands for an OCPP 2.0.1 charge station,
// as many variables in each as the charge station takes (devicemodel.ItemsPerMessage).
// The value of a secret variable (devicemodel.SecretVariable) is removed from the stored
// command once it is sent.
func (s *Server) SetChargeStationVariables(w http.ResponseWriter, r *http.Request, csId string) {
	var req VariablesChangeRequest
	if !decodeBody(w, r, &req) {
		return
	}
	version, ok := s.deviceModelQueue(w, r, csId)
	if !ok {
		return
	}
	per := devicemodel.ItemsPerMessage(r.Context(), s.store, csId, "SetVariables")
	s.enqueueVariables(w, r, csId, tenancy.PermStationWrite, version, "SetVariables", len(req.Variables), per,
		func(from, to int) (any, []string) {
			payload := &ocpp201.SetVariablesRequestJson{SetVariableData: make([]ocpp201.SetVariableDataType, 0, to-from)}
			var secrets []string
			for i, v := range req.Variables[from:to] {
				payload.SetVariableData = append(payload.SetVariableData, ocpp201.SetVariableDataType{
					AttributeType:  ocppAttributeType(v.AttributeType),
					AttributeValue: v.AttributeValue,
					Component:      ocppComponent(v.Component),
					Variable:       ocpp201.VariableType{Name: v.Variable.Name, Instance: v.Variable.Instance},
				})
				if devicemodel.SecretVariable(v.Variable.Name) {
					secrets = append(secrets, fmt.Sprintf("setVariableData.%d.attributeValue", i))
				}
			}
			return payload, secrets
		})
}

// GetChargeStationVariablesFromStation queues GetVariables commands for an OCPP 2.0.1
// charge station, as many variables in each as the charge station takes
// (devicemodel.ItemsPerMessage). The results go to the device model.
func (s *Server) GetChargeStationVariablesFromStation(w http.ResponseWriter, r *http.Request, csId string) {
	var req VariablesGetRequest
	if !decodeBody(w, r, &req) {
		return
	}
	version, ok := s.deviceModelQueue(w, r, csId)
	if !ok {
		return
	}
	per := devicemodel.ItemsPerMessage(r.Context(), s.store, csId, "GetVariables")
	s.enqueueVariables(w, r, csId, tenancy.PermStationRead, version, "GetVariables", len(req.Variables), per,
		func(from, to int) (any, []string) {
			payload := &ocpp201.GetVariablesRequestJson{GetVariableData: make([]ocpp201.GetVariableDataType, 0, to-from)}
			for _, v := range req.Variables[from:to] {
				payload.GetVariableData = append(payload.GetVariableData, ocpp201.GetVariableDataType{
					AttributeType: ocppAttributeType(v.AttributeType),
					Component:     ocppComponent(v.Component),
					Variable:      ocpp201.VariableType{Name: v.Variable.Name, Instance: v.Variable.Instance},
				})
			}
			return payload, nil
		})
}

// enqueueVariables queues the n variables of a request as commands of the action that
// hold at most per variables each, in the order of the request, and answers the commands
// (202). payload builds the payload of the variables from up to to, and the paths of its
// secrets. Every payload is checked before the first command is queued; when a command
// cannot be queued, those queued before it stay queued and the error is answered.
func (s *Server) enqueueVariables(w http.ResponseWriter, r *http.Request, csId, permission string, version transport.OcppVersion,
	action string, n, per int, payload func(from, to int) (any, []string)) {
	if n == 0 {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("no variables")))
		return
	}
	type chunk struct {
		payload any
		secrets []string
		size    int
	}
	var chunks []chunk
	for from := 0; from < n; from += per {
		to := min(from+per, n)
		p, secrets := payload(from, to)
		if err := s.checkCommandPayload(version, action, p); err != nil {
			renderEnqueueError(w, r, err)
			return
		}
		chunks = append(chunks, chunk{p, secrets, to - from})
	}

	resp := VariablesQueuedResponse{Commands: make([]VariablesQueuedCommand, 0, len(chunks))}
	for _, c := range chunks {
		cmd := s.newCommand(w, r, csId, permission, action, c.payload)
		if cmd == nil {
			return
		}
		cmd.RedactPaths = c.secrets
		queued, err := s.commands.Enqueue(r.Context(), cmd)
		if err != nil {
			renderEnqueueError(w, r, err)
			return
		}
		id, ok := commandUUID(w, r, queued)
		if !ok {
			return
		}
		resp.Commands = append(resp.Commands, VariablesQueuedCommand{Id: id, Variables: c.size})
	}
	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, resp)
}

// RefreshChargeStationDeviceModel asks an OCPP 2.0.1 charge station for a report of its
// device model: a GetBaseReport with reportBase, a GetReport with componentVariables
// and/or componentCriteria. The report request is stored before the command is queued
// (devicemodel.RequestReport).
func (s *Server) RefreshChargeStationDeviceModel(w http.ResponseWriter, r *http.Request, csId string) {
	var req DeviceModelRefreshRequest
	if !decodeBody(w, r, &req) {
		return
	}
	custom := req.ComponentVariables != nil || req.ComponentCriteria != nil
	if (req.ReportBase != nil) == custom {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New(
			"give reportBase for a base report, or componentVariables and/or componentCriteria for a custom report")))
		return
	}
	version, ok := s.deviceModelQueue(w, r, csId)
	if !ok {
		return
	}

	action, payload := devicemodel.GetBaseReport, any(nil)
	if req.ReportBase != nil {
		payload = &ocpp201.GetBaseReportRequestJson{ReportBase: ocpp201.ReportBaseEnumType(*req.ReportBase)}
	} else {
		action = devicemodel.GetReport
		report := &ocpp201.GetReportRequestJson{}
		if req.ComponentCriteria != nil {
			for _, c := range *req.ComponentCriteria {
				report.ComponentCriteria = append(report.ComponentCriteria, ocpp201.ComponentCriterionEnumType(c))
			}
		}
		if req.ComponentVariables != nil {
			for _, cv := range *req.ComponentVariables {
				item := ocpp201.ComponentVariableType{Component: ocppComponent(cv.Component)}
				if cv.Variable != nil {
					item.Variable = &ocpp201.VariableType{Name: cv.Variable.Name, Instance: cv.Variable.Instance}
				}
				report.ComponentVariable = append(report.ComponentVariable, item)
			}
		}
		payload = report
	}
	if err := s.checkCommandPayload(version, action, payload); err != nil {
		renderEnqueueError(w, r, err)
		return
	}
	cmd := s.newCommand(w, r, csId, tenancy.PermStationRead, action, payload)
	if cmd == nil {
		return
	}
	queued, err := devicemodel.RequestReport(r.Context(), s.store, s.commands.Enqueue, cmd, s.clock.Now())
	if err != nil {
		renderEnqueueError(w, r, err)
		return
	}
	id, ok := commandUUID(w, r, queued)
	if !ok {
		return
	}
	if queued.RequestId == nil {
		renderInternalError(w, r, "answering with a report request", fmt.Errorf("command %s has no request id", queued.Id))
		return
	}
	setCommandLocation(w, queued)
	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, DeviceModelRefreshResponse{CommandId: id, RequestId: *queued.RequestId})
}

// GetChargeStationDeviceModelReport answers a report request of the charge station.
func (s *Server) GetChargeStationDeviceModelReport(w http.ResponseWriter, r *http.Request, csId string, requestId int) {
	req, err := s.store.GetDeviceModelReportRequest(r.Context(), csId, requestId)
	switch {
	case errors.Is(err, store.ErrNotFound):
		_ = render.Render(w, r, ErrNotFound)
		return
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errDeviceModelNotKept)
		return
	case err != nil:
		renderInternalError(w, r, "looking up a report request", err)
		return
	}
	resp := DeviceModelReportRequest{
		RequestId:   req.RequestId,
		Kind:        DeviceModelReportRequestKind(req.Kind),
		ReportBase:  req.ReportBase,
		Status:      DeviceModelReportRequestStatus(req.Status),
		RequestedAt: req.RequestedAt,
		GeneratedAt: req.GeneratedAt,
		LastSeqNo:   req.LastSeqNo,
		Frames:      req.Frames,
		CompletedAt: req.CompletedAt,
	}
	if req.CommandId != nil {
		if id, err := uuid.Parse(*req.CommandId); err == nil {
			resp.CommandId = &id
		}
	}
	render.Status(r, http.StatusOK)
	render.JSON(w, r, resp)
}

// refusedUnlessOcpp201 answers an operation on the device model of a charge station that
// booted as an OCPP 1.6 station, which has none (400): its configuration is at
// /cs/{csId}/configuration. It reports whether it answered the request.
func (s *Server) refusedUnlessOcpp201(w http.ResponseWriter, r *http.Request, csId string) bool {
	version, err := s.bootedVersion(r.Context(), csId)
	if err != nil {
		renderInternalError(w, r, "finding out the OCPP version of a charge station", err)
		return true
	}
	if version == transport.OcppVersion16 {
		_ = render.Render(w, r, ErrInvalidRequest(errors.New(errorStationVersionUnsupported+
			": an OCPP 1.6 charge station has no device model: its configuration is at /cs/{csId}/configuration")))
		return true
	}
	return false
}

// deviceModelQueue returns the OCPP version of an OCPP 2.0.1 charge station whose commands
// go through the queue, for an operation that sends a command on its device model. Any
// other charge station is answered: 400 for an OCPP 1.6 station, 409 for one that never
// booted or when the manager keeps no commands.
func (s *Server) deviceModelQueue(w http.ResponseWriter, r *http.Request, csId string) (transport.OcppVersion, bool) {
	if s.refusedUnlessOcpp201(w, r, csId) {
		return "", false
	}
	return s.versionQueue(w, r, csId, "only an OCPP 2.0.1 charge station that booted is sent commands on its device model")
}

// ocppComponent is the component of a request as OCPP 2.0.1 names it.
func ocppComponent(c DeviceModelComponent) ocpp201.ComponentType {
	out := ocpp201.ComponentType{Name: c.Name, Instance: c.Instance}
	if c.Evse != nil {
		out.Evse = &ocpp201.EVSEType{Id: c.Evse.Id, ConnectorId: c.Evse.ConnectorId}
	}
	return out
}

// ocppAttributeType is the attribute type of a request as OCPP 2.0.1 names it.
func ocppAttributeType(t *DeviceModelAttributeType) *ocpp201.AttributeEnumType {
	if t == nil {
		return nil
	}
	a := ocpp201.AttributeEnumType(*t)
	return &a
}

// Render implementations for configuration-related types

func (c ChargeStationSettings) Bind(r *http.Request) error {
	return nil
}

// Helper functions

// splitKeys splits a comma-separated list of keys
func splitKeys(keys string) []string {
	var result []string
	for _, k := range splitBy(keys, ',') {
		if trimmed := trimSpace(k); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

func splitBy(s string, sep rune) []string {
	var result []string
	var current string
	for _, c := range s {
		if c == sep {
			result = append(result, current)
			current = ""
		} else {
			current += string(c)
		}
	}
	if current != "" || len(result) > 0 {
		result = append(result, current)
	}
	return result
}

func trimSpace(s string) string {
	start := 0
	end := len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}
