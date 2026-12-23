// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

// TariffsRenderer renders the pushes of the tariffs module. The object key of a push is
// the id of the tariff of the manager; the URL has its OCPI id.
type TariffsRenderer struct {
	Tariffs store.TariffStore
	Retry   RetryPolicy
}

var _ Renderer = (*TariffsRenderer)(nil)

func (r *TariffsRenderer) Module() v221.ModuleID { return v221.ModuleTariffs }

func (r *TariffsRenderer) Policy() RetryPolicy { return r.Retry }

// Render renders the push from the tariff as it is now, whatever the operation of the item
// is: a PUT of a tariff that the connection sees, and a DELETE of one that it saw with an
// earlier version or before it was deleted. The peer is told nothing about a tariff that
// it never saw.
func (r *TariffsRenderer) Render(ctx context.Context, _ *store.Tenant, p *store.OcpiTenantParty, conn *store.OcpiConnection, item *store.OcpiPushItem) (*Request, error) {
	endpoint, ok := conn.Endpoint(string(v221.ModuleTariffs), string(v221.InterfaceRoleReceiver))
	if !ok {
		return nil, ErrSkip
	}
	to, ok := Recipient(conn)
	if !ok {
		return nil, ErrSkip
	}
	tariff, err := r.Tariffs.LookupTariff(ctx, item.ObjectKey)
	if err != nil {
		return nil, err
	}
	if tariff == nil || tariff.PartyRef != p.Id {
		return nil, ErrSkip
	}
	req := &Request{
		Method:        http.MethodPut,
		URL:           strings.TrimSuffix(endpoint, "/") + "/" + p.CountryCode + "/" + p.PartyId + "/" + url.PathEscape(tariff.OcpiId),
		ToCountryCode: to.CountryCode,
		ToPartyId:     to.PartyId,
	}
	if render.VisibleTariff(conn, tariff) {
		if req.Body, err = tariffs.RenderOcpiTariff(tariff, tariff.Current, p.CountryCode, p.PartyId); err != nil {
			return nil, err
		}
		return req, nil
	}
	versions, err := r.Tariffs.ListTariffVersions(ctx, tariff.Id)
	if err != nil {
		return nil, err
	}
	for _, v := range versions {
		if render.VisibleTariffVersion(conn, v) {
			req.Method = http.MethodDelete
			return req, nil
		}
	}
	return nil, ErrSkip
}

func (r *TariffsRenderer) OnDelivered(context.Context, *store.OcpiConnection, *store.OcpiPushItem, *peer.Response) error {
	return nil
}

// TariffSyncer enqueues a PUT of every tariff that the connection sees.
type TariffSyncer struct {
	Tariffs store.TariffStore
	Pushes  store.OcpiPushStore
}

var _ Syncer = (*TariffSyncer)(nil)

func (s *TariffSyncer) Module() v221.ModuleID { return v221.ModuleTariffs }

func (s *TariffSyncer) Sync(ctx context.Context, conn *store.OcpiConnection) (int, error) {
	visible, err := render.VisibleTariffs(ctx, s.Tariffs, conn)
	if err != nil {
		return 0, err
	}
	for n, tariff := range visible {
		err := s.Pushes.EnqueueOcpiPush(ctx, &store.OcpiPushItem{
			ConnectionId: conn.Id, Module: string(v221.ModuleTariffs), ObjectKey: tariff.Id, Operation: store.OcpiPushPut,
		})
		if err != nil {
			return n, fmt.Errorf("enqueue the tariff %s: %w", tariff.Id, err)
		}
	}
	return len(visible), nil
}

// tariffUpdated pushes the tariff, and tells the locations that a new version changes the
// tariff_ids of: one that is valid at other times, or that other peers see.
func (e *Enqueuer) tariffUpdated(ctx context.Context, orgId string, d events.TariffUpdatedData) error {
	if d.Change == events.TariffChangeRenamed {
		// the name is not published
		return nil
	}
	tariff, err := e.tariffChanged(ctx, d.TariffId)
	if tariff == nil || err != nil || d.Change != events.TariffChangeVersioned {
		return err
	}
	var versions [2]*store.TariffVersion
	for i := range versions {
		v, err := e.Tariffs.Tariffs.LookupTariffVersion(ctx, d.TariffId, d.Version-1+i)
		if err != nil {
			return fmt.Errorf("read the tariff %s: %w", d.TariffId, err)
		}
		if v == nil {
			// a read replica that is behind: the event comes again
			return fmt.Errorf("the tariff %s has no version %d yet", d.TariffId, d.Version-1+i)
		}
		versions[i] = v
	}
	before, after := versions[0], versions[1]
	if equal(before.Type, after.Type) && sameTime(before.StartDateTime, after.StartDateTime) && sameTime(before.EndDateTime, after.EndDateTime) {
		return nil
	}
	return e.emitLocations(ctx, orgId, &d.PartyRef, func(c *store.AssetConnector, t *tariffs.ConnectorTariff) bool {
		if c.AdhocTariffRef != nil && strings.EqualFold(*c.AdhocTariffRef, d.TariffId) {
			return true
		}
		for _, ref := range t.Considered {
			if strings.EqualFold(ref, d.TariffId) {
				return true
			}
		}
		return false
	})
}

// tariffChanged enqueues a push of the tariff to every connection of its party; the
// renderer knows which of them see it. It returns the tariff, nil when there is none.
func (e *Enqueuer) tariffChanged(ctx context.Context, tariffId string) (*store.Tariff, error) {
	tariff, err := e.Tariffs.Tariffs.LookupTariff(ctx, tariffId)
	if err != nil {
		return nil, fmt.Errorf("read the tariff %s: %w", tariffId, err)
	}
	if tariff == nil {
		return nil, nil
	}
	op := store.OcpiPushPut
	if tariff.DeletedAt != nil {
		op = store.OcpiPushDelete
	}
	targets, err := e.Targets(ctx, tariff.OrgId, tariff.PartyRef, v221.ModuleTariffs)
	if err != nil {
		return nil, err
	}
	return tariff, e.enqueueTo(ctx, targets, v221.ModuleTariffs, tariff.Id, op)
}

// emitLocations emits location.updated for the locations of the org (of the party, when it
// is not nil) with a connector that is affected; t is the tariff of the connector now,
// without its ad hoc one. Every page of locations is a transaction of its own, so that a
// tenant with many locations blocks nobody: an error makes the event that asked for it
// come again, and the locations that were told already are told again.
func (e *Enqueuer) emitLocations(ctx context.Context, orgId string, partyRef *string, affected func(c *store.AssetConnector, t *tariffs.ConnectorTariff) bool) error {
	filter := store.AssetLocationFilter{OrgIds: []string{orgId}, PartyRef: partyRef, Page: store.PageRequest{Limit: store.MaxPageLimit}}
	for {
		locations, next, err := e.Assets.ListAssetLocations(ctx, filter)
		if err != nil {
			return fmt.Errorf("list the locations of the org %s: %w", orgId, err)
		}
		var changed []events.Event
		for _, loc := range locations {
			is, err := e.anyConnector(ctx, loc, affected)
			if err != nil {
				return err
			}
			if is {
				changed = append(changed, events.LocationUpdated(loc, loc.OrgId, events.LocationChangeUpdated, ""))
			}
		}
		if err := e.Events.Emit(ctx, changed...); err != nil {
			return fmt.Errorf("emit %s: %w", events.TypeLocationUpdated, err)
		}
		if next == "" {
			return nil
		}
		filter.Page.Cursor = next
	}
}

func (e *Enqueuer) anyConnector(ctx context.Context, loc *store.AssetLocation, affected func(c *store.AssetConnector, t *tariffs.ConnectorTariff) bool) (bool, error) {
	evses, err := e.Assets.ListAssetEvsesForLocation(ctx, loc.Id)
	if err != nil {
		return false, fmt.Errorf("list the EVSEs of the location %s: %w", loc.Id, err)
	}
	for _, evse := range evses {
		for _, c := range evse.Connectors {
			t, err := e.Tariffs.ForConnector(ctx, loc.OrgId, loc, c, false, e.Clock.Now())
			if err != nil {
				return false, fmt.Errorf("tariff of the connector %s: %w", c.Id, err)
			}
			if affected(c, t) {
				return true, nil
			}
		}
	}
	return false, nil
}

func equal[T comparable](a, b *T) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

func sameTime(a, b *time.Time) bool {
	return a == b || (a != nil && b != nil && a.Equal(*b))
}
