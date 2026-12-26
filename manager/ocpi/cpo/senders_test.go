// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/commands"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/internal/ocpitest"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// withEveryModule serves every module on the fixture.
func withEveryModule(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	config := f.server.deps.Config
	config.MaxRequestBytes = 1 << 12
	parties := &hubs.Parties{Client: f.svc.Peer, Connections: f.store, Tenants: f.store, Clock: f.svc.Clock}
	f.server = NewServer(Deps{Tenants: f.store, Parties: f.store, Connections: f.store, Credentials: f.svc,
		Locations: &render.LocationRenderer{Assets: f.store, Index: f.store, Status: f.store, Stations: f.store},
		Assets:    f.store, LocationIndex: f.store, Sessions: f.store, Cdrs: f.store, Tariffs: f.store, Tokens: f.store, Tx: f.store,
		Commands: &commands.Service{Store: f.store, Queue: &commandQueue{}, Client: f.svc.Peer, Hubs: parties, Clock: f.svc.Clock,
			Config: commands.Config{ResultTimeout: time.Minute, ResponseTimeout: 30 * time.Second}},
		Hubs: parties, Clock: f.svc.Clock, Config: config})
	return f
}

// from are the headers of a request of the party "<country><party>".
func from(party string) []string {
	return []string{"OCPI-from-country-code", party[:2], "OCPI-from-party-id", party[2:], "OCPI-to-country-code", "DE", "OCPI-to-party-id", "ACM"}
}

// listParty stores a party in the list of the hub.
func (f *fixture) listParty(t *testing.T, party, role, status string) {
	t.Helper()
	_, err := f.store.SetOcpiHubParty(context.Background(), &store.OcpiHubParty{ConnectionId: hubConnection, CountryCode: party[:2],
		PartyId: party[2:], Role: role, Status: status, LastUpdated: testNow})
	require.NoError(t, err)
}

// wholeList makes the hub one whose list was pulled a moment ago.
func (f *fixture) wholeList(t *testing.T) {
	t.Helper()
	f.changeConnection(t, hubConnection, func(c *store.OcpiConnection) {
		c.PeerEndpoints = append(c.PeerEndpoints, store.OcpiPeerEndpoint{Identifier: "hubclientinfo", Role: "SENDER", Url: "https://hub.example.com/hubclientinfo"})
	})
	_, err := f.store.RecordOcpiModuleSync(context.Background(), hubConnection, "hubclientinfo", store.OcpiSyncPull, f.svc.Clock.Now(), nil)
	require.NoError(t, err)
}

func TestSendersThroughAHub(t *testing.T) {
	f := withEveryModule(t)
	get := func(headers ...string) (int, string) {
		t.Helper()
		rec := f.call(t, http.MethodGet, tariffsURL, tokenHub, nil, headers...)
		env := decodeEnvelope(t, rec)
		assert.Equal(t, http.StatusOK, rec.Code, "a refusal is no HTTP error")
		if env.StatusCode == v221.StatusSuccess {
			assert.Equal(t, headers[1]+headers[3], rec.Header().Get("OCPI-to-country-code")+rec.Header().Get("OCPI-to-party-id"))
		}
		return env.StatusCode, env.StatusMessage
	}
	code, _ := get(from("NLNEW")...)
	assert.Equal(t, v221.StatusSuccess, code, "any party through a hub without a list")

	f.wholeList(t)
	f.listParty(t, "NLEMS", "EMSP", "CONNECTED")
	f.listParty(t, "NLPLA", "EMSP", "PLANNED")
	f.listParty(t, "NLOFF", "EMSP", "OFFLINE")
	f.listParty(t, "NLNSP", "NSP", "CONNECTED")
	f.listParty(t, "NLSUS", "EMSP", "SUSPENDED")
	for _, party := range []string{"DEHUB", "NLEMS", "NLPLA", "NLOFF", "NLNSP"} {
		code, message := get(from(party)...)
		assert.Equal(t, v221.StatusSuccess, code, "%s: %s", party, message)
	}
	for _, party := range []string{"NLSUS", "NLNEW", "NLLONGER"} {
		code, message := get(from(party)...)
		assert.Equal(t, v221.StatusInvalidParameters, code, party)
		assert.Equal(t, "unknown sender party", message, party)
	}
	code, _ = get()
	assert.Equal(t, v221.StatusInvalidParameters, code, "no sender")
	assert.Equal(t, []string{"NLEMS EMSP CONNECTED", "NLNSP NSP CONNECTED", "NLOFF EMSP OFFLINE", "NLPLA EMSP PLANNED", "NLSUS EMSP SUSPENDED"},
		hubParties(t, f), "a request changes no party")
}

// Every route is behind the check of the sender, but for those that have no routing headers.
func TestEveryFunctionalModuleChecksTheSender(t *testing.T) {
	f := withEveryModule(t)
	f.wholeList(t)
	f.listParty(t, "NLEMS", "EMSP", "CONNECTED")
	functional := map[v221.ModuleID]bool{}
	for _, m := range f.server.modules {
		if m.Identifier != v221.ModuleCredentials && m.Identifier != v221.ModuleHubClientInfo {
			functional[m.Identifier] = false
		}
	}
	require.Len(t, functional, 6)
	parameter := regexp.MustCompile(`\{\w+\}`)
	require.NoError(t, chi.Walk(f.server.Handler().(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		_, path, ok := strings.Cut(route, "/2.2.1/")
		module := v221.ModuleID(strings.Split(path, "/")[0])
		if !ok || module == "" || module == v221.ModuleCredentials || module == v221.ModuleHubClientInfo {
			return nil
		}
		functional[module] = true
		url := "http://" + testHost + "/DEACM/cpo/2.2.1/" + parameter.ReplaceAllString(path, "NL")
		env := decodeEnvelope(t, f.call(t, method, url, tokenHub, strings.NewReader("{}"), from("NLNEW")...))
		assert.Equal(t, "unknown sender party", env.StatusMessage, "%s %s", method, route)
		return nil
	}))
	for module, checked := range functional {
		assert.True(t, checked, module)
	}
}

func TestTokensThatAHubBroadcasts(t *testing.T) {
	f := withEveryModule(t)
	patch := func() *strings.Reader {
		return strings.NewReader(`{"valid":false,"last_updated":"2026-12-22T00:00:00Z"}`)
	}
	f.wholeList(t)
	f.listParty(t, "NLEMS", "EMSP", "CONNECTED")
	f.listParty(t, "BEOTH", "EMSP", "CONNECTED")

	// the hub sends the token of an eMSP of its list
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenHub, tokenBody(t, nil), from("DEHUB")...), http.StatusOK, v221.StatusSuccess)
	token := storedToken(t, f, "party-a")
	require.NotNil(t, token)
	assert.Equal(t, []string{"NL", "EMS", hubConnection}, []string{token.CountryCode, token.PartyId, token.ConnectionId})
	assertStatus(t, f.call(t, http.MethodGet, cardURL, tokenHub, nil, from("DEHUB")...), http.StatusOK, v221.StatusSuccess)
	assertStatus(t, f.call(t, http.MethodPatch, cardURL, tokenHub, patch(), from("DEHUB")...), http.StatusOK, v221.StatusSuccess)
	assert.False(t, storedToken(t, f, "party-a").Valid)

	// another eMSP behind the hub, for the same token
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenHub, tokenBody(t, nil), from("BEOTH")...), http.StatusOK, v221.StatusInvalidParameters)
	assertStatus(t, f.call(t, http.MethodGet, cardURL, tokenHub, nil, from("BEOTH")...), http.StatusNotFound, v221.StatusUnknownToken)
	assertStatus(t, f.call(t, http.MethodPatch, cardURL, tokenHub, patch(), from("BEOTH")...), http.StatusNotFound, v221.StatusUnknownToken)

	// the hub, for an eMSP that is not in its list, or suspended
	f.listParty(t, "FRSUS", "EMSP", "SUSPENDED")
	for url, party := range map[string]string{tokensURL + "FR/NEW/04C1D2E3F4A580": "FRNEW", tokensURL + "FR/SUS/04C1D2E3F4A580": "FRSUS"} {
		body := tokenBody(t, map[string]any{"country_code": party[:2], "party_id": party[2:]})
		assertStatus(t, f.call(t, http.MethodPut, url, tokenHub, body, from("DEHUB")...), http.StatusOK, v221.StatusInvalidParameters, party)
	}
}

func TestAHubWithoutAListBroadcastsAnyToken(t *testing.T) {
	f := withEveryModule(t)
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenHub, tokenBody(t, nil), from("DEHUB")...), http.StatusOK, v221.StatusSuccess)
	assert.NotNil(t, storedToken(t, f, "party-a"))
}

func TestAPartyThatIsNewAtTheHub(t *testing.T) {
	f := withEveryModule(t)
	hub := ocpitest.NewFakeEMSP()
	t.Cleanup(hub.Close)
	hub.Accept("token-of-the-hub")
	sealed, err := f.svc.Sealer.Seal("token-of-the-hub")
	require.NoError(t, err)
	f.changeConnection(t, hubConnection, func(c *store.OcpiConnection) {
		c.OutboundToken, c.PeerVersionsUrl, c.PeerVersionUrl = &sealed, hub.VersionsURL(), hub.VersionURL()
		c.PeerEndpoints = []store.OcpiPeerEndpoint{{Identifier: "hubclientinfo", Role: "SENDER", Url: hub.ModuleURL(v221.ModuleHubClientInfo)}}
	})
	_, err = f.store.RecordOcpiModuleSync(context.Background(), hubConnection, "hubclientinfo", store.OcpiSyncPull, f.svc.Clock.Now().Add(-time.Hour), nil)
	require.NoError(t, err)
	f.listParty(t, "NLEMS", "EMSP", "CONNECTED")
	hub.Script(http.MethodGet, "/2.2.1/hubclientinfo", ocpitest.Scripted{Data: []any{json.RawMessage(
		`{"country_code":"NL","party_id":"NEW","role":"EMSP","status":"CONNECTED","last_updated":"2026-12-22T08:00:00Z"}`)}})

	rec := f.call(t, http.MethodGet, tariffsURL, tokenHub, nil, from("NLNEW")...)
	assertStatus(t, rec, http.StatusOK, v221.StatusInvalidParameters)
	require.Eventually(t, func() bool {
		return decodeEnvelope(t, f.call(t, http.MethodGet, tariffsURL, tokenHub, nil, from("NLNEW")...)).StatusCode == v221.StatusSuccess
	}, 5*time.Second, 5*time.Millisecond)
	assert.Len(t, hub.RequestsTo(http.MethodGet, "/2.2.1/hubclientinfo"), 1)
}

// noSenders cannot say who may send through a hub.
type noSenders struct{ store.OcpiConnectionStore }

func (noSenders) LookupOcpiHubSender(context.Context, string, string, string) (store.OcpiHubSender, error) {
	return "", errors.New("the database is gone")
}

func TestASenderThatCannotBeChecked(t *testing.T) {
	f := withEveryModule(t)
	f.server.deps.Hubs.Connections = noSenders{f.store}
	for _, rec := range []func() int{
		func() int { return f.call(t, http.MethodGet, tariffsURL, tokenHub, nil, from("NLEMS")...).Code },
		func() int {
			return f.call(t, http.MethodPut, cardURL, tokenHub, tokenBody(t, nil), from("DEHUB")...).Code
		},
	} {
		assert.Equal(t, http.StatusInternalServerError, rec())
	}
	assert.Nil(t, storedToken(t, f, "party-a"))
}
