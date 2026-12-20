// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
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

// UpdateChargeStationFirmware asks the charge station to update its firmware. For an
// OCPP 1.6 or 2.0.1 charge station that booted it queues the command of firmwareCommand
// and answers it. Other charge stations get a firmware update request in the store. A
// firmware image of the file store (fileId) goes to the charge stations whose commands
// go through the queue only: its command names it by a reference, which becomes a URL
// when the command is sent.
func (s *Server) UpdateChargeStationFirmware(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(FirmwareUpdateRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	build := func(version transport.OcppVersion) (string, any, error) { return s.firmwareCommand(version, req) }
	if req.FileId != nil {
		version, ok := s.fileTransferQueue(w, r, csId)
		if !ok || !s.firmwareSignature(w, r, csId, req) {
			return
		}
		if cmd := s.enqueueBuilt(w, r, csId, tenancy.PermConnectorCommand, version, build); cmd != nil {
			s.renderQueued(w, r, http.StatusAccepted, cmd)
		}
		return
	}
	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, build) {
		return
	}

	// Build firmware update request
	firmwareReq := &store.FirmwareUpdateRequest{
		ChargeStationId: csId,
		Location:        *req.Location,
		Status:          store.FirmwareUpdateRequestStatusPending,
		SendAfter:       s.clock.Now(),
	}

	if req.RetrieveDate != nil {
		firmwareReq.RetrieveDate = req.RetrieveDate
	}
	if req.Retries != nil {
		firmwareReq.Retries = req.Retries
	}
	if req.RetryInterval != nil {
		firmwareReq.RetryInterval = req.RetryInterval
	}
	if req.Signature != nil {
		firmwareReq.Signature = req.Signature
	}
	if req.SigningCertificate != nil {
		firmwareReq.SigningCertificate = req.SigningCertificate
	}

	err := s.store.SetFirmwareUpdateRequest(r.Context(), csId, firmwareReq)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// firmwareSignature takes the signature and the signing certificate that a request for a
// firmware image of the file store leaves out from the metadata of the image (its fields
// signature and signingCertificate). The image is only read for a caller who may queue
// the command, and only when the charge station may use it: otherwise the request is
// answered as the command would be, and false is reported.
func (s *Server) firmwareSignature(w http.ResponseWriter, r *http.Request, csId string, req *FirmwareUpdateRequest) bool {
	if req.Signature != nil && req.SigningCertificate != nil {
		return true
	}
	orgId, _, ok := s.commandOrg(w, r, csId, tenancy.PermConnectorCommand)
	if !ok {
		return false
	}
	svc, err := s.files.Service()
	var image *store.FileRecord
	if err == nil {
		image, err = svc.UsableFirmware(r.Context(), *req.FileId, orgId)
	}
	if err != nil {
		renderEnqueueError(w, r, err)
		return false
	}
	var metadata struct {
		Signature          *string `json:"signature"`
		SigningCertificate *string `json:"signingCertificate"`
	}
	if len(image.Metadata) > 0 && json.Unmarshal(image.Metadata, &metadata) != nil {
		// metadata of another form names neither
		metadata.Signature, metadata.SigningCertificate = nil, nil
	}
	if req.Signature == nil {
		req.Signature = metadata.Signature
	}
	if req.SigningCertificate == nil {
		req.SigningCertificate = metadata.SigningCertificate
	}
	return true
}

// firmwareCommand returns the command that updates the firmware as the request asks. For
// OCPP 1.6 it is SignedUpdateFirmware when the request has a signature and the
// certificate that signed it, UpdateFirmware when it has neither; installDate and
// requestId are not used by an update without signature. For OCPP 2.0.1 it is
// UpdateFirmware, with the signature and the signing certificate that the request has.
// The firmware is retrieved at the retrieve date, or at once, from the location of the
// request or from the firmware image of the file store that fileId names
// (files.FileReference). A command with a request id has the one of the request, or a
// random one.
func (s *Server) firmwareCommand(version transport.OcppVersion, req *FirmwareUpdateRequest) (action string, payload any, err error) {
	retrieveDate := s.clock.Now()
	if req.RetrieveDate != nil {
		retrieveDate = *req.RetrieveDate
	}
	var location string
	if req.Location != nil {
		location = *req.Location
	} else {
		location = files.FileReference(*req.FileId, transferProtocol(req.DownloadProtocol))
	}

	requestId := commands.RandomRequestId()
	if req.RequestId != nil {
		requestId = *req.RequestId
	}
	if version == transport.OcppVersion201 {
		return "UpdateFirmware", &ocpp201.UpdateFirmwareRequestJson{
			RequestId: requestId,
			Firmware: ocpp201.FirmwareType{
				Location:           location,
				RetrieveDateTime:   ocppDateTime(retrieveDate),
				InstallDateTime:    optionalOcppDateTime(req.InstallDate),
				SigningCertificate: req.SigningCertificate,
				Signature:          req.Signature,
			},
			Retries:       req.Retries,
			RetryInterval: req.RetryInterval,
		}, nil
	}

	switch {
	case req.Signature == nil && req.SigningCertificate == nil:
		return "UpdateFirmware", &ocpp16.UpdateFirmwareJson{
			Location:      location,
			RetrieveDate:  ocppDateTime(retrieveDate),
			Retries:       req.Retries,
			RetryInterval: req.RetryInterval,
		}, nil
	case req.Signature == nil || req.SigningCertificate == nil:
		return "", nil, invalidRequest("a signed firmware update needs both signature and signingCertificate")
	}

	return "SignedUpdateFirmware", &ocpp16.SignedUpdateFirmwareJson{
		RequestId: requestId,
		Firmware: ocpp16.SignedUpdateFirmwareFirmwareType{
			Location:           location,
			RetrieveDateTime:   ocppDateTime(retrieveDate),
			InstallDateTime:    optionalOcppDateTime(req.InstallDate),
			SigningCertificate: *req.SigningCertificate,
			Signature:          *req.Signature,
		},
		Retries:       req.Retries,
		RetryInterval: req.RetryInterval,
	}, nil
}

func (s *Server) GetChargeStationFirmwareStatus(w http.ResponseWriter, r *http.Request, csId string) {
	status, err := s.store.GetFirmwareUpdateStatus(r.Context(), csId)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}
	if status == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	resp := &FirmwareStatus{
		Status: FirmwareStatusStatus(status.Status),
	}

	if !status.UpdatedAt.IsZero() {
		resp.LastUpdate = &status.UpdatedAt
	}

	// Note: CurrentVersion and PendingVersion would need to come from additional
	// charge station runtime details. For now, we only return status based on
	// FirmwareUpdateStatus notifications from the charge station.

	_ = render.Render(w, r, resp)
}

func (s *Server) GetChargeStationDiagnosticsStatus(w http.ResponseWriter, r *http.Request, csId string) {
	diagStatus, err := s.store.GetDiagnosticsStatus(r.Context(), csId)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	if diagStatus == nil {
		resp := DiagnosticsStatus{
			Status: DiagnosticsStatusStatusIdle,
		}
		_ = render.Render(w, r, &resp)
		return
	}

	lastUpdate := diagStatus.UpdatedAt
	resp := DiagnosticsStatus{
		Status:     DiagnosticsStatusStatus(diagStatus.Status),
		LastUpdate: &lastUpdate,
	}
	_ = render.Render(w, r, &resp)
}

// Render implementations

// Bind checks that the request names the firmware once: a location or a fileId, and a
// downloadProtocol only with a fileId.
func (f FirmwareUpdateRequest) Bind(r *http.Request) error {
	switch {
	case (f.Location == nil) == (f.FileId == nil):
		return errors.New("exactly one of location and fileId is required")
	case f.DownloadProtocol != nil && f.FileId == nil:
		return errors.New("downloadProtocol is only for a firmware image of the file store (fileId)")
	}
	return nil
}

// Render implementations

func (f FirmwareStatus) Render(w http.ResponseWriter, r *http.Request) error {
	return nil
}
