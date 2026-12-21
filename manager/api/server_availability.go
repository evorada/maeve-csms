// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// ResetChargeStation asks the charge station to reset. For an OCPP 1.6 or 2.0.1 charge
// station it queues a Reset command and answers it: an OCPP 2.0.1 charge station gets
// OnIdle for Soft and Immediate for Hard, for the EVSE when the request names one. Other
// charge stations get a reset request in the store.
func (s *Server) ResetChargeStation(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(ResetRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version != transport.OcppVersion201 {
			return "Reset", &ocpp16.ResetJson{Type: ocpp16.ResetJsonType(req.Type)}, nil
		}
		resetType := ocpp201.ResetEnumTypeOnIdle
		if req.Type == Hard {
			resetType = ocpp201.ResetEnumTypeImmediate
		}
		return "Reset", &ocpp201.ResetRequestJson{Type: resetType, EvseId: req.EvseId}, nil
	}) {
		return
	}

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

	// Store the reset request
	resetReq := &store.ResetRequest{
		ChargeStationId: csId,
		Type:            store.ResetType(req.Type),
		Status:          store.ResetRequestStatusPending,
		CreatedAt:       s.clock.Now(),
	}

	err = s.store.SetResetRequest(r.Context(), csId, resetReq)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// UnlockConnector asks the charge station to unlock a connector. For an OCPP 1.6 or
// 2.0.1 charge station it queues an UnlockConnector command and answers it: an OCPP 2.0.1
// charge station gets the EVSE of the connector too (evseOfConnector201). Other charge
// stations get an unlock request in the store.
func (s *Server) UnlockConnector(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(UnlockConnectorRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version != transport.OcppVersion201 {
			return "UnlockConnector", &ocpp16.UnlockConnectorJson{ConnectorId: req.ConnectorId}, nil
		}
		evseId, err := s.evseOfConnector201(r.Context(), csId, req.EvseId, req.ConnectorId)
		if err != nil {
			return "", nil, err
		}
		return "UnlockConnector", &ocpp201.UnlockConnectorRequestJson{EvseId: evseId, ConnectorId: req.ConnectorId}, nil
	}) {
		return
	}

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

	// Store the unlock request
	unlockReq := &store.UnlockConnectorRequest{
		ChargeStationId: csId,
		ConnectorId:     int(req.ConnectorId),
		Status:          store.UnlockConnectorRequestStatusPending,
		CreatedAt:       s.clock.Now(),
	}

	err = s.store.SetUnlockConnectorRequest(r.Context(), csId, unlockReq)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// ChangeAvailability asks the charge station to change the availability of a connector
// or of the whole charge station. For an OCPP 1.6 or 2.0.1 charge station it queues a
// ChangeAvailability command and answers it. OCPP 1.6 has no EVSEs, so evseId is not
// used, and no connector is connector 0, the whole charge station. An OCPP 2.0.1 charge
// station gets the EVSE that the request names, with the connector when it names one
// too; a connector without an EVSE is looked up in the asset model
// (evseOfConnector201); neither is the whole charge station. Other charge stations get
// an availability change in the store.
func (s *Server) ChangeAvailability(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(ChangeAvailabilityRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version != transport.OcppVersion201 {
			payload := &ocpp16.ChangeAvailabilityJson{Type: ocpp16.ChangeAvailabilityJsonType(req.Type)}
			if req.ConnectorId != nil {
				payload.ConnectorId = *req.ConnectorId
			}
			return "ChangeAvailability", payload, nil
		}
		payload := &ocpp201.ChangeAvailabilityRequestJson{OperationalStatus: ocpp201.OperationalStatusEnumType(req.Type)}
		connectorId := 0
		if req.ConnectorId != nil {
			connectorId = *req.ConnectorId
		}
		if (req.EvseId != nil && *req.EvseId > 0) || connectorId > 0 {
			evseId, err := s.evseOfConnector201(r.Context(), csId, req.EvseId, connectorId)
			if err != nil {
				return "", nil, err
			}
			payload.Evse = &ocpp201.EVSEType{Id: evseId}
			if connectorId > 0 {
				payload.Evse.ConnectorId = &connectorId
			}
		}
		return "ChangeAvailability", payload, nil
	}) {
		return
	}

	changeAvailability := &store.ChargeStationChangeAvailability{
		ChargeStationId: csId,
		ConnectorId:     req.ConnectorId,
		EvseId:          req.EvseId,
		Type:            store.AvailabilityType(req.Type),
		Status:          store.AvailabilityStatusPending,
		SendAfter:       s.clock.Now(),
	}

	err := s.store.SetChargeStationChangeAvailability(r.Context(), csId, changeAvailability)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// Render implementations

func (r ResetRequest) Bind(_ *http.Request) error {
	return nil
}

// Render implementations

func (u UnlockConnectorRequest) Bind(_ *http.Request) error {
	return nil
}

// Render implementations

func (c ChangeAvailabilityRequest) Bind(r *http.Request) error {
	return nil
}
