// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

// Enqueuer turns the domain events that change what a peer sees into pushes. Pushes of
// one object to one connection merge in the queue, so many changes of an object make one
// push.
type Enqueuer struct {
	Pushes      store.OcpiPushStore
	Connections store.OcpiConnectionStore
	Index       store.OcpiLocationIndexStore
	Assets      store.AssetStore
	Clock       clock.PassiveClock
	// Sessions gets the session events and the new CDRs; nil ignores them.
	Sessions SessionProjector
	// Tariffs selects the tariffs of the connectors; nil ignores the events of tariffs.
	Tariffs *tariffs.Selector
	// Events gets location.updated for the locations whose tariff another tariff event
	// changed.
	Events events.Emitter
}

// Handle enqueues the pushes of the event of the org; it ignores the types it does not
// handle. An error means the event should be handled again.
func (e *Enqueuer) Handle(ctx context.Context, eventType, orgId string, payload json.RawMessage) error {
	// the event can come before a read replica has what it tells about
	ctx = store.WithPrimaryReads(ctx)
	switch eventType {
	case events.TypeLocationUpdated:
		var d events.LocationUpdatedData
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		return e.locationUpdated(ctx, d)
	case events.TypeConnectorStatusChanged:
		var d events.ConnectorStatusChangedData
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		if d.EvseId == 0 {
			// OCPP 1.6 connector 0 is the whole station
			return e.stationChanged(ctx, d.StationKey, d.Timestamp)
		}
		evse, err := e.Assets.LookupAssetEvseByOcpp(ctx, d.StationKey, d.EvseId)
		if err != nil {
			return fmt.Errorf("look up the EVSE %s/%d: %w", d.StationKey, d.EvseId, err)
		}
		if evse == nil {
			return nil
		}
		return e.evseChanged(ctx, evse, d.Timestamp)
	case events.TypeStationConnected:
		var d events.StationConnectedData
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		return e.stationChanged(ctx, d.StationKey, d.ConnectedAt)
	case events.TypeStationDisconnected:
		var d events.StationDisconnectedData
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		return e.stationChanged(ctx, d.StationKey, d.DisconnectedAt)
	case events.TypeSessionStarted, events.TypeSessionUpdated, events.TypeSessionCompleted:
		if e.Sessions == nil {
			return nil
		}
		// the three payloads name the transaction alike
		var d struct {
			StationKey    string `json:"station_key"`
			TransactionId string `json:"transaction_id"`
		}
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		return e.Sessions.OnSessionEvent(ctx, orgId, d.StationKey, d.TransactionId, strings.TrimPrefix(eventType, "session."))
	case events.TypeTariffUpdated:
		var d events.TariffUpdatedData
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		if e.Tariffs == nil {
			return nil
		}
		return e.tariffUpdated(ctx, orgId, d)
	case events.TypeTariffDeleted:
		var d events.TariffDeletedData
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		if e.Tariffs == nil {
			return nil
		}
		_, err := e.tariffChanged(ctx, d.TariffId)
		return err
	case events.TypeTenantDefaultTariffChanged:
		if e.Tariffs == nil {
			return nil
		}
		return e.emitLocations(ctx, orgId, nil, func(_ *store.AssetConnector, t *tariffs.ConnectorTariff) bool {
			// no other tariff comes before the default tariff of the tenant
			return t.Source == tariffs.SourceTenantDefault || t.Source == tariffs.SourceNone
		})
	case events.TypeCdrCreated:
		if e.Sessions == nil {
			return nil
		}
		var d events.CdrCreatedData
		if err := json.Unmarshal(payload, &d); err != nil {
			return fmt.Errorf("decode %s: %w", eventType, err)
		}
		return e.Sessions.OnCdrCreated(ctx, orgId, d.CdrId)
	}
	return nil
}

// Targets returns the connected and the suspended connections of the party of the org
// whose peer takes pushes of the module (Receives). The pushes to a suspended one wait.
func (e *Enqueuer) Targets(ctx context.Context, orgId, partyRef string, module v221.ModuleID) ([]*store.OcpiConnection, error) {
	conns, err := e.Connections.ListOcpiConnections(ctx, store.OcpiConnectionFilter{OrgId: orgId, PartyRef: &partyRef,
		Statuses: []store.OcpiConnectionStatus{store.OcpiConnectionStatusConnected, store.OcpiConnectionStatusSuspended}})
	if err != nil {
		return nil, fmt.Errorf("list the connections of the party %s: %w", partyRef, err)
	}
	targets := conns[:0]
	for _, conn := range conns {
		if Receives(conn, module) {
			targets = append(targets, conn)
		}
	}
	return targets, nil
}

// locationUpdated puts the location as it is now to every connection that sees it, and
// to every connection of the party when the change unpublished it, so that their peers
// get it with publish false.
func (e *Enqueuer) locationUpdated(ctx context.Context, d events.LocationUpdatedData) error {
	loc, err := e.touch(ctx, d.LocationId, e.Clock.Now())
	if loc == nil || err != nil {
		return err
	}
	return e.enqueue(ctx, loc, loc.Id, store.OcpiPushPut, d.PublishChanged && !loc.Publish)
}

// stationChanged patches the status of every EVSE of the station.
func (e *Enqueuer) stationChanged(ctx context.Context, stationKey string, at time.Time) error {
	evses, err := e.Assets.ListAssetEvsesForStation(ctx, stationKey)
	if err != nil {
		return fmt.Errorf("list the EVSEs of the station %s: %w", stationKey, err)
	}
	for _, evse := range evses {
		if err := e.evseChanged(ctx, evse, at); err != nil {
			return err
		}
	}
	return nil
}

// evseChanged patches the status of the EVSE to every connection that sees its location.
// An EVSE without a connector is not one that OCPI knows.
func (e *Enqueuer) evseChanged(ctx context.Context, evse *store.AssetEvse, at time.Time) error {
	if len(evse.Connectors) == 0 {
		return nil
	}
	if at.IsZero() {
		at = e.Clock.Now()
	}
	loc, err := e.touch(ctx, evse.LocationId, at)
	if loc == nil || err != nil {
		return err
	}
	return e.enqueue(ctx, loc, loc.Id+"/"+evse.Id, store.OcpiPushPatch, false)
}

// touch updates the location index entry of the location and returns the location, or
// nil when there is none or its party is not an OCPI party.
func (e *Enqueuer) touch(ctx context.Context, locationId string, at time.Time) (*store.AssetLocation, error) {
	loc, err := e.Assets.GetAssetLocation(ctx, locationId)
	if err != nil {
		return nil, fmt.Errorf("read the location %s: %w", locationId, err)
	}
	if loc == nil {
		return nil, nil
	}
	err = e.Index.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{
		LocationId: loc.Id, OrgId: loc.OrgId, PartyRef: loc.PartyRef, Publish: loc.Publish, LastUpdated: at,
	})
	if errors.Is(err, store.ErrNotFound) {
		// the party is not an OCPI party of the org: nobody sees the location
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("touch the location %s: %w", loc.Id, err)
	}
	return loc, nil
}

// enqueue puts a push of the object of the location to the connections of its party that
// see it, or to all of them.
func (e *Enqueuer) enqueue(ctx context.Context, loc *store.AssetLocation, objectKey string, op store.OcpiPushOperation, all bool) error {
	targets, err := e.Targets(ctx, loc.OrgId, loc.PartyRef, v221.ModuleLocations)
	if err != nil {
		return err
	}
	if !all {
		targets = slices.DeleteFunc(targets, func(conn *store.OcpiConnection) bool { return !render.Visible(conn, loc) })
	}
	return e.enqueueTo(ctx, targets, v221.ModuleLocations, objectKey, op)
}

// enqueueTo puts a push of the object of the module to the connections.
func (e *Enqueuer) enqueueTo(ctx context.Context, targets []*store.OcpiConnection, module v221.ModuleID, objectKey string, op store.OcpiPushOperation) error {
	for _, conn := range targets {
		err := e.Pushes.EnqueueOcpiPush(ctx, &store.OcpiPushItem{
			ConnectionId: conn.Id, Module: string(module), ObjectKey: objectKey, Operation: op,
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("enqueue %s %s to the connection %s: %w", op, objectKey, conn.Id, err)
		}
	}
	return nil
}
