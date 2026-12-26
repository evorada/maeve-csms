// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/connections"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/cpo"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/tokens"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// stubPeer is an eMSP that takes every request: its versions, its 2.2.1 endpoints and
// its credentials module, which answers with a new token each time. failPost makes the
// POST of the credentials fail.
type stubPeer struct {
	*httptest.Server
	mu       sync.Mutex
	tokens   []string // the tokens it handed out
	failPost bool
	hub      bool // it has the role HUB, and a list of two parties
	failList bool
}

func newStubPeer(t *testing.T) *stubPeer {
	t.Helper()
	p := &stubPeer{}
	p.Server = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.Close)
	return p
}

func (p *stubPeer) serve(w http.ResponseWriter, r *http.Request) {
	answer := func(status, code int, data any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"status_code": code, "data": data, "timestamp": "2026-01-02T03:04:05Z"})
	}
	switch {
	case r.URL.Path == "/versions":
		answer(http.StatusOK, 1000, []map[string]string{{"version": "2.2.1", "url": p.URL + "/2.2.1"}})
	case r.URL.Path == "/2.2.1":
		answer(http.StatusOK, 1000, map[string]any{"version": "2.2.1", "endpoints": []map[string]string{
			{"identifier": "credentials", "role": "RECEIVER", "url": p.URL + "/credentials"},
			{"identifier": "locations", "role": "RECEIVER", "url": p.URL + "/locations"},
			{"identifier": "cdrs", "role": "RECEIVER", "url": p.URL + "/cdrs"},
			{"identifier": "tokens", "role": "SENDER", "url": p.URL + "/tokens"},
			{"identifier": "hubclientinfo", "role": "SENDER", "url": p.URL + "/hubclientinfo"},
		}})
	case r.URL.Path == "/hubclientinfo" && p.failList:
		answer(http.StatusOK, 3000, nil)
	case r.URL.Path == "/hubclientinfo":
		answer(http.StatusOK, 1000, []map[string]string{
			{"country_code": "NL", "party_id": "EMS", "role": "EMSP", "status": "CONNECTED", "last_updated": "2026-01-02T03:04:05Z"},
			{"country_code": "DE", "party_id": "NSP", "role": "NSP", "status": "SUSPENDED", "last_updated": "2026-01-02T03:04:05Z"},
		})
	case r.URL.Path == "/tokens":
		answer(http.StatusOK, 1000, []map[string]any{
			{"country_code": "NL", "party_id": "EMS", "uid": "04A1", "type": "RFID", "contract_id": "NL-EMS-C1", "issuer": "Peer eMSP",
				"valid": true, "whitelist": "ALLOWED", "last_updated": "2026-01-02T03:04:05Z"},
			{"country_code": "NL", "party_id": "EMS", "uid": "04A2", "type": "RFID", "contract_id": "NL-EMS-C2", "issuer": "Peer eMSP",
				"valid": false, "whitelist": "NEVER", "last_updated": "2026-01-02T03:04:05Z"},
		})
	case r.URL.Path == "/credentials" && r.Method == http.MethodDelete:
		answer(http.StatusOK, 1000, nil)
	case r.URL.Path == "/credentials":
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.failPost && r.Method == http.MethodPost {
			answer(http.StatusInternalServerError, 3000, nil)
			return
		}
		token := "peer-token-" + strings.Repeat("c", len(p.tokens)+1)
		p.tokens = append(p.tokens, token)
		role := "EMSP"
		if p.hub {
			role = "HUB"
		}
		answer(http.StatusOK, 1000, map[string]any{"token": token, "url": p.URL + "/versions", "roles": []map[string]any{
			{"role": role, "country_code": "NL", "party_id": "EMS", "business_details": map[string]string{"name": "Peer eMSP"}},
		}})
	default:
		http.NotFound(w, r)
	}
}

func (p *stubPeer) handedOut() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.tokens...)
}

// ocpiRouter is the router of an API server of a multi-party manager: the parties of the
// tenants A and B are OCPI parties.
func (m *multiTenant) ocpiRouter(t *testing.T) *chi.Mux {
	t.Helper()
	return m.ocpiRouterWith(t, &push.LocationSyncer{Assets: m.engine, Index: m.engine, Pushes: m.engine},
		&push.CdrSyncer{Cdrs: m.engine, Pushes: m.engine})
}

// ocpiRouterWith is ocpiRouter with the syncers of the modules that are pushed.
func (m *multiTenant) ocpiRouterWith(t *testing.T, pushed ...push.Syncer) *chi.Mux {
	t.Helper()
	ctx := context.Background()
	for _, orgId := range []string{orgA, orgB} {
		tenant, err := m.engine.GetTenant(ctx, orgId)
		require.NoError(t, err)
		require.NoError(t, cpo.SyncTenantParties(ctx, m.engine, tenant))
	}
	sealer, err := peer.NewTokenSealer(map[string][]byte{"k1": bytes.Repeat([]byte{3}, peer.TokenKeySize)}, "k1")
	require.NoError(t, err)
	client, err := peer.NewClient(peer.ClientConfig{AllowHTTP: true, Timeout: 5 * time.Second, MaxResponseBytes: 1 << 20}, sealer)
	require.NoError(t, err)
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	svc := &connections.Service{
		Tenants: m.engine, Parties: m.engine, Connections: m.engine, Pushes: m.engine, Tokens: m.engine, Tx: m.engine, Events: domainEvents,
		Peer: client, Sealer: sealer, Clock: m.clock, Config: connections.Config{PublicURLTemplate: "https://{slug}.ocpi.example.com"},
	}
	t.Cleanup(svc.Wait)
	srv, err := api.NewServer(m.engine, m.clock, ocpi.NewOCPI(m.engine, nil, "GB", "TWK", testOrgId), domainEvents,
		api.WithScoper(m.scoper), api.WithOcpiConnections(svc),
		api.WithOcpiSyncers(append(pushed, &tokens.Puller{Client: client, Tokens: m.engine, Connections: m.engine, Parties: m.engine,
			Tenants: m.engine, Clock: m.clock}, &hubs.Parties{Client: client, Connections: m.engine, Tenants: m.engine, Clock: m.clock})...))
	require.NoError(t, err)
	return routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
}

func registerBody(peerURL, token string) string {
	return `{"name":"Peer eMSP","kind":"direct","peer_versions_url":"` + peerURL + `/versions","peer_token":"` + token + `"}`
}

func TestOcpiParties(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouter(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	rr := inSpec(t, r, as(callerOfA, http.MethodGet, "/ocpi/parties", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, api.OcpiPartyList{Items: []api.OcpiParty{{
		Id: partyOfA, OrgId: orgA, CountryCode: "BE", PartyId: "AAA", Status: api.OcpiPartyStatusActive, Name: "BEAAA",
		BaseUrl: "https://tenant-a.ocpi.example.com/BEAAA/cpo", VersionsUrl: "https://tenant-a.ocpi.example.com/BEAAA/cpo/versions",
	}}}, decode[api.OcpiPartyList](t, rr))

	rr = serve(r, as(callerOfA, http.MethodGet, "/ocpi/parties?org_id="+orgB, ""))
	assert.Equal(t, http.StatusNotFound, rr.Code, "an org outside the scope")

	rr = serve(r, as(callerOf(orgC, tenancy.OrgScopeSelf), http.MethodGet, "/ocpi/parties", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"items":[]}`, rr.Body.String(), "a tenant without parties")
}

func TestOcpiConnectionOperations(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouter(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	connectionsOfA := "/ocpi/parties/" + partyOfA + "/connections"

	// create: token A only in this answer
	rr := inSpec(t, r, as(callerOfA, http.MethodPost, connectionsOfA, `{"name":"Waiting peer","kind":"direct"}`))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	created := decode[api.OcpiConnectionCreated](t, rr)
	assert.NotEmpty(t, created.TokenA)
	assert.Equal(t, "https://tenant-a.ocpi.example.com/BEAAA/cpo/versions", created.VersionsUrl)
	assert.Equal(t, api.OcpiConnectionStatusPending, created.Connection.Status)
	assert.Equal(t, api.OcpiConnectionInitiatedByPeer, created.Connection.InitiatedBy)
	assert.Equal(t, api.OcpiConnectionPurposeRoaming, created.Connection.Purpose)
	assert.Equal(t, "/api/v0/ocpi/connections/"+created.Connection.Id, rr.Header().Get("Location"))

	// register with a peer
	stub := newStubPeer(t)
	rr = inSpec(t, r, as(callerOfA, http.MethodPost, connectionsOfA+":register", registerBody(stub.URL, "peer-token-a")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	registered := decode[api.OcpiConnection](t, rr)
	assert.Equal(t, api.OcpiConnectionStatusConnected, registered.Status)
	assert.Equal(t, []api.OcpiPeerRole{{Role: "EMSP", CountryCode: "NL", PartyId: "EMS", Name: "Peer eMSP"}}, registered.PeerRoles)
	assert.Equal(t, stub.URL+"/versions", registered.PeerVersionsUrl)
	require.NotNil(t, registered.RegisteredAt)
	connection := "/ocpi/connections/" + registered.Id

	// list and get
	rr = inSpec(t, r, as(callerOfA, http.MethodGet, connectionsOfA, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Len(t, decode[api.OcpiConnectionList](t, rr).Items, 2)
	rr = inSpec(t, r, as(callerOfA, http.MethodGet, connection, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	got := decode[api.OcpiConnection](t, rr)
	require.NotNil(t, got.Modules)
	assert.Empty(t, *got.Modules)

	// change, suspend, resume
	rr = inSpec(t, r, as(callerOfA, http.MethodPatch, connection, `{"name":"Renamed","disabled_modules":["tokens"],"suspended":true}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	changed := decode[api.OcpiConnection](t, rr)
	assert.Equal(t, "Renamed", changed.Name)
	assert.Equal(t, []string{"tokens"}, changed.DisabledModules)
	assert.Equal(t, api.OcpiConnectionStatusSuspended, changed.Status)
	rr = serve(r, as(callerOfA, http.MethodPost, connection+":rotate-token", ""))
	assert.Equal(t, http.StatusConflict, rr.Code, "a suspended connection does not rotate")
	rr = inSpec(t, r, as(callerOfA, http.MethodPatch, connection, `{"suspended":false}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = inSpec(t, r, as(callerOfA, http.MethodPatch, connection, `{"disabled_modules":["chargingprofiles"]}`))
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	// rotate and close
	rr = serve(r, as(callerOfA, http.MethodPost, connection+":rotate-token", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, api.OcpiConnectionStatusConnected, decode[api.OcpiConnection](t, rr).Status)
	rr = inSpec(t, r, as(callerOfA, http.MethodDelete, connection, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, api.OcpiConnectionStatusClosed, decode[api.OcpiConnection](t, rr).Status)

	t.Run("no other answer holds a token", func(t *testing.T) {
		tokens := append(stub.handedOut(), created.TokenA, "peer-token-a")
		require.Len(t, tokens, 4)
		for _, req := range []*http.Request{
			as(callerOfA, http.MethodGet, connectionsOfA, ""),
			as(callerOfA, http.MethodGet, connection, ""),
			as(callerOfA, http.MethodGet, "/ocpi/connections/"+created.Connection.Id, ""),
			as(callerOfA, http.MethodPost, connectionsOfA+":register", registerBody(stub.URL, "peer-token-a")),
		} {
			rr := serve(r, req)
			require.Less(t, rr.Code, 300, rr.Body.String())
			for _, token := range tokens {
				assert.NotContains(t, rr.Body.String(), token)
			}
		}
	})
}

func TestOcpiConnectionsOfAnotherOrg(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouter(t)
	callerOfA, callerOfB := callerOf(orgA, tenancy.OrgScopeSelf), callerOf(orgB, tenancy.OrgScopeSelf)
	rr := serve(r, as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections", `{"name":"Peer","kind":"direct"}`))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	connection := "/ocpi/connections/" + decode[api.OcpiConnectionCreated](t, rr).Connection.Id

	for _, req := range []*http.Request{
		as(callerOfB, http.MethodGet, "/ocpi/parties/"+partyOfA+"/connections", ""),
		as(callerOfB, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections", `{"name":"Peer","kind":"direct"}`),
		as(callerOfB, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections:register", registerBody("https://emsp.example.com", "t")),
		as(callerOfB, http.MethodPost, "/ocpi/parties/unknown/connections", `{"name":"Peer","kind":"direct"}`),
		as(callerOfB, http.MethodGet, connection, ""),
		as(callerOfB, http.MethodPatch, connection, `{"name":"Mine"}`),
		as(callerOfB, http.MethodPost, connection+":rotate-token", ""),
		as(callerOfB, http.MethodDelete, connection, ""),
		as(callerOfB, http.MethodGet, "/ocpi/connections/"+unknownAssetId, ""),
	} {
		rr := serve(r, req)
		assert.Equal(t, http.StatusNotFound, rr.Code, "%s %s: %s", req.Method, req.URL, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
	}
}

func TestOcpiConnectionsOfASuspendedTenant(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouter(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	stub := newStubPeer(t)
	rr := serve(r, as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections:register", registerBody(stub.URL, "peer-token-a")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	connection := "/ocpi/connections/" + decode[api.OcpiConnection](t, rr).Id
	m.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	for _, req := range []*http.Request{
		as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections", `{"name":"Peer","kind":"direct"}`),
		as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections:register", registerBody(stub.URL, "peer-token-a")),
	} {
		rr := inSpec(t, r, req)
		assert.Equal(t, http.StatusForbidden, rr.Code, "%s %s", req.Method, req.URL)
		assert.JSONEq(t, suspendedBody, rr.Body.String())
	}

	// the specification helper of the tests does not match the :action paths
	for _, c := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/ocpi/parties", ""},
		{http.MethodGet, "/ocpi/parties/" + partyOfA + "/connections", ""},
		{http.MethodGet, connection, ""},
		{http.MethodPatch, connection, `{"suspended":true}`},
		{http.MethodPatch, connection, `{"suspended":false}`},
		{http.MethodPost, connection + ":rotate-token", ""},
		{http.MethodDelete, connection, ""},
	} {
		rr := serve(r, as(callerOfA, c.method, c.path, c.body))
		assert.Equal(t, http.StatusOK, rr.Code, "%s %s: %s", c.method, c.path, rr.Body.String())
	}
}

func TestOcpiRegistrationThatFails(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouter(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	stub := newStubPeer(t)
	stub.failPost = true

	rr := inSpec(t, r, as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections:register", registerBody(stub.URL, "peer-token-a")))
	require.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "peer-token-a")
	rr = serve(r, as(callerOfA, http.MethodGet, "/ocpi/parties/"+partyOfA+"/connections", ""))
	require.Equal(t, http.StatusOK, rr.Code)
	items := decode[api.OcpiConnectionList](t, rr).Items
	require.Len(t, items, 1)
	assert.Equal(t, api.OcpiConnectionStatusFailed, items[0].Status)
	require.NotNil(t, items[0].LastError)
	assert.Contains(t, rr.Body.String(), items[0].Id)

	for body, status := range map[string]int{
		`{"name":"Peer","kind":"direct","purpose":"adhoc"}`: http.StatusBadRequest,
		`{"name":"Peer","kind":"internal"}`:                 http.StatusBadRequest, // no internal host suffix
		`{"name":"Peer","kind":"other"}`:                    http.StatusBadRequest,
		`{"kind":"direct"}`:                                 http.StatusBadRequest,
	} {
		rr := serve(r, as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections", body))
		assert.Equal(t, status, rr.Code, "%s: %s", body, rr.Body.String())
	}
}

func TestOcpiConnectionsWithoutMultiPartyOcpi(t *testing.T) {
	m := newMultiTenant(t)
	r := m.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	for _, req := range []*http.Request{
		as(callerOfA, http.MethodGet, "/ocpi/parties", ""),
		as(callerOfA, http.MethodGet, "/ocpi/parties/"+partyOfA+"/connections", ""),
		as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections", `{"name":"Peer","kind":"direct"}`),
		as(callerOfA, http.MethodGet, "/ocpi/connections/"+unknownAssetId, ""),
	} {
		rr := serve(r, req)
		assert.Equal(t, http.StatusNotFound, rr.Code, "%s %s", req.Method, req.URL)
	}
}

func TestOcpiConnectionPushes(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouter(t)
	ctx := context.Background()
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	stub := newStubPeer(t)
	rr := serve(r, as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections:register", registerBody(stub.URL, "peer-token-a")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	connectionId := decode[api.OcpiConnection](t, rr).Id
	connection := "/ocpi/connections/" + connectionId
	for i, publish := range []bool{true, true, false} {
		require.NoError(t, m.engine.CreateAssetLocation(ctx, &store.AssetLocation{
			OrgId: orgA, PartyRef: partyOfA, OcpiId: fmt.Sprintf("SYNC-%d", i),
			Address: "Calle Mayor 1", City: "Madrid", Country: "ESP", Latitude: "40.416775", Longitude: "-3.703790",
			TimeZone: "Europe/Madrid", Publish: publish,
		}))
	}
	m.assetsOf(t, orgB, stationOfB) // of another tenant
	sync := func(t *testing.T, body string) *httptest.ResponseRecorder {
		t.Helper()
		// the specification helper of the tests does not match the :action paths
		return serve(r, as(callerOfA, http.MethodPost, connection+":sync", body))
	}
	pushes := func(t *testing.T, query string) []api.OcpiPushItem {
		t.Helper()
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, connection+"/pushes"+query, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decode[api.OcpiPushList](t, rr).Items
	}

	// a PUT of each published location of the party
	rr = sync(t, `{"module":"locations"}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, api.OcpiSyncResult{Module: "locations", Enqueued: 2}, decode[api.OcpiSyncResult](t, rr))
	pending := pushes(t, "?status=pending")
	require.Len(t, pending, 2)
	for _, p := range pending {
		assert.Equal(t, "locations", p.Module)
		assert.Equal(t, api.OcpiPushOperationPut, p.Operation)
		assert.Equal(t, api.OcpiPushStatusPending, p.Status)
		assert.Zero(t, p.Attempts)
	}
	rr = sync(t, `{"module":"locations"}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Len(t, pushes(t, ""), 2, "a sync again merges into the queued pushes")
	assert.Empty(t, pushes(t, "?status=failed"))
	assert.Len(t, pushes(t, "?limit=1"), 1)

	// a failed push is queued again once
	require.NoError(t, m.engine.FailOcpiPush(ctx, pending[0].Id, "HTTP 500"))
	failed := pushes(t, "?status=failed")
	require.Len(t, failed, 1)
	assert.Equal(t, pending[0].Id, failed[0].Id)
	assert.Equal(t, ptr("HTTP 500"), failed[0].LastError)
	retry := fmt.Sprintf("%s/pushes/%d:retry", connection, failed[0].Id)
	rr = serve(r, as(callerOfA, http.MethodPost, retry, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	retried := decode[api.OcpiPushItem](t, rr)
	assert.Equal(t, api.OcpiPushStatusPending, retried.Status)
	assert.Equal(t, 2, retried.Attempts)
	assert.Len(t, pushes(t, "?status=pending"), 2)
	rr = serve(r, as(callerOfA, http.MethodPost, retry, ""))
	assert.Equal(t, http.StatusConflict, rr.Code, "a pending push: %s", rr.Body.String())
	rr = serve(r, as(callerOfA, http.MethodPost, connection+"/pushes/999999:retry", ""))
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	// a suspended tenant syncs: roaming is charging
	m.setTenantStatus(t, orgA, store.TenantStatusSuspended)
	rr = sync(t, `{"module":"locations"}`)
	assert.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	m.setTenantStatus(t, orgA, store.TenantStatusActive)

	// a POST of each CDR of the eMSP of the connection that was never delivered
	session := &store.OcpiSessionRecord{Id: "0193b2c4-0000-7000-8000-00000000d001", OrgId: orgA, PartyRef: partyOfA,
		ConnectionId: connectionId, EmspCountryCode: "NL", EmspPartyId: "EMS", StationKey: "cs-sync", TransactionId: "tx-sync",
		Status: store.OcpiSessionStatusCompleted, Data: []byte(`{}`), LastUpdated: m.clock.Now()}
	require.NoError(t, m.engine.UpsertOcpiSession(ctx, session))
	for _, id := range []string{"cdr-sync-1", "cdr-sync-2"} {
		require.NoError(t, m.engine.CreateOcpiCdr(ctx, &store.OcpiCdrRecord{Id: id, OrgId: orgA, PartyRef: partyOfA,
			ConnectionId: connectionId, EmspCountryCode: "NL", EmspPartyId: "EMS", SessionId: &session.Id, Data: []byte(`{}`),
			LastUpdated: m.clock.Now()}))
	}
	require.NoError(t, m.engine.MarkOcpiCdrDelivered(ctx, "cdr-sync-2", connectionId, m.clock.Now(), nil))
	rr = sync(t, `{"module":"cdrs"}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, api.OcpiSyncResult{Module: "cdrs", Enqueued: 1}, decode[api.OcpiSyncResult](t, rr))

	for _, c := range []struct {
		name, patch, body string
		want              int
	}{
		{name: "the parties of a peer that is no hub", body: `{"module":"hubclientinfo"}`, want: http.StatusConflict},
		{name: "an unknown module", body: `{"module":"chargingprofiles"}`, want: http.StatusBadRequest},
		{name: "a connection with the module disabled", patch: `{"disabled_modules":["locations"]}`, body: `{"module":"locations"}`, want: http.StatusConflict},
		{name: "the module enabled again", patch: `{"disabled_modules":[]}`, body: `{"module":"locations"}`, want: http.StatusAccepted},
		{name: "a suspended connection", patch: `{"suspended":true}`, body: `{"module":"locations"}`, want: http.StatusConflict},
	} {
		if c.patch != "" {
			rr := serve(r, as(callerOfA, http.MethodPatch, connection, c.patch))
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		}
		rr := sync(t, c.body)
		assert.Equal(t, c.want, rr.Code, "%s: %s", c.name, rr.Body.String())
	}

	rr = serve(r, as(callerOfA, http.MethodGet, connection+"/pushes?limit=501", ""))
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	callerOfB := callerOf(orgB, tenancy.OrgScopeSelf)
	for _, req := range []*http.Request{
		as(callerOfB, http.MethodPost, connection+":sync", `{"module":"locations"}`),
		as(callerOfB, http.MethodGet, connection+"/pushes", ""),
		as(callerOfB, http.MethodPost, retry, ""),
	} {
		rr := serve(r, req)
		assert.Equal(t, http.StatusNotFound, rr.Code, "%s %s: the connection of another tenant", req.Method, req.URL)
	}
	assert.NotContains(t, rr.Body.String(), "peer-token")
}

// The tokens of a peer are pulled and listed also when the pushes are off.
func TestOcpiConnectionTokens(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouterWith(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	rr := serve(r, as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections:register", registerBody(newStubPeer(t).URL, "peer-token-a")))
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	connection := "/ocpi/connections/" + decode[api.OcpiConnection](t, rr).Id

	rr = serve(r, as(callerOfA, http.MethodPost, connection+":sync", `{"module":"locations"}`))
	assert.Equal(t, http.StatusConflict, rr.Code, "the pushes are off: %s", rr.Body.String())
	rr = serve(r, as(callerOfA, http.MethodPost, connection+":sync", `{"module":"tokens"}`))
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, api.OcpiSyncResult{Module: "tokens", Enqueued: 2}, decode[api.OcpiSyncResult](t, rr))

	rr = inSpec(t, r, as(callerOfA, http.MethodGet, connection+"/tokens?offset=1&limit=1", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "2", rr.Header().Get("X-Total-Count"))
	assert.JSONEq(t, `{"items":[{"country_code":"NL","party_id":"EMS","uid":"04A2","type":"RFID","contract_id":"NL-EMS-C2",
		"visual_number":null,"issuer":"Peer eMSP","group_id":null,"valid":false,"whitelist":"NEVER","last_updated":"2026-01-02T03:04:05Z"}]}`,
		rr.Body.String())
	rr = serve(r, as(callerOfA, http.MethodGet, connection+"/tokens?limit=501", ""))
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	rr = serve(r, as(callerOf(orgB, tenancy.OrgScopeSelf), http.MethodGet, connection+"/tokens", ""))
	assert.Equal(t, http.StatusNotFound, rr.Code, "the connection of another tenant")

	rr = serve(r, as(callerOfA, http.MethodPatch, connection, `{"disabled_modules":["tokens"]}`))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = serve(r, as(callerOfA, http.MethodPost, connection+":sync", `{"module":"tokens"}`))
	assert.Equal(t, http.StatusConflict, rr.Code, "the module is disabled: %s", rr.Body.String())
}

// The parties of a hub are pulled and listed.
func TestOcpiConnectionHubParties(t *testing.T) {
	m := newMultiTenant(t)
	r := m.ocpiRouterWith(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	hub, direct := newStubPeer(t), newStubPeer(t)
	hub.hub = true
	register := func(peer *stubPeer, kind string) string {
		body := strings.Replace(registerBody(peer.URL, "peer-token-a"), `"kind":"direct"`, `"kind":"`+kind+`"`, 1)
		rr := serve(r, as(callerOfA, http.MethodPost, "/ocpi/parties/"+partyOfA+"/connections:register", body))
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		return "/ocpi/connections/" + decode[api.OcpiConnection](t, rr).Id
	}
	connection := register(hub, "hub")

	rr := inSpec(t, r, as(callerOfA, http.MethodGet, connection+"/hub-parties", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"items":[]}`, rr.Body.String())
	rr = serve(r, as(callerOfA, http.MethodPost, connection+":sync", `{"module":"hubclientinfo"}`))
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, api.OcpiSyncResult{Module: "hubclientinfo", Enqueued: 2}, decode[api.OcpiSyncResult](t, rr))
	rr = inSpec(t, r, as(callerOfA, http.MethodGet, connection+"/hub-parties?offset=1&limit=1", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "2", rr.Header().Get("X-Total-Count"))
	assert.JSONEq(t, `{"items":[{"country_code":"NL","party_id":"EMS","role":"EMSP","status":"CONNECTED","last_updated":"2026-01-02T03:04:05Z"}]}`,
		rr.Body.String())
	rr = serve(r, as(callerOfA, http.MethodGet, connection+"/hub-parties?limit=501", ""))
	assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	for _, req := range []*http.Request{
		as(callerOf(orgB, tenancy.OrgScopeSelf), http.MethodGet, connection+"/hub-parties", ""),
		as(callerOf(orgB, tenancy.OrgScopeSelf), http.MethodPost, connection+":sync", `{"module":"hubclientinfo"}`),
	} {
		assert.Equal(t, http.StatusNotFound, serve(r, req).Code, "the connection of another tenant")
	}

	hub.failList = true
	rr = serve(r, as(callerOfA, http.MethodPost, connection+":sync", `{"module":"hubclientinfo"}`))
	assert.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
	rr = serve(r, as(callerOfA, http.MethodGet, connection, ""))
	assert.Contains(t, rr.Body.String(), "OCPI status 3000", "the module says why")

	rr = serve(r, as(callerOfA, http.MethodGet, register(direct, "direct")+"/hub-parties", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"items":[]}`, rr.Body.String(), "a peer that is no hub")
}
