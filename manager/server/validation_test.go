// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"k8s.io/utils/clock"
)

// requestWithBody sends a request with a JSON body, or without a body, to a handler
// that needs no token.
func requestWithBody(handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

// errorOf returns the error of an answer of the API.
func errorOf(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var answer struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &answer), rr.Body.String())
	return answer.Error
}

// The handler of the API listener checks every request against the API spec, also
// when its target has the prefix of the API, a query string, a path parameter, a path
// parameter with an encoded character or a path parameter followed by an action: a
// request that breaks the spec is answered with 400 and changes nothing.
func TestApiListenerValidatesRequestsAgainstTheSpec(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth}))
	handler := newApiHandler(engine, devVerifier)

	for name, tc := range map[string]struct {
		method, target, body string
		wantError            string // a part of the error of the answer
	}{
		"a property of the wrong type": {
			http.MethodPost, "/api/v0/cs/cs002", `{"securityProfile":"two"}`, `Error at "/securityProfile": value must be an integer`},
		"with a query string": {
			http.MethodPost, "/api/v0/cs/cs002?x=1", `{"securityProfile":"two"}`, `Error at "/securityProfile": value must be an integer`},
		"a property that is too long": {
			http.MethodPost, "/api/v0/cs/cs002", `{"base64SHA256Password":"` + strings.Repeat("x", 65) + `"}`, `Error at "/base64SHA256Password": maximum string length is 64`},
		"no body": {
			http.MethodPost, "/api/v0/cs/cs002", ``, `request body has an error: value is required but missing`},
		"an encoded slash in the path parameter": {
			http.MethodPost, "/api/v0/cs/cs%2F002", `{"securityProfile":"two"}`, `Error at "/securityProfile": value must be an integer`},
		"an encoded dot in the path parameter": {
			http.MethodPost, "/api/v0/cs/cs%2E002?x=1", `{"securityProfile":"two"}`, `Error at "/securityProfile": value must be an integer`},
		"a path parameter that is too long": {
			http.MethodPost, "/api/v0/cs/" + strings.Repeat("c", 81), `{"securityProfile":2}`, `parameter "csId" in path has an error: maximum string length is 80`},
		"a path below a path parameter": {
			http.MethodPost, "/api/v0/cs/cs001/reset", `{}`, `Error at "/type": property "type" is missing`},
		"a path below a path parameter, with a query string": {
			http.MethodPost, "/api/v0/cs/cs001/reset?x=1", `{"type":"Warm"}`, `Error at "/type": value is not one of the allowed values`},
		"a query parameter below its minimum": {
			http.MethodGet, "/api/v0/cs/cs001/transactions?limit=0", ``, `parameter "limit" in query has an error: number must be at least 1`},
		"a query parameter above its maximum": {
			http.MethodPost, "/api/v0/cs/cs001/commands?waitSeconds=31", `{"action":"Reset","payload":{"type":"Soft"}}`, `parameter "waitSeconds" in query has an error: number must be at most 30`},
		"a query parameter that is not in the enum": {
			http.MethodGet, "/api/v0/cs/cs001/transactions?status=none&limit=5", ``, `parameter "status" in query has an error: value is not one of the allowed values`},
		"a path without a parameter": {
			http.MethodPost, "/api/v0/token", `{"not":"a token"}`, `request body has an error: doesn't match schema #/components/schemas/Token`},
		"a body that is not JSON": {
			http.MethodPost, "/api/v0/token?x=1", `{"countryCode":`, `request body has an error: failed to decode request body`},
	} {
		t.Run(name, func(t *testing.T) {
			rr := requestWithBody(handler, tc.method, tc.target, tc.body)
			require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Equal(t, "application/json; charset=utf-8", rr.Header().Get("Content-Type"))
			assert.Contains(t, rr.Body.String(), `"status":"Bad Request"`)
			assert.Contains(t, errorOf(t, rr), tc.wantError)
		})
	}

	// nothing was written
	for _, csId := range []string{"cs002", "cs/002", "cs.002", strings.Repeat("c", 81)} {
		auth, err := engine.LookupChargeStationAuth(ctx, csId)
		require.NoError(t, err)
		assert.Nil(t, auth, csId)
	}
	tokens, err := engine.ListTokens(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, tokens)

	t.Run("a path parameter followed by an action", func(t *testing.T) {
		// the operation is found and the request reaches it: this manager has no
		// command queue, which is what the operation answers
		rr := requestWithBody(handler, http.MethodPost, "/api/v0/commands/0193b2c4-0000-7000-8000-000000000001:cancel?x=1", "")
		require.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
		rr = requestWithBody(handler, http.MethodGet, "/api/v0/commands/0193b2c4-0000-7000-8000-000000000001?x=1", "")
		require.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
	})

	t.Run("a request that matches the spec reaches its operation with its body", func(t *testing.T) {
		for target, csId := range map[string]string{
			"/api/v0/cs/cs002?x=1": "cs002",
			"/api/v0/cs/cs%2F002":  "cs/002",
			"/api/v0/cs/cs%2E002":  "cs.002",
		} {
			rr := requestWithBody(handler, http.MethodPost, target, `{"securityProfile":2,"base64SHA256Password":"`+strings.Repeat("x", 64)+`"}`)
			require.Equal(t, http.StatusCreated, rr.Code, "%s: %s", target, rr.Body.String())
			auth, err := engine.LookupChargeStationAuth(ctx, csId)
			require.NoError(t, err)
			require.NotNil(t, auth, csId)
			assert.Equal(t, store.TLSWithClientSideCertificates, auth.SecurityProfile)
			assert.Equal(t, strings.Repeat("x", 64), auth.Base64SHA256Password)
		}
	})
}

// Every operation of the spec that needs a body refuses a request without one, on the
// API listener as the manager builds it. The validation does not find the operation of
// a request that is answered in another way here.
func TestApiListenerValidatesEveryOperationThatNeedsABody(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), "cs001", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth}))
	handler := newApiHandler(engine, devVerifier)

	swagger, err := api.GetSwagger()
	require.NoError(t, err)
	uuidParam := regexp.MustCompile(`\{(commandId|locationId|evseUid|connectorUid|cdrId|tariffId|groupId|ruleId|connectionId)\}`)
	otherParam := regexp.MustCompile(`\{[^}]+\}`)

	walked := 0
	for path, item := range swagger.Paths.Map() {
		for method, operation := range item.Operations() {
			if operation.RequestBody == nil || !operation.RequestBody.Value.Required {
				continue
			}
			walked++
			target := strings.ReplaceAll(path, "{csId}", "cs001")
			if path != "/location/{locationId}" {
				target = uuidParam.ReplaceAllString(target, "0193b2c4-0000-7000-8000-000000000001")
			}
			target = "/api/v0" + otherParam.ReplaceAllString(target, "1") + "?x=1"

			rr := requestWithBody(handler, method, target, "")
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s %s: %s", method, target, rr.Body.String())
			assert.JSONEq(t, `{"status":"Bad Request","error":"request body has an error: value is required but missing"}`, rr.Body.String(), "%s %s", method, path)
		}
	}
	assert.Greater(t, walked, 30)
}

// A request is authenticated and authorised before it is checked against the spec: a
// caller that may not call the operation, or may not reach its charge station, gets
// the answer that it always got, and learns nothing from the reason of a 400.
func TestApiListenerChecksTheCallerBeforeTheRequest(t *testing.T) {
	const tokenTarget, notAToken = "/api/v0/token?x=1", `{"not":"a token"}`
	// a reset that the spec does not allow, and a change of a charge station that it
	// does not allow either
	const reset, patch = `{"type":"Warm"}`, `{"display_name":5}`
	resetOf := func(csId string) string { return "/api/v0/cs/" + csId + "/reset?x=1" }

	t.Run("without a token", func(t *testing.T) {
		handler, _, _ := newMultiTenantApiHandler(t)
		for _, tc := range []struct{ method, target, body string }{
			{http.MethodPost, resetOf(stationOfA), reset},
			{http.MethodPatch, "/api/v0/cs/" + stationOfA, patch},
			{http.MethodPost, tokenTarget, notAToken},
		} {
			rr := requestWithBody(handler, tc.method, tc.target, tc.body)
			require.Equal(t, http.StatusUnauthorized, rr.Code, "%s %s: %s", tc.method, tc.target, rr.Body.String())
			assert.JSONEq(t, `{"status":"Unauthorized","error":"missing bearer token"}`, rr.Body.String())
		}
	})

	t.Run("without the permission of the operation", func(t *testing.T) {
		handler, platform, _ := newMultiTenantApiHandler(t)
		for _, tc := range []struct{ method, target, body, permission string }{
			{http.MethodPost, resetOf(stationOfA), reset, tenancy.PermConnectorCommand},
			{http.MethodPatch, "/api/v0/cs/" + stationOfA, patch, tenancy.PermStationWrite},
			{http.MethodPost, tokenTarget, notAToken, tenancy.PermTokenWrite},
		} {
			var others []string
			for _, perm := range tenancy.AllPermissions {
				if perm != tc.permission {
					others = append(others, perm)
				}
			}
			rr := request(handler, tc.method, tc.target, tokenOf(platform, orgA, others...), tc.body)
			require.Equal(t, http.StatusForbidden, rr.Code, "%s %s: %s", tc.method, tc.target, rr.Body.String())
			assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission `+tc.permission+`"}`, rr.Body.String())

			// with the permission the request is looked at
			rr = request(handler, tc.method, tc.target, tokenOf(platform, orgA, tc.permission), tc.body)
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s %s: %s", tc.method, tc.target, rr.Body.String())
		}
	})

	t.Run("the charge station of another tenant", func(t *testing.T) {
		handler, platform, _ := newMultiTenantApiHandler(t)
		tokenOfB := tokenOf(platform, orgB, tenancy.AllPermissions...)
		for _, tc := range []struct{ method, target, unknown, body string }{
			{http.MethodPost, resetOf(stationOfA), resetOf("aaaa.UNKNOWN"), reset},
			{http.MethodPost, resetOf(stationOfA), resetOf("bbbb.UNKNOWN"), reset},
			{http.MethodPatch, "/api/v0/cs/" + stationOfA, "/api/v0/cs/aaaa.UNKNOWN", patch},
		} {
			other := request(handler, tc.method, tc.target, tokenOfB, tc.body)
			unknown := request(handler, tc.method, tc.unknown, tokenOfB, tc.body)
			require.Equal(t, http.StatusNotFound, other.Code, "%s %s: %s", tc.method, tc.target, other.Body.String())
			assert.JSONEq(t, `{"status":"Not Found"}`, other.Body.String())
			assert.Equal(t, unknown.Code, other.Code)
			assert.Equal(t, unknown.Body.String(), other.Body.String())
			assert.Equal(t, unknown.Header(), other.Header())
		}

		// the own charge station: the request is looked at
		rr := request(handler, http.MethodPost, resetOf(stationOfB), tokenOfB, reset)
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		assert.Contains(t, errorOf(t, rr), `Error at "/type"`)
	})

	t.Run("a tenant that is suspended", func(t *testing.T) {
		handler, platform, engine := newMultiTenantApiHandler(t)
		found, err := engine.SetTenantStatus(context.Background(), orgA, store.TenantStatusSuspended)
		require.NoError(t, err)
		require.True(t, found)
		tokenOfA := tokenOf(platform, orgA, tenancy.AllPermissions...)

		// a write for the tenant is refused because of the suspension, whatever it asks
		rr := request(handler, http.MethodPatch, "/api/v0/cs/"+stationOfA, tokenOfA, patch)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Forbidden","error":"tenant_suspended"}`, rr.Body.String())

		// a command is not a write: its request is looked at
		rr = request(handler, http.MethodPost, resetOf(stationOfA), tokenOfA, reset)
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	})
}

// An operation without a charge station finds out itself whether the caller may reach
// what it works on, after its request was checked against the spec. The answer to a
// request that breaks the spec does not depend on what exists: it is the same for the
// location of another tenant and for a location that does not exist, as the 404 for a
// request that matches the spec is.
func TestApiListenerAnswersARequestThatBreaksTheSpecTheSameForWhatTheCallerCannotReach(t *testing.T) {
	handler, platform, engine := newMultiTenantApiHandler(t)
	ctx := context.Background()
	tenantA, err := engine.GetTenant(ctx, orgA)
	require.NoError(t, err)
	tenantA.Parties = []store.TenantParty{{Id: "cpo-aaaa", Role: "CPO", CountryCode: "BE", PartyId: "TWK"}}
	require.NoError(t, engine.PutTenant(ctx, tenantA))
	tokenOfA := tokenOf(platform, orgA, tenancy.AllPermissions...)
	tokenOfB := tokenOf(platform, orgB, tenancy.AllPermissions...)

	const location = `{"party_ref":"cpo-aaaa","name":"Gent","address":"F. Rooseveltlaan 3A","city":"Gent",` +
		`"country":"BEL","coordinates":{"latitude":"51.047599","longitude":"3.729944"},"time_zone":"Europe/Brussels"}`
	rr := request(handler, http.MethodPost, "/api/v0/locations", tokenOfA, location)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	ofA := rr.Header().Get("Location")
	require.NotEmpty(t, ofA)
	const unknown = "/api/v0/locations/0193b2c4-0000-7000-8000-00000000ffff"

	for name, tc := range map[string]struct {
		body       string
		wantStatus int
	}{
		"a request that breaks the spec":  {`{"party_ref":5}`, http.StatusBadRequest},
		"a request that matches the spec": {location, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			other := request(handler, http.MethodPut, ofA, tokenOfB, tc.body)
			none := request(handler, http.MethodPut, unknown, tokenOfB, tc.body)
			require.Equal(t, tc.wantStatus, other.Code, other.Body.String())
			assert.Equal(t, none.Code, other.Code)
			assert.Equal(t, none.Body.String(), other.Body.String())
			assert.Equal(t, none.Header(), other.Header())
		})
	}

	// the location is as it was
	rr = get(handler, ofA, tokenOfA)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), `"name":"Gent"`)

	// the same for the org of what is created: another tenant, and an org that does
	// not exist
	inOrg := func(orgId, body string) string { return `{"org_id":"` + orgId + `",` + body[1:] }
	const noOrg = "0193b2c4-0000-7000-8000-00000000eeee"
	for name, tc := range map[string]struct {
		body       string
		wantStatus int
	}{
		"a location that breaks the spec":  {`{"party_ref":"cpo-aaaa","city":5}`, http.StatusBadRequest},
		"a location that matches the spec": {location, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			other := request(handler, http.MethodPost, "/api/v0/locations", tokenOfB, inOrg(orgA, tc.body))
			none := request(handler, http.MethodPost, "/api/v0/locations", tokenOfB, inOrg(noOrg, tc.body))
			require.Equal(t, tc.wantStatus, other.Code, other.Body.String())
			assert.Equal(t, none.Code, other.Code)
			assert.Equal(t, none.Body.String(), other.Body.String())
			assert.Equal(t, none.Header(), other.Header())
		})
	}
}

// What the repository itself sends to the API of a manager in dev mode is accepted:
// the requests of the Makefile of the end-to-end tests, which are those of the README.
func TestApiListenerAcceptsTheRequestsOfTheEndToEndSetup(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	handler := newApiHandler(engine, devVerifier)

	for _, tc := range []struct{ target, body string }{
		{"/api/v0/cs/cs001", `{"securityProfile":2}`},
		{"/api/v0/token", `{"countryCode": "GB","partyId": "TWK","type": "RFID","uid": "DEADBEEF","contractId": "GBTWK012345678V","issuer": "Thoughtworks","valid": true,"cacheMode": "ALWAYS"}`},
		{"/api/v0/token", `{"countryCode": "GB","partyId": "TWK","type": "RFID","uid": "EMP77TWTW99999","contractId": "GBTWK012345678V","issuer": "Thoughtworks","valid": true,"cacheMode": "ALWAYS"}`},
	} {
		// curl -d sends the body with a Content-Length
		rr := requestWithBody(handler, http.MethodPost, tc.target, tc.body)
		require.Equal(t, http.StatusCreated, rr.Code, "%s: %s", tc.target, rr.Body.String())
	}

	auth, err := engine.LookupChargeStationAuth(ctx, "cs001")
	require.NoError(t, err)
	require.NotNil(t, auth)
	assert.Equal(t, store.TLSWithClientSideCertificates, auth.SecurityProfile)
	tokens, err := engine.ListTokens(ctx, 0, 10)
	require.NoError(t, err)
	assert.Len(t, tokens, 2)
}

// A charge station is registered without a security profile, or with null, when the
// default of its tenant is wanted: the spec allows what the operation accepts.
func TestApiListenerRegistersAChargeStationWithoutASecurityProfile(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	handler := newApiHandler(engine, devVerifier)

	for csId, body := range map[string]string{
		"cs001": `{}`,
		"cs002": `{"securityProfile":null}`,
		"cs003": `{"securityProfile":null,"base64SHA256Password":"DEADBEEF"}`,
	} {
		rr := requestWithBody(handler, http.MethodPost, "/api/v0/cs/"+csId, body)
		require.Equal(t, http.StatusCreated, rr.Code, "%s: %s", body, rr.Body.String())
		auth, err := engine.LookupChargeStationAuth(ctx, csId)
		require.NoError(t, err)
		require.NotNil(t, auth, csId)
		assert.Equal(t, store.TLSWithBasicAuth, auth.SecurityProfile, body)

		// the answer of the lookup always has the security profile
		rr = get(handler, "/api/v0/cs/"+csId+"/auth", "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), `"securityProfile":1`)
	}
}

// A query parameter that is sent empty is checked as an empty value, and a date-time
// needs a time and a time zone.
func TestApiListenerValidatesEmptyQueryParametersAndDateTimes(t *testing.T) {
	engine := inmemory.NewStore(clock.RealClock{})
	require.NoError(t, engine.SetChargeStationAuth(context.Background(), "cs001", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth}))
	handler := newApiHandler(engine, devVerifier)

	for target, wantError := range map[string]string{
		// "" when the request is accepted
		"/api/v0/cs?q=&vendor=&model=&cursor=":                                "",
		"/api/v0/cs/cs001/meter-values?transactionId=":                        "",
		"/api/v0/cs/cs001/transactions?startDate=2026-11-30T10:00:00Z":        "",
		"/api/v0/cs/cs001/transactions?startDate=2026-11-30T10:00:00%2B01:00": "",
		"/api/v0/cs/cs001/transactions?status=":                               `parameter "status" in query has an error: value is not one of the allowed values`,
		"/api/v0/cs?state=":                                                   `parameter "state" in query has an error: empty value is not allowed`,
		"/api/v0/cs/cs001/transactions?startDate=":                            `parameter "startDate" in query has an error: string doesn't match the format "date-time"`,
		"/api/v0/cs/cs001/transactions?startDate=2026-11-30":                  `parameter "startDate" in query has an error: string doesn't match the format "date-time"`,
		"/api/v0/cs/cs001/commands?createdAfter=2026-11-30":                   `parameter "createdAfter" in query has an error: string doesn't match the format "date-time"`,
	} {
		rr := get(handler, target, "")
		if wantError == "" {
			assert.Equal(t, http.StatusOK, rr.Code, "%s: %s", target, rr.Body.String())
			continue
		}
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", target, rr.Body.String())
		assert.Contains(t, errorOf(t, rr), wantError, target)
	}

	// in a body too
	rr := requestWithBody(handler, http.MethodPost, "/api/v0/cs/cs001/reservation",
		`{"connectorId":1,"expiryDate":"2026-12-01T10:00:00","idTag":"ABC","reservationId":1}`)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, errorOf(t, rr), `Error at "/expiryDate": string doesn't match the format "date-time"`)
}
