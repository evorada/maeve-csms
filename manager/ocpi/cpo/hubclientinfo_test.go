// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/hubs"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	hubConnection = "00000000-0000-4000-8000-000000000006"
	clientInfoURL = "http://" + testHost + "/DEACM/cpo/2.2.1/hubclientinfo/"
)

// withHubs serves the hubclientinfo module on the fixture.
func withHubs(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	config := f.server.deps.Config
	config.MaxRequestBytes = 1 << 12
	f.server = NewServer(Deps{Tenants: f.store, Parties: f.store, Connections: f.store, Credentials: f.svc, Clock: f.svc.Clock,
		Hubs: &hubs.Parties{Connections: f.store, Tenants: f.store, Clock: f.svc.Clock}, Config: config})
	return f
}

// clientInfo is a ClientInfo object; at "" leaves last_updated out.
func clientInfo(party, role, status, at string) *strings.Reader {
	if at != "" {
		at = `,"last_updated":"` + at + `"`
	}
	return strings.NewReader(`{"country_code":"` + party[:2] + `","party_id":"` + party[2:] + `","role":"` + role + `","status":"` + status + `"` + at + `}`)
}

// hubParties lists the parties of the hub as "<party> <role> <status>".
func hubParties(t *testing.T, f *fixture) []string {
	t.Helper()
	parties, _, err := f.store.ListOcpiHubParties(context.Background(), hubConnection, 0, 0)
	require.NoError(t, err)
	out := []string{}
	for _, p := range parties {
		out = append(out, p.CountryCode+p.PartyId+" "+p.Role+" "+p.Status)
	}
	return out
}

func TestPutAndGetAPartyOfAHub(t *testing.T) {
	f := withHubs(t)
	put := func(url, party, role, status, at string) {
		t.Helper()
		// wrong routing headers: they are not looked at
		rec := f.call(t, http.MethodPut, clientInfoURL+url, tokenHub, clientInfo(party, role, status, at), "OCPI-to-country-code", "DE", "OCPI-to-party-id", "XXX")
		assertStatus(t, rec, http.StatusOK, v221.StatusSuccess, url)
		assert.Empty(t, rec.Header().Get("OCPI-from-country-code"), "a configuration module has no routing headers")
	}
	put("NL/EMS", "NLEMS", "NSP", "CONNECTED", "2026-12-01T10:00:00Z")
	put("nl/ems", "nlems", "EMSP", "PLANNED", "2026-12-01T10:00:00Z")
	put("NL/EMS", "NLEMS", "EMSP", "SUSPENDED", "2026-12-01T09:59:59Z") // older than the stored one
	assert.Equal(t, []string{"NLEMS EMSP PLANNED", "NLEMS NSP CONNECTED"}, hubParties(t, f))

	rec := f.call(t, http.MethodGet, clientInfoURL+"nl/ems", tokenHub, nil)
	assertStatus(t, rec, http.StatusOK, v221.StatusSuccess)
	assert.Empty(t, rec.Header().Get("OCPI-from-country-code"))
	data := decodeEnvelope(t, rec).Data
	validate(t, "client_info.schema.json", data)
	assert.JSONEq(t, `{"country_code":"NL","party_id":"EMS","role":"EMSP","status":"PLANNED","last_updated":"2026-12-01T10:00:00Z"}`, string(data))

	// without last_updated: now
	put("NL/EMS", "NLEMS", "EMSP", "CONNECTED", "")
	rec = f.call(t, http.MethodGet, clientInfoURL+"NL/EMS", tokenHub, nil)
	assert.Contains(t, rec.Body.String(), `"status":"CONNECTED","last_updated":"2026-12-22T09:00:00Z"`)
	put("NL/EMS", "NLEMS", "EMSP", "OFFLINE", testNow.Add(-time.Second).Format(time.RFC3339))
	assert.Contains(t, hubParties(t, f), "NLEMS EMSP CONNECTED")

	assertStatus(t, f.call(t, http.MethodGet, clientInfoURL+"NL/OTH", tokenHub, nil), http.StatusNotFound, v221.StatusUnknownLocation)
	syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), hubConnection)
	require.NoError(t, err)
	require.Len(t, syncs, 1, "the connection shows that the hub sends its parties")
	assert.Equal(t, store.OcpiSyncServe, syncs[0].Direction)

	rec = f.call(t, http.MethodGet, "http://"+testHost+"/DEACM/cpo/2.2.1", tokenHub, nil)
	assert.Contains(t, rec.Body.String(), `{"identifier":"hubclientinfo","role":"RECEIVER","url":"https://acme.ocpi.example.com/DEACM/cpo/2.2.1/hubclientinfo"}`)
}

func TestAPartyOfAHubThatIsRefusedChangesNothing(t *testing.T) {
	const at = "2026-12-01T10:00:00Z"
	for name, c := range map[string]struct {
		token, url string
		body       *strings.Reader
		http, code int
	}{
		"a direct connection":     {tokenA, "NL/EMS", clientInfo("NLEMS", "EMSP", "CONNECTED", at), http.StatusBadRequest, v221.StatusClientError},
		"an internal connection":  {tokenB, "NL/EMS", clientInfo("NLEMS", "EMSP", "CONNECTED", at), http.StatusBadRequest, v221.StatusClientError},
		"another party":           {tokenHub, "NL/OTH", clientInfo("NLEMS", "EMSP", "CONNECTED", at), http.StatusBadRequest, v221.StatusInvalidParameters},
		"another country":         {tokenHub, "BE/EMS", clientInfo("NLEMS", "EMSP", "CONNECTED", at), http.StatusBadRequest, v221.StatusInvalidParameters},
		"an unknown role":         {tokenHub, "NL/EMS", clientInfo("NLEMS", "DRIVER", "CONNECTED", at), http.StatusBadRequest, v221.StatusInvalidParameters},
		"an unknown status":       {tokenHub, "NL/EMS", clientInfo("NLEMS", "EMSP", "ONLINE", at), http.StatusBadRequest, v221.StatusInvalidParameters},
		"codes that are too long": {tokenHub, "NL/EMSP", clientInfo("NLEMSP", "EMSP", "CONNECTED", at), http.StatusBadRequest, v221.StatusInvalidParameters},
		"no JSON":                 {tokenHub, "NL/EMS", strings.NewReader(`{"country_code":`), http.StatusBadRequest, v221.StatusInvalidParameters},
		"null":                    {tokenHub, "NL/EMS", strings.NewReader(`null`), http.StatusBadRequest, v221.StatusInvalidParameters},
		"a list":                  {tokenHub, "NL/EMS", strings.NewReader(`[1]`), http.StatusBadRequest, v221.StatusInvalidParameters},
		"no body":                 {tokenHub, "NL/EMS", strings.NewReader(``), http.StatusBadRequest, v221.StatusInvalidParameters},
	} {
		t.Run(name, func(t *testing.T) {
			f := withHubs(t)
			f.changeConnection(t, "00000000-0000-4000-8000-000000000002", func(c *store.OcpiConnection) { c.Kind = store.OcpiConnectionKindInternal })
			url := clientInfoURL + c.url
			if c.token == tokenB {
				url = strings.Replace(url, "DEACM", "DEBCM", 1)
			}
			assertStatus(t, f.call(t, http.MethodPut, url, c.token, c.body), c.http, c.code)
			assert.Empty(t, hubParties(t, f))
			if c.token != tokenHub {
				assertStatus(t, f.call(t, http.MethodGet, url, c.token, nil), c.http, c.code)
			}
		})
	}

	t.Run("a suspended connection", func(t *testing.T) {
		f := withHubs(t)
		f.changeConnection(t, hubConnection, func(c *store.OcpiConnection) { c.Status = store.OcpiConnectionStatusSuspended })
		rec := f.call(t, http.MethodPut, clientInfoURL+"NL/EMS", tokenHub, clientInfo("NLEMS", "EMSP", "CONNECTED", at))
		assertStatus(t, rec, http.StatusUnauthorized, v221.StatusClientError)
		assert.Empty(t, hubParties(t, f))
	})

	t.Run("the module is disabled", func(t *testing.T) {
		f := withHubs(t)
		f.changeConnection(t, hubConnection, func(c *store.OcpiConnection) { c.DisabledModules = []string{"hubclientinfo"} })
		rec := f.call(t, http.MethodPut, clientInfoURL+"NL/EMS", tokenHub, clientInfo("NLEMS", "EMSP", "CONNECTED", at))
		assertStatus(t, rec, http.StatusNotFound, v221.StatusClientError)
	})

	t.Run("the store fails", func(t *testing.T) {
		f := withHubs(t)
		f.server.deps.Connections = brokenHubParties{f.store}
		rec := f.call(t, http.MethodPut, clientInfoURL+"NL/EMS", tokenHub, clientInfo("NLEMS", "EMSP", "CONNECTED", at))
		assertStatus(t, rec, http.StatusInternalServerError, v221.StatusServerError)
		assertStatus(t, f.call(t, http.MethodGet, clientInfoURL+"NL/EMS", tokenHub, nil), http.StatusInternalServerError, v221.StatusServerError)
	})
}

// changeConnection changes a stored connection.
func (f *fixture) changeConnection(t *testing.T, id string, change func(c *store.OcpiConnection)) {
	t.Helper()
	conn, err := f.store.GetOcpiConnection(context.Background(), id)
	require.NoError(t, err)
	change(conn)
	require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
}

// brokenHubParties neither stores nor finds the parties of a hub.
type brokenHubParties struct{ store.OcpiConnectionStore }

func (brokenHubParties) SetOcpiHubParty(context.Context, *store.OcpiHubParty) (bool, error) {
	return false, errors.New("the database is gone")
}

func (brokenHubParties) GetOcpiHubParty(context.Context, string, string, string, string) (*store.OcpiHubParty, error) {
	return nil, errors.New("the database is gone")
}
