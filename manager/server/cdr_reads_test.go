// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/server"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The sessions and the CDRs through the handler of the API listener, with the tokens of
// the platform, the prefix of the API and their filters in the query string: the lists,
// the export and the sums need the permission cpms.session.read and have what belongs
// to the orgs of the caller.
func TestSessionsAndCdrsThroughTheApiHandler(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	for orgId, orgKey := range map[string]string{orgA: "aaaa", orgB: "bbbb"} {
		require.NoError(t, engine.PutTenant(ctx, &store.Tenant{OrgId: orgId, Path: store.OrgPathLabel(orgId), Slug: "tenant-" + orgKey, OrgKey: orgKey}))
		require.NoError(t, engine.SetChargeStationAuth(ctx, orgKey+".CP001", &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgId}))
	}
	// a session of A in October with its CDR (3.30 without and 3.99 with VAT), and one of B
	start := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	stop := start.Add(time.Hour)
	connector := 1
	for _, stationKey := range []string{stationOfA, "bbbb.CP001"} {
		require.NoError(t, engine.CreateTransaction(ctx, stationKey, "tx-1", "04A1B2C3", "ISO14443", nil, 0, false))
		require.NoError(t, engine.UpdateTransactionDetails(ctx, stationKey, "tx-1", &store.TransactionDetails{StartedAt: &start, ConnectorId: &connector}))
		require.NoError(t, engine.EndTransaction(ctx, stationKey, "tx-1", "04A1B2C3", "ISO14443", nil, 1))
		require.NoError(t, engine.UpdateTransactionDetails(ctx, stationKey, "tx-1", &store.TransactionDetails{StoppedAt: &stop}))
	}
	cdrOf := func(orgId, stationKey string) *store.Cdr {
		cdr := &store.Cdr{
			OrgId: orgId, StationKey: stationKey, TransactionId: "tx-1", FinancialType: store.CdrFinancialTypeDebit,
			StartDateTime: start, EndDateTime: stop, AuthMethod: store.CdrAuthMethodAuthRequest,
			Token: store.CdrToken{Uid: "04A1B2C3", Type: "RFID", ContractId: "ESABCC00000001X", CountryCode: "ES", PartyId: "ABC"}, Currency: "EUR",
			ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
			TotalEnergyWh: 11000, TotalTimeS: 3600, TotalChargingS: 3600,
			TotalCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900}, TotalEnergyCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
		}
		require.NoError(t, engine.CreateCdr(ctx, cdr))
		return cdr
	}
	ofA, ofB := cdrOf(orgA, stationOfA), cdrOf(orgB, "bbbb.CP001")

	platform, verifier := newPlatformVerifier(t)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine, DefaultOrgId: store.LegacyOrgId}
	handler := server.NewApiHandler(server.ApiDeps{Engine: engine, Verifier: verifier, Scoper: scoperOf(resolver), Events: eventsOf(engine, resolver)})
	reader := tokenOf(platform, orgA, tenancy.PermSessionRead)
	const october = "from=2026-10-01T00:00:00Z&to=2026-11-01T00:00:00Z"
	targets := []string{
		"/api/v0/sessions", "/api/v0/sessions?status=completed&tokenUid=04A1B2C3&limit=10",
		"/api/v0/cdrs", "/api/v0/cdrs?emsp=ES*ABC&financialType=DEBIT&" + october,
		"/api/v0/cdrs/" + ofA.Id,
		"/api/v0/cdrs/export?" + october, "/api/v0/cdrs/export?" + october + "&emsp=es*abc&periodField=start",
		"/api/v0/cdrs/summary", "/api/v0/cdrs/summary?format=csv&" + october,
	}

	// every permission but the one of the operations
	var others []string
	for _, perm := range tenancy.AllPermissions {
		if perm != tenancy.PermSessionRead {
			others = append(others, perm)
		}
	}
	for _, target := range targets {
		rr := get(handler, target, tokenOf(platform, orgA, others...))
		require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", target, rr.Body.String())
		assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.session.read"}`, rr.Body.String(), target)
		rr = get(handler, target, "")
		require.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", target, rr.Body.String())
		// with the permission alone, also with a query string
		rr = get(handler, target, reader)
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", target, rr.Body.String())
		assert.NotContains(t, rr.Body.String(), ofB.Id, target)
		assert.NotContains(t, rr.Body.String(), ofB.OcpiId, target)
		assert.NotContains(t, rr.Body.String(), "bbbb.CP001", target)
	}

	// what the answers have
	rr := get(handler, "/api/v0/sessions?status=completed&tokenUid=04A1B2C3&limit=10", reader)
	assert.JSONEq(t, `{"items":[{"chargeStationId":"aaaa.CP001","orgId":"`+orgA+`","transactionId":"tx-1","idTag":"04A1B2C3","status":"completed",
		"startTime":"2026-10-01T10:00:00Z","stopTime":"2026-10-01T11:00:00Z","meterStart":0,"connectorId":1,"cdrId":"`+ofA.Id+`"}],"nextCursor":null}`, rr.Body.String())
	rr = get(handler, "/api/v0/sessions?status=active", reader)
	assert.JSONEq(t, `{"items":[],"nextCursor":null}`, rr.Body.String())

	rr = get(handler, "/api/v0/cdrs?emsp=ES*ABC&financialType=DEBIT&"+october, reader)
	var page struct {
		Items []struct {
			Id string `json:"id"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	assert.Equal(t, ofA.Id, page.Items[0].Id)
	for _, query := range []string{"?emsp=NL*TNM", "?emsp=none", "?from=2026-11-01T00:00:00Z", "?chargeStationId=bbbb.CP001", "?financialType=CREDIT"} {
		rr = get(handler, "/api/v0/cdrs"+query, reader)
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", query, rr.Body.String())
		assert.JSONEq(t, `{"items":[],"nextCursor":null}`, rr.Body.String(), query)
	}

	rr = get(handler, "/api/v0/cdrs/export?"+october+"&emsp=es*abc&periodField=start", reader)
	assert.Equal(t, "text/csv; charset=utf-8", rr.Header().Get("Content-Type"))
	assert.Equal(t, `attachment; filename="2026-10-01_2026-11-01_esabc_ALL.csv"`, rr.Header().Get("Content-Disposition"))
	lines := strings.Split(strings.TrimSuffix(rr.Body.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.True(t, strings.HasPrefix(lines[0], "CDR_ID;Start_datetime;End_datetime;Duration;Volume;"))
	assert.Len(t, strings.Split(lines[0], ";"), 44)
	fields := strings.Split(lines[1], ";")
	require.Len(t, fields, 44)
	assert.Equal(t, []string{ofA.OcpiId, "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "1.0000", "11.000"}, fields[:5])
	assert.Equal(t, []string{"ESABC", "", "3.30"}, fields[17:20])
	assert.Equal(t, "tenant-aaaa", fields[24])
	assert.Equal(t, []string{"tx-1", "APPROVED", ""}, fields[41:])

	rr = get(handler, "/api/v0/cdrs/summary?format=csv&"+october, reader)
	assert.Equal(t, "emsp;countryCode;partyId;currency;cdrCount;totalExclVat;totalInclVat;totalEnergyKwh\nES*ABC;ES;ABC;EUR;1;3.30;3.99;11.000\n", rr.Body.String())
	rr = get(handler, "/api/v0/cdrs/summary", reader)
	assert.JSONEq(t, `{"rows":[{"emsp":"ES*ABC","countryCode":"ES","partyId":"ABC","currency":"EUR","cdrCount":1,"totalExclVat":3.3,"totalInclVat":3.99,"totalEnergyKwh":11}]}`,
		rr.Body.String())

	// a CDR of another org: like a CDR that does not exist
	other := get(handler, "/api/v0/cdrs/"+ofB.Id, reader)
	unknown := get(handler, "/api/v0/cdrs/0193b2c6-ffff-7000-8000-000000000000", reader)
	require.Equal(t, http.StatusNotFound, other.Code, other.Body.String())
	assert.Equal(t, unknown.Body.String(), other.Body.String())

	// requests that the operations refuse, with their query strings
	for _, target := range []string{
		"/api/v0/cdrs/export", "/api/v0/cdrs/export?from=2026-10-01T00:00:00Z", "/api/v0/cdrs/export?from=2026-11-01T00:00:00Z&to=2026-10-01T00:00:00Z",
		"/api/v0/cdrs/export?from=2025-01-01T00:00:00Z&to=2026-10-01T00:00:00Z", "/api/v0/cdrs?emsp=ES", "/api/v0/cdrs?limit=0",
		"/api/v0/cdrs/summary?format=xml", "/api/v0/sessions?status=all", "/api/v0/sessions?cursor=nope",
	} {
		rr := get(handler, target, reader)
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", target, rr.Body.String())
	}
}
