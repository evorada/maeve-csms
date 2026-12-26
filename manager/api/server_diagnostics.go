// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// RequestChargeStationDiagnostics asks the charge station to upload its diagnostics.
// For an OCPP 1.6 charge station it queues a GetDiagnostics command and answers it: the
// result handler of GetDiagnostics records that the upload started when the charge
// station answers. For an OCPP 2.0.1 charge station it queues a GetLog command of its
// DiagnosticsLog, with a random request id. For other charge stations the diagnostics
// status says at once that the upload started. Without a location the charge station
// uploads into the file store (uploadFor).
func (s *Server) RequestChargeStationDiagnostics(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(DiagnosticsRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	build := func(location string) versionedCommand {
		return func(version transport.OcppVersion) (string, any, error) {
			if version == transport.OcppVersion201 {
				return "GetLog", &ocpp201.GetLogRequestJson{
					LogType:   ocpp201.LogEnumTypeDiagnosticsLog,
					RequestId: commands.RandomRequestId(),
					Log: ocpp201.LogParametersType{
						RemoteLocation:  location,
						OldestTimestamp: optionalOcppDateTime(req.StartTime),
						LatestTimestamp: optionalOcppDateTime(req.StopTime),
					},
					Retries:       req.Retries,
					RetryInterval: req.RetryInterval,
				}, nil
			}
			return "GetDiagnostics", &ocpp16.GetDiagnosticsJson{
				Location:      location,
				StartTime:     optionalOcppDateTime(req.StartTime),
				StopTime:      optionalOcppDateTime(req.StopTime),
				Retries:       req.Retries,
				RetryInterval: req.RetryInterval,
			}, nil
		}
	}
	if req.Location == nil {
		s.uploadFor(w, r, csId, build(files.NewUploadReference(transferProtocol(req.UploadProtocol))))
		return
	}
	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, build(*req.Location)) {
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

// RequestChargeStationLogs asks the charge station to upload a log. For an OCPP 1.6 or
// 2.0.1 charge station it queues a GetLog command and answers it: the log status changes
// when the charge station reports it (LogStatusNotification). For other charge stations
// the log status says at once that the upload started. Without a remote location the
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
	build := func(location string) versionedCommand {
		return func(version transport.OcppVersion) (string, any, error) {
			if version == transport.OcppVersion201 {
				return "GetLog", &ocpp201.GetLogRequestJson{
					LogType:   ocpp201.LogEnumType(req.LogType),
					RequestId: requestId,
					Log: ocpp201.LogParametersType{
						RemoteLocation:  location,
						OldestTimestamp: optionalOcppDateTime(req.Log.OldestTimestamp),
						LatestTimestamp: optionalOcppDateTime(req.Log.LatestTimestamp),
					},
					Retries:       req.Retries,
					RetryInterval: req.RetryInterval,
				}, nil
			}
			return "GetLog", &ocpp16.GetLogJson{
				LogType:   ocpp16.LogEnumType(req.LogType),
				RequestId: requestId,
				Log: ocpp16.LogParametersType{
					RemoteLocation:  location,
					OldestTimestamp: optionalOcppDateTime(req.Log.OldestTimestamp),
					LatestTimestamp: optionalOcppDateTime(req.Log.LatestTimestamp),
				},
				Retries:       req.Retries,
				RetryInterval: req.RetryInterval,
			}, nil
		}
	}
	if req.Log.RemoteLocation == nil {
		s.uploadFor(w, r, csId, build(files.NewUploadReference(transferProtocol(req.UploadProtocol))))
		return
	}
	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, build(*req.Log.RemoteLocation)) {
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

// uploadFor queues the command of build that asks the charge station to upload into the
// file store (its payload names the upload with files.NewUploadReference) and answers it:
// the command creates the file, whose id is the fileId of its progress.
func (s *Server) uploadFor(w http.ResponseWriter, r *http.Request, csId string, build versionedCommand) {
	version, ok := s.fileTransferQueue(w, r, csId)
	if !ok {
		return
	}
	if cmd := s.enqueueBuilt(w, r, csId, tenancy.PermConnectorCommand, version, build); cmd != nil {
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
