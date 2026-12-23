// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/tokens"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The operations of the modules of the OCPI connections: sync a module, list the queued
// pushes and retry a failed one, list the tokens of the peer and the parties of a hub.
// They work for a suspended tenant too: roaming is charging.

const (
	defaultOcpiPushLimit = 100
	defaultOcpiPageLimit = 100
)

// WithOcpiSyncers sets what the sync operation runs, one per module. The modules that are
// pushed have none when the pushes are off, and their sync answers 409.
func WithOcpiSyncers(syncers ...push.Syncer) ServerOption {
	return func(s *Server) {
		s.ocpiSyncers = map[string]push.Syncer{}
		for _, syncer := range syncers {
			s.ocpiSyncers[string(syncer.Module())] = syncer
		}
	}
}

// SyncOcpiConnection queues a push of every object of the module that the connection
// sees, or pulls the tokens of the peer or the parties of the hub.
func (s *Server) SyncOcpiConnection(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID) {
	conn, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	in := new(OcpiSyncRequest)
	if !decodeBody(w, r, in) {
		return
	}
	module := string(in.Module)
	syncer := s.ocpiSyncers[module]
	pulled := in.Module == OcpiSyncModuleTokens || in.Module == OcpiSyncModuleHubclientinfo
	switch {
	case !pulled && !slices.Contains([]OcpiSyncRequestModule{OcpiSyncModuleLocations, OcpiSyncModuleTariffs, OcpiSyncModuleCdrs}, in.Module):
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("unknown module %q", module)))
		return
	case syncer == nil && !pulled:
		_ = render.Render(w, r, ErrConflict("the pushes to the peers are off ([ocpi.push] enabled = false)"))
		return
	case syncer == nil:
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("the module %s cannot be synced", module)))
		return
	case conn.Status != store.OcpiConnectionStatusConnected:
		_ = render.Render(w, r, ErrConflict(fmt.Sprintf("the connection is %s, not connected", conn.Status)))
		return
	case in.Module == OcpiSyncModuleTokens && !tokens.Offered(conn):
		_ = render.Render(w, r, ErrConflict("the peer does not offer its tokens, or the module is disabled"))
		return
	case in.Module == OcpiSyncModuleHubclientinfo && !hubs.Offered(conn):
		_ = render.Render(w, r, ErrConflict("the peer is not a hub that offers the list of its parties, or the module is disabled"))
		return
	case !pulled && !push.Receives(conn, v221.ModuleID(module)):
		_ = render.Render(w, r, ErrConflict(fmt.Sprintf("the peer does not take the module %s, or it is disabled", module)))
		return
	}
	n, err := syncer.Sync(r.Context(), conn)
	if err != nil && pulled {
		// logged by the pull
		_ = render.Render(w, r, errBadGateway("the list of the peer was not pulled: the modules of the connection say why"))
		return
	}
	if err != nil {
		slog.Error("ocpi sync", "connectionId", conn.Id, "module", module, "enqueued", n, "err", err)
		_ = render.Render(w, r, errInternal)
		return
	}
	slog.Info("ocpi sync", "orgId", conn.OrgId, "connectionId", conn.Id, "module", module, "enqueued", n)
	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, OcpiSyncResult{Module: module, Enqueued: n})
}

// ListOcpiConnectionTokens answers a page of the tokens that the peer of the connection
// sent, with their number in X-Total-Count.
func (s *Server) ListOcpiConnectionTokens(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID, params ListOcpiConnectionTokensParams) {
	conn, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	offset, limit, ok := ocpiPage(w, r, params.Offset, params.Limit)
	if !ok {
		return
	}
	page, total, err := s.ocpiConnections.Tokens.ListOcpiTokens(r.Context(), conn.Id, offset, limit)
	if err != nil {
		renderOcpiConnectionError(w, r, fmt.Errorf("list the tokens of %s: %w", conn.Id, err))
		return
	}
	list := OcpiTokenList{Items: make([]OcpiToken, len(page))}
	for i, t := range page {
		list.Items[i] = OcpiToken{
			CountryCode: t.CountryCode, PartyId: t.PartyId, Uid: t.Uid, Type: OcpiTokenType(t.Type), ContractId: t.ContractId,
			VisualNumber: t.VisualNumber, Issuer: t.Issuer, GroupId: t.GroupId, Valid: t.Valid,
			Whitelist: OcpiTokenWhitelist(t.Whitelist), LastUpdated: t.LastUpdated,
		}
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	render.JSON(w, r, list)
}

// ListOcpiConnectionHubParties answers a page of the parties that are connected to the
// hub of the connection, with their number in X-Total-Count; a peer that is no hub has
// none.
func (s *Server) ListOcpiConnectionHubParties(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID, params ListOcpiConnectionHubPartiesParams) {
	conn, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	offset, limit, ok := ocpiPage(w, r, params.Offset, params.Limit)
	if !ok {
		return
	}
	page, total, err := s.ocpiConnections.Connections.ListOcpiHubParties(r.Context(), conn.Id, offset, limit)
	if err != nil {
		renderOcpiConnectionError(w, r, fmt.Errorf("list the parties of the hub %s: %w", conn.Id, err))
		return
	}
	list := OcpiHubPartyList{Items: make([]OcpiHubParty, len(page))}
	for i, p := range page {
		list.Items[i] = OcpiHubParty{CountryCode: p.CountryCode, PartyId: p.PartyId, Role: OcpiHubPartyRole(p.Role),
			Status: OcpiHubPartyStatus(p.Status), LastUpdated: p.LastUpdated}
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	render.JSON(w, r, list)
}

// ocpiPage reads the page that a list is asked for; it answers 400 and returns false when
// it is not valid.
func ocpiPage(w http.ResponseWriter, r *http.Request, offsetParam, limitParam *int) (offset, limit int, ok bool) {
	limit = defaultOcpiPageLimit
	if offsetParam != nil {
		offset = *offsetParam
	}
	if limitParam != nil {
		limit = *limitParam
	}
	if offset < 0 || limit < 1 || limit > 500 {
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("offset must not be negative (%d) and limit between 1 and 500 (%d)", offset, limit)))
		return 0, 0, false
	}
	return offset, limit, true
}

// ListOcpiConnectionPushes answers the queued pushes of the connection, oldest first.
func (s *Server) ListOcpiConnectionPushes(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID, params ListOcpiConnectionPushesParams) {
	conn, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	limit := defaultOcpiPushLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 || limit > 500 {
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("limit must be between 1 and 500: %d", limit)))
		return
	}
	// pending is pending or being sent
	statuses := []store.OcpiPushStatus{""}
	if params.Status != nil {
		switch *params.Status {
		case OcpiPushStatusPending:
			statuses = []store.OcpiPushStatus{store.OcpiPushPending, store.OcpiPushInFlight}
		case OcpiPushStatusFailed:
			statuses = []store.OcpiPushStatus{store.OcpiPushFailed}
		default:
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("unknown status %q", *params.Status)))
			return
		}
	}
	var items []*store.OcpiPushItem
	for _, status := range statuses {
		some, err := s.ocpiConnections.Pushes.ListOcpiPushes(r.Context(), conn.Id, status, limit)
		if err != nil {
			renderOcpiConnectionError(w, r, fmt.Errorf("list the pushes of %s: %w", conn.Id, err))
			return
		}
		items = append(items, some...)
	}
	slices.SortFunc(items, func(a, b *store.OcpiPushItem) int { return cmp.Compare(a.Id, b.Id) })
	list := OcpiPushList{Items: []OcpiPushItem{}}
	for _, item := range items[:min(limit, len(items))] {
		list.Items = append(list.Items, apiOcpiPush(item))
	}
	render.JSON(w, r, list)
}

// RetryOcpiConnectionPush queues a failed push of the connection again, due at once.
func (s *Server) RetryOcpiConnectionPush(w http.ResponseWriter, r *http.Request, connectionId openapi_types.UUID, pushId int64) {
	conn, ok := s.visibleOcpiConnection(w, r, connectionId.String())
	if !ok {
		return
	}
	// the failed pushes of a connection are few: they are deleted after [ocpi.push] failed_retention
	failed, err := s.ocpiConnections.Pushes.ListOcpiPushes(r.Context(), conn.Id, store.OcpiPushFailed, 0)
	if err != nil {
		renderOcpiConnectionError(w, r, fmt.Errorf("list the failed pushes of %s: %w", conn.Id, err))
		return
	}
	i := slices.IndexFunc(failed, func(item *store.OcpiPushItem) bool { return item.Id == pushId })
	if i < 0 {
		s.renderOcpiPushNotFailed(w, r, conn.Id, pushId)
		return
	}
	if conn.Status == store.OcpiConnectionStatusClosed {
		_ = render.Render(w, r, ErrConflict("the connection is closed"))
		return
	}
	item := failed[i]
	lastError := ""
	if item.LastError != nil {
		lastError = *item.LastError
	}
	now := s.clock.Now()
	err = s.ocpiConnections.Pushes.RetryOcpiPush(r.Context(), item.Id, item.Operation, now, lastError)
	if err != nil {
		renderOcpiConnectionError(w, r, fmt.Errorf("retry the push %d: %w", item.Id, err))
		return
	}
	slog.Info("ocpi push queued again", "orgId", conn.OrgId, "connectionId", conn.Id, "pushId", item.Id)
	item.Status, item.Attempts, item.NextAttemptAt = store.OcpiPushPending, item.Attempts+1, now
	render.JSON(w, r, apiOcpiPush(item))
}

// renderOcpiPushNotFailed answers a retry of a push that is not a failed push of the
// connection: 409 when it is one of its pending pushes, 404 otherwise.
func (s *Server) renderOcpiPushNotFailed(w http.ResponseWriter, r *http.Request, connectionId string, pushId int64) {
	for _, status := range []store.OcpiPushStatus{store.OcpiPushPending, store.OcpiPushInFlight} {
		items, err := s.ocpiConnections.Pushes.ListOcpiPushes(r.Context(), connectionId, status, 0)
		if err != nil {
			renderOcpiConnectionError(w, r, fmt.Errorf("list the pushes of %s: %w", connectionId, err))
			return
		}
		if slices.ContainsFunc(items, func(item *store.OcpiPushItem) bool { return item.Id == pushId }) {
			_ = render.Render(w, r, ErrConflict("the push is not failed"))
			return
		}
	}
	renderOcpiConnectionError(w, r, fmt.Errorf("push %d of %s: %w", pushId, connectionId, store.ErrNotFound))
}

// apiOcpiPush is the push without its body, which may hold the rendered object.
func apiOcpiPush(item *store.OcpiPushItem) OcpiPushItem {
	status := OcpiPushStatusPending
	if item.Status == store.OcpiPushFailed {
		status = OcpiPushStatusFailed
	}
	return OcpiPushItem{
		Id: item.Id, Module: item.Module, ObjectKey: item.ObjectKey, Operation: OcpiPushItemOperation(item.Operation),
		Status: status, Attempts: item.Attempts, NextAttemptAt: item.NextAttemptAt, LastError: item.LastError,
		CreatedAt: item.CreatedAt,
	}
}
