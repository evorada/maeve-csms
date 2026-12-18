// SPDX-License-Identifier: Apache-2.0

package tenancy

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// maxGateStations is how many charge stations a StationGate remembers the org of.
const maxGateStations = 100_000

// StationGate drops what the charge stations of a tenant that is being purged or is
// purged still send: their OCPP messages and their connection events. It stands before
// everything that handles or records them, so nothing is written for such a station,
// whatever is added behind it later. The decision is that of Resolver.OrgIdForStation.
//
// A tenant that is active, suspended or cancelled is never refused here: its charge
// stations keep charging. In single mode nothing is refused at all.
//
// The gate remembers the org of a station key for the cache TTL of the resolver, so
// that a message costs no read of the store. The status of the tenant is not
// remembered here: it is that of the resolver, which this manager invalidates at once.
// Before a message is dropped the org is read again: a charge station that was
// transferred to another org a moment ago is not held up by what was remembered.
//
// When the org or the status cannot be read, the message or the event is let through and
// the error is logged: a failed read of the store must never stop the charge stations of
// every tenant. A tenant that is being purged is refused again at its next read, and the
// purge deletes what got through meanwhile in its next pass.
type StationGate struct {
	Resolver *Resolver

	mu       sync.Mutex
	stations map[string]gateStation
}

// gateStation is what the gate remembers of a station key.
type gateStation struct {
	orgId string
	// tenant is whether the org was a tenant when it was read. An org that is not a
	// tenant is never purged.
	tenant  bool
	expires time.Time
}

// NewStationGate returns the gate over the resolver.
func NewStationGate(resolver *Resolver) *StationGate {
	return &StationGate{Resolver: resolver}
}

// Refused reports whether what the charge station sends must be dropped.
func (g *StationGate) Refused(ctx context.Context, stationKey string) (bool, error) {
	r := g.Resolver
	if r == nil || !r.multi() {
		return false, nil
	}
	now := r.now()

	g.mu.Lock()
	known, found := g.stations[stationKey]
	g.mu.Unlock()
	if found && now.Before(known.expires) {
		if !known.tenant {
			return false, nil
		}
		if purged, err := r.OrgPurged(ctx, known.orgId); err == nil && !purged {
			return false, nil
		}
		// purged, or not known: decided again below, with the org as it is now
	}

	orgId, err := r.OrgIdForStation(ctx, stationKey)
	if errors.Is(err, ErrTenantPurged) {
		g.mu.Lock()
		delete(g.stations, stationKey)
		g.mu.Unlock()
		return true, nil
	}
	if err != nil {
		return false, err
	}
	tenant, err := r.TenantByOrgId(ctx, orgId)
	if err != nil {
		return false, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stations == nil || len(g.stations) >= maxGateStations {
		g.stations = make(map[string]gateStation)
	}
	g.stations[stationKey] = gateStation{orgId: orgId, tenant: tenant != nil, expires: now.Add(r.cacheTTL())}
	return false, nil
}

// drop reports whether what the charge station sends is dropped, and logs why.
func (g *StationGate) drop(ctx context.Context, stationKey, what string) bool {
	refused, err := g.Refused(ctx, stationKey)
	if err != nil {
		slog.Error("let "+what+" of a charge station through: whether its tenant is being purged could not be read",
			slog.String("chargeStationId", stationKey), "err", err)
		return false
	}
	if refused {
		slog.Debug("dropped "+what+" of a charge station: its tenant is being purged or is purged",
			slog.String("chargeStationId", stationKey))
	}
	return refused
}

// WrapHandler returns a handler that gives next the messages of the charge stations
// that are not refused. A nil gate gives next itself.
func (g *StationGate) WrapHandler(next transport.MessageHandler) transport.MessageHandler {
	if g == nil || next == nil {
		return next
	}
	return transport.MessageHandlerFunc(func(ctx context.Context, chargeStationId string, message *transport.Message) {
		if g.drop(ctx, chargeStationId, "a message") {
			return
		}
		next.Handle(ctx, chargeStationId, message)
	})
}

// WrapConnectionEvents returns a handler that gives next the connection events of the
// charge stations that are not refused. A nil gate gives next itself.
func (g *StationGate) WrapConnectionEvents(next transport.ConnectionEventHandler) transport.ConnectionEventHandler {
	if g == nil || next == nil {
		return next
	}
	return transport.ConnectionEventHandlerFunc(func(ctx context.Context, ev *transport.ConnectionEvent) {
		if ev == nil || g.drop(ctx, ev.StationKey, "a connection event") {
			return
		}
		next.HandleConnectionEvent(ctx, ev)
	})
}
