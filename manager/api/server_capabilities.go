// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// errSecurityExtensionNotRecorded answers the operation that records the OCPP 1.6
// security extension of a charge station on a manager whose storage engine does not
// record it.
var errSecurityExtensionNotRecorded = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not record the security extension of a charge station",
}

// SetOcpp16SecurityExtension records whether the charge station speaks the certificate
// messages of the OCPP 1.6 security extension: true, false, or null for not known, which
// lets the manager find it out from the messages of the charge station again. The charge
// station is one that the caller may reach (AuthzMiddleware); one without auth details
// is answered like one that does not exist.
func (s *Server) SetOcpp16SecurityExtension(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(Ocpp16SecurityExtension)
	if !decodeBody(w, r, req) {
		return
	}

	err := s.store.SetOcpp16SecurityExtension(r.Context(), csId, req.Supported)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errSecurityExtensionNotRecorded)
	case errors.Is(err, store.ErrNotFound):
		_ = render.Render(w, r, ErrNotFound)
	default:
		renderInternalError(w, r, "recording the OCPP 1.6 security extension of a charge station", err)
	}
}

// nativeCertificateMessages reports whether the manager sends the charge station the
// certificate messages of the OCPP 1.6 security extension (InstallCertificate,
// ExtendedTriggerMessage) and not the Plug & Charge DataTransfer messages: the commands
// to the charge station go through the command queue (queueFor) and the charge station
// is recorded as speaking the extension. A charge station of which nothing is recorded
// gets the DataTransfer messages. When it cannot be found out the request is answered
// (500) and ok is false.
func (s *Server) nativeCertificateMessages(w http.ResponseWriter, r *http.Request, csId string) (native, ok bool) {
	queue, ok := s.useQueue(w, r, csId)
	if !ok || !queue {
		return false, ok
	}
	auth, err := s.store.LookupChargeStationAuth(r.Context(), csId)
	if err != nil {
		renderInternalError(w, r, "looking up the OCPP 1.6 security extension of a charge station", err)
		return false, false
	}
	return auth != nil && auth.Ocpp16SecurityExtension != nil && *auth.Ocpp16SecurityExtension, true
}
