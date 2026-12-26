// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// recordingTariffSync records the charge stations and the orgs whose TariffCostCtrlr is
// configured.
type recordingTariffSync struct {
	mu       sync.Mutex
	stations []string
	orgs     []string
}

func (r *recordingTariffSync) SyncStationInBackground(_ context.Context, stationKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stations = append(r.stations, stationKey)
}

func (r *recordingTariffSync) SyncOrgInBackground(_ context.Context, orgId string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orgs = append(r.orgs, orgId)
}

func (r *recordingTariffSync) synced() (stations, orgs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stations...), append([]string(nil), r.orgs...)
}

// routerWithTariffSync is the router of the API server that configures the stations
// whose tariffs a change made.
func (m *multiTenant) routerWithTariffSync(t *testing.T) (*chi.Mux, *recordingTariffSync) {
	t.Helper()
	syncs := &recordingTariffSync{}
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, err := api.NewServer(m.engine, m.clock, ocpi.NewOCPI(m.engine, nil, "GB", "TWK", testOrgId), domainEvents,
		api.WithScoper(m.scoper), api.WithTariffSync(syncs))
	require.NoError(t, err)
	return routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	}), syncs
}

func TestTariffChangesConfigureTheStations(t *testing.T) {
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	t.Run("the tariff of a connector", func(t *testing.T) {
		m := newMultiTenant(t)
		r, syncs := m.routerWithTariffSync(t)
		ofA := m.assetsOf(t, orgA, stationOfA)
		regular := createTariffThroughApi(t, r, callerOfA, partyOfA, "Regular")
		adhoc := createTariffThroughApi(t, r, callerOfA, partyOfA, "Ad hoc", set("type", "AD_HOC_PAYMENT"))

		connector := connectorInput(2)
		connector.TariffRef = &regular.Id
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, ofA.connectorPath(), jsonBody(t, connector)), `"1"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		stations, orgs := syncs.synced()
		assert.Equal(t, []string{stationOfA}, stations)
		assert.Empty(t, orgs)

		// another change of the connector changes no tariff
		connector.MaxAmperage = 16
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, ofA.connectorPath(), jsonBody(t, connector)), `"2"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		stations, _ = syncs.synced()
		assert.Len(t, stations, 1)

		connector.AdhocTariffRef = &adhoc.Id
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, ofA.connectorPath(), jsonBody(t, connector)), `"3"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		stations, _ = syncs.synced()
		assert.Equal(t, []string{stationOfA, stationOfA}, stations)

		// a change that is refused configures nothing
		connector.TariffRef = nil
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, ofA.connectorPath(), jsonBody(t, connector)), `"1"`))
		require.Equal(t, http.StatusPreconditionFailed, rr.Code, rr.Body.String())
		stations, _ = syncs.synced()
		assert.Len(t, stations, 2)
	})

	t.Run("a new connector and a new EVSE", func(t *testing.T) {
		m := newMultiTenant(t)
		r, syncs := m.routerWithTariffSync(t)
		ofA := m.assetsOf(t, orgA, stationOfA)

		rr := inSpec(t, r, as(callerOfA, http.MethodPost, ofA.evsePath()+"/connectors", jsonBody(t, connectorInput(3))))
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		rr = inSpec(t, r, as(callerOfA, http.MethodPost, ofA.locationPath()+"/evses", jsonBody(t, evseInput(stationOfA, 2, 1))))
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		stations, _ := syncs.synced()
		assert.Equal(t, []string{stationOfA, stationOfA}, stations)
	})

	t.Run("the default tariff of a location", func(t *testing.T) {
		m := newMultiTenant(t)
		r, syncs := m.routerWithTariffSync(t)
		ofA := m.assetsOf(t, orgA, stationOfA)
		regular := createTariffThroughApi(t, r, callerOfA, partyOfA, "Regular")

		// a change that keeps the default tariff
		location := locationInput(partyOfA, "Renamed")
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, ofA.locationPath(), jsonBody(t, location)), `"1"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		_, orgs := syncs.synced()
		assert.Empty(t, orgs)

		location.DefaultTariffRef = &regular.Id
		rr = inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, ofA.locationPath(), jsonBody(t, location)), `"2"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		stations, orgs := syncs.synced()
		assert.Equal(t, []string{orgA}, orgs)
		assert.Empty(t, stations)
	})

	t.Run("a new version of a tariff", func(t *testing.T) {
		m := newMultiTenant(t)
		r, syncs := m.routerWithTariffSync(t)
		regular := createTariffThroughApi(t, r, callerOfA, partyOfA, "Regular")
		_, orgs := syncs.synced()
		assert.Empty(t, orgs, "a new tariff applies nowhere yet")

		version := tariffDoc(t, "", "", elements(t, `[{"priceComponents": [{"type": "ENERGY", "price": 0.35, "vat": 21, "stepSize": 1}]}]`))
		rr := inSpec(t, r, ifMatch(as(callerOfA, http.MethodPut, "/tariffs/"+regular.Id, version), `"1"`))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		_, orgs = syncs.synced()
		assert.Equal(t, []string{orgA}, orgs)
	})
}
