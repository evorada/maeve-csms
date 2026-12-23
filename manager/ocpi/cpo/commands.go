// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// postCommand takes a command of an eMSP (commands module, RECEIVER). The answer says
// whether the charge station gets it; what the station does goes to the response_url.
func (s *Server) postCommand(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	conn := ConnectionFrom(ctx)
	if !s.moduleEnabled(w, conn, v221.ModuleCommands) {
		return
	}
	var body json.RawMessage
	if !s.decodeJSON(w, r, &body) {
		return
	}
	country, party := PeerPartyFrom(ctx)
	response, err := s.deps.Commands.Handle(ctx, commands.Request{Tenant: TenantFrom(ctx), Party: PartyFrom(ctx), Connection: conn,
		From: store.OcpiPartyCode{CountryCode: country, PartyId: party}, Command: v221.CommandType(chi.URLParam(r, "command")), Body: body})
	var invalid *commands.InvalidError
	switch {
	case errors.As(err, &invalid):
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, invalid.Message)
	case errors.Is(err, commands.ErrUnknownLocation):
		v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusUnknownLocation, "Unknown location, EVSE or connector")
	case err != nil:
		s.internalError(w, r, "handle a command", err)
	default:
		v221.WriteData(w, s.now(), response)
		s.recordServed(ctx, conn, v221.ModuleCommands)
	}
}
