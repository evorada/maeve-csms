// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// RequestChargeStationDiagnostics asks the charge station to upload its diagnostics.
// For an OCPP 1.6 charge station it queues a GetDiagnostics command and answers it: the
// result handler of GetDiagnostics records that the upload started when the charge
// station answers. For other charge stations the diagnostics status says at once that
// the upload started. Without a location an OCPP 1.6 charge station uploads into the
// file store (uploadFor).
func (s *Server) RequestChargeStationDiagnostics(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(DiagnosticsRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	payload := &ocpp16.GetDiagnosticsJson{
		StartTime:     optionalOcppDateTime(req.StartTime),
		StopTime:      optionalOcppDateTime(req.StopTime),
		Retries:       req.Retries,
		RetryInterval: req.RetryInterval,
	}
	if req.Location == nil {
		payload.Location = files.NewUploadReference(transferProtocol(req.UploadProtocol))
		s.uploadFor(w, r, csId, "GetDiagnostics", payload)
		return
	}
	payload.Location = *req.Location
	if s.answerThroughQueue(w, r, csId, http.StatusAccepted, "GetDiagnostics", payload) {
		return
	}

	diagStatus := &store.DiagnosticsStatus{
		ChargeStationId: csId,
		Status:          store.DiagnosticsStatusUploading,
		Location:        *req.Location,
		UpdatedAt:       s.clock.Now(),
	}

	if err := s.store.SetDiagnosticsStatus(r.Context(), csId, diagStatus); err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// RequestChargeStationLogs asks the charge station to upload a log. For an OCPP 1.6
// charge station it queues a GetLog command and answers it: the log status changes when
// the charge station reports it (LogStatusNotification). For other charge stations the
// log status says at once that the upload started. Without a remote location an OCPP 1.6
// charge station uploads into the file store (uploadFor). A request without a requestId
// gets a random one.
func (s *Server) RequestChargeStationLogs(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(LogRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	requestId := commands.RandomRequestId()
	if req.RequestId != nil {
		requestId = *req.RequestId
	}
	payload := &ocpp16.GetLogJson{
		LogType:   ocpp16.LogEnumType(req.LogType),
		RequestId: requestId,
		Log: ocpp16.LogParametersType{
			OldestTimestamp: optionalOcppDateTime(req.Log.OldestTimestamp),
			LatestTimestamp: optionalOcppDateTime(req.Log.LatestTimestamp),
		},
		Retries:       req.Retries,
		RetryInterval: req.RetryInterval,
	}
	if req.Log.RemoteLocation == nil {
		payload.Log.RemoteLocation = files.NewUploadReference(transferProtocol(req.UploadProtocol))
		s.uploadFor(w, r, csId, "GetLog", payload)
		return
	}
	payload.Log.RemoteLocation = *req.Log.RemoteLocation
	if s.answerThroughQueue(w, r, csId, http.StatusAccepted, "GetLog", payload) {
		return
	}

	logStatus := &store.LogStatus{
		ChargeStationId: csId,
		Status:          store.LogStatusUploading,
		RequestId:       requestId,
		UpdatedAt:       s.clock.Now(),
	}

	if err := s.store.SetLogStatus(r.Context(), csId, logStatus); err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// uploadFor queues a command that asks an OCPP 1.6 charge station to upload into the file
// store (payload names the upload with files.NewUploadReference) and answers it: the
// command creates the file, whose id is the fileId of its progress.
func (s *Server) uploadFor(w http.ResponseWriter, r *http.Request, csId, action string, payload any) {
	if !s.fileTransferQueue(w, r, csId) {
		return
	}
	if cmd := s.enqueueFor(w, r, csId, action, payload); cmd != nil {
		s.renderQueued(w, r, http.StatusAccepted, cmd)
	}
}

func (s *Server) GetChargeStationLogStatus(w http.ResponseWriter, r *http.Request, csId string, params GetChargeStationLogStatusParams) {
	logStatus, err := s.store.GetLogStatus(r.Context(), csId)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	if logStatus == nil {
		resp := LogStatus{
			Status: LogStatusStatusIdle,
		}
		_ = render.Render(w, r, &resp)
		return
	}

	lastUpdate := logStatus.UpdatedAt
	requestId := logStatus.RequestId
	resp := LogStatus{
		Status:     LogStatusStatus(logStatus.Status),
		LastUpdate: &lastUpdate,
		RequestId:  &requestId,
	}
	_ = render.Render(w, r, &resp)
}

// Render implementations

// Bind checks that an uploadProtocol comes without a location: it is for an upload into
// the file store.
func (d DiagnosticsRequest) Bind(r *http.Request) error {
	if d.Location != nil && d.UploadProtocol != nil {
		return errors.New("uploadProtocol is only for an upload into the file store: leave location out")
	}
	return nil
}

// Render implementations

func (d DiagnosticsStatus) Render(w http.ResponseWriter, r *http.Request) error {
	return nil
}

// Render implementations

// Bind checks that an uploadProtocol comes without a remote location: it is for an upload
// into the file store.
func (l LogRequest) Bind(r *http.Request) error {
	if l.Log.RemoteLocation != nil && l.UploadProtocol != nil {
		return errors.New("uploadProtocol is only for an upload into the file store: leave log.remoteLocation out")
	}
	return nil
}

// Render implementations

func (l LogStatus) Render(w http.ResponseWriter, r *http.Request) error {
	return nil
}
