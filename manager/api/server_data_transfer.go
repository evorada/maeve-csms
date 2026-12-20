// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// SendDataTransfer sends vendor data to the charge station. For an OCPP 1.6 or 2.0.1
// charge station it queues a DataTransfer command and answers its id without a status:
// the status is what the charge station answers, the result of the command. An OCPP
// 2.0.1 charge station gets the data as a JSON string. Other charge stations get a data
// transfer in the store, and the answer is Accepted.
func (s *Server) SendDataTransfer(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(DataTransferRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	cmd, answered := s.enqueueForVersion(w, r, csId, tenancy.PermConnectorCommand, func(version transport.OcppVersion) (string, any, error) {
		if version != transport.OcppVersion201 {
			return "DataTransfer", &ocpp16.DataTransferJson{VendorId: req.VendorId, MessageId: req.MessageId, Data: req.Data}, nil
		}
		payload := &ocpp201.DataTransferRequestJson{VendorId: req.VendorId, MessageId: req.MessageId}
		if req.Data != nil {
			data, err := json.Marshal(*req.Data)
			if err != nil {
				return "", nil, err
			}
			payload.Data = data
		}
		return "DataTransfer", payload, nil
	})
	if cmd != nil {
		id, ok := commandUUID(w, r, cmd)
		if !ok {
			return
		}
		setCommandLocation(w, cmd)
		render.Status(r, http.StatusAccepted)
		render.JSON(w, r, &DataTransferResponse{CommandId: &id})
	}
	if answered {
		return
	}

	dataTransfer := &store.ChargeStationDataTransfer{
		ChargeStationId: csId,
		VendorId:        req.VendorId,
		MessageId:       req.MessageId,
		Data:            req.Data,
		Status:          store.DataTransferStatusPending,
		SendAfter:       s.clock.Now(),
	}

	err := s.store.SetChargeStationDataTransfer(r.Context(), csId, dataTransfer)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	// Return accepted immediately; the actual transfer happens asynchronously
	acceptedStatus := DataTransferResponseStatusAccepted
	resp := &DataTransferResponse{
		Status: &acceptedStatus,
	}

	w.WriteHeader(http.StatusAccepted)
	_ = render.Render(w, r, resp)
}

// ClearAuthorizationCache asks the charge station to clear its authorization cache. For
// an OCPP 1.6 or 2.0.1 charge station it queues a ClearCache command and answers it;
// other charge stations get a clear cache request in the store.
func (s *Server) ClearAuthorizationCache(w http.ResponseWriter, r *http.Request, csId string) {
	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version != transport.OcppVersion201 {
			return "ClearCache", &ocpp16.ClearCacheJson{}, nil
		}
		return "ClearCache", &ocpp201.ClearCacheRequestJson{}, nil
	}) {
		return
	}

	clearCache := &store.ChargeStationClearCache{
		ChargeStationId: csId,
		Status:          store.ClearCacheStatusPending,
		SendAfter:       s.clock.Now(),
	}

	err := s.store.SetChargeStationClearCache(r.Context(), csId, clearCache)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// Render implementations

func (d DataTransferRequest) Bind(r *http.Request) error {
	return nil
}

// Render implementations

func (d DataTransferResponse) Render(w http.ResponseWriter, r *http.Request) error {
	return nil
}
