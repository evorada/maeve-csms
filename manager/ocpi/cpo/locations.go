// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/ocpiurl"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// serveSyncInterval is how often a list of a module is recorded as a sync of the
// connection at most.
const serveSyncInterval = time.Minute

// mountLocations serves the locations module as SENDER.
func (s *Server) mountLocations(r chi.Router) {
	r.Get("/"+string(v221.ModuleLocations), s.listLocations)
	r.Get("/"+string(v221.ModuleLocations)+"/{locationId}", s.getLocation)
	r.Get("/"+string(v221.ModuleLocations)+"/{locationId}/{evseUid}", s.getEvse)
	r.Get("/"+string(v221.ModuleLocations)+"/{locationId}/{evseUid}/{connectorId}", s.getConnector)
}

// locationsEnabled answers 404 when the module is disabled on the connection.
func (s *Server) locationsEnabled(w http.ResponseWriter, conn *store.OcpiConnection) bool {
	if conn.ModuleEnabled(string(v221.ModuleLocations)) {
		return true
	}
	v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusClientError, "the locations module is disabled for this connection")
	return false
}

// listLocations answers a page of the locations of the party that the connection sees,
// ordered by their last update (the location index).
func (s *Server) listLocations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenant, party, conn := TenantFrom(ctx), PartyFrom(ctx), ConnectionFrom(ctx)
	if !s.locationsEnabled(w, conn) {
		return
	}
	req, err := v221.ParsePageRequest(r, s.deps.Config.DefaultLimit, s.deps.Config.MaxLimit)
	if err != nil {
		v221.WriteError(w, s.now(), v221.StatusInvalidParameters, err.Error())
		return
	}
	entries, total, err := s.deps.LocationIndex.ListOcpiLocationIndex(ctx, store.OcpiLocationIndexFilter{
		PartyRef:           party.Id,
		IncludeUnpublished: conn.Kind == store.OcpiConnectionKindInternal,
		UpdatedFrom:        req.DateFrom,
		UpdatedTo:          req.DateTo,
	}, req.Offset, req.Limit)
	if err != nil {
		s.internalError(w, r, "list the location index", err)
		return
	}
	data := []v221.Location{}
	for _, entry := range entries {
		loc, err := s.deps.Assets.GetAssetLocation(ctx, entry.LocationId)
		if err != nil {
			s.internalError(w, r, "read a location", err)
			return
		}
		if loc == nil || loc.OrgId != party.OrgId || loc.PartyRef != party.Id {
			slog.WarnContext(ctx, "ocpi: an entry of the location index has no location of the party", "location_id", entry.LocationId)
			continue
		}
		if !render.Visible(conn, loc) {
			continue
		}
		rendered, err := s.deps.Locations.Location(ctx, party, conn, loc)
		if err != nil {
			s.internalError(w, r, "render a location", err)
			return
		}
		data = append(data, *rendered)
	}

	self, err := url.Parse(ocpiurl.ModuleURL(ocpiurl.BaseURL(s.deps.Config.PublicURLTemplate, tenant, party), v221.ModuleLocations))
	if err != nil {
		s.internalError(w, r, "the URL of the locations module", err)
		return
	}
	self.RawQuery = r.URL.RawQuery
	v221.WritePageHeaders(w, self, req, total, len(entries))
	v221.WriteData(w, s.now(), data)
	s.recordServed(ctx, conn, v221.ModuleLocations)
}

// recordServed records a list as a sync of the module, once a minute per connection.
func (s *Server) recordServed(ctx context.Context, conn *store.OcpiConnection, module v221.ModuleID) {
	now := s.now()
	key := conn.Id + "/" + string(module)
	s.servedMu.Lock()
	if last, ok := s.servedAt[key]; ok && now.Sub(last) < serveSyncInterval {
		s.servedMu.Unlock()
		return
	}
	s.servedAt[key] = now
	s.servedMu.Unlock()
	if _, err := s.deps.Connections.RecordOcpiModuleSync(ctx, conn.Id, string(module), store.OcpiSyncServe, now, nil); err != nil {
		slog.WarnContext(ctx, "ocpi: record a sync of a module", "connection_id", conn.Id, "module", module, "error", err)
	}
}

// location returns the location with the OCPI id of the path when the connection sees
// it, else answers 404 with 2003.
func (s *Server) location(w http.ResponseWriter, r *http.Request) *store.AssetLocation {
	ctx := r.Context()
	party, conn := PartyFrom(ctx), ConnectionFrom(ctx)
	if !s.locationsEnabled(w, conn) {
		return nil
	}
	loc, err := s.deps.Assets.GetAssetLocationByOcpiId(ctx, party.Id, chi.URLParam(r, "locationId"))
	if err != nil {
		s.internalError(w, r, "read a location", err)
		return nil
	}
	if loc == nil || loc.OrgId != party.OrgId || !render.Visible(conn, loc) {
		v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusUnknownLocation, "Unknown location")
		return nil
	}
	return loc
}

// evse returns the EVSE of the location with the uid of the path, deleted or not, else
// answers 404 with 2003. An EVSE without a connector is not one that OCPI knows.
func (s *Server) evse(w http.ResponseWriter, r *http.Request, loc *store.AssetLocation) *store.AssetEvse {
	evses, err := s.deps.Assets.ListAssetEvsesIncludingDeleted(r.Context(), loc.Id)
	if err != nil {
		s.internalError(w, r, "read the EVSEs of a location", err)
		return nil
	}
	uid := chi.URLParam(r, "evseUid")
	for _, e := range evses {
		if e.Id == uid && len(e.Connectors) > 0 {
			return e
		}
	}
	v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusUnknownLocation, "Unknown location")
	return nil
}

func (s *Server) getLocation(w http.ResponseWriter, r *http.Request) {
	loc := s.location(w, r)
	if loc == nil {
		return
	}
	ctx := r.Context()
	rendered, err := s.deps.Locations.Location(ctx, PartyFrom(ctx), ConnectionFrom(ctx), loc)
	if err != nil {
		s.internalError(w, r, "render a location", err)
		return
	}
	v221.WriteData(w, s.now(), rendered)
}

func (s *Server) getEvse(w http.ResponseWriter, r *http.Request) {
	loc := s.location(w, r)
	if loc == nil {
		return
	}
	e := s.evse(w, r, loc)
	if e == nil {
		return
	}
	rendered, err := s.deps.Locations.Evse(r.Context(), ConnectionFrom(r.Context()), loc, e)
	if err != nil {
		s.internalError(w, r, "render an EVSE", err)
		return
	}
	v221.WriteData(w, s.now(), rendered)
}

func (s *Server) getConnector(w http.ResponseWriter, r *http.Request) {
	loc := s.location(w, r)
	if loc == nil {
		return
	}
	e := s.evse(w, r, loc)
	if e == nil {
		return
	}
	id := chi.URLParam(r, "connectorId")
	for _, c := range e.Connectors {
		if c.OcpiId == id {
			v221.WriteData(w, s.now(), s.deps.Locations.Connector(r.Context(), ConnectionFrom(r.Context()), c))
			return
		}
	}
	v221.WriteHTTPError(w, s.now(), http.StatusNotFound, v221.StatusUnknownLocation, "Unknown location")
}

// internalError logs the error and answers 3000 without its details.
func (s *Server) internalError(w http.ResponseWriter, r *http.Request, what string, err error) {
	slog.ErrorContext(r.Context(), "ocpi: "+what, "error", err)
	v221.WriteError(w, s.now(), v221.StatusServerError, "internal error")
}
