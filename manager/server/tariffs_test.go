// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// requestWith sends a request with headers and a token of the platform.
func requestWith(handler http.Handler, method, target, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

// The tariffs and the token groups through the handler of the API listener, with the
// tokens of the platform and the prefix of the API: each operation needs its permission,
// reaches only what belongs to the orgs of the caller, also with a query string, and
// records the subject of the token.
func TestTariffsAndTokenGroupsThroughTheApiHandler(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	for orgId, orgKey := range map[string]string{orgA: "aaaa", orgB: "bbbb"} {
		require.NoError(t, engine.PutTenant(ctx, &store.Tenant{
			OrgId: orgId, Path: store.OrgPathLabel(orgId), Slug: "tenant-" + orgKey, OrgKey: orgKey,
			Parties: []store.TenantParty{{Id: "cpo-" + orgKey, Role: "CPO", CountryCode: "BE", PartyId: "AAA"}},
		}))
	}
	require.NoError(t, engine.SetToken(ctx, &store.Token{
		OrgId: orgA, CountryCode: "GB", PartyId: "TWK", Type: "RFID", Uid: "TAG1", ContractId: "GBTWK012345678V",
		Issuer: "TWK", Valid: true, CacheMode: store.CacheModeAlways, LastUpdated: "2026-01-02T03:04:05Z",
	}))

	platform, verifier := newPlatformVerifier(t)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	handler := server.NewApiHandler(server.ApiDeps{Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver), Events: eventsOf(engine, resolver)})
	const tariff = `{"partyRef":"cpo-aaaa","name":"Day","currency":"EUR","type":"REGULAR",` +
		`"elements":[{"priceComponents":[{"type":"ENERGY","price":0.3,"vat":21,"stepSize":1}]}]}`
	const version = `{"currency":"EUR","elements":[{"priceComponents":[{"type":"ENERGY","price":0.35,"vat":21,"stepSize":1}]}]}`
	withMatch := func(method, target, token, body, match string) int {
		rr := requestWith(handler, method, target, token, body, map[string]string{"If-Match": match})
		return rr.Code
	}

	// each operation needs its own permission, and nothing else
	writer := tokenOf(platform, orgA, tenancy.PermTariffWrite)
	reader := tokenOf(platform, orgA, tenancy.PermStationRead)
	rr := request(handler, http.MethodPost, "/api/v0/tariffs", reader, tariff)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.tariff.write"}`, rr.Body.String())
	rr = request(handler, http.MethodGet, "/api/v0/tariffs", writer, "")
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	rr = get(handler, "/api/v0/tariffs", "")
	require.Equal(t, http.StatusUnauthorized, rr.Code, rr.Body.String())

	rr = request(handler, http.MethodPost, "/api/v0/tariffs", writer, tariff)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var created struct {
		Id      string `json:"id"`
		OrgId   string `json:"orgId"`
		Current struct {
			CreatedBy string `json:"createdBy"`
		} `json:"current"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &created))
	assert.Equal(t, orgA, created.OrgId)
	assert.Equal(t, "user:alice", created.Current.CreatedBy)
	assert.Equal(t, "/api/v0/tariffs/"+created.Id, rr.Header().Get("Location"))
	path := "/api/v0/tariffs/" + created.Id

	// a new version names the current one
	rr = request(handler, http.MethodPut, path, writer, version)
	require.Equal(t, http.StatusPreconditionRequired, rr.Code, rr.Body.String())
	require.Equal(t, http.StatusPreconditionFailed, withMatch(http.MethodPut, path, writer, version, `"7"`))
	require.Equal(t, http.StatusOK, withMatch(http.MethodPut, path, writer, version, `"1"`))

	// the list and its filters, which are in the query string
	for query, want := range map[string]int{"": 1, "?type=REGULAR": 0, "?q=day&limit=10": 1, "?partyRef=cpo-aaaa&includeDeleted=true": 1, "?partyRef=cpo-bbbb": 0} {
		rr = request(handler, http.MethodGet, "/api/v0/tariffs"+query, reader, "")
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", query, rr.Body.String())
		var page struct {
			Items []json.RawMessage `json:"items"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &page))
		assert.Len(t, page.Items, want, query)
	}
	rr = request(handler, http.MethodGet, "/api/v0/tariffs?limit=0", reader, "")
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	for _, target := range []string{path, path + "/versions", path + "/versions/1", path + "/ocpi"} {
		rr = request(handler, http.MethodGet, target, reader, "")
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", target, rr.Body.String())
	}

	// a caller of another org: like a tariff that does not exist
	ofB := tokenOf(platform, orgB, tenancy.AllPermissions...)
	for _, target := range []string{path, path + "/versions", path + "/ocpi"} {
		other := request(handler, http.MethodGet, target, ofB, "")
		require.Equal(t, http.StatusNotFound, other.Code, "%s: %s", target, other.Body.String())
		assert.JSONEq(t, `{"status":"Not Found"}`, other.Body.String())
	}
	require.Equal(t, http.StatusNotFound, withMatch(http.MethodPut, path, ofB, version, `"2"`))
	rr = request(handler, http.MethodDelete, path, ofB, "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	// a tariff that breaks a rule is refused
	rr = request(handler, http.MethodPost, "/api/v0/tariffs", writer, `{"partyRef":"cpo-aaaa","name":"Night","currency":"EUR","elements":[]}`)
	assert.Contains(t, []int{http.StatusBadRequest, http.StatusUnprocessableEntity}, rr.Code, rr.Body.String())
	rr = request(handler, http.MethodPost, "/api/v0/tariffs", writer, `{"partyRef":"cpo-bbbb","name":"Night","currency":"EUR",`+
		`"elements":[{"priceComponents":[{"type":"ENERGY","price":0.2}]}]}`)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"invalid","errors":[{"field":"partyRef","reason":"is not a CPO party of the tenant of the org"}]}`, rr.Body.String())

	// a token group with the tariff, and a token in it
	groups := tokenOf(platform, orgA, tenancy.PermTokenWrite, tenancy.PermTokenRead)
	rr = request(handler, http.MethodPost, "/api/v0/token-groups", writer, `{"name":"Staff"}`)
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.token.write"}`, rr.Body.String())
	rr = request(handler, http.MethodPost, "/api/v0/token-groups", groups, `{"name":"Staff","prefixMatch":true,"overrideTariffRef":"`+created.Id+`"}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	var group struct {
		Id string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &group))
	groupPath := "/api/v0/token-groups/" + group.Id
	rr = request(handler, http.MethodPut, groupPath+"/members/TAG1", groups, "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	rr = request(handler, http.MethodGet, groupPath+"/members?limit=5", groups, "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), `"uid":"TAG1"`)
	rr = request(handler, http.MethodGet, groupPath+"/members?"+url.Values{"limit": {"5"}}.Encode(), ofB, "")
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	require.Equal(t, http.StatusPreconditionFailed, withMatch(http.MethodPut, groupPath, groups, `{"name":"Employees"}`, `"4"`))
	require.Equal(t, http.StatusOK, withMatch(http.MethodPut, groupPath, groups, `{"name":"Employees","overrideTariffRef":"`+created.Id+`"}`, `"1"`))

	// the tariff is in use until the group lets go of it
	rr = request(handler, http.MethodDelete, path, writer, "")
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	rr = request(handler, http.MethodDelete, groupPath, groups, "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())
	rr = request(handler, http.MethodDelete, path, writer, "")
	require.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())

	// the events of the tariff are in the outbox, in its org, with the caller as their actor
	var types, changes, actors []string
	_, err := engine.RelayOutboxEvents(ctx, 10, func(_ context.Context, evs []*store.OutboxEvent) (int, error) {
		for _, ev := range evs {
			assert.Equal(t, orgA, ev.OrgId)
			types = append(types, ev.Type)
			assert.Equal(t, "urn:cpms:"+orgA+":tariff/"+created.Id, ev.Subject)
			var data struct {
				Change string `json:"change"`
			}
			require.NoError(t, json.Unmarshal(ev.Data, &data))
			changes, actors = append(changes, data.Change), append(actors, ev.Actor)
		}
		return len(evs), nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"tariff.updated", "tariff.updated", "tariff.updated", "tariff.deleted"}, types)
	assert.Equal(t, []string{"created", "versioned", "deleted", ""}, changes)
	assert.Equal(t, []string{"user:alice", "user:alice", "user:alice", "user:alice"}, actors)
}
