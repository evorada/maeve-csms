// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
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
		}})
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
		answer(http.StatusOK, 1000, map[string]any{"token": token, "url": p.URL + "/versions", "roles": []map[string]any{
			{"role": "EMSP", "country_code": "NL", "party_id": "EMS", "business_details": map[string]string{"name": "Peer eMSP"}},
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
		Tenants: m.engine, Parties: m.engine, Connections: m.engine, Pushes: m.engine, Tx: m.engine, Events: domainEvents,
		Peer: client, Sealer: sealer, Clock: m.clock, Config: connections.Config{PublicURLTemplate: "https://{slug}.ocpi.example.com"},
	}
	t.Cleanup(svc.Wait)
	srv, err := api.NewServer(m.engine, m.clock, ocpi.NewOCPI(m.engine, nil, "GB", "TWK", testOrgId), domainEvents,
		api.WithScoper(m.scoper), api.WithOcpiConnections(svc))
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
