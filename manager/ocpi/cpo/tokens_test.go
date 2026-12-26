// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	tokensURL = "http://" + testHost + "/DEACM/cpo/2.2.1/tokens/"
	cardURL   = tokensURL + "NL/EMS/04C1D2E3F4A580"
)

// withTokens serves the tokens module on the fixture.
func withTokens(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	config := f.server.deps.Config
	config.MaxRequestBytes = 1 << 12
	f.server = NewServer(Deps{Tenants: f.store, Parties: f.store, Connections: f.store, Credentials: f.svc, Clock: f.svc.Clock,
		Tokens: f.store, Tx: f.store, Config: config})
	return f
}

// tokenBody is a Token of NL*EMS with the changes; nil removes a field.
func tokenBody(t *testing.T, changes map[string]any) *strings.Reader {
	t.Helper()
	raw, err := os.ReadFile("../v221/testdata/tokens/full.json")
	require.NoError(t, err)
	var token map[string]any
	require.NoError(t, json.Unmarshal(raw, &token))
	for name, value := range changes {
		if value == nil {
			delete(token, name)
		} else {
			token[name] = value
		}
	}
	data, err := json.Marshal(token)
	require.NoError(t, err)
	return strings.NewReader(string(data))
}

func assertStatus(t *testing.T, rec *httptest.ResponseRecorder, httpStatus, code int, msg ...any) {
	t.Helper()
	assert.Equal(t, httpStatus, rec.Code, append(msg, rec.Body.String())...)
	assert.Equal(t, code, decodeEnvelope(t, rec).StatusCode, msg...)
}

// refusedBody is the HTTP status of a body that is refused: only one that is not JSON is
// an HTTP error.
func refusedBody(body string) int {
	if json.Valid([]byte(body)) {
		return http.StatusOK
	}
	return http.StatusBadRequest
}

func storedToken(t *testing.T, f *fixture, partyRef string) *store.OcpiToken {
	t.Helper()
	token, err := f.store.GetOcpiToken(context.Background(), partyRef, "NL", "EMS", "04C1D2E3F4A580", "RFID")
	require.NoError(t, err)
	return token
}

func TestPutAndGetAToken(t *testing.T) {
	f := withTokens(t)
	assertStatus(t, f.call(t, http.MethodGet, cardURL, tokenA, nil), http.StatusNotFound, v221.StatusUnknownToken)

	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, tokenBody(t, nil)), http.StatusOK, v221.StatusSuccess)
	stored := storedToken(t, f, "party-a")
	require.NotNil(t, stored)
	assert.Equal(t, connA, stored.ConnectionId)
	assert.Equal(t, testOrg, stored.OrgId)
	assert.Nil(t, storedToken(t, f, "party-b"), "the token is one of party-a only")

	// the uid in another case, and the codes too, name the same token
	for _, url := range []string{cardURL, tokensURL + "nl/ems/04c1d2e3f4a580", cardURL + "?type=RFID"} {
		rec := f.call(t, http.MethodGet, url, tokenA, nil)
		assertStatus(t, rec, http.StatusOK, v221.StatusSuccess, url)
		want, err := os.ReadFile("../v221/testdata/tokens/full.json")
		require.NoError(t, err)
		assert.JSONEq(t, string(want), string(decodeEnvelope(t, rec).Data))
	}
	assertStatus(t, f.call(t, http.MethodGet, cardURL+"?type=APP_USER", tokenA, nil), http.StatusNotFound, v221.StatusUnknownToken)

	syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), connA)
	require.NoError(t, err)
	require.Len(t, syncs, 1)
	assert.Equal(t, "tokens", syncs[0].Module)
	assert.Equal(t, store.OcpiSyncServe, syncs[0].Direction)

	// a uid with characters that a path escapes
	assertStatus(t, f.call(t, http.MethodPut, tokensURL+"NL/EMS/a%2Fb%20c%25?type=OTHER", tokenA,
		tokenBody(t, map[string]any{"uid": "a/b c%", "type": "OTHER"})), http.StatusOK, v221.StatusSuccess)
	assertStatus(t, f.call(t, http.MethodGet, tokensURL+"NL/EMS/a%2Fb%20c%25?type=OTHER", tokenA, nil), http.StatusOK, v221.StatusSuccess)
	assertStatus(t, f.call(t, http.MethodPut, tokensURL+"NL/EMS/100%25?type=OTHER", tokenA,
		tokenBody(t, map[string]any{"uid": "100%", "type": "OTHER"})), http.StatusOK, v221.StatusSuccess)
}

func TestPutTokenRefusesWhatIsNotValid(t *testing.T) {
	f := withTokens(t)
	for name, c := range map[string]struct {
		url     string
		changes map[string]any
	}{
		"another uid":            {cardURL, map[string]any{"uid": "OTHER"}},
		"another country":        {cardURL, map[string]any{"country_code": "BE"}},
		"another party":          {cardURL, map[string]any{"party_id": "EM2"}},
		"another type":           {cardURL, map[string]any{"type": "APP_USER"}},
		"the type of the URL":    {cardURL + "?type=APP_USER", nil},
		"an unknown type":        {cardURL + "?type=CARD", map[string]any{"type": "CARD"}},
		"no last_updated":        {cardURL, map[string]any{"last_updated": nil}},
		"a last_updated of text": {cardURL, map[string]any{"last_updated": "yesterday"}},
		"no valid":               {cardURL, map[string]any{"valid": nil}},
		"valid as text":          {cardURL, map[string]any{"valid": "yes"}},
		"unknown whitelist":      {cardURL, map[string]any{"whitelist": "MAYBE"}},
		"a long contract":        {cardURL, map[string]any{"contract_id": strings.Repeat("x", 37)}},
		"a long supplier":        {cardURL, map[string]any{"energy_contract": map[string]any{"supplier_name": strings.Repeat("x", 65)}}},
		"no issuer":              {cardURL, map[string]any{"issuer": nil}},
	} {
		assertStatus(t, f.call(t, http.MethodPut, c.url, tokenA, tokenBody(t, c.changes)), http.StatusOK, v221.StatusInvalidParameters, name)
	}
	for _, body := range []string{"", "null", "[]", `"token"`, "{"} {
		assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, strings.NewReader(body)), refusedBody(body), v221.StatusInvalidParameters, body)
	}
	assert.Nil(t, storedToken(t, f, "party-a"))
}

func TestATokenThatIsOlderThanTheStoredOneChangesNothing(t *testing.T) {
	f := withTokens(t)
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, tokenBody(t, nil)), http.StatusOK, v221.StatusSuccess)
	late := map[string]any{"valid": false, "last_updated": "2026-12-01T10:15:59Z"}
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, tokenBody(t, late)), http.StatusOK, v221.StatusSuccess)
	assert.True(t, storedToken(t, f, "party-a").Valid)
	assertStatus(t, f.call(t, http.MethodPatch, cardURL, tokenA, strings.NewReader(`{"valid":false,"last_updated":"2026-12-01T10:15:59Z"}`)),
		http.StatusOK, v221.StatusSuccess)
	assert.True(t, storedToken(t, f, "party-a").Valid)
}

func TestAPeerReachesOnlyItsOwnTokens(t *testing.T) {
	f := withTokens(t)
	otherURL := tokensURL + "BE/OTH/04C1D2E3F4A580"
	body := func() *strings.Reader { return tokenBody(t, map[string]any{"country_code": "BE", "party_id": "OTH"}) }
	// through a hub, the token of the party that the request comes from
	from := []string{"OCPI-from-country-code", "BE", "OCPI-from-party-id", "OTH"}
	assertStatus(t, f.call(t, http.MethodPut, otherURL, tokenHub, body(), from...), http.StatusOK, v221.StatusSuccess)
	assertStatus(t, f.call(t, http.MethodGet, otherURL, tokenHub, nil, from...), http.StatusOK, v221.StatusSuccess)
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenHub, tokenBody(t, nil), from...), http.StatusOK, v221.StatusInvalidParameters)

	patch := func() *strings.Reader {
		return strings.NewReader(`{"valid":false,"last_updated":"2026-12-02T00:00:00Z"}`)
	}
	assertStatus(t, f.call(t, http.MethodPut, otherURL, tokenA, body()), http.StatusOK, v221.StatusInvalidParameters)
	assertStatus(t, f.call(t, http.MethodGet, otherURL, tokenA, nil), http.StatusNotFound, v221.StatusUnknownToken)
	assertStatus(t, f.call(t, http.MethodPatch, otherURL, tokenA, patch()), http.StatusNotFound, v221.StatusUnknownToken)
	token, err := f.store.GetOcpiToken(context.Background(), "party-a", "BE", "OTH", "04C1D2E3F4A580", "RFID")
	require.NoError(t, err)
	assert.True(t, token.Valid)

	conn, err := f.store.GetOcpiConnection(context.Background(), connA)
	require.NoError(t, err)
	conn.DisabledModules = []string{"tokens"}
	require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, tokenBody(t, nil)), http.StatusNotFound, v221.StatusClientError)
}

func TestPatchToken(t *testing.T) {
	f := withTokens(t)
	patch := func(body string) *httptest.ResponseRecorder {
		return f.call(t, http.MethodPatch, cardURL, tokenA, strings.NewReader(body))
	}
	assertStatus(t, patch(`{"valid":false,"last_updated":"2026-12-02T00:00:00Z"}`), http.StatusNotFound, v221.StatusUnknownToken)
	assertStatus(t, f.call(t, http.MethodPut, cardURL, tokenA, tokenBody(t, nil)), http.StatusOK, v221.StatusSuccess)
	before := storedToken(t, f, "party-a")

	for _, body := range []string{
		`{"valid":false}`,
		`{"valid":false,"last_updated":null}`,
		`{"valid":"yes","last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":null,"last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":false,"expires":"2027-01-01","last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":false,"uid":"OTHER","last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":false,"uid":7,"last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":false,"whitelist":"MAYBE","last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":false,"language":["nl"],"last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":false,"energy_contract":{},"last_updated":"2026-12-02T00:00:00Z"}`,
		`{"valid":false,"contract_id":"","last_updated":"2026-12-02T00:00:00Z"}`,
		`null`, `[]`, `7`, `{`, ``,
	} {
		assertStatus(t, patch(body), refusedBody(body), v221.StatusInvalidParameters, body)
	}
	assert.Equal(t, before, storedToken(t, f, "party-a"), "nothing changed")

	assertStatus(t, patch(`{"uid":"04c1d2e3f4a580","valid":false,"visual_number":null,"whitelist":"NEVER",
		"energy_contract":{"supplier_name":"Another"},"last_updated":"2026-12-02T00:00:00Z"}`), http.StatusOK, v221.StatusSuccess)
	after := storedToken(t, f, "party-a")
	assert.JSONEq(t, `{"supplier_name":"Another"}`, string(after.EnergyContract), "the object is replaced")
	want := *before
	want.Valid, want.VisualNumber, want.Whitelist = false, nil, "NEVER"
	want.LastUpdated = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	want.EnergyContract, want.UpdatedAt = after.EnergyContract, after.UpdatedAt
	assert.Equal(t, &want, after)
}
