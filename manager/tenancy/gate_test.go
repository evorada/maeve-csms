// SPDX-License-Identifier: Apache-2.0

package tenancy_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

const orgGateB = "0193b2c4-0000-7000-8000-0000000000b2"

// gateFixture is a multi-tenant resolver over the tenants A (org key aaaa) and B (org key
// bbbb), with the charge stations aaaa.CP001 of A, bbbb.CP001 of B and aaaa.MOVED, which
// was transferred from A to B. aaaa.NEW is not registered.
type gateFixture struct {
	engine   *inmemory.Store
	resolver *tenancy.Resolver
	gate     *tenancy.StationGate
	// handled and events are what got through the gate, by station key
	handled []string
	events  []string
	handler transport.MessageHandler
	conns   transport.ConnectionEventHandler
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	for _, tenant := range []*store.Tenant{
		{OrgId: orgA, Path: store.OrgPathLabel(orgA), Slug: "tenant-a", OrgKey: "aaaa", Hostnames: []string{"a.example.com"}},
		{OrgId: orgGateB, Path: store.OrgPathLabel(orgGateB), Slug: "tenant-b", OrgKey: "bbbb", Hostnames: []string{"b.example.com"}},
	} {
		require.NoError(t, engine.PutTenant(ctx, tenant))
	}
	for station, orgId := range map[string]string{"aaaa.CP001": orgA, "bbbb.CP001": orgGateB, "aaaa.MOVED": orgGateB} {
		require.NoError(t, engine.SetChargeStationAuth(ctx, station, &store.ChargeStationAuth{OrgId: orgId}))
	}
	f := &gateFixture{engine: engine}
	f.resolver = &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	f.gate = tenancy.NewStationGate(f.resolver)
	f.handler = f.gate.WrapHandler(transport.MessageHandlerFunc(func(_ context.Context, station string, _ *transport.Message) {
		f.handled = append(f.handled, station)
	}))
	f.conns = f.gate.WrapConnectionEvents(transport.ConnectionEventHandlerFunc(func(_ context.Context, ev *transport.ConnectionEvent) {
		f.events = append(f.events, ev.StationKey)
	}))
	return f
}

// send sends a message and a connection event of each station, and returns the stations
// whose message and whose event got through.
func (f *gateFixture) send(stations ...string) (handled, events []string) {
	f.handled, f.events = nil, nil
	ctx := context.Background()
	for _, station := range stations {
		f.handler.Handle(ctx, station, &transport.Message{MessageType: transport.MessageTypeCall, Action: "Heartbeat"})
		f.conns.HandleConnectionEvent(ctx, &transport.ConnectionEvent{Type: transport.ConnectionEventConnected, StationKey: station})
	}
	return f.handled, f.events
}

func (f *gateFixture) setStatus(t *testing.T, orgId string, status store.TenantStatus) {
	t.Helper()
	changed, err := f.engine.SetTenantStatus(context.Background(), orgId, status)
	require.NoError(t, err)
	require.True(t, changed)
	f.resolver.Invalidate(orgId)
}

var gateStations = []string{"aaaa.CP001", "aaaa.NEW", "aaaa.MOVED", "bbbb.CP001", "cccc.CP001"}

func TestStationGateLetsEveryStationOfATenantThatIsNotPurgingThrough(t *testing.T) {
	f := newGateFixture(t)
	for _, status := range []store.TenantStatus{store.TenantStatusActive, store.TenantStatusSuspended, store.TenantStatusCancelled, store.TenantStatusActive} {
		if status == store.TenantStatusSuspended || status == store.TenantStatusActive {
			// a cancelled tenant is not suspended: make it active first
			_, err := f.engine.SetTenantStatus(context.Background(), orgA, store.TenantStatusActive)
			require.NoError(t, err)
		}
		f.setStatus(t, orgA, status)
		handled, events := f.send(gateStations...)
		assert.Equal(t, gateStations, handled, status)
		assert.Equal(t, gateStations, events, status)
		for _, station := range gateStations {
			refused, err := f.gate.Refused(context.Background(), station)
			require.NoError(t, err)
			assert.False(t, refused, "%s of a tenant that is %s", station, status)
			refused, err = f.resolver.StationRefused(context.Background(), station)
			require.NoError(t, err)
			assert.False(t, refused, "%s of a tenant that is %s", station, status)
		}
	}
}

func TestStationGateDropsWhatTheStationsOfAPurgingTenantSend(t *testing.T) {
	ctx := context.Background()
	f := newGateFixture(t)
	// the gate has seen every station while A was active
	handled, _ := f.send(gateStations...)
	require.Equal(t, gateStations, handled)

	f.setStatus(t, orgA, store.TenantStatusCancelled)
	require.NoError(t, f.engine.BeginTenantPurge(ctx, orgA))
	f.resolver.Invalidate(orgA)

	for _, step := range []string{"purging", "purged"} {
		if step == "purged" {
			require.NoError(t, f.engine.FinishTenantPurge(ctx, orgA))
			f.resolver.Invalidate(orgA)
		}
		// the station of A, registered or not: dropped; the station that was transferred
		// to B and the stations of B and of no tenant: let through
		handled, events := f.send(gateStations...)
		let := []string{"aaaa.MOVED", "bbbb.CP001", "cccc.CP001"}
		assert.Equal(t, let, handled, step)
		assert.Equal(t, let, events, step)

		for _, station := range []string{"aaaa.CP001", "aaaa.NEW"} {
			refused, err := f.gate.Refused(ctx, station)
			require.NoError(t, err)
			assert.True(t, refused, station)
			refused, err = f.resolver.StationRefused(ctx, station)
			require.NoError(t, err)
			assert.True(t, refused, station)
			_, err = f.resolver.OrgIdForStation(ctx, station)
			assert.ErrorIs(t, err, tenancy.ErrTenantPurged, station)
		}
	}
}

// A station that is transferred to another org after the gate saw it in a purging
// tenant is let through at once: the org is read again before a message is dropped.
func TestStationGateReadsTheOrgAgainBeforeItDrops(t *testing.T) {
	ctx := context.Background()
	f := newGateFixture(t)
	f.setStatus(t, orgA, store.TenantStatusCancelled)
	require.NoError(t, f.engine.BeginTenantPurge(ctx, orgA))
	f.resolver.Invalidate(orgA)
	handled, _ := f.send("aaaa.CP001")
	require.Empty(t, handled)

	require.NoError(t, f.engine.SetChargeStationAuth(ctx, "aaaa.CP001", &store.ChargeStationAuth{OrgId: orgGateB}))
	handled, events := f.send("aaaa.CP001")
	assert.Equal(t, []string{"aaaa.CP001"}, handled)
	assert.Equal(t, []string{"aaaa.CP001"}, events)
}

// tenantsThatFail cannot read a tenant.
type tenantsThatFail struct {
	store.TenantStore
}

func (tenantsThatFail) GetTenant(context.Context, string) (*store.Tenant, error) {
	return nil, errors.New("database is down")
}

func (tenantsThatFail) LookupTenantByHost(context.Context, string) (*store.Tenant, error) {
	return nil, errors.New("database is down")
}

func (tenantsThatFail) LookupTenantByOrgKey(context.Context, string) (*store.Tenant, error) {
	return nil, errors.New("database is down")
}

// A store that cannot be read must not stop the charge stations of every tenant: what a
// station sends goes on to the handlers, as without the gate.
func TestStationGateLetsThroughWhenTheTenantCannotBeRead(t *testing.T) {
	f := newGateFixture(t)
	f.resolver.Tenants = tenantsThatFail{f.engine}
	handled, events := f.send("aaaa.CP001", "aaaa.NEW")
	assert.Equal(t, []string{"aaaa.CP001", "aaaa.NEW"}, handled)
	assert.Equal(t, []string{"aaaa.CP001", "aaaa.NEW"}, events)
}

func TestStationGateInSingleModeRefusesNothing(t *testing.T) {
	ctx := context.Background()
	f := newGateFixture(t)
	f.setStatus(t, orgA, store.TenantStatusCancelled)
	require.NoError(t, f.engine.BeginTenantPurge(ctx, orgA))
	f.resolver.Mode = tenancy.ModeSingle
	f.resolver.Tenants = tenantsThatFail{f.engine}
	f.resolver.Invalidate(orgA)

	handled, events := f.send(gateStations...)
	assert.Equal(t, gateStations, handled)
	assert.Equal(t, gateStations, events)

	var nilGate *tenancy.StationGate
	next := transport.MessageHandlerFunc(func(context.Context, string, *transport.Message) {})
	assert.NotNil(t, nilGate.WrapHandler(next))
}
