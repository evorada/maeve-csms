// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

const (
	testOrg     = "0193b2c4-0000-7000-8000-0000000000a1"
	testStation = "acme01.CP001"
	// locationsPath is the path of the locations of DE*ACM at the fake eMSP.
	locationsPath = "/2.2.1/locations/DE/ACM/"
)

var testNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

// recorder keeps the events that the worker emits.
type recorder struct {
	mu  sync.Mutex
	evs []events.Event
}

func (r *recorder) Emit(_ context.Context, evs ...events.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, evs...)
	return nil
}

func (r *recorder) events() []events.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]events.Event(nil), r.evs...)
}

// fixture is the tenant acme with the CPO party DE*ACM, the station acme01.CP001, a fake
// eMSP, the worker and the enqueuer, on a fake clock.
type fixture struct {
	store    *inmemory.Store
	clock    *clocktest.FakeClock
	emsp     *ocpitest.FakeEMSP
	sealer   *peer.TokenSealer
	events   *recorder
	worker   *push.Worker
	enqueuer *push.Enqueuer
	n        int // connections so far
	evses    int // EVSEs so far
}

// primaryReads is the store, with a check that the reads that follow an event or a claimed
// push are of the primary: a read replica may not have the object yet.
type primaryReads struct {
	*inmemory.Store
	t *testing.T
}

func (s primaryReads) GetOcpiTenantParty(ctx context.Context, id string) (*store.OcpiTenantParty, error) {
	assert.True(s.t, store.PrimaryReads(ctx), "the party is read from the primary")
	return s.Store.GetOcpiTenantParty(ctx, id)
}

func (s primaryReads) GetAssetLocation(ctx context.Context, id string) (*store.AssetLocation, error) {
	assert.True(s.t, store.PrimaryReads(ctx), "the location is read from the primary")
	return s.Store.GetAssetLocation(ctx, id)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clocktest.NewFakeClock(testNow)
	s := inmemory.NewStore(clk)
	tenant := &store.Tenant{
		OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "acme", OrgKey: "acme01", Hostnames: []string{"acme.ocpi.example.com"},
		Parties: []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM", Name: "Acme Charging"}},
	}
	require.NoError(t, s.PutTenant(ctx, tenant))
	require.NoError(t, cpo.SyncTenantParties(ctx, s, tenant))
	require.NoError(t, s.SetChargeStationAuth(ctx, testStation, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: testOrg}))

	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": bytes.Repeat([]byte{7}, peer.TokenKeySize)}, "k1")
	require.NoError(t, err)
	client, err := peer.NewClient(peer.ClientConfig{AllowHTTP: true, Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}, sealer)
	require.NoError(t, err)
	emsp := ocpitest.NewFakeEMSP()
	t.Cleanup(emsp.Close)
	f := &fixture{store: s, clock: clk, emsp: emsp, sealer: sealer, events: &recorder{}}
	selector := &tariffs.Selector{Tariffs: s, Tenants: render.TenantConfigs{Tenants: s}}
	f.worker = &push.Worker{
		Pushes: s, Connections: s, Parties: primaryReads{s, t}, Tenants: s, Client: client,
		Renderers: map[v221.ModuleID]push.Renderer{
			v221.ModuleLocations: &push.LocationsRenderer{
				Assets:    s,
				Locations: &render.LocationRenderer{Assets: s, Index: s, Status: s, Stations: s, Tariffs: selector, Clock: clk},
				Pushes:    s,
				Retry:     push.RetryPolicy{MaxAge: 24 * time.Hour, SyncFailedAfter: 3},
			},
			v221.ModuleSessions: &push.SessionsRenderer{Sessions: s, Clock: clk, Retry: push.RetryPolicy{MaxAge: 24 * time.Hour, SyncFailedAfter: 3}},
			v221.ModuleCdrs:     &push.CdrsRenderer{Cdrs: s, Clock: clk, Retry: push.RetryPolicy{SyncFailedAfter: 3}},
			v221.ModuleTariffs:  &push.TariffsRenderer{Tariffs: s, Retry: push.RetryPolicy{MaxAge: 24 * time.Hour, SyncFailedAfter: 3}},
			v221.ModuleCommands: &push.CommandsRenderer{Commands: s, Tx: s, Client: client, Clock: clk, Retry: push.RetryPolicy{MaxAge: 15 * time.Minute, SyncFailedAfter: 3, Answer: true}},
		},
		Events: f.events, Clock: clk,
		Config: push.Config{Workers: 50, BatchSize: 50, PerConnectionInFlight: 50, PollInterval: time.Second, Lease: 2 * time.Minute,
			InitialBackoff: 10 * time.Second, MaxBackoff: time.Hour, DeferWhileHeld: 5 * time.Minute},
	}
	f.enqueuer = &push.Enqueuer{Pushes: s, Connections: s, Index: s, Assets: primaryReads{s, t}, Clock: clk, Tariffs: selector, Events: f.events}
	return f
}

// connection adds a connected connection of DE*ACM of the kind to the fake eMSP, which
// takes its token; an internal one is that of the ad hoc payments.
func (f *fixture) connection(t *testing.T, kind store.OcpiConnectionKind) *store.OcpiConnection {
	t.Helper()
	f.n++
	token := fmt.Sprintf("token-of-connection-%d", f.n)
	f.emsp.Accept(token)
	sealed, err := f.sealer.Seal(token)
	require.NoError(t, err)
	role := store.OcpiPeerRole{Role: "EMSP", CountryCode: "NL", PartyId: "EMS"}
	if kind == store.OcpiConnectionKindHub {
		role = store.OcpiPeerRole{Role: "HUB", CountryCode: "NL", PartyId: "HUB"}
	}
	purpose := store.OcpiConnectionPurposeRoaming
	if kind == store.OcpiConnectionKindInternal {
		purpose = store.OcpiConnectionPurposeAdhoc
	}
	conn := &store.OcpiConnection{
		Id: fmt.Sprintf("00000000-0000-4000-8000-%012d", f.n), OrgId: testOrg, PartyRef: "party-a", Name: "peer",
		Kind: kind, Purpose: purpose, Status: store.OcpiConnectionStatusConnected,
		InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		PeerVersionsUrl: f.emsp.VersionsURL(), PeerVersionUrl: f.emsp.VersionURL(), PeerRoles: []store.OcpiPeerRole{role},
		PeerEndpoints: []store.OcpiPeerEndpoint{
			{Identifier: "locations", Role: "RECEIVER", Url: f.emsp.ModuleURL(v221.ModuleLocations)},
			{Identifier: "sessions", Role: "RECEIVER", Url: f.emsp.ModuleURL(v221.ModuleSessions)},
			{Identifier: "cdrs", Role: "RECEIVER", Url: f.emsp.ModuleURL(v221.ModuleCdrs)},
			{Identifier: "tariffs", Role: "RECEIVER", Url: f.emsp.ModuleURL(v221.ModuleTariffs)},
		},
		InboundTokenHash: peer.HashToken(token + "-c"), OutboundToken: &sealed,
	}
	require.NoError(t, f.store.CreateOcpiConnection(context.Background(), conn))
	return conn
}

// update changes the connection; the worker reads it again after its cache time.
func (f *fixture) update(t *testing.T, conn *store.OcpiConnection, change func(c *store.OcpiConnection)) {
	t.Helper()
	current, err := f.store.GetOcpiConnection(context.Background(), conn.Id)
	require.NoError(t, err)
	change(current)
	require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), current))
	f.clock.Step(11 * time.Second)
}

// location adds a location of DE*ACM with an EVSE of one connector at the station.
func (f *fixture) location(t *testing.T, ocpiId string, publish bool) (*store.AssetLocation, *store.AssetEvse) {
	t.Helper()
	ctx := context.Background()
	loc := &store.AssetLocation{OrgId: testOrg, PartyRef: "party-a", OcpiId: ocpiId, Address: "Example Street 1", City: "Exampletown",
		Country: "DEU", Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: publish}
	require.NoError(t, f.store.CreateAssetLocation(ctx, loc))
	f.evses++
	evse := &store.AssetEvse{OrgId: testOrg, LocationId: loc.Id, StationKey: testStation, OcppEvseId: f.evses,
		Connectors: []*store.AssetConnector{{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32}}}
	require.NoError(t, f.store.CreateAssetEvse(ctx, evse))
	return loc, evse
}

func (f *fixture) enqueue(t *testing.T, conn *store.OcpiConnection, objectKey string, op store.OcpiPushOperation) {
	t.Helper()
	require.NoError(t, f.store.EnqueueOcpiPush(context.Background(), &store.OcpiPushItem{
		ConnectionId: conn.Id, Module: "locations", ObjectKey: objectKey, Operation: op}))
}

// process claims the pushes that are due, sends them at once and returns how many they were.
func (f *fixture) process(t *testing.T) int {
	t.Helper()
	ctx := context.Background()
	var items []*store.OcpiPushItem
	for item := f.worker.Claim(ctx); item != nil; item = f.worker.Claim(ctx) {
		items = append(items, item)
	}
	var sends sync.WaitGroup
	for _, item := range items {
		sends.Go(func() { f.worker.Process(ctx, item) })
	}
	sends.Wait()
	return len(items)
}

func (f *fixture) pushes(t *testing.T, conn *store.OcpiConnection, status store.OcpiPushStatus) []*store.OcpiPushItem {
	t.Helper()
	items, err := f.store.ListOcpiPushes(context.Background(), conn.Id, status, 0)
	require.NoError(t, err)
	return items
}

func (f *fixture) syncOf(t *testing.T, conn *store.OcpiConnection) *store.OcpiModuleSync {
	t.Helper()
	return f.moduleSyncOf(t, conn, "locations")
}

func (f *fixture) moduleSyncOf(t *testing.T, conn *store.OcpiConnection, module string) *store.OcpiModuleSync {
	t.Helper()
	syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), conn.Id)
	require.NoError(t, err)
	for _, s := range syncs {
		if s.Module == module && s.Direction == store.OcpiSyncPush {
			return s
		}
	}
	return nil
}

func (f *fixture) handle(t *testing.T, eventType string, data any) {
	t.Helper()
	payload, err := json.Marshal(data)
	require.NoError(t, err)
	require.NoError(t, f.enqueuer.Handle(context.Background(), eventType, testOrg, payload))
}

func decodeBody[T any](t *testing.T, r ocpitest.Request) T {
	t.Helper()
	var v T
	require.NoError(t, json.Unmarshal(r.Body, &v), string(r.Body))
	return v
}
