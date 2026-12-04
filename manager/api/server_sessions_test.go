// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// secondStationOfA is a second charge station of the tenant A.
const secondStationOfA = "aaaa.CP002"

// sessionOf stores a transaction of the charge station on its connector 1 for the token:
// it starts so many minutes after cdrSessionStart and takes the energy in its duration. A
// duration of 0 is a transaction that still runs. With a tariff the transaction is charged
// with version 1 of it; without one it has no tariff.
func (m *multiTenant) sessionOf(t *testing.T, stationKey, transactionId, tokenUid string, startMinute, minutes int, wh float64, tariffId string) {
	t.Helper()
	ctx := context.Background()
	const meterStartWh = 100_000
	start := cdrSessionStart.Add(time.Duration(startMinute) * time.Minute)
	reading := func(at time.Time, sessionWh float64, readingContext string) store.MeterValue {
		return store.MeterValue{
			Timestamp: at.Format(time.RFC3339),
			SampledValues: []store.SampledValue{{
				Context: &readingContext, Measurand: ptr("Energy.Active.Import.Register"), Location: ptr("Outlet"),
				UnitOfMeasure: &store.UnitOfMeasure{Unit: "Wh"}, Value: meterStartWh + sessionWh,
			}},
		}
	}
	require.NoError(t, m.engine.CreateTransaction(ctx, stationKey, transactionId, tokenUid, "ISO14443",
		[]store.MeterValue{reading(start, 0, "Transaction.Begin")}, 0, false))
	require.NoError(t, m.engine.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		ConnectorId: ptr(1), EvseId: ptr(1), StartedAt: &start, MeterStartWh: ptr(int64(meterStartWh)),
	}))
	if tariffId != "" {
		require.NoError(t, m.engine.SetTransactionTariff(ctx, stationKey, transactionId, &tariffId, ptr(1), "connector"))
	} else {
		require.NoError(t, m.engine.SetTransactionTariff(ctx, stationKey, transactionId, nil, nil, "none"))
	}
	if minutes == 0 {
		return
	}
	stop := start.Add(time.Duration(minutes) * time.Minute)
	require.NoError(t, m.engine.EndTransaction(ctx, stationKey, transactionId, tokenUid, "ISO14443",
		[]store.MeterValue{reading(stop, wh, "Transaction.End")}, 1))
	require.NoError(t, m.engine.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		StoppedAt: &stop, MeterStopWh: ptr(int64(meterStartWh + wh)), EnergyWh: ptr(int64(wh)), StopReason: ptr("Local"),
	}))
}

// cdrFor makes the CDR of an ended transaction, as the manager does when it ends.
func (m *multiTenant) cdrFor(t *testing.T, stationKey, transactionId string) *store.Cdr {
	t.Helper()
	cdr, err := newCdrGenerator(m.engine, m.clock, events.NopEmitter{}, m.scoper).GenerateForTransaction(context.Background(), stationKey, transactionId)
	require.NoError(t, err)
	return cdr
}

func sessionKeys(page api.SessionPage) []string {
	keys := make([]string, len(page.Items))
	for i, session := range page.Items {
		keys[i] = session.ChargeStationId + "/" + session.TransactionId
	}
	return keys
}

// sessionFixture is the sessions of the list tests: three of the tenant A at two charge
// stations, the first of which has an EVSE at a location, and one of the tenant B.
type sessionFixture struct {
	*multiTenant
	assets *assetFixture
	tariff string
	cdr    *store.Cdr
}

func newSessionFixture(t *testing.T) *sessionFixture {
	t.Helper()
	ctx := context.Background()
	m := newMultiTenant(t)
	require.NoError(t, m.engine.SetChargeStationAuth(ctx, secondStationOfA, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
	f := &sessionFixture{multiTenant: m, assets: m.assetsOf(t, orgA, stationOfA), tariff: m.createTariff(t, orgA, "")}

	// 10 kWh in an hour at 0.30 per kWh, with its CDR
	m.sessionOf(t, stationOfA, "tx-1", "TAG1", 0, 60, 10_000, f.tariff)
	f.cdr = m.cdrFor(t, stationOfA, "tx-1")
	// a session that runs, and one at the other charge station with the id of the first
	m.sessionOf(t, stationOfA, "tx-2", "TAG2", 120, 0, 0, f.tariff)
	m.sessionOf(t, secondStationOfA, "tx-1", "TAG1", 60, 30, 5_000, "")
	m.sessionOf(t, stationOfB, "tx-b", "TAG1", 60, 30, 5_000, "")
	return f
}

const (
	sessionA1  = stationOfA + "/tx-1"
	sessionA2  = stationOfA + "/tx-2"
	sessionA21 = secondStationOfA + "/tx-1"
	sessionB   = stationOfB + "/tx-b"
)

func (f *sessionFixture) list(t *testing.T, r http.Handler, caller *tenancy.Principal, query string) api.SessionPage {
	t.Helper()
	rr := inSpec(t, r, as(caller, http.MethodGet, "/sessions"+query, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	return decode[api.SessionPage](t, rr)
}

// The sessions of every charge station of an org, the one that started last first, each
// with what the list of the transactions of a charge station shows and with its charge
// station, its org, its location and its CDR.
func TestListSessions(t *testing.T) {
	ctx := context.Background()
	f := newSessionFixture(t)
	r := f.router(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	// what the manager worked out about the first session when it ended
	idleStartedAt := cdrSessionStart.Add(50 * time.Minute)
	require.NoError(t, f.engine.SetTransactionAnalysis(ctx, stationOfA, "tx-1", store.TransactionAnalysis{
		IdleStartedAt: &idleStartedAt, IdleS: 600, ChargingS: 3000, AveragePowerW: ptr(12000.5), AnalysedAt: f.clock.Now(),
	}))
	require.NoError(t, f.engine.SetTransactionCost(ctx, stationOfA, "tx-1", store.TransactionCost{
		Currency: "EUR", Total: money.Price{ExclVat: 3_0000, InclVat: 3_6300}, Final: true, RatedAt: f.clock.Now(),
	}))

	rr := inSpec(t, r, as(callerOfA, http.MethodGet, "/sessions", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"items": [
		{
			"chargeStationId": "aaaa.CP001", "orgId": "`+orgA+`", "transactionId": "tx-2", "idTag": "TAG2", "status": "active",
			"startTime": "2025-12-30T12:00:00Z", "meterStart": 100000, "connectorId": 1, "evseId": 1,
			"locationId": "`+f.assets.location.Id+`", "tariffId": "`+f.tariff+`", "tariffVersion": 1, "tariffSource": "connector"
		},
		{
			"chargeStationId": "aaaa.CP002", "orgId": "`+orgA+`", "transactionId": "tx-1", "idTag": "TAG1", "status": "completed",
			"startTime": "2025-12-30T11:00:00Z", "stopTime": "2025-12-30T11:30:00Z", "meterStart": 100000, "meterStop": 105000,
			"connectorId": 1, "evseId": 1, "stopReason": "Local", "energyWh": 5000, "tariffSource": "none"
		},
		{
			"chargeStationId": "aaaa.CP001", "orgId": "`+orgA+`", "transactionId": "tx-1", "idTag": "TAG1", "status": "completed",
			"startTime": "2025-12-30T10:00:00Z", "stopTime": "2025-12-30T11:00:00Z", "meterStart": 100000, "meterStop": 110000,
			"connectorId": 1, "evseId": 1, "locationId": "`+f.assets.location.Id+`", "stopReason": "Local", "energyWh": 10000,
			"idleStartedAt": "2025-12-30T10:50:00Z", "idleS": 600, "chargingS": 3000, "averagePowerW": 12000.5,
			"tariffId": "`+f.tariff+`", "tariffVersion": 1, "tariffSource": "connector",
			"cost": {"currency": "EUR", "exclVat": 3, "inclVat": 3.63, "final": true},
			"cdrId": "`+f.cdr.Id+`"
		}
	], "nextCursor": null}`, rr.Body.String())

	t.Run("filters", func(t *testing.T) {
		at := func(minute int) string {
			return url.QueryEscape(cdrSessionStart.Add(time.Duration(minute) * time.Minute).Format(time.RFC3339))
		}
		for query, want := range map[string][]string{
			"":                                        {sessionA2, sessionA21, sessionA1},
			"?chargeStationId=aaaa.CP001":             {sessionA2, sessionA1},
			"?chargeStationId=aaaa.CP002":             {sessionA21},
			"?chargeStationId=bbbb.CP001":             {},
			"?chargeStationId=aaaa.CP999":             {},
			"?locationId=" + f.assets.location.Id:     {sessionA2, sessionA1},
			"?locationId=" + unknownAssetId:           {},
			"?status=active":                          {sessionA2},
			"?status=completed":                       {sessionA21, sessionA1},
			"?tokenUid=TAG1":                          {sessionA21, sessionA1},
			"?tokenUid=TAG2":                          {sessionA2},
			"?tokenUid=tag1":                          {},
			"?from=" + at(60):                         {sessionA2, sessionA21},
			"?to=" + at(60):                           {sessionA1},
			"?from=" + at(60) + "&to=" + at(120):      {sessionA21},
			"?from=" + at(60) + "&to=" + at(60):       {},
			"?from=2025-12-30T12%3A00%3A00%2B01%3A00": {sessionA2, sessionA21},
			"?chargeStationId=aaaa.CP001&locationId=" + f.assets.location.Id + "&status=completed&tokenUid=TAG1&from=" + at(0) + "&to=" + at(1): {sessionA1},
			"?chargeStationId=aaaa.CP001&status=completed&tokenUid=TAG2":                                                                        {},
		} {
			assert.Equal(t, want, sessionKeys(f.list(t, r, callerOfA, query)), "query %q", query)
		}
	})

	t.Run("pages", func(t *testing.T) {
		var keys []string
		query := "?limit=2"
		for pages := 1; ; pages++ {
			page := f.list(t, r, callerOfA, query)
			keys = append(keys, sessionKeys(page)...)
			if page.NextCursor == nil {
				assert.Equal(t, 2, pages)
				break
			}
			assert.Len(t, page.Items, 2)
			query = "?limit=2&cursor=" + url.QueryEscape(*page.NextCursor)
		}
		assert.Equal(t, []string{sessionA2, sessionA21, sessionA1}, keys)
		// a filter holds on the next page too
		first := f.list(t, r, callerOfA, "?limit=1&tokenUid=TAG1")
		require.NotNil(t, first.NextCursor)
		assert.Equal(t, []string{sessionA21}, sessionKeys(first))
		assert.Equal(t, []string{sessionA1}, sessionKeys(f.list(t, r, callerOfA, "?limit=1&tokenUid=TAG1&cursor="+url.QueryEscape(*first.NextCursor))))
	})

	t.Run("parameters that cannot be", func(t *testing.T) {
		for _, query := range []string{"?limit=0", "?limit=201", "?cursor=not-a-cursor", "?status=all", "?locationId=plaza", "?from=yesterday", "?to=noon"} {
			rr := serve(r, as(callerOfA, http.MethodGet, "/sessions"+query, ""))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
		}
	})

	t.Run("a CDR that a correction took back is not the CDR of the session", func(t *testing.T) {
		withCdrs, _ := f.withCdrs(t)
		rr := correct(withCdrs, callerOfA, f.cdr.Id, "", `{"mode":"manual","reason":"agreed","components":{"energy":{"exclVat":2}}}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		corrected := decode[api.CdrCorrectionResult](t, rr)
		page := f.list(t, r, callerOfA, "?chargeStationId=aaaa.CP001&status=completed")
		require.Len(t, page.Items, 1)
		assert.Equal(t, corrected.Debit.Id, page.Items[0].CdrId, "the new debit CDR stands")

		rr = correct(withCdrs, callerOfA, *corrected.Debit.Id, "", `{"mode":"credit_only","reason":"charged by mistake"}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		page = f.list(t, r, callerOfA, "?chargeStationId=aaaa.CP001&status=completed")
		require.Len(t, page.Items, 1)
		assert.Nil(t, page.Items[0].CdrId, "no CDR charges the session any more")
	})
}

// A session belongs to the org that owned its charge station when it started: a caller
// gets the sessions of the orgs that it may reach, and no others.
func TestSessionsOfAnotherOrgAreNotListed(t *testing.T) {
	ctx := context.Background()
	f := newSessionFixture(t)
	r := f.router(t)
	callerOfA, callerOfB := callerOf(orgA, tenancy.OrgScopeSelf), callerOf(orgB, tenancy.OrgScopeSelf)

	for name, tc := range map[string]struct {
		caller *tenancy.Principal
		want   []string
	}{
		"tenant A":              {callerOfA, []string{sessionA2, sessionA21, sessionA1}},
		"tenant B":              {callerOfB, []string{sessionB}},
		"tenant C":              {callerOf(orgC, tenancy.OrgScopeSubtree), []string{}},
		"the partner":           {callerOf(orgPartner, tenancy.OrgScopeSubtree), []string{sessionA2, sessionB, sessionA21, sessionA1}},
		"the partner on itself": {callerOf(orgPartner, tenancy.OrgScopeSelf), []string{}},
	} {
		page := f.list(t, r, tc.caller, "")
		assert.Equal(t, tc.want, sessionKeys(page), name)
		assert.NotNil(t, page.Items, name)
	}
	// a filter does not reach into another org
	assert.Empty(t, f.list(t, r, callerOfB, "?chargeStationId=aaaa.CP001").Items)
	assert.Empty(t, f.list(t, r, callerOfB, "?locationId="+f.assets.location.Id).Items)

	t.Run("after the charge station moved to another org", func(t *testing.T) {
		require.NoError(t, f.engine.MoveChargeStationToLocation(ctx, stationOfA, f.assets.location.Id))
		_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{
			StationKey: stationOfA, FromOrgId: orgA, ToOrgId: orgB, MoveLocation: true, TargetPartyRef: ptr(partyOfB),
		})
		require.NoError(t, err)
		f.scoper.Resolver.Invalidate(orgA)
		// a session of the new owner at the charge station
		f.sessionOf(t, stationOfA, "tx-3", "TAG9", 240, 0, 0, "")

		// the sessions of before stay with the org that owned them, without the location,
		// which belongs to the other org now
		page := f.list(t, r, callerOfA, "")
		assert.Equal(t, []string{sessionA2, sessionA21, sessionA1}, sessionKeys(page))
		for _, session := range page.Items {
			assert.Equal(t, orgA, session.OrgId)
			assert.Nil(t, session.LocationId, session.TransactionId)
		}
		assert.Equal(t, &f.cdr.Id, page.Items[2].CdrId)
		assert.Empty(t, f.list(t, r, callerOfA, "?locationId="+f.assets.location.Id).Items)
		assert.Equal(t, []string{sessionA2, sessionA1}, sessionKeys(f.list(t, r, callerOfA, "?chargeStationId=aaaa.CP001")))

		// the new owner has the sessions since, at the location that it has now
		page = f.list(t, r, callerOfB, "")
		assert.Equal(t, []string{stationOfA + "/tx-3", sessionB}, sessionKeys(page))
		assert.Equal(t, orgB, page.Items[0].OrgId)
		assert.Equal(t, &f.assets.location.Id, page.Items[0].LocationId)
		assert.Equal(t, []string{stationOfA + "/tx-3"}, sessionKeys(f.list(t, r, callerOfB, "?chargeStationId=aaaa.CP001")))
		assert.Equal(t, []string{stationOfA + "/tx-3"}, sessionKeys(f.list(t, r, callerOfB, "?locationId="+f.assets.location.Id)))
	})
}

// The sessions are read with cpms.session.read.
func TestSessionsNeedThePermission(t *testing.T) {
	f := newSessionFixture(t)
	r := f.router(t)
	var others []string
	for _, permission := range tenancy.AllPermissions {
		if permission != tenancy.PermSessionRead {
			others = append(others, permission)
		}
	}

	rr := inSpec(t, r, as(&tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: others}, http.MethodGet, "/sessions", ""))
	require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.session.read"}`, rr.Body.String())
	rr = inSpec(t, r, as(nil, http.MethodGet, "/sessions", ""))
	require.Equal(t, http.StatusUnauthorized, rr.Code, rr.Body.String())

	reader := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermSessionRead}}
	assert.Len(t, f.list(t, r, reader, "").Items, 3)
	// a suspended tenant still reads its sessions
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)
	assert.Len(t, f.list(t, r, reader, "").Items, 3)
}

// noSessionList is a store that cannot list the transactions of every charge station,
// like the Firestore store.
type noSessionList struct {
	store.Engine
}

func (noSessionList) QueryTransactions(context.Context, store.TransactionQuery) ([]*store.TransactionRecord, string, error) {
	return nil, "", store.ErrNotImplemented
}

// A manager whose storage engine cannot list the sessions of every charge station says
// so.
func TestSessionsWithoutAList(t *testing.T) {
	m := newMultiTenant(t)
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, err := api.NewServer(noSessionList{m.engine}, m.clock, nil, domainEvents, api.WithScoper(m.scoper))
	require.NoError(t, err)
	r := routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})

	rr := inSpec(t, r, as(callerOf(orgA, tenancy.OrgScopeSelf), http.MethodGet, "/sessions", ""))
	require.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Not Implemented","error":"the storage engine of the manager does not list the sessions of every charge station"}`, rr.Body.String())
}

// In single mode the sessions of the charge stations of no org are those of the one org.
func TestSessionsOfASingleTenant(t *testing.T) {
	ctx := context.Background()
	f := newSessionFixture(t)
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, "cs001", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth}))
	f.sessionOf(t, "cs001", "tx-legacy", "TAG1", 0, 30, 1_000, "")
	r := newSingleTenantRouter(t, f.engine, f.clock, nil)

	rr := inSpec(t, r, as(nil, http.MethodGet, "/sessions", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	page := decode[api.SessionPage](t, rr)
	require.Equal(t, []string{"cs001/tx-legacy"}, sessionKeys(page), "the sessions of the tenants are not those of the one org")
	assert.Equal(t, testOrgId, page.Items[0].OrgId, "what belongs to no org belongs to the default org")
}
