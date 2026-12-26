// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// pncVendorId is the vendor of the DataTransfer messages that carry the OCPP 2.0.1
// messages of ISO 15118 Plug & Charge to an OCPP 1.6 charge station.
const pncVendorId = "org.openchargealliance.iso15118pnc"

// TriggerChargeStation asks the charge station to send a message. For an OCPP 1.6
// charge station it queues a command and answers it: a TriggerMessage for the messages
// of OCPP 1.6, otherwise the OCPP 2.0.1 TriggerMessage in a Plug & Charge DataTransfer,
// as the trigger sync sends them. An OCPP 1.6 charge station that speaks the security
// extension (see nativeCertificateMessages) is asked for the request of its own
// certificate with an ExtendedTriggerMessage instead. An OCPP 2.0.1 charge station gets
// its own TriggerMessage (trigger201). Other charge stations get a trigger message in the
// store.
func (s *Server) TriggerChargeStation(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(ChargeStationTrigger)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	version, err := s.queueVersion(r.Context(), csId)
	if err != nil {
		renderInternalError(w, r, "finding out how to send a command", err)
		return
	}
	if version == transport.OcppVersion201 {
		if cmd := s.enqueueFor(w, r, csId, "TriggerMessage", trigger201(req)); cmd != nil {
			s.renderQueued(w, r, http.StatusCreated, cmd)
		}
		return
	}
	if version == transport.OcppVersion16 {
		native := false
		if req.Trigger == SignChargingStationCertificate {
			var ok bool
			if native, ok = s.nativeCertificateMessages(w, r, csId); !ok {
				return
			}
		}
		action, payload, err := triggerCommand(req, native)
		if err != nil {
			renderInternalError(w, r, "building the payload of a trigger", err)
			return
		}
		if cmd := s.enqueueFor(w, r, csId, action, payload); cmd != nil {
			s.renderQueued(w, r, http.StatusCreated, cmd)
		}
		return
	}

	err = s.store.SetChargeStationTriggerMessage(r.Context(), csId, &store.ChargeStationTriggerMessage{
		TriggerMessage: store.TriggerMessage(req.Trigger),
		ConnectorId:    req.ConnectorId,
		TriggerStatus:  store.TriggerStatusPending,
	})
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusCreated)
}

// trigger201 is the TriggerMessage of an OCPP 2.0.1 charge station for the trigger: the
// connector of the request is the EVSE, and DiagnosticsStatusNotification, a message of
// OCPP 1.6, is LogStatusNotification. A trigger that OCPP 2.0.1 does not have is refused
// by the schema of TriggerMessage.
func trigger201(req *ChargeStationTrigger) *ocpp201.TriggerMessageRequestJson {
	trigger := &ocpp201.TriggerMessageRequestJson{RequestedMessage: ocpp201.MessageTriggerEnumType(req.Trigger)}
	if req.Trigger == DiagnosticsStatusNotification {
		trigger.RequestedMessage = ocpp201.MessageTriggerEnumTypeLogStatusNotification
	}
	if req.ConnectorId != nil && *req.ConnectorId > 0 {
		trigger.Evse = &ocpp201.EVSEType{Id: *req.ConnectorId}
	}
	return trigger
}

// triggerCommand returns the OCPP 1.6 action and payload that ask a charge station for
// the message of the trigger. securityExtension says that the charge station speaks the
// certificate messages of the OCPP 1.6 security extension: the request of its own
// certificate is then asked for with an ExtendedTriggerMessage, which makes the charge
// station send a SignCertificate call. The request of a V2G certificate has no message in
// the extension and stays a Plug & Charge DataTransfer.
func triggerCommand(req *ChargeStationTrigger, securityExtension bool) (string, any, error) {
	switch req.Trigger {
	case BootNotification, DiagnosticsStatusNotification, FirmwareStatusNotification,
		Heartbeat, MeterValues, StatusNotification:
		return "TriggerMessage", &ocpp16.TriggerMessageJson{
			RequestedMessage: ocpp16.TriggerMessageJsonRequestedMessage(req.Trigger),
			ConnectorId:      req.ConnectorId,
		}, nil
	case SignChargingStationCertificate:
		if securityExtension {
			return "ExtendedTriggerMessage", &ocpp16.ExtendedTriggerMessageJson{
				RequestedMessage: ocpp16.ExtendedTriggerMessageJsonRequestedMessageSignChargePointCertificate,
				ConnectorId:      req.ConnectorId,
			}, nil
		}
	}

	trigger := &ocpp201.TriggerMessageRequestJson{
		RequestedMessage: ocpp201.MessageTriggerEnumType(req.Trigger),
	}
	if req.ConnectorId != nil {
		trigger.Evse = &ocpp201.EVSEType{Id: *req.ConnectorId}
	}
	data, err := json.Marshal(trigger)
	if err != nil {
		return "", nil, err
	}
	messageId, dataString := "TriggerMessage", string(data)
	return "DataTransfer", &ocpp16.DataTransferJson{
		VendorId:  pncVendorId,
		MessageId: &messageId,
		Data:      &dataString,
	}, nil
}

// Render implementations

func (c ChargeStationTrigger) Bind(r *http.Request) error {
	return nil
}
