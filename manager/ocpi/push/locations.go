// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// LocationsRenderer renders the pushes of the locations module. The object key of a push
// is "{location id}" (PUT of the location) or "{location id}/{EVSE uid}" (PATCH of the
// status of the EVSE, PUT of the EVSE when the peer does not know it), with the ids of
// the asset model; the URL has the OCPI id of the location.
type LocationsRenderer struct {
	Assets    store.AssetStore
	Locations *render.LocationRenderer
	// Pushes gets the PUT of a location for the time that one of its tariffs starts or
	// ends.
	Pushes store.OcpiPushStore
	Retry  RetryPolicy
}

var _ Renderer = (*LocationsRenderer)(nil)

func (r *LocationsRenderer) Module() v221.ModuleID { return v221.ModuleLocations }

func (r *LocationsRenderer) Policy() RetryPolicy { return r.Retry }

// Render renders the push as the location is now. A location that the connection does
// not see is sent with publish false (only the notice that it was unpublished is pushed
// to such a connection); the status of an EVSE of such a location is not sent.
func (r *LocationsRenderer) Render(ctx context.Context, _ *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection, item *store.OcpiPushItem) (*Request, error) {
	endpoint, ok := conn.Endpoint(string(v221.ModuleLocations), string(v221.InterfaceRoleReceiver))
	if !ok {
		return nil, ErrSkip
	}
	to, ok := recipient(conn)
	if !ok {
		return nil, ErrSkip
	}
	locationId, evseUid, isEvse := strings.Cut(item.ObjectKey, "/")
	loc, err := r.Assets.GetAssetLocation(ctx, locationId)
	if err != nil {
		return nil, err
	}
	if loc == nil || loc.OrgId != p.OrgId || loc.PartyRef != p.Id {
		// gone, or moved to another party: its peers keep the last version they got
		return nil, ErrSkip
	}
	req := &Request{
		Method:        http.MethodPut,
		URL:           strings.TrimSuffix(endpoint, "/") + "/" + p.CountryCode + "/" + p.PartyId + "/" + url.PathEscape(loc.OcpiId),
		ToCountryCode: to.CountryCode,
		ToPartyId:     to.PartyId,
	}
	if !isEvse {
		if req.Body, err = r.Locations.Location(ctx, p, conn, loc); err != nil {
			return nil, err
		}
		if err := r.scheduleNext(ctx, conn, loc); err != nil {
			return nil, err
		}
		return req, nil
	}

	if !render.Visible(conn, loc) {
		return nil, ErrSkip
	}
	evses, err := r.Assets.ListAssetEvsesIncludingDeleted(ctx, loc.Id)
	if err != nil {
		return nil, err
	}
	for _, e := range evses {
		if e.Id != evseUid || len(e.Connectors) == 0 {
			continue
		}
		evse, err := r.Locations.Evse(ctx, conn, loc, e)
		if err != nil {
			return nil, err
		}
		req.URL += "/" + url.PathEscape(e.Id)
		if item.Operation == store.OcpiPushPatch {
			req.Method, req.Body = http.MethodPatch, v221.EVSEStatusPatch{Status: evse.Status, LastUpdated: evse.LastUpdated}
		} else {
			req.Body = evse
		}
		return req, nil
	}
	return nil, ErrSkip
}

// scheduleNext enqueues the PUT of the location for the next time that its tariff_ids
// change because a tariff starts or ends: no event tells that. It runs while the push of
// now is sent, not when the tariff changes, so an earlier push of the location that takes
// its place in the queue schedules it again.
func (r *LocationsRenderer) scheduleNext(ctx context.Context, conn *store.OcpiConnection, loc *store.AssetLocation) error {
	if !render.Visible(conn, loc) {
		return nil
	}
	next, err := r.Locations.NextTariffChange(ctx, conn, loc)
	if next.IsZero() || err != nil {
		return err
	}
	return r.Pushes.EnqueueOcpiPush(ctx, &store.OcpiPushItem{
		ConnectionId: conn.Id, Module: string(v221.ModuleLocations), ObjectKey: loc.Id, Operation: store.OcpiPushPut, NextAttemptAt: next,
	})
}

func (r *LocationsRenderer) OnDelivered(context.Context, *store.OcpiConnection, *store.OcpiPushItem, *peer.Response) error {
	return nil
}
