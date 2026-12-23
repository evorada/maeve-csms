// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// SessionProjector projects the session events and the new CDRs as OCPI sessions and
// CDRs and enqueues their pushes (sessions.Projector).
type SessionProjector interface {
	OnSessionEvent(ctx context.Context, orgId, stationKey, transactionId, kind string) error
	OnCdrCreated(ctx context.Context, orgId, cdrId string) error
}

// SessionsRenderer renders the pushes of the sessions module. The object key of a push is
// the OCPI session id; a PUT sends the session as it was stored, a PATCH the fields that
// change while it runs.
type SessionsRenderer struct {
	Sessions store.OcpiSessionStore
	Clock    clock.PassiveClock
	Retry    RetryPolicy
}

var _ Renderer = (*SessionsRenderer)(nil)

func (r *SessionsRenderer) Module() v221.ModuleID { return v221.ModuleSessions }

func (r *SessionsRenderer) Policy() RetryPolicy { return r.Retry }

func (r *SessionsRenderer) Render(ctx context.Context, _ *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection, item *store.OcpiPushItem) (*Request, error) {
	endpoint, ok := conn.Endpoint(string(v221.ModuleSessions), string(v221.InterfaceRoleReceiver))
	if !ok {
		return nil, ErrSkip
	}
	rec, err := r.Sessions.GetOcpiSession(ctx, item.ObjectKey)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.PartyRef != p.Id {
		return nil, ErrSkip
	}
	req := &Request{
		Method:        http.MethodPut,
		URL:           strings.TrimSuffix(endpoint, "/") + "/" + p.CountryCode + "/" + p.PartyId + "/" + url.PathEscape(rec.Id),
		Body:          json.RawMessage(rec.Data),
		ToCountryCode: rec.EmspCountryCode,
		ToPartyId:     rec.EmspPartyId,
	}
	if item.Operation == store.OcpiPushPatch {
		var session v221.Session
		if err := json.Unmarshal(rec.Data, &session); err != nil {
			return nil, fmt.Errorf("decode the OCPI session %s: %w", rec.Id, err)
		}
		req.Method, req.Body = http.MethodPatch, render.PatchOf(&session)
	}
	return req, nil
}

func (r *SessionsRenderer) OnDelivered(ctx context.Context, _ *store.OcpiConnection, item *store.OcpiPushItem, _ *peer.Response) error {
	return r.Sessions.MarkOcpiSessionPushed(ctx, item.ObjectKey, r.Clock.Now())
}

// CdrsRenderer renders the pushes of the cdrs module: a POST of the CDR as it was stored.
// The object key of a push is the id of the CDR of the manager.
type CdrsRenderer struct {
	Cdrs  store.OcpiCdrStore
	Clock clock.PassiveClock
	Retry RetryPolicy
}

var _ Renderer = (*CdrsRenderer)(nil)

func (r *CdrsRenderer) Module() v221.ModuleID { return v221.ModuleCdrs }

func (r *CdrsRenderer) Policy() RetryPolicy { return r.Retry }

func (r *CdrsRenderer) Render(ctx context.Context, _ *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection, item *store.OcpiPushItem) (*Request, error) {
	endpoint, ok := conn.Endpoint(string(v221.ModuleCdrs), string(v221.InterfaceRoleReceiver))
	if !ok {
		return nil, ErrSkip
	}
	rec, err := r.Cdrs.GetOcpiCdr(ctx, item.ObjectKey)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.PartyRef != p.Id || rec.DeliveredAt != nil {
		return nil, ErrSkip
	}
	return &Request{Method: http.MethodPost, URL: endpoint, Body: json.RawMessage(rec.Data),
		ToCountryCode: rec.EmspCountryCode, ToPartyId: rec.EmspPartyId}, nil
}

// OnDelivered records the delivery with the place of the CDR at the eMSP (the Location
// header of the answer).
func (r *CdrsRenderer) OnDelivered(ctx context.Context, conn *store.OcpiConnection, item *store.OcpiPushItem, resp *peer.Response) error {
	var location *string
	if resp != nil {
		if l := resp.Header.Get("Location"); l != "" {
			location = &l
		}
	}
	return r.Cdrs.MarkOcpiCdrDelivered(ctx, item.ObjectKey, conn.Id, r.Clock.Now(), location)
}

// CdrSyncer enqueues a POST of every CDR of the party for the eMSPs of the connection
// that was never delivered: the EMSP roles of a direct or internal connection, the CDRs
// of the sessions of a hub connection.
type CdrSyncer struct {
	Cdrs   store.OcpiCdrStore
	Pushes store.OcpiPushStore
}

var _ Syncer = (*CdrSyncer)(nil)

func (s *CdrSyncer) Module() v221.ModuleID { return v221.ModuleCdrs }

func (s *CdrSyncer) Sync(ctx context.Context, conn *store.OcpiConnection) (int, error) {
	hub := conn.Kind == store.OcpiConnectionKindHub
	var emsps []store.OcpiPartyCode
	if !hub {
		emsps = EmspParties(conn)
		if len(emsps) == 0 {
			return 0, nil
		}
	}
	cdrs, err := s.Cdrs.ListUndeliveredOcpiCdrs(ctx, conn.PartyRef, emsps, 0)
	if err != nil {
		return 0, fmt.Errorf("list the undelivered CDRs of the party %s: %w", conn.PartyRef, err)
	}
	n := 0
	for _, c := range cdrs {
		if c.OrgId != conn.OrgId || (hub && c.ConnectionId != conn.Id) {
			continue
		}
		err := s.Pushes.EnqueueOcpiPush(ctx, &store.OcpiPushItem{ConnectionId: conn.Id, Module: string(v221.ModuleCdrs),
			ObjectKey: c.Id, Operation: store.OcpiPushPost, ToCountryCode: &c.EmspCountryCode, ToPartyId: &c.EmspPartyId})
		if err != nil {
			return n, fmt.Errorf("enqueue the CDR %s: %w", c.Id, err)
		}
		n++
	}
	return n, nil
}

// EmspParties are the EMSP roles of the peer of the connection.
func EmspParties(conn *store.OcpiConnection) []store.OcpiPartyCode {
	var out []store.OcpiPartyCode
	for _, r := range conn.PeerRoles {
		if r.Role == string(v221.RoleEMSP) {
			out = append(out, store.OcpiPartyCode{CountryCode: strings.ToUpper(r.CountryCode), PartyId: strings.ToUpper(r.PartyId)})
		}
	}
	return out
}
