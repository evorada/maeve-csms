// SPDX-License-Identifier: Apache-2.0

package hubs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clocktest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
)

const (
	testOrg  = "0193b2c4-0000-7000-8000-0000000000a1"
	listPath = "/2.2.1/hubclientinfo"
)

var testNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

// fixture is the tenant acme with the CPO party DE*ACM (party-a) and a fake hub, on a
// fake clock.
type fixture struct {
	*Parties
	store  *inmemory.Store
	clock  *clocktest.FakeClock
	hub    *ocpitest.FakeEMSP
	sealer *peer.TokenSealer
	n      int // connections so far
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clocktest.NewFakeClock(testNow)
	s := inmemory.NewStore(clk)
	require.NoError(t, s.PutTenant(ctx, &store.Tenant{
		OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "acme", OrgKey: "acme01", Hostnames: []string{"acme.ocpi.example.com"},
		Parties: []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "DE", PartyId: "ACM", Name: "Acme Charging"}},
	}))
	require.NoError(t, s.SyncOcpiTenantParties(ctx, testOrg, []*store.OcpiTenantParty{{Id: "party-a", OrgId: testOrg, CountryCode: "DE",
		PartyId: "ACM", BusinessDetails: store.OcpiBusinessDetails{Name: "Acme Charging"}, Status: store.OcpiTenantPartyStatusActive}}))
	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": bytes.Repeat([]byte{7}, peer.TokenKeySize)}, "k1")
	require.NoError(t, err)
	client, err := peer.NewClient(peer.ClientConfig{AllowHTTP: true, Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}, sealer)
	require.NoError(t, err)
	hub := ocpitest.NewFakeEMSP()
	t.Cleanup(hub.Close)
	return &fixture{Parties: &Parties{Client: client, Connections: s, Tenants: s, Clock: clk}, store: s, clock: clk, hub: hub, sealer: sealer}
}

// connection adds a connected hub connection of party-a to the fake hub.
func (f *fixture) connection(t *testing.T, change func(c *store.OcpiConnection)) *store.OcpiConnection {
	t.Helper()
	f.n++
	token := fmt.Sprintf("token-of-connection-%d", f.n)
	f.hub.Accept(token)
	sealed, err := f.sealer.Seal(token)
	require.NoError(t, err)
	conn := &store.OcpiConnection{
		Id: fmt.Sprintf("00000000-0000-4000-8000-%012d", f.n), OrgId: testOrg, PartyRef: "party-a", Name: "hub",
		Kind: store.OcpiConnectionKindHub, Purpose: store.OcpiConnectionPurposeRoaming, Status: store.OcpiConnectionStatusConnected,
		InitiatedBy: store.OcpiConnectionInitiatorUs, Version: "2.2.1",
		PeerVersionsUrl: f.hub.VersionsURL(), PeerVersionUrl: f.hub.VersionURL(),
		PeerRoles:        []store.OcpiPeerRole{{Role: "HUB", CountryCode: "DE", PartyId: "HUB"}},
		PeerEndpoints:    []store.OcpiPeerEndpoint{{Identifier: "hubclientinfo", Role: "SENDER", Url: f.hub.ModuleURL(v221.ModuleHubClientInfo)}},
		InboundTokenHash: peer.HashToken(token + "-c"), OutboundToken: &sealed,
	}
	if change != nil {
		change(conn)
	}
	require.NoError(t, f.store.CreateOcpiConnection(context.Background(), conn))
	return conn
}

func info(partyId string, role v221.Role, status v221.ConnectionStatus, at time.Time) v221.ClientInfo {
	return v221.ClientInfo{CountryCode: "NL", PartyId: partyId, Role: role, Status: status, LastUpdated: v221.DateTime{Time: at}}
}

// page makes the fake answer the next request for the list with the parties.
func (f *fixture) page(header http.Header, parties ...any) {
	if parties == nil {
		parties = []any{}
	}
	f.hub.Script(http.MethodGet, listPath, ocpitest.Scripted{Data: parties, Header: header, Times: 1})
}

func (f *fixture) lines(t *testing.T, conn *store.OcpiConnection) []string {
	t.Helper()
	parties, _, err := f.store.ListOcpiHubParties(context.Background(), conn.Id, 0, 0)
	require.NoError(t, err)
	out := []string{}
	for _, p := range parties {
		out = append(out, p.CountryCode+p.PartyId+" "+p.Role+" "+p.Status)
	}
	return out
}

func (f *fixture) pullOf(t *testing.T, conn *store.OcpiConnection) *store.OcpiModuleSync {
	t.Helper()
	syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), conn.Id)
	require.NoError(t, err)
	if len(syncs) == 0 {
		return nil
	}
	require.Len(t, syncs, 1)
	assert.Equal(t, "hubclientinfo", syncs[0].Module)
	assert.Equal(t, store.OcpiSyncPull, syncs[0].Direction)
	return syncs[0]
}

func (f *fixture) requests() []ocpitest.Request {
	return f.hub.RequestsTo(http.MethodGet, listPath)
}

func TestFromPeer(t *testing.T) {
	conn := &store.OcpiConnection{Id: "00000000-0000-4000-8000-000000000001"}
	party, err := FromPeer(conn, []byte(`{"country_code":"nl","party_id":"ems","role":"EMSP","status":"PLANNED","last_updated":"2026-12-01T10:16:00Z"}`), testNow)
	require.NoError(t, err)
	want := &store.OcpiHubParty{ConnectionId: conn.Id, CountryCode: "NL", PartyId: "EMS", Role: "EMSP", Status: "PLANNED",
		LastUpdated: time.Date(2026, 12, 1, 10, 16, 0, 0, time.UTC)}
	assert.Equal(t, want, party)
	assert.Equal(t, info("EMS", v221.RoleEMSP, v221.ConnectionStatusPlanned, want.LastUpdated), ToOcpi(party))

	party, err = FromPeer(conn, []byte(`{"country_code":"NL","party_id":"EMS","role":"CPO","status":"SUSPENDED"}`), testNow)
	require.NoError(t, err)
	assert.Equal(t, testNow, party.LastUpdated, "the time of the request")

	for name, body := range map[string]string{
		"null":              `null`,
		"a list":            `[]`,
		"a number as code":  `{"country_code":1,"party_id":"EMS","role":"EMSP","status":"PLANNED"}`,
		"a long party id":   `{"country_code":"NL","party_id":"EMSP","role":"EMSP","status":"PLANNED"}`,
		"no country code":   `{"party_id":"EMS","role":"EMSP","status":"PLANNED"}`,
		"an unknown role":   `{"country_code":"NL","party_id":"EMS","role":"emsp","status":"PLANNED"}`,
		"an unknown status": `{"country_code":"NL","party_id":"EMS","role":"EMSP","status":"ONLINE"}`,
		"a time of its own": `{"country_code":"NL","party_id":"EMS","role":"EMSP","status":"PLANNED","last_updated":"yesterday"}`,
	} {
		_, err := FromPeer(conn, []byte(body), testNow)
		assert.Error(t, err, name)
	}
}

func TestPullTheListOfAHub(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	conn := f.connection(t, nil)
	before := testNow.Add(-time.Hour)

	// with links, an object that is not valid and a party with two roles
	f.page(http.Header{"Link": {`<` + f.hub.ModuleURL(v221.ModuleHubClientInfo) + `?offset=2&limit=2>; rel="next"`}, "X-Total-Count": {"5"}, "X-Limit": {"2"}},
		info("EMS", v221.RoleEMSP, v221.ConnectionStatusConnected, before), info("EMS", "DRIVER", v221.ConnectionStatusConnected, before))
	f.page(http.Header{"X-Total-Count": {"5"}, "X-Limit": {"2"}},
		info("EMS", v221.RoleNSP, v221.ConnectionStatusOffline, before), "text", info("OTH", v221.RoleEMSP, v221.ConnectionStatusPlanned, before))
	n, err := f.Sync(ctx, conn)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, []string{"NLEMS EMSP CONNECTED", "NLEMS NSP OFFLINE", "NLOTH EMSP PLANNED"}, f.lines(t, conn))
	assert.Equal(t, testNow, *f.pullOf(t, conn).LastSuccessAt)
	requests := f.requests()
	require.Len(t, requests, 2)
	for _, r := range requests {
		for _, h := range []string{"OCPI-from-country-code", "OCPI-from-party-id", "OCPI-to-country-code", "OCPI-to-party-id"} {
			assert.Empty(t, r.Header.Get(h), "hubclientinfo is not routed")
		}
		query, err := url.ParseQuery(r.Query)
		require.NoError(t, err)
		assert.False(t, query.Has("date_from"), "always the whole list")
	}

	// without links: an older update changes nothing, and a party that is gone stays
	later := testNow.Add(-time.Minute)
	f.page(http.Header{"X-Limit": {"1"}}, info("EMS", v221.RoleEMSP, v221.ConnectionStatusSuspended, before.Add(-time.Second)))
	f.page(http.Header{"X-Limit": {"1"}}, info("OTH", v221.RoleEMSP, v221.ConnectionStatusConnected, later))
	f.page(http.Header{"X-Limit": {"1"}})
	n, err = f.Sync(ctx, conn)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"NLEMS EMSP CONNECTED", "NLEMS NSP OFFLINE", "NLOTH EMSP CONNECTED"}, f.lines(t, conn))
	assert.Len(t, f.requests(), 5)
}

func TestNothingIsAskedOfAPeerWithoutAList(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for name, change := range map[string]func(c *store.OcpiConnection){
		"no hub":                 func(c *store.OcpiConnection) { c.Kind = store.OcpiConnectionKindDirect },
		"a hub without the list": func(c *store.OcpiConnection) { c.PeerEndpoints[0].Role = "RECEIVER" },
		"the module is disabled": func(c *store.OcpiConnection) { c.DisabledModules = []string{"hubclientinfo"} },
	} {
		conn := f.connection(t, change)
		assert.False(t, Offered(conn), name)
		require.NoError(t, f.OnConnected(ctx, conn))
		assert.Nil(t, f.pullOf(t, conn), name)
	}
	require.NoError(t, f.PullDue(ctx))
	assert.Empty(t, f.hub.Requests())
}

func TestTheJobPullsTheHubsOnceADay(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	failing := f.connection(t, func(c *store.OcpiConnection) { c.PeerEndpoints[0].Url = f.hub.VersionURL() + "/broken" })
	f.hub.Script(http.MethodGet, "/2.2.1/broken", ocpitest.Scripted{HTTPStatus: http.StatusBadGateway})
	good := f.connection(t, nil)
	f.connection(t, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusSuspended })
	job := f.Job()
	assert.Equal(t, 15*time.Minute, job.Interval)

	f.page(nil, info("EMS", v221.RoleEMSP, v221.ConnectionStatusConnected, testNow))
	require.NoError(t, job.Run(ctx))
	assert.Equal(t, []string{"NLEMS EMSP CONNECTED"}, f.lines(t, good))
	assert.Nil(t, f.pullOf(t, failing).LastSuccessAt)

	// only the hub whose pull failed is asked again on the same day
	f.clock.Step(23 * time.Hour)
	require.NoError(t, job.Run(ctx))
	assert.Len(t, f.requests(), 1)
	assert.Len(t, f.hub.RequestsTo(http.MethodGet, "/2.2.1/broken"), 2)
	assert.Equal(t, 2, f.pullOf(t, failing).ConsecutiveFailures)

	// the billing state does not matter; a tenant whose data is being deleted is not pulled
	f.clock.Step(2 * time.Hour)
	_, err := f.store.SetTenantStatus(ctx, testOrg, store.TenantStatusCancelled)
	require.NoError(t, err)
	require.NoError(t, job.Run(ctx))
	assert.Len(t, f.requests(), 2)
	require.NoError(t, f.store.BeginTenantPurge(ctx, testOrg))
	f.clock.Step(25 * time.Hour)
	require.NoError(t, job.Run(ctx))
	_, err = f.Sync(ctx, good)
	require.NoError(t, err)
	assert.Len(t, f.requests(), 2)
}

// brokenStore does not store the parties.
type brokenStore struct{ store.OcpiConnectionStore }

func (brokenStore) SetOcpiHubParty(context.Context, *store.OcpiHubParty) (bool, error) {
	return false, errors.New("the database is gone")
}

func TestAPullThatDoesNotStoreIsRecordedAsFailed(t *testing.T) {
	f := newFixture(t)
	conn := f.connection(t, nil)
	f.Connections = brokenStore{f.store}
	f.page(nil, info("EMS", v221.RoleEMSP, v221.ConnectionStatusConnected, testNow))
	_, err := f.Sync(context.Background(), conn)
	require.ErrorContains(t, err, "page 1: store a party: the database is gone")
	sync := f.pullOf(t, conn)
	assert.Nil(t, sync.LastSuccessAt)
	require.NotNil(t, sync.LastError)
}
