// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// mountHubClientInfo serves the hubclientinfo module as RECEIVER: a hub sends the parties
// that are connected to it. It is a configuration module: no routing headers.
func (s *Server) mountHubClientInfo(r chi.Router) {
	const path = "/" + string(v221.ModuleHubClientInfo) + "/{countryCode}/{partyId}"
	r.Get(path, s.getClientInfo)
	r.Put(path, s.putClientInfo)
}

// clientInfoPath reads the codes of the URL, in capital letters; it answers and returns
// false when the peer is no hub or the module is disabled.
func (s *Server) clientInfoPath(w http.ResponseWriter, r *http.Request) (countryCode, partyId string, ok bool) {
	conn := ConnectionFrom(r.Context())
	if conn.Kind != store.OcpiConnectionKindHub {
		v221.WriteError(w, s.now(), v221.StatusClientError, "not a hub connection")
		return "", "", false
	}
	if !s.moduleEnabled(w, conn, v221.ModuleHubClientInfo) {
		return "", "", false
	}
	return strings.ToUpper(chi.URLParam(r, "countryCode")), strings.ToUpper(chi.URLParam(r, "partyId")), true
}

// getClientInfo answers a party of the hub as the hub sent it, one with several roles as
// EMSP first.
func (s *Server) getClientInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	countryCode, partyId, ok := s.clientInfoPath(w, r)
	if !ok {
		return
	}
	conn := ConnectionFrom(ctx)
	party, err := s.deps.Connections.GetOcpiHubParty(ctx, conn.Id, countryCode, partyId, "")
	if err != nil {
		s.internalError(w, r, "read a party of a hub", err)
		return
	}
	if party == nil {
		v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusUnknownLocation, "Unknown party")
		return
	}
	v221.WriteData(w, s.now(), hubs.ToOcpi(party))
	s.recordServed(ctx, conn, v221.ModuleHubClientInfo)
}

// putClientInfo stores a party of the hub. One that is older than the stored one changes
// nothing and is answered as a success: the hub has nothing to send again.
func (s *Server) putClientInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	countryCode, partyId, ok := s.clientInfoPath(w, r)
	if !ok {
		return
	}
	var body json.RawMessage
	if !s.decodeJSON(w, r, &body) {
		return
	}
	conn := ConnectionFrom(ctx)
	party, err := hubs.FromPeer(conn, body, s.now())
	if err != nil {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "the body: "+err.Error())
		return
	}
	if party.CountryCode != countryCode || party.PartyId != partyId {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "country_code and party_id must be those of the URL")
		return
	}
	if _, err := s.deps.Connections.SetOcpiHubParty(ctx, party); err != nil {
		s.internalError(w, r, "store a party of a hub", err)
		return
	}
	v221.WriteData(w, s.now(), nil)
	s.recordServed(ctx, conn, v221.ModuleHubClientInfo)
}
