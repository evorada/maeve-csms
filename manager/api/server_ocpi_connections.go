// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The OCPI connection operations (/ocpi/parties, /ocpi/connections) of multi-party OCPI.
// Reading needs cpms.roaming.read, the rest cpms.roaming.write. A suspended tenant cannot
// create or register a connection (403 tenant_suspended); it keeps listing, changing,
// rotating and closing the connections it has, and they keep working. No answer holds a
// token but token A in the answer to a create.

// WithOcpiConnections sets the service of the OCPI connection operations. Without it, or
// with nil (OCPI is not multi-party), they answer 404.
func WithOcpiConnections(service *connections.Service) ServerOption {
	return func(s *Server) {
		s.ocpiConnections = service
	}
}

// ListOcpiParties answers the parties of the requested org, or of the org of the caller.
func (s *Server) ListOcpiParties(w http.ResponseWriter, r *http.Request, params ListOcpiPartiesParams) {
	if !s.ocpiConnectionsAvailable(w, r) {
		return
	}
	orgId, ok := s.scopedOrg(w, r, params.OrgId)
	if !ok {
		return
	}
	parties, err := s.ocpiConnections.ListParties(r.Context(), orgId)
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	list := OcpiPartyList{Items: make([]OcpiParty, len(parties))}
	for i, p := range parties {
		list.Items[i] = OcpiParty{
			Id: p.Id, OrgId: p.OrgId, CountryCode: p.CountryCode, PartyId: p.PartyId, Internal: p.Internal,
			Status: OcpiPartyStatus(p.Status), Name: p.BusinessDetails.Name, BaseUrl: p.BaseURL, VersionsUrl: p.VersionsURL,
		}
	}
	render.JSON(w, r, list)
}

// ListOcpiConnections answers the connections of the party.
func (s *Server) ListOcpiConnections(w http.ResponseWriter, r *http.Request, partyRef string) {
	party, ok := s.visibleOcpiParty(w, r, partyRef)
	if !ok {
		return
	}
	conns, err := s.ocpiConnections.List(r.Context(), party.OrgId, &party.Id)
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	list := OcpiConnectionList{Items: make([]OcpiConnection, len(conns))}
	for i, c := range conns {
		list.Items[i] = apiOcpiConnection(c, nil)
	}
	render.JSON(w, r, list)
}

// CreateOcpiConnection creates a pending connection of the party and answers with it,
// token A and the versions URL of the party.
func (s *Server) CreateOcpiConnection(w http.ResponseWriter, r *http.Request, partyRef string) {
	party, ok := s.writableOcpiParty(w, r, partyRef)
	if !ok {
		return
	}
	in := new(OcpiConnectionCreate)
	if !decodeBody(w, r, in) {
		return
	}
	conn, tokenA, versionsURL, err := s.ocpiConnections.Create(r.Context(), connections.CreateInput{
		OrgId: party.OrgId, PartyRef: party.Id, Name: in.Name, Kind: store.OcpiConnectionKind(in.Kind), Purpose: purposeOf(in.Purpose),
	})
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	slog.Info("ocpi connection created", "orgId", conn.OrgId, "partyRef", conn.PartyRef, "connectionId", conn.Id)
	w.Header().Set("Location", BasePath+"/ocpi/connections/"+conn.Id)
	render.Status(r, http.StatusCreated)
	render.JSON(w, r, OcpiConnectionCreated{Connection: apiOcpiConnection(conn, nil), TokenA: tokenA, VersionsUrl: versionsURL})
}

// RegisterOcpiConnection registers the party with a peer and answers with the connected
// connection, or 502 when the registration failed: the connection is then kept as failed.
func (s *Server) RegisterOcpiConnection(w http.ResponseWriter, r *http.Request, partyRef string) {
	party, ok := s.writableOcpiParty(w, r, partyRef)
	if !ok {
		return
	}
	in := new(OcpiConnectionRegister)
	if !decodeBody(w, r, in) {
		return
	}
	conn, err := s.ocpiConnections.Register(r.Context(), connections.RegisterInput{
		CreateInput: connections.CreateInput{
			OrgId: party.OrgId, PartyRef: party.Id, Name: in.Name, Kind: store.OcpiConnectionKind(in.Kind), Purpose: purposeOf(in.Purpose),
		},
		PeerVersionsURL: in.PeerVersionsUrl, PeerToken: in.PeerToken,
	})
	var refused *connections.Error
	if errors.As(err, &refused) && refused.HTTPStatus == http.StatusBadGateway && conn != nil {
		_ = render.Render(w, r, errBadGateway(fmt.Sprintf("%s; connection %s is kept as failed", refused.Message, conn.Id)))
		return
	}
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	slog.Info("ocpi connection registered", "orgId", conn.OrgId, "partyRef", conn.PartyRef, "connectionId", conn.Id)
	w.Header().Set("Location", BasePath+"/ocpi/connections/"+conn.Id)
	render.Status(r, http.StatusCreated)
	render.JSON(w, r, apiOcpiConnection(conn, nil))
}

// GetOcpiConnection answers the connection with the syncs of its modules.
func (s *Server) GetOcpiConnection(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID) {
	visible, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	conn, syncs, err := s.ocpiConnections.Get(r.Context(), visible.OrgId, visible.Id)
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	modules := make([]OcpiModuleSync, len(syncs))
	for i, sync := range syncs {
		modules[i] = OcpiModuleSync{
			Module: sync.Module, Direction: string(sync.Direction), LastSuccessAt: sync.LastSuccessAt, LastFailureAt: sync.LastFailureAt,
			LastError: sync.LastError, ConsecutiveFailures: sync.ConsecutiveFailures,
		}
	}
	render.JSON(w, r, apiOcpiConnection(conn, &modules))
}

// UpdateOcpiConnection renames the connection, sets its disabled modules, or suspends or
// resumes it.
func (s *Server) UpdateOcpiConnection(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID) {
	visible, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	in := new(OcpiConnectionUpdate)
	if !decodeBody(w, r, in) {
		return
	}
	conn, err := s.ocpiConnections.Update(r.Context(), visible.OrgId, visible.Id, connections.UpdateInput{
		Name: in.Name, DisabledModules: in.DisabledModules, Suspended: in.Suspended,
	})
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	render.JSON(w, r, apiOcpiConnection(conn, nil))
}

// DeleteOcpiConnection closes the connection, telling its peer first when it is registered.
func (s *Server) DeleteOcpiConnection(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID) {
	visible, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	conn, err := s.ocpiConnections.Unregister(r.Context(), visible.OrgId, visible.Id)
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	slog.Info("ocpi connection closed", "orgId", conn.OrgId, "connectionId", conn.Id)
	render.JSON(w, r, apiOcpiConnection(conn, nil))
}

// RotateOcpiConnectionToken gives the peer a new token and takes its new one.
func (s *Server) RotateOcpiConnectionToken(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID) {
	visible, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	conn, err := s.ocpiConnections.RotateToken(r.Context(), visible.OrgId, visible.Id)
	if err != nil {
		renderOcpiConnectionError(w, r, err)
		return
	}
	slog.Info("ocpi connection tokens rotated", "orgId", conn.OrgId, "connectionId", conn.Id)
	render.JSON(w, r, apiOcpiConnection(conn, nil))
}

// ocpiConnectionsAvailable reports whether the manager runs multi-party OCPI; when it
// does not the request is answered (404).
func (s *Server) ocpiConnectionsAvailable(w http.ResponseWriter, r *http.Request) bool {
	if s.ocpiConnections == nil {
		_ = render.Render(w, r, ErrNotFound)
		return false
	}
	return true
}

// visibleOcpiParty returns the party when it exists and the caller reaches its org.
// Otherwise the request is answered (404, like a party that does not exist) and false
// is reported.
func (s *Server) visibleOcpiParty(w http.ResponseWriter, r *http.Request, partyRef string) (*store.OcpiTenantParty, bool) {
	if !s.ocpiConnectionsAvailable(w, r) {
		return nil, false
	}
	p, ok := s.caller(w, r)
	if !ok {
		return nil, false
	}
	party, err := s.ocpiConnections.Parties.GetOcpiTenantParty(r.Context(), partyRef)
	if err != nil {
		renderOcpiConnectionError(w, r, fmt.Errorf("read ocpi party %s: %w", partyRef, err))
		return nil, false
	}
	if party == nil {
		_ = render.Render(w, r, ErrNotFound)
		return nil, false
	}
	if !s.ocpiInScope(w, r, p, party.OrgId) {
		return nil, false
	}
	return party, true
}

// writableOcpiParty is visibleOcpiParty for a new connection: a party of a suspended
// tenant is answered 403 tenant_suspended.
func (s *Server) writableOcpiParty(w http.ResponseWriter, r *http.Request, partyRef string) (*store.OcpiTenantParty, bool) {
	party, ok := s.visibleOcpiParty(w, r, partyRef)
	if !ok {
		return nil, false
	}
	if err := s.scoper.CheckWritable(r.Context(), party.OrgId); err != nil {
		renderNotWritable(w, r, err)
		return nil, false
	}
	return party, true
}

// visibleOcpiConnection returns the connection when it exists and the caller reaches its
// org. Otherwise the request is answered (404, like a connection that does not exist)
// and false is reported.
func (s *Server) visibleOcpiConnection(w http.ResponseWriter, r *http.Request, id string) (*store.OcpiConnection, bool) {
	if !s.ocpiConnectionsAvailable(w, r) {
		return nil, false
	}
	p, ok := s.caller(w, r)
	if !ok {
		return nil, false
	}
	conn, err := s.ocpiConnections.Connections.GetOcpiConnection(r.Context(), id)
	if err != nil {
		renderOcpiConnectionError(w, r, fmt.Errorf("read ocpi connection %s: %w", id, err))
		return nil, false
	}
	if conn == nil {
		_ = render.Render(w, r, ErrNotFound)
		return nil, false
	}
	if !s.ocpiInScope(w, r, p, conn.OrgId) {
		return nil, false
	}
	return conn, true
}

func (s *Server) ocpiInScope(w http.ResponseWriter, r *http.Request, p *tenancy.Principal, orgId string) bool {
	inScope, err := s.scoper.InScope(r.Context(), p, orgId)
	if err != nil {
		renderScopeError(w, r, err)
		return false
	}
	if !inScope {
		_ = render.Render(w, r, ErrNotFound)
		return false
	}
	return true
}

// renderOcpiConnectionError answers an OCPI connection operation that failed with err: a
// refusal of the service with its status, anything else 500 with the reason in the log.
func renderOcpiConnectionError(w http.ResponseWriter, r *http.Request, err error) {
	var refused *connections.Error
	switch {
	case errors.As(err, &refused):
		switch refused.HTTPStatus {
		case http.StatusBadRequest:
			_ = render.Render(w, r, ErrInvalidRequest(refused))
		case http.StatusNotFound:
			_ = render.Render(w, r, ErrNotFound)
		case http.StatusBadGateway:
			_ = render.Render(w, r, errBadGateway(refused.Message))
		default:
			_ = render.Render(w, r, ErrConflict(refused.Message))
		}
	case errors.Is(err, store.ErrNotFound):
		// deleted by another request between the read and the write of this one
		_ = render.Render(w, r, ErrNotFound)
	default:
		slog.Error("ocpi connection operation", "method", r.Method, "path", r.URL.Path, "err", err)
		_ = render.Render(w, r, errInternal)
	}
}

// errBadGateway answers an operation that a peer made fail.
func errBadGateway(msg string) render.Renderer {
	return &ErrResponse{
		HTTPStatusCode: http.StatusBadGateway,
		StatusText:     http.StatusText(http.StatusBadGateway),
		ErrorText:      msg,
	}
}

func purposeOf(p *OcpiConnectionPurpose) store.OcpiConnectionPurpose {
	if p == nil {
		return ""
	}
	return store.OcpiConnectionPurpose(*p)
}

// apiOcpiConnection is the connection without its tokens.
func apiOcpiConnection(c *store.OcpiConnection, modules *[]OcpiModuleSync) OcpiConnection {
	roles := make([]OcpiPeerRole, len(c.PeerRoles))
	for i, role := range c.PeerRoles {
		roles[i] = OcpiPeerRole{Role: role.Role, CountryCode: role.CountryCode, PartyId: role.PartyId}
		if role.BusinessDetails != nil {
			roles[i].Name = role.BusinessDetails.Name
		}
	}
	endpoints := make([]OcpiPeerEndpoint, len(c.PeerEndpoints))
	for i, e := range c.PeerEndpoints {
		endpoints[i] = OcpiPeerEndpoint{Identifier: e.Identifier, Role: e.Role, Url: e.Url}
	}
	return OcpiConnection{
		Id: c.Id, OrgId: c.OrgId, PartyRef: c.PartyRef, Name: c.Name, Kind: OcpiConnectionKind(c.Kind),
		Purpose: OcpiConnectionPurpose(c.Purpose), Status: OcpiConnectionStatus(c.Status), InitiatedBy: OcpiConnectionInitiatedBy(c.InitiatedBy),
		Version: c.Version, PeerVersionsUrl: c.PeerVersionsUrl, PeerRoles: roles, PeerEndpoints: endpoints,
		DisabledModules: append([]string{}, c.DisabledModules...), LastError: c.LastError, RegisteredAt: c.RegisteredAt,
		CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, Modules: modules,
	}
}
