// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

const tariffsURL = "http://" + testHost + "/DEACM/cpo/2.2.1/tariffs"

// withTariffs serves the tariffs and the locations modules on the fixture.
func withTariffs(t *testing.T, f *fixture) {
	t.Helper()
	withLocations(t, f)
	deps := f.server.deps
	deps.Tariffs = f.store
	deps.Locations.Tariffs = &tariffs.Selector{Tariffs: f.store, Tenants: render.TenantConfigs{Tenants: f.store}}
	deps.Locations.Clock = f.svc.Clock
	f.server = NewServer(deps)
}

// addTariff creates a tariff of the party at the time.
func addTariff(t *testing.T, f *fixture, partyRef, ocpiId string, tariffType *store.TariffType, at time.Time) *store.Tariff {
	t.Helper()
	orgId := testOrg
	if partyRef == "party-o" {
		orgId = testOtherOrg
	}
	clk := f.svc.Clock.(*clockTest.FakePassiveClock)
	clk.SetTime(at)
	defer clk.SetTime(testNow)
	tariff := &store.Tariff{OrgId: orgId, PartyRef: partyRef, OcpiId: ocpiId, Name: ocpiId}
	require.NoError(t, f.store.CreateTariff(context.Background(), tariff, &store.TariffVersion{Currency: "EUR", Type: tariffType, CreatedBy: "user:alice",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 3456, StepSize: 1}}}}}))
	return tariff
}

func TestTariffsList(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	withTariffs(t, f)
	// created from the newest to the oldest
	for i := 11; i >= 0; i-- {
		addTariff(t, f, "party-a", fmt.Sprintf("T%02d", i), nil, testNow.Add(time.Duration(i-20)*time.Minute))
	}
	payment := store.TariffTypeAdHocPayment
	addTariff(t, f, "party-a", "PAYMENT", &payment, testNow.Add(-time.Minute))
	addTariff(t, f, "party-b", "OF-B", nil, testNow)
	addTariff(t, f, "party-o", "OF-OTHER-ORG", nil, testNow)
	gone := addTariff(t, f, "party-a", "GONE", nil, testNow)
	require.NoError(t, f.store.DeleteTariff(ctx, gone.Id))

	t.Run("a page, with the headers of the next one", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, tariffsURL+"?offset=5&limit=4", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		env := decodeEnvelope(t, rec)
		assert.Equal(t, v221.StatusSuccess, env.StatusCode)
		assert.Equal(t, []string{"T05", "T06", "T07", "T08"}, objectIds(t, env.Data), "ordered by their last update")
		assert.Equal(t, "12", rec.Header().Get("X-Total-Count"), "neither the ad hoc tariff nor the ones of others are counted")
		assert.Equal(t, "4", rec.Header().Get("X-Limit"))
		assert.Equal(t, `<https://acme.ocpi.example.com/DEACM/cpo/2.2.1/tariffs?limit=4&offset=9>; rel="next"`, rec.Header().Get("Link"))

		var list []v221.Tariff
		require.NoError(t, json.Unmarshal(env.Data, &list))
		assert.Equal(t, "DE", list[0].CountryCode)
		assert.Equal(t, "ACM", list[0].PartyId)
		assert.Equal(t, 0.3456, list[0].Elements[0].PriceComponents[0].Price)
		assert.Equal(t, testNow.Add(-15*time.Minute), list[0].LastUpdated.Time)
	})

	t.Run("the last page and an empty one", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, tariffsURL+"?offset=8&limit=4", tokenA, nil)
		assert.Equal(t, []string{"T08", "T09", "T10", "T11"}, objectIds(t, decodeEnvelope(t, rec).Data))
		assert.Empty(t, rec.Header().Get("Link"))
		rec = f.call(t, http.MethodGet, tariffsURL+"?offset=100", tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `[]`, string(decodeEnvelope(t, rec).Data))
	})

	t.Run("date_from is inclusive and date_to exclusive", func(t *testing.T) {
		from := testNow.Add(-17 * time.Minute).Format(time.RFC3339)
		to := testNow.Add(-14 * time.Minute).Format(time.RFC3339)
		rec := f.call(t, http.MethodGet, tariffsURL+"?date_from="+from+"&date_to="+to, tokenA, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, []string{"T03", "T04", "T05"}, objectIds(t, decodeEnvelope(t, rec).Data))
		assert.Equal(t, "3", rec.Header().Get("X-Total-Count"))
	})

	t.Run("only the connection of the ad hoc payments sees their tariff", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, tariffsURL+"?offset=11", tokenInternal, nil)
		assert.Equal(t, []string{"T11", "PAYMENT"}, objectIds(t, decodeEnvelope(t, rec).Data))
		rec = f.call(t, http.MethodGet, tariffsURL+"?offset=11", tokenHub, nil, fromHub...)
		assert.Equal(t, []string{"T11"}, objectIds(t, decodeEnvelope(t, rec).Data), "a hub is like any peer")
	})

	t.Run("a bad parameter is 2001", func(t *testing.T) {
		rec := f.call(t, http.MethodGet, tariffsURL+"?limit=x", tokenA, nil)
		assert.Equal(t, v221.StatusInvalidParameters, decodeEnvelope(t, rec).StatusCode)
	})

	t.Run("a tenant that does not pay is served", func(t *testing.T) {
		for _, status := range []store.TenantStatus{store.TenantStatusSuspended, store.TenantStatusCancelled} {
			_, err := f.store.SetTenantStatus(ctx, testOrg, status)
			require.NoError(t, err)
			rec := f.call(t, http.MethodGet, tariffsURL, tokenA, nil)
			require.Equal(t, http.StatusOK, rec.Code, status)
			assert.Equal(t, "12", rec.Header().Get("X-Total-Count"), status)
		}
	})

	t.Run("a disabled module is not served", func(t *testing.T) {
		conn, err := f.store.GetOcpiConnection(ctx, connA)
		require.NoError(t, err)
		conn.DisabledModules = []string{"tariffs"}
		require.NoError(t, f.store.UpdateOcpiConnection(ctx, conn))
		rec := f.call(t, http.MethodGet, tariffsURL, tokenA, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Equal(t, v221.StatusClientError, decodeEnvelope(t, rec).StatusCode)
	})
}

// A peer can read every tariff that its locations name.
func TestTariffIdsOfTheLocationsAreInTheList(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	withTariffs(t, f)
	regular := addTariff(t, f, "party-a", "REGULAR", nil, testNow)
	paymentType := store.TariffTypeAdHocPayment
	payment := addTariff(t, f, "party-a", "PAYMENT", &paymentType, testNow)
	_, evse := addLocation(t, f, "party-a", "LOC-1", true, testNow)
	connector := evse.Connectors[0]
	connector.TariffRef, connector.AdhocTariffRef = &regular.Id, &payment.Id
	require.NoError(t, f.store.UpdateAssetConnector(ctx, connector))
	// the second connector would charge a peer what the peer may not read
	evse.Connectors[1].TariffRef = &payment.Id
	require.NoError(t, f.store.UpdateAssetConnector(ctx, evse.Connectors[1]))

	for token, want := range map[string][][]string{
		tokenA:        {{"REGULAR"}, nil},
		tokenHub:      {{"REGULAR"}, nil},
		tokenInternal: {{"PAYMENT"}, {"PAYMENT"}},
	} {
		var from []string
		if token == tokenHub {
			from = fromHub
		}
		listed := objectIds(t, decodeEnvelope(t, f.call(t, http.MethodGet, tariffsURL, token, nil, from...)).Data)
		var locations []v221.Location
		require.NoError(t, json.Unmarshal(decodeEnvelope(t, f.call(t, http.MethodGet, locationsURL, token, nil, from...)).Data, &locations))
		require.Len(t, locations, 1)
		for i, c := range locations[0].Evses[0].Connectors {
			assert.Equal(t, want[i], c.TariffIds, token)
			assert.Subset(t, listed, c.TariffIds, token)
		}
	}
}
