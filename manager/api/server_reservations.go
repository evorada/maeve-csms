// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net/http"
	"sort"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// CreateReservation reserves a connector of the charge station for an idTag. A
// reservation id that a reservation of another charge station has is refused. For an
// OCPP 1.6 or 2.0.1 charge station it queues a ReserveNow command and answers it: the
// result handler of ReserveNow stores the reservation when the charge station accepts
// it. An OCPP 2.0.1 charge station gets the connector of the request as the EVSE (none
// for connector 0), the idTag as an idToken (tokenType201) and the parentIdTag as a
// Central groupIdToken. Other charge stations get the reservation in the store at once.
func (s *Server) CreateReservation(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(ReservationRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	// reservation ids are shared by all charge stations: a reservation of another
	// charge station, which may belong to another org, is never replaced
	existing, err := s.store.GetReservation(r.Context(), int(req.ReservationId))
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}
	if existing != nil && existing.ChargeStationId != csId {
		_ = render.Render(w, r, ErrConflict("reservation id already in use"))
		return
	}

	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version != transport.OcppVersion201 {
			return "ReserveNow", &ocpp16.ReserveNowJson{
				ConnectorId:   int(req.ConnectorId),
				ExpiryDate:    ocppDateTime(req.ExpiryDate),
				IdTag:         req.IdTag,
				ParentIdTag:   req.ParentIdTag,
				ReservationId: int(req.ReservationId),
			}, nil
		}
		idToken, err := s.idToken201(r.Context(), req.IdTag)
		if err != nil {
			return "", nil, err
		}
		payload := &ocpp201.ReserveNowRequestJson{
			Id:             int(req.ReservationId),
			ExpiryDateTime: ocppDateTime(req.ExpiryDate),
			IdToken:        idToken,
		}
		if req.ConnectorId > 0 {
			evseId := int(req.ConnectorId)
			payload.EvseId = &evseId
		}
		if req.ParentIdTag != nil {
			payload.GroupIdToken = &ocpp201.IdTokenType{IdToken: *req.ParentIdTag, Type: ocpp201.IdTokenEnumTypeCentral}
		}
		return "ReserveNow", payload, nil
	}) {
		return
	}
	if s.refusedUnlessChargingAllowed(w, r, csId) {
		return
	}

	// Build reservation
	reservation := &store.Reservation{
		ReservationId:   int(req.ReservationId),
		ChargeStationId: csId,
		ConnectorId:     int(req.ConnectorId),
		IdTag:           req.IdTag,
		ExpiryDate:      req.ExpiryDate,
		Status:          store.ReservationStatusAccepted, // Initial status
		CreatedAt:       s.clock.Now(),
	}

	if req.ParentIdTag != nil {
		reservation.ParentIdTag = req.ParentIdTag
	}

	// Store the reservation
	err = s.store.CreateReservation(r.Context(), reservation)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	// Return 202 Accepted - actual OCPP command will be sent asynchronously
	w.WriteHeader(http.StatusAccepted)
}

// CancelReservation cancels a reservation of the charge station. For an OCPP 1.6 or 2.0.1
// charge station it queues a CancelReservation command and answers it: the result handler of
// CancelReservation cancels the reservation in the store when the charge station
// accepts. Other charge stations get the reservation cancelled in the store at once.
func (s *Server) CancelReservation(w http.ResponseWriter, r *http.Request, csId string, reservationId int32) {
	// Check if the reservation exists
	reservation, err := s.store.GetReservation(r.Context(), int(reservationId))
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}
	if reservation == nil {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	// Verify the reservation belongs to the specified charge station
	if reservation.ChargeStationId != csId {
		_ = render.Render(w, r, ErrNotFound)
		return
	}

	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version != transport.OcppVersion201 {
			return "CancelReservation", &ocpp16.CancelReservationJson{ReservationId: int(reservationId)}, nil
		}
		return "CancelReservation", &ocpp201.CancelReservationRequestJson{ReservationId: int(reservationId)}, nil
	}) {
		return
	}

	// Cancel the reservation
	err = s.store.CancelReservation(r.Context(), int(reservationId))
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	// Return 202 Accepted - actual OCPP command will be sent asynchronously
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) ListReservations(w http.ResponseWriter, r *http.Request, csId string, params ListReservationsParams) {
	// Default status filter is "active"
	statusFilter := "active"
	if params.Status != nil {
		statusFilter = string(*params.Status)
	}

	var reservations []*store.Reservation
	var err error

	switch statusFilter {
	case "active":
		// Get active reservations (accepted status, not expired)
		reservations, err = s.store.GetActiveReservations(r.Context(), csId)
		if err != nil {
			_ = render.Render(w, r, ErrInternalError(err))
			return
		}
	case "all":
		// For "all", we still use GetActiveReservations as the primary method
		// In a real implementation, you might want a separate store method
		reservations, err = s.store.GetActiveReservations(r.Context(), csId)
		if err != nil {
			_ = render.Render(w, r, ErrInternalError(err))
			return
		}
		// Note: This is a simplified implementation
		// A full implementation might need a GetAllReservations method
	case "expired":
		// For expired, we'd need a separate query
		// For now, return empty list as a placeholder
		reservations = []*store.Reservation{}
	default:
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("invalid status filter: %s", statusFilter)))
		return
	}

	// Sort by reservation ID for deterministic ordering
	sort.Slice(reservations, func(i, j int) bool {
		return reservations[i].ReservationId < reservations[j].ReservationId
	})

	// Convert to API response format
	response := &ReservationList{
		Reservations: make([]ReservationResponse, 0, len(reservations)),
	}

	for _, res := range reservations {
		createdAt := res.CreatedAt
		apiRes := ReservationResponse{
			ReservationId: int32(res.ReservationId),
			ConnectorId:   int32(res.ConnectorId),
			ExpiryDate:    res.ExpiryDate,
			IdTag:         res.IdTag,
			Status:        ReservationResponseStatus(res.Status),
			CreatedAt:     &createdAt,
		}
		if res.ParentIdTag != nil {
			apiRes.ParentIdTag = res.ParentIdTag
		}
		response.Reservations = append(response.Reservations, apiRes)
	}

	_ = render.Render(w, r, response)
}

// Render implementations

func (r ReservationRequest) Bind(req *http.Request) error {
	return nil
}

// Render implementations

func (r ReservationList) Render(w http.ResponseWriter, req *http.Request) error {
	return nil
}
