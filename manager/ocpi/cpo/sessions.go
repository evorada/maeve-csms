// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/ocpiurl"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// mountSessions serves the sessions and the cdrs modules as SENDER.
func (s *Server) mountSessions(r chi.Router) {
	r.Get("/"+string(v221.ModuleSessions), s.listSessions)
	r.Put("/"+string(v221.ModuleSessions)+"/{sessionId}/charging_preferences", s.putChargingPreferences)
	r.Get("/"+string(v221.ModuleCdrs), s.listCdrs)
}

// moduleEnabled answers 404 when the module is disabled on the connection.
func (s *Server) moduleEnabled(w http.ResponseWriter, conn *store.OcpiConnection, module v221.ModuleID) bool {
	if conn.ModuleEnabled(string(module)) {
		return true
	}
	v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusClientError, "the "+string(module)+" module is disabled for this connection")
	return false
}

// objectFilter selects the sessions or CDRs that the peer of the request sees: those of
// the EMSP roles of a direct or internal connection, also when they came through an
// earlier connection of the peer; through a hub those of the hub connection, for the
// party of the OCPI-from headers when the request has them. ok is false when the peer
// sees none.
func objectFilter(r *http.Request, party *store.OcpiTenantParty, conn *store.OcpiConnection) (f store.OcpiObjectFilter, ok bool) {
	f = store.OcpiObjectFilter{PartyRef: party.Id}
	if conn.Kind == store.OcpiConnectionKindHub {
		f.ConnectionId = &conn.Id
		if country, partyId, _ := headerPair(r.Header, peer.HeaderFromCountryCode, peer.HeaderFromPartyId); country != "" {
			f.EmspParties = []store.OcpiPartyCode{{CountryCode: country, PartyId: partyId}}
		}
		return f, true
	}
	f.EmspParties = push.EmspParties(conn)
	return f, len(f.EmspParties) > 0
}

// sees reports whether the peer of the request sees the session or CDR of the eMSP on the
// connection.
func sees(f store.OcpiObjectFilter, partyRef, connectionId, countryCode, partyId string) bool {
	if partyRef != f.PartyRef || (f.ConnectionId != nil && *f.ConnectionId != connectionId) {
		return false
	}
	if len(f.EmspParties) == 0 {
		return true
	}
	for _, e := range f.EmspParties {
		if e.CountryCode == countryCode && e.PartyId == partyId {
			return true
		}
	}
	return false
}

// listSessions answers a page of the sessions of the party that the peer sees, ordered by
// their last update, as they were stored.
func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	s.listObjects(w, r, v221.ModuleSessions, func(f store.OcpiObjectFilter, req v221.PageRequest) ([]json.RawMessage, int64, error) {
		recs, total, err := s.deps.Sessions.ListOcpiSessions(r.Context(), f, req.Offset, req.Limit)
		data := make([]json.RawMessage, len(recs))
		for i, rec := range recs {
			data[i] = rec.Data
		}
		return data, total, err
	})
}

// listCdrs answers a page of the CDRs of the party that the peer sees, ordered by their
// last update, as they were stored.
func (s *Server) listCdrs(w http.ResponseWriter, r *http.Request) {
	s.listObjects(w, r, v221.ModuleCdrs, func(f store.OcpiObjectFilter, req v221.PageRequest) ([]json.RawMessage, int64, error) {
		recs, total, err := s.deps.Cdrs.ListOcpiCdrs(r.Context(), f, req.Offset, req.Limit)
		data := make([]json.RawMessage, len(recs))
		for i, rec := range recs {
			data[i] = rec.Data
		}
		return data, total, err
	})
}

type listFunc func(f store.OcpiObjectFilter, req v221.PageRequest) ([]json.RawMessage, int64, error)

func (s *Server) listObjects(w http.ResponseWriter, r *http.Request, module v221.ModuleID, list listFunc) {
	ctx := r.Context()
	party, conn := PartyFrom(ctx), ConnectionFrom(ctx)
	if !s.moduleEnabled(w, conn, module) {
		return
	}
	req, err := v221.ParsePageRequest(r, s.deps.Config.DefaultLimit, s.deps.Config.MaxLimit)
	if err != nil {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, err.Error())
		return
	}
	data, total := []json.RawMessage{}, int64(0)
	if f, ok := objectFilter(r, party, conn); ok {
		f.UpdatedFrom, f.UpdatedTo = req.DateFrom, req.DateTo
		if data, total, err = list(f, req); err != nil {
			s.internalError(w, r, "list the "+string(module), err)
			return
		}
	}
	s.writePage(w, r, module, req, total, len(data), data)
}

// writePage answers a page of a list of the module: returned of its total objects.
func (s *Server) writePage(w http.ResponseWriter, r *http.Request, module v221.ModuleID, req v221.PageRequest, total int64, returned int, data any) {
	ctx := r.Context()
	self, err := url.Parse(ocpiurl.ModuleURL(ocpiurl.BaseURL(s.deps.Config.PublicURLTemplate, TenantFrom(ctx), PartyFrom(ctx)), module))
	if err != nil {
		s.internalError(w, r, "the URL of the "+string(module)+" module", err)
		return
	}
	self.RawQuery = r.URL.RawQuery
	v221.WritePageHeaders(w, self, req, total, returned)
	v221.WriteData(w, s.now(), data)
	s.recordServed(ctx, ConnectionFrom(ctx), module)
}

// putChargingPreferences answers NOT_POSSIBLE for a session of the peer: smart charging
// preferences are not supported. A session that the peer does not see is unknown.
func (s *Server) putChargingPreferences(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	party, conn := PartyFrom(ctx), ConnectionFrom(ctx)
	if !s.moduleEnabled(w, conn, v221.ModuleSessions) {
		return
	}
	var prefs v221.ChargingPreferences
	if err := json.NewDecoder(r.Body).Decode(&prefs); err != nil || prefs.ProfileType == "" {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, "the body is not charging preferences")
		return
	}
	rec, err := s.deps.Sessions.GetOcpiSession(ctx, chi.URLParam(r, "sessionId"))
	if err != nil {
		s.internalError(w, r, "read a session", err)
		return
	}
	f, ok := objectFilter(r, party, conn)
	if rec == nil || !ok || !sees(f, rec.PartyRef, rec.ConnectionId, rec.EmspCountryCode, rec.EmspPartyId) {
		v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusUnknownLocation, "Unknown session")
		return
	}
	v221.WriteData(w, s.now(), v221.ChargingPreferencesNotPossible)
}
