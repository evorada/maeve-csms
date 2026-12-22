// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	tokenInternal    = "token-of-an-internal-connection"
	locationsStation = "acme01.CP001"
)

// withLocations serves the locations module on the fixture, with an internal connection
// of DE*ACM, a station of the tenant and nothing at a location yet.
func withLocations(t *testing.T, f *fixture) {
	t.Helper()
	ctx := context.Background()
	f.server = NewServer(Deps{
		Tenants: f.store, Parties: f.store, Connections: f.store, Credentials: f.svc, Clock: f.svc.Clock,
		Locations:     &render.LocationRenderer{Assets: f.store, Index: f.store, Status: f.store, Stations: f.store},
		Assets:        f.store,
		LocationIndex: f.store,
		Config:        f.server.deps.Config,
	})
	require.NoError(t, f.store.CreateOcpiConnection(ctx, &store.OcpiConnection{
		Id: "00000000-0000-4000-8000-0000000000aa", OrgId: testOrg, PartyRef: "party-a", Name: "internal",
		Kind: store.OcpiConnectionKindInternal, Purpose: store.OcpiConnectionPurposeAdhoc,
		Status: store.OcpiConnectionStatusConnected, InitiatedBy: store.OcpiConnectionInitiatorUs,
		PeerRoles:        []store.OcpiPeerRole{{Role: "EMSP", CountryCode: "XX", PartyId: "INT"}},
		InboundTokenHash: peer.HashToken(tokenInternal), CreatedAt: testNow, UpdatedAt: testNow,
	}))
	require.NoError(t, f.store.SetChargeStationAuth(ctx, locationsStation,
		&store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: testOrg}))
}

// nextOcppEvseId numbers the EVSEs of the station of the tests.
var nextOcppEvseId atomic.Int32

// addLocation creates a location of the party with an EVSE of two connectors and indexes
// it at the time.
func addLocation(t *testing.T, f *fixture, partyRef, ocpiId string, publish bool, at time.Time) (*store.AssetLocation, *store.AssetEvse) {
	t.Helper()
	ctx := context.Background()
	orgId := testOrg
	if partyRef == "party-o" {
		orgId = testOtherOrg
	}
	loc := &store.AssetLocation{OrgId: orgId, PartyRef: partyRef, OcpiId: ocpiId, Address: "Example Street 1", City: "Exampletown",
		Country: "DEU", Latitude: "52.52", Longitude: "13.405", TimeZone: "Europe/Berlin", Publish: publish}
	require.NoError(t, f.store.CreateAssetLocation(ctx, loc))
	var evse *store.AssetEvse
	if orgId == testOrg {
		evse = &store.AssetEvse{OrgId: orgId, LocationId: loc.Id, StationKey: locationsStation, OcppEvseId: int(nextOcppEvseId.Add(1)),
			Connectors: []*store.AssetConnector{
				{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32},
				{OcppConnectorId: 2, Standard: "IEC_62196_T2_COMBO", Format: "CABLE", PowerType: "DC", MaxVoltage: 920, MaxAmperage: 200},
			}}
		require.NoError(t, f.store.CreateAssetEvse(ctx, evse))
	}
	require.NoError(t, f.store.TouchOcpiLocation(ctx, &store.OcpiLocationIndexEntry{
		LocationId: loc.Id, OrgId: orgId, PartyRef: partyRef, Publish: publish, LastUpdated: at}))
	return loc, evse
}

func locationIds(t *testing.T, data json.RawMessage) []string {
	t.Helper()
	var locations []v221.Location
	require.NoError(t, json.Unmarshal(data, &locations))
	ids := []string{}
	for _, loc := range locations {
		ids = append(ids, loc.Id)
	}
	return ids
}

func TestLocationsList(t *testing.T) {
	f := newFixture(t)
	withLocations(t, f)
	for i := range 25 {
		addLocation(t, f, "party-a", fmt.Sprintf("L%02d", i), true, testNow.Add(time.Duration(i)*time.Minute))
	}
	addLocation(t, f, "party-a", "HIDDEN", false, testNow.Add(time.Hour))
	addLocation(t, f, "party-b", "OF-B", true, testNow)
	addLocation(t, f, "party-o", "OF-OTHER-ORG", true, testNow)

	t.Run("a page, with the headers of the next one", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, locationsURL+"?offset=5&limit=4", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		env := decodeEnvelope(t, rec)
		assert.Equal(t, v221.StatusSuccess, env.StatusCode)
		assert.Equal(t, []string{"L05", "L06", "L07", "L08"}, locationIds(t, env.Data))
		assert.Equal(t, "25", rec.Header().Get("X-Total-Count"), "the unpublished location and other parties are not counted")
		assert.Equal(t, "4", rec.Header().Get("X-Limit"))
		assert.Equal(t, `<https://acme.ocpi.example.com/DEACM/cpo/2.2.1/locations?limit=4&offset=9>; rel="next"`, rec.Header().Get("Link"))
		assert.Equal(t, "DE", rec.Header().Get(peer.HeaderFromCountryCode))
		assert.Equal(t, "ACM", rec.Header().Get(peer.HeaderFromPartyId))
		assert.Equal(t, "NL", rec.Header().Get(peer.HeaderToCountryCode))
	})

	t.Run("the limit is capped and the last page has no link", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, locationsURL+"?limit=100", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Len(t, locationIds(t, decodeEnvelope(t, rec).Data), 20)
		assert.Equal(t, "20", rec.Header().Get("X-Limit"))
		assert.NotEmpty(t, rec.Header().Get("Link"))

		rec = f.call(t, http.MethodGet, locationsURL+"?offset=20&limit=20", tokenA, nil)
		assert.Len(t, locationIds(t, decodeEnvelope(t, rec).Data), 5)
		assert.Empty(t, rec.Header().Get("Link"))
	})

	t.Run("date_from is inclusive and date_to exclusive", func(t *testing.T) {
		from := testNow.Add(3 * time.Minute).Format(time.RFC3339)
		to := testNow.Add(6 * time.Minute).Format(time.RFC3339)
		rec := f.call(t, http.MethodGet, locationsURL+"?date_from="+from+"&date_to="+to, tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"L03", "L04", "L05"}, locationIds(t, decodeEnvelope(t, rec).Data))
		assert.Equal(t, "3", rec.Header().Get("X-Total-Count"))
	})

	t.Run("an empty page is an empty list", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, locationsURL+"?offset=100", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `[]`, string(decodeEnvelope(t, rec).Data))
	})

	t.Run("an internal connection sees the unpublished location", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, locationsURL+"?offset=20", tokenInternal, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"L20", "L21", "L22", "L23", "L24", "HIDDEN"}, locationIds(t, decodeEnvelope(t, rec).Data))
	})

	t.Run("a bad parameter is 2001", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, locationsURL+"?offset=-1", tokenA, nil)
		assert.Equal(t, v221.StatusInvalidParameters, decodeEnvelope(t, rec).StatusCode)
	})

	t.Run("a list is recorded as a sync, once a minute", func(t *testing.T) {
		syncs, err := f.store.ListOcpiModuleSyncs(context.Background(), "00000000-0000-4000-8000-000000000001")
		require.NoError(t, err)
		require.Len(t, syncs, 1)
		assert.Equal(t, "locations", syncs[0].Module)
		assert.Equal(t, store.OcpiSyncServe, syncs[0].Direction)
		assert.Equal(t, testNow, *syncs[0].LastSuccessAt)
	})

	t.Run("a disabled module is not served", func(t *testing.T) {
		conn, err := f.store.GetOcpiConnection(context.Background(), "00000000-0000-4000-8000-000000000001")
		require.NoError(t, err)
		conn.DisabledModules = []string{"locations"}
		require.NoError(t, f.store.UpdateOcpiConnection(context.Background(), conn))
		rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, v221.StatusClientError, decodeEnvelope(t, rec).StatusCode)
	})
}

func TestLocationObjects(t *testing.T) {
	f := newFixture(t)
	withLocations(t, f)
	ctx := context.Background()
	loc, evse := addLocation(t, f, "party-a", "LOC-1", true, testNow)
	hidden, _ := addLocation(t, f, "party-a", "HIDDEN", false, testNow)
	addLocation(t, f, "party-b", "OF-B", true, testNow)
	require.NoError(t, f.store.SetChargeStationStatus(ctx, locationsStation, &store.ChargeStationStatus{Connected: true}))
	statusAt := testNow.Add(time.Hour)
	require.NoError(t, f.store.SetConnectorStatus(ctx, locationsStation, 1, &store.ConnectorStatus{
		EvseId: evse.OcppEvseId, ConnectorId: 1, Status: store.ConnectorStatusCharging, Timestamp: &statusAt}))

	get := func(path, token string) (int, envelope) {
		rec := f.call(t, http.MethodGet, locationsURL+path, token, nil)
		return rec.Code, decodeEnvelope(t, rec)
	}

	code, env := get("/LOC-1", tokenA)
	require.Equal(t, http.StatusOK, code)
	var location v221.Location
	require.NoError(t, json.Unmarshal(env.Data, &location))
	assert.Equal(t, "DE", location.CountryCode)
	assert.Equal(t, "ACM", location.PartyId)
	assert.Equal(t, "52.520000", location.Coordinates.Latitude)
	assert.Equal(t, &v221.BusinessDetails{Name: "Acme Charging", Website: "https://acme.example.com"}, location.Operator)
	require.Len(t, location.Evses, 1)
	assert.Equal(t, v221.StatusCharging, location.Evses[0].Status)

	code, env = get("/LOC-1/"+evse.Id, tokenA)
	require.Equal(t, http.StatusOK, code)
	var e v221.EVSE
	require.NoError(t, json.Unmarshal(env.Data, &e))
	assert.Equal(t, evse.Id, e.Uid)
	assert.Len(t, e.Connectors, 2)

	code, env = get("/LOC-1/"+evse.Id+"/2", tokenA)
	require.Equal(t, http.StatusOK, code)
	var c v221.Connector
	require.NoError(t, json.Unmarshal(env.Data, &c))
	assert.Equal(t, v221.PowerTypeDC, c.PowerType)

	for name, path := range map[string]string{
		"unknown location":                "/NOPE",
		"location of another party":       "/OF-B",
		"unpublished location":            "/HIDDEN",
		"unknown EVSE":                    "/LOC-1/" + hidden.Id,
		"unknown connector":               "/LOC-1/" + evse.Id + "/3",
		"EVSE of a location it is not at": "/HIDDEN/" + evse.Id,
	} {
		code, env := get(path, tokenA)
		assert.Equal(t, http.StatusNotFound, code, name)
		assert.Equal(t, v221.StatusUnknownLocation, env.StatusCode, name)
	}
	code, _ = get("/HIDDEN", tokenInternal)
	assert.Equal(t, http.StatusOK, code, "an internal connection sees an unpublished location")

	// a deleted EVSE stays as REMOVED, and so do the EVSEs of a deleted location
	require.NoError(t, f.store.DeleteAssetEvse(ctx, evse.Id))
	require.NoError(t, f.store.DeleteAssetLocation(ctx, loc.Id))
	code, env = get("/LOC-1/"+evse.Id, tokenA)
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, json.Unmarshal(env.Data, &e))
	assert.Equal(t, v221.StatusRemoved, e.Status)
	code, env = get("/LOC-1", tokenA)
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, json.Unmarshal(env.Data, &location))
	assert.Equal(t, v221.StatusRemoved, location.Evses[0].Status)
	rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil)
	assert.Equal(t, []string{"LOC-1"}, locationIds(t, decodeEnvelope(t, rec).Data), "a deleted location is still listed")
}

// Roaming is charging: a tenant that is suspended or cancelled is still served.
func TestLocationsOfATenantThatDoesNotPay(t *testing.T) {
	for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			withLocations(t, f)
			addLocation(t, f, "party-a", "LOC-1", true, testNow)
			tenant, err := f.store.GetTenant(context.Background(), testOrg)
			require.NoError(t, err)
			tenant.Status = status
			require.NoError(t, f.store.PutTenant(context.Background(), tenant))

			rec := f.call(t, http.MethodGet, locationsURL, tokenA, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, []string{"LOC-1"}, locationIds(t, decodeEnvelope(t, rec).Data))
		})
	}
}
