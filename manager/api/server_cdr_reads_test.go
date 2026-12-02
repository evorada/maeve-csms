// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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

// cdrReads is the CDRs of the tests of the lists, the export and the sums. The tenant A
// has, by the start of their sessions:
//
//	es      10:00  stationOfA, token of ES*ABC, 10 kWh: 3.00
//	nl      11:00  stationOfA, token of NL*TNM,  5 kWh: 1.50, corrected later to 1.00:
//	nlCredit       its credit CDR, -1.50
//	nlAgain        its new debit CDR, 1.00
//	plain   12:00  stationOfA, a token that is not stored, 2 kWh: 0.60
//	free    13:00  stationOfA, token of ES*ABC, no tariff: no price
//	second  14:00  the second charge station, which has no place, token of ES*ABC, 4 kWh: 1.20
//
// and the tenant B one CDR (ofB). The tariff of A charges 0.30 per kWh, without VAT. The
// CDRs of the sessions are stored at the time of the test clock, those of the correction
// a day later.
type cdrReads struct {
	*multiTenant
	r                                                   http.Handler
	assets                                              *assetFixture
	tariff                                              string
	es, nl, nlCredit, nlAgain, plain, free, second, ofB *store.Cdr
	// stored is when the CDRs of the sessions were stored, corrected when those of the
	// correction were
	stored, corrected time.Time
}

// issuedToken is a token of the org that the party issued.
func issuedToken(orgId, uid, countryCode, partyId, contractId string) *store.Token {
	token := storedToken(orgId, uid, "issued")
	token.CountryCode, token.PartyId, token.ContractId = countryCode, partyId, contractId
	return token
}

func newCdrReads(t *testing.T) *cdrReads {
	t.Helper()
	ctx := context.Background()
	m := newMultiTenant(t)
	require.NoError(t, m.engine.SetChargeStationAuth(ctx, secondStationOfA, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
	require.NoError(t, m.engine.SetChargeStationRuntimeDetails(ctx, stationOfA, &store.ChargeStationRuntimeDetails{OcppVersion: "1.6", MeterSerialNumber: ptr("MTR-77")}))
	require.NoError(t, m.engine.SetToken(ctx, issuedToken(orgA, "TAG-ES", "ES", "ABC", "ESABCC00000001X")))
	require.NoError(t, m.engine.SetToken(ctx, issuedToken(orgA, "TAG-NL", "NL", "TNM", "NLTNMC00122045K")))
	require.NoError(t, m.engine.SetToken(ctx, issuedToken(orgB, "TAG-ES", "ES", "ABC", "ESABCC00000001X")))
	f := &cdrReads{multiTenant: m, assets: m.assetsOf(t, orgA, stationOfA), tariff: m.createTariff(t, orgA, "")}
	require.NoError(t, m.engine.MoveChargeStationToLocation(ctx, stationOfA, f.assets.location.Id))

	charged := func(stationKey, transactionId, tokenUid string, startMinute, minutes int, wh float64, tariffId string) *store.Cdr {
		m.sessionOf(t, stationKey, transactionId, tokenUid, startMinute, minutes, wh, tariffId)
		return m.cdrFor(t, stationKey, transactionId)
	}
	f.es = charged(stationOfA, "tx-es", "TAG-ES", 0, 60, 10_000, f.tariff)
	f.nl = charged(stationOfA, "tx-nl", "TAG-NL", 60, 30, 5_000, f.tariff)
	f.plain = charged(stationOfA, "tx-plain", "DEADBEEF", 120, 30, 2_000, f.tariff)
	f.free = charged(stationOfA, "tx-free", "TAG-ES", 180, 30, 1_000, "")
	f.second = charged(secondStationOfA, "tx-es", "TAG-ES", 240, 30, 4_000, f.tariff)
	f.ofB = charged(stationOfB, "tx-b", "TAG-ES", 60, 30, 5_000, m.createTariff(t, orgB, ""))
	require.Equal(t, []money.Amount{3_0000, 1_5000, 6000, 0, 1_2000},
		[]money.Amount{f.es.TotalCost.ExclVat, f.nl.TotalCost.ExclVat, f.plain.TotalCost.ExclVat, f.free.TotalCost.ExclVat, f.second.TotalCost.ExclVat})

	// a day later the session of the second token is corrected
	f.stored = m.clock.Now().UTC()
	f.corrected = f.stored.Add(24 * time.Hour)
	m.clock.SetTime(f.corrected)
	withCdrs, _ := m.withCdrs(t)
	f.r = withCdrs
	rr := correct(withCdrs, callerOf(orgA, tenancy.OrgScopeSelf), f.nl.Id, "", `{"mode":"manual","reason":"agreed with the driver","components":{"energy":{"exclVat":1}}}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	chain := m.cdrsOfTransaction(t, stationOfA, "tx-nl")
	require.Len(t, chain, 3)
	f.nlCredit, f.nlAgain = chain[1], chain[2]
	return f
}

func cdrIdsOf(page api.CdrPage) []string {
	ids := make([]string, len(page.Items))
	for i, cdr := range page.Items {
		ids[i] = *cdr.Id
	}
	return ids
}

func ids(cdrs ...*store.Cdr) []string {
	out := make([]string, len(cdrs))
	for i, cdr := range cdrs {
		out[i] = cdr.Id
	}
	return out
}

func (f *cdrReads) list(t *testing.T, caller *tenancy.Principal, query string) api.CdrPage {
	t.Helper()
	rr := inSpec(t, f.r, as(caller, http.MethodGet, "/cdrs"+query, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	return decode[api.CdrPage](t, rr)
}

// at is a moment of the sessions of the tests, as the value of a query parameter.
func at(minute int) string {
	return url.QueryEscape(cdrSessionStart.Add(time.Duration(minute) * time.Minute).Format(time.RFC3339))
}

func queryTime(moment time.Time) string {
	return url.QueryEscape(moment.UTC().Format(time.RFC3339Nano))
}

// The CDRs of every charge station of an org, by the start of their session, and the
// filters of the list.
func TestListCdrs(t *testing.T) {
	f := newCdrReads(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	page := f.list(t, callerOfA, "")
	// the CDRs that cost nothing are left out; those of a session are by their id
	assert.Equal(t, ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain, f.second), cdrIdsOf(page))
	assert.Nil(t, page.NextCursor)

	t.Run("a CDR of the list has what a CDR holds", func(t *testing.T) {
		first := page.Items[0]
		assert.Equal(t, orgA, first.OrgId)
		assert.Equal(t, stationOfA, first.ChargeStationId)
		assert.Equal(t, "tx-es", first.TransactionId)
		assert.Equal(t, apiPrice(3_0000, 3_0000), first.TotalCost)
		assert.Equal(t, api.CdrToken{Uid: "TAG-ES", Type: "RFID", ContractId: "ESABCC00000001X", CountryCode: "ES", PartyId: "ABC"}, first.Token)
		assert.Equal(t, ptr(partyOfA), first.PartyRef)
		assert.Equal(t, &f.assets.location.Id, first.LocationId)
		require.NotNil(t, first.Location)
		assert.Equal(t, "Europe/Madrid", first.Location.TimeZone)
		// the tariff version that the session was rated with, as it was
		require.NotNil(t, first.Tariff)
		assert.Equal(t, &f.tariff, first.Tariff.TariffId)
		assert.Equal(t, ptr(1), first.Tariff.Version)
		require.Len(t, first.Tariff.Elements, 1)
		assert.Equal(t, ptr(money.Amount(3000)), first.Tariff.Elements[0].PriceComponents[0].Price)
		// the price as a flat list
		require.NotNil(t, first.PriceInfo)
		assert.JSONEq(t, `{
			"startPrice": 0, "energyPrice": 3, "chargingTimePrice": 0, "parkingTimePrice": 0, "totalPrice": 3,
			"totalChargingTimeInMinutes": 60, "totalChargingTimeSteps": 0, "totalParkingTimeInMinutes": 0, "totalParkingTimeSteps": 0
		}`, string(*first.PriceInfo))
		assert.Nil(t, first.Chain, "the CDRs of its transaction come with a read of the CDR")
		// a session without a tariff has none, and no price
		withFree := f.list(t, callerOfA, "?includeFree=true&transactionId=tx-free")
		require.Len(t, withFree.Items, 1)
		assert.Nil(t, withFree.Items[0].Tariff)
		assert.True(t, withFree.Items[0].Unpriced)
	})

	t.Run("filters", func(t *testing.T) {
		location := f.assets.location.Id
		for query, want := range map[string][]string{
			"?includeFree=true":                               ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain, f.free, f.second),
			"?includeFree=false":                              ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain, f.second),
			"?emsp=ES*ABC":                                    ids(f.es, f.second),
			"?emsp=es*abc&includeFree=true":                   ids(f.es, f.free, f.second),
			"?emsp=NL*TNM":                                    ids(f.nl, f.nlCredit, f.nlAgain),
			"?emsp=NL*ABC":                                    {},
			"?emsp=none":                                      ids(f.plain),
			"?partyRef=cpo-a":                                 ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain),
			"?partyRef=cpo-b":                                 {},
			"?locationId=" + location:                         ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain),
			"?locationId=" + unknownAssetId:                   {},
			"?chargeStationId=aaaa.CP002":                     ids(f.second),
			"?chargeStationId=bbbb.CP001":                     {},
			"?transactionId=tx-nl":                            ids(f.nl, f.nlCredit, f.nlAgain),
			"?transactionId=tx-es":                            ids(f.es, f.second),
			"?transactionId=tx-es&chargeStationId=aaaa.CP001": ids(f.es),
			"?financialType=CREDIT":                           ids(f.nlCredit),
			"?financialType=DEBIT&emsp=NL*TNM":                ids(f.nl, f.nlAgain),
			"?contractIdPrefix=NLTNM":                         ids(f.nl, f.nlCredit, f.nlAgain),
			"?contractIdPrefix=esabc":                         ids(f.es, f.second),
			"?contractIdPrefix=TNM":                           {},
			"?from=" + at(120):                                ids(f.plain, f.second),
			"?to=" + at(60):                                   ids(f.es),
			"?from=" + at(60) + "&to=" + at(120):              ids(f.nl, f.nlCredit, f.nlAgain),
			"?from=" + at(60) + "&to=" + at(60):               {},
			"?periodField=start&from=" + at(120):              ids(f.plain, f.second),
			// the CDRs of the correction were stored a day after the others
			"?periodField=created&from=" + queryTime(f.corrected): ids(f.nlCredit, f.nlAgain),
			"?periodField=created&to=" + queryTime(f.corrected):   ids(f.es, f.nl, f.plain, f.second),
			"?periodField=created&from=" + at(0):                  ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain, f.second),
			"?periodField=created&to=" + at(1000):                 {},
			"?from=" + queryTime(f.corrected):                     {},
			"?emsp=NL*TNM&financialType=DEBIT&from=" + at(60) + "&to=" + at(61) + "&partyRef=cpo-a&locationId=" + location + "&contractIdPrefix=nl": ids(f.nl, f.nlAgain),
		} {
			assert.Equal(t, want, cdrIdsOf(f.list(t, callerOfA, query)), "query %q", query)
		}
	})

	t.Run("pages", func(t *testing.T) {
		var listed []string
		query := "?limit=4"
		for pages := 1; ; pages++ {
			page := f.list(t, callerOfA, query)
			listed = append(listed, cdrIdsOf(page)...)
			if page.NextCursor == nil {
				assert.Equal(t, 2, pages)
				break
			}
			assert.Len(t, page.Items, 4)
			query = "?limit=4&cursor=" + url.QueryEscape(*page.NextCursor)
		}
		assert.Equal(t, ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain, f.second), listed)
		// a filter holds on the next page too
		first := f.list(t, callerOfA, "?limit=2&emsp=NL*TNM")
		require.NotNil(t, first.NextCursor)
		assert.Equal(t, ids(f.nlAgain), cdrIdsOf(f.list(t, callerOfA, "?limit=2&emsp=NL*TNM&cursor="+url.QueryEscape(*first.NextCursor))))
	})

	t.Run("parameters that cannot be", func(t *testing.T) {
		for _, query := range []string{"?limit=0", "?limit=201", "?cursor=not-a-cursor", "?emsp=ES", "?emsp=ES*ABCD", "?emsp=ESABC", "?emsp=all",
			"?periodField=end", "?financialType=REFUND", "?locationId=plaza", "?from=yesterday", "?includeFree=perhaps"} {
			rr := serve(f.r, as(callerOfA, http.MethodGet, "/cdrs"+query, ""))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
		}
	})
}

// A CDR is read with every CDR of its transaction.
func TestGetCdr(t *testing.T) {
	f := newCdrReads(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	get := func(t *testing.T, caller *tenancy.Principal, cdrId string) api.Cdr {
		t.Helper()
		rr := inSpec(t, f.r, as(caller, http.MethodGet, "/cdrs/"+cdrId, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decode[api.Cdr](t, rr)
	}
	created := f.stored.Format(time.RFC3339)
	corrected := f.corrected.Format(time.RFC3339)
	correction := `{"mode":"manual","reason":"agreed with the driver","actor":"user:test","originalCdrId":"` + f.nl.Id + `","at":"` + corrected + `"}`
	chain := `[
		{"id":"` + f.nl.Id + `","ocpiId":"` + f.nl.OcpiId + `","revision":0,"financialType":"DEBIT","currency":"EUR",
		 "totalCost":{"exclVat":1.5,"inclVat":1.5},"createdAt":"` + created + `"},
		{"id":"` + f.nlCredit.Id + `","ocpiId":"` + f.nlCredit.OcpiId + `","revision":0,"financialType":"CREDIT","creditReferenceId":"` + f.nl.Id + `",
		 "currency":"EUR","totalCost":{"exclVat":-1.5,"inclVat":-1.5},"correction":` + correction + `,"createdAt":"` + corrected + `"},
		{"id":"` + f.nlAgain.Id + `","ocpiId":"` + f.nlAgain.OcpiId + `","revision":1,"financialType":"DEBIT","currency":"EUR",
		 "totalCost":{"exclVat":1,"inclVat":1},"correction":` + correction + `,"createdAt":"` + corrected + `"}
	]`

	// each CDR of a corrected session shows the same chain
	for name, cdr := range map[string]*store.Cdr{"the CDR that was corrected": f.nl, "its credit CDR": f.nlCredit, "the new debit CDR": f.nlAgain} {
		rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/"+cdr.Id, ""))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", name, rr.Body.String())
		var document map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &document))
		assert.JSONEq(t, chain, string(document["chain"]), name)
		assert.JSONEq(t, `"`+cdr.Id+`"`, string(document["id"]), name)
		for _, key := range jsonKeys(t, rr.Body.Bytes()) {
			assert.NotContains(t, key, "_", "the fields of the answer have the names of the API")
		}
	}
	read := get(t, callerOfA, f.nlAgain.Id)
	assert.Equal(t, apiPrice(1_0000, 1_0000), read.TotalCost)
	assert.Equal(t, 1, read.Revision)
	require.NotNil(t, read.Correction)
	assert.Equal(t, api.CdrCorrectionModeManual, read.Correction.Mode)
	require.NotNil(t, read.Tariff)
	assert.Equal(t, &f.tariff, read.Tariff.TariffId)
	require.NotNil(t, read.PriceInfo)
	assert.JSONEq(t, `{
		"startPrice": 0, "energyPrice": 1, "chargingTimePrice": 0, "parkingTimePrice": 0, "totalPrice": 1,
		"totalChargingTimeInMinutes": 30, "totalChargingTimeSteps": 0, "totalParkingTimeInMinutes": 0, "totalParkingTimeSteps": 0
	}`, string(*read.PriceInfo))

	// a CDR that was not corrected is the only CDR of its transaction, also when another
	// charge station has a transaction with the same id
	single := get(t, callerOfA, f.es.Id)
	require.NotNil(t, single.Chain)
	require.Len(t, *single.Chain, 1)
	assert.Equal(t, f.es.Id, (*single.Chain)[0].Id)
	assert.Nil(t, (*single.Chain)[0].Correction)
	assert.Len(t, *get(t, callerOfA, f.second.Id).Chain, 1)
	// a CDR that costs nothing is read like any other
	assert.True(t, get(t, callerOfA, f.free.Id).Unpriced)

	t.Run("a session that was rated with the price of the manager for sessions without a tariff", func(t *testing.T) {
		// that price is the tariff of the CDR, and no version of a tariff
		start := cdrSessionStart.Add(48 * time.Hour)
		fallback := &store.Cdr{
			OrgId: orgA, StationKey: stationOfA, TransactionId: "tx-fallback", FinancialType: store.CdrFinancialTypeDebit,
			StartDateTime: start, EndDateTime: start.Add(time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
			Token: store.CdrToken{Uid: "TAG1", Type: "RFID"}, Currency: "EUR", TariffSource: ptr("fallback"),
			Tariff: &store.TariffVersion{Currency: "EUR", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
				{Type: store.PriceComponentEnergy, Price: 5500, StepSize: 1},
			}}}},
			ChargingPeriods: json.RawMessage(`[]`), PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`),
			TotalEnergyWh: 1000, TotalTimeS: 3600, TotalCost: money.Price{ExclVat: 5500, InclVat: 5500},
		}
		require.NoError(t, f.engine.CreateCdr(context.Background(), fallback))
		rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/"+fallback.Id, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var document map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &document))
		assert.JSONEq(t, `{"currency":"EUR","elements":[{"priceComponents":[{"type":"ENERGY","price":0.55,"stepSize":1}]}]}`, string(document["tariff"]))
		assert.NotContains(t, document, "tariffId")
	})

	t.Run("only the CDRs of the org of the CDR are in its chain", func(t *testing.T) {
		// a CDR of another org for the same transaction of the charge station, which the
		// manager does not make
		foreign := &store.Cdr{
			OrgId: orgB, StationKey: stationOfA, TransactionId: "tx-es", Revision: 7, FinancialType: store.CdrFinancialTypeDebit,
			StartDateTime: cdrSessionStart, EndDateTime: cdrSessionStart.Add(time.Hour), AuthMethod: store.CdrAuthMethodAuthRequest,
			Token: store.CdrToken{Uid: "TAG1", Type: "RFID"}, Currency: "EUR", ChargingPeriods: json.RawMessage(`[]`),
			PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`), TotalCost: money.Price{ExclVat: 9_0000, InclVat: 9_0000},
		}
		require.NoError(t, f.engine.CreateCdr(context.Background(), foreign))
		chainOf := get(t, callerOfA, f.es.Id).Chain
		require.NotNil(t, chainOf)
		require.Len(t, *chainOf, 1)
		assert.Equal(t, f.es.Id, (*chainOf)[0].Id)
		// and the other org reads its own
		chainOf = get(t, callerOf(orgB, tenancy.OrgScopeSelf), foreign.Id).Chain
		require.Len(t, *chainOf, 1)
		assert.Equal(t, foreign.Id, (*chainOf)[0].Id)
	})

	t.Run("a CDR of another org is answered like one that does not exist", func(t *testing.T) {
		for callerName, caller := range map[string]*tenancy.Principal{
			"a caller of another tenant":           callerOf(orgB, tenancy.OrgScopeSelf),
			"a caller of a tenant on its own":      callerOf(orgC, tenancy.OrgScopeSubtree),
			"a caller of the partner without tree": callerOf(orgPartner, tenancy.OrgScopeSelf),
		} {
			unknown := inSpec(t, f.r, as(caller, http.MethodGet, "/cdrs/"+unknownCdrId, ""))
			require.Equal(t, http.StatusNotFound, unknown.Code, unknown.Body.String())
			assert.JSONEq(t, notFoundBody, unknown.Body.String())
			other := inSpec(t, f.r, as(caller, http.MethodGet, "/cdrs/"+f.nl.Id, ""))
			require.Equal(t, http.StatusNotFound, other.Code, "%s: %s", callerName, other.Body.String())
			assert.Equal(t, unknown.Body.String(), other.Body.String(), callerName)
			assert.Equal(t, unknown.Header(), other.Header(), callerName)
		}
		// the partner above the tenants reads the CDRs of both
		partner := callerOf(orgPartner, tenancy.OrgScopeSubtree)
		assert.Equal(t, orgA, get(t, partner, f.nl.Id).OrgId)
		assert.Equal(t, orgB, get(t, partner, f.ofB.Id).OrgId)
		rr := serve(f.r, as(callerOfA, http.MethodGet, "/cdrs/not-a-uuid", ""))
		require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	})
}

// serveUntilAbort serves a request whose handler gives its connection up (it panics with
// http.ErrAbortHandler, which the HTTP server answers by closing the connection), and
// returns what was written until then.
func serveUntilAbort(t *testing.T, handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() { handler.ServeHTTP(rr, req) })
	return rr
}

// exported reads a CSV answer: the lines by the names of their columns.
func exported(t *testing.T, body []byte) (header []string, rows []map[string]string) {
	t.Helper()
	reader := csv.NewReader(bytes.NewReader(body))
	reader.Comma = ';'
	lines, err := reader.ReadAll()
	require.NoError(t, err, string(body))
	require.NotEmpty(t, lines)
	for _, line := range lines[1:] {
		row := map[string]string{}
		for i, column := range lines[0] {
			row[column] = line[i]
		}
		rows = append(rows, row)
	}
	return lines[0], rows
}

func column(rows []map[string]string, name string) []string {
	values := make([]string, len(rows))
	for i, row := range rows {
		values[i] = row[name]
	}
	return values
}

// The CDRs of a period as the CDR export (CSV, 44 columns).
func TestExportCdrs(t *testing.T) {
	f := newCdrReads(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	period := "from=" + at(0) + "&to=" + at(24*60)
	export := func(t *testing.T, caller *tenancy.Principal, query string) ([]string, []map[string]string) {
		t.Helper()
		rr := inSpec(t, f.r, as(caller, http.MethodGet, "/cdrs/export?"+query, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "text/csv; charset=utf-8", rr.Header().Get("Content-Type"))
		return exported(t, rr.Body.Bytes())
	}

	rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/export?"+period, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, "text/csv; charset=utf-8", rr.Header().Get("Content-Type"))
	assert.Equal(t, `attachment; filename="2025-12-30T100000Z_2025-12-31T100000Z_ALL_ALL.csv"`, rr.Header().Get("Content-Disposition"))
	header, rows := exported(t, rr.Body.Bytes())
	// the 44 columns, in their order, separated by ;
	assert.Equal(t, []string{
		"CDR_ID", "Start_datetime", "End_datetime", "Duration", "Volume", "Charge_Point_Address", "Charge_Point_ZIP", "Charge_Point_City",
		"Charge_Point_Country", "Charge_Point_Type", "Product_Type", "Tariff_Type", "Authentication_ID", "Contract_ID", "Meter_ID", "OBIS_Code",
		"Charge_Point_ID", "Service_Provider_ID", "Infra_Provider_ID", "Calculated_Cost", "Timezone", "LocalStart_datetime", "LocalEnd_datetime",
		"Location_ID", "OU_Code", "Tariff_Name", "Start_Tariff", "Tariff_kWh", "Token_OU_Code", "Token_OU_Name", "OU_Name", "Owner", "Operator",
		"Sub_Operator", "MeterStart", "MeterStop", "ExternalReference", "Charging_Time_Cost", "Parking_Time_Cost", "ConnectorId", "EnergyCosts",
		"TransactionId", "ApprovalStatus", "FirstSuccessfulSync",
	}, header)
	assert.True(t, strings.HasPrefix(rr.Body.String(), "CDR_ID;Start_datetime;End_datetime;"))

	// by the start of the session, without the CDRs that cost nothing
	assert.Equal(t, []string{f.es.OcpiId, f.nl.OcpiId, f.nlCredit.OcpiId, f.nlAgain.OcpiId, f.plain.OcpiId, f.second.OcpiId}, column(rows, "CDR_ID"))
	assert.Equal(t, []string{"3.00", "1.50", "-1.50", "1.00", "0.60", "1.20"}, column(rows, "Calculated_Cost"))
	assert.Equal(t, []string{"3.00", "1.50", "-1.50", "1.00", "0.60", "1.20"}, column(rows, "EnergyCosts"))
	assert.Equal(t, []string{"10.000", "5.000", "-5.000", "5.000", "2.000", "4.000"}, column(rows, "Volume"))
	assert.Equal(t, []string{"APPROVED", "APPROVED", "CREDIT", "APPROVED", "APPROVED", "APPROVED"}, column(rows, "ApprovalStatus"))
	assert.Equal(t, map[string]string{
		"CDR_ID": f.es.OcpiId, "Start_datetime": "2025-12-30T10:00:00Z", "End_datetime": "2025-12-30T11:00:00Z", "Duration": "1.0000", "Volume": "10.000",
		"Charge_Point_Address": "Calle Mayor 1", "Charge_Point_ZIP": "", "Charge_Point_City": "Madrid", "Charge_Point_Country": "ESP",
		"Charge_Point_Type": "", "Product_Type": "", "Tariff_Type": "", "Authentication_ID": "TAG-ES", "Contract_ID": "ESABCC00000001X",
		"Meter_ID": "MTR-77", "OBIS_Code": "", "Charge_Point_ID": "CP001", "Service_Provider_ID": "ESABC", "Infra_Provider_ID": "BEAAA",
		"Calculated_Cost": "3.00", "Timezone": "Europe/Madrid",
		// the time of the location, with its offset: winter time
		"LocalStart_datetime": "2025-12-30T11:00:00+01:00", "LocalEnd_datetime": "2025-12-30T12:00:00+01:00",
		"Location_ID": "LOC-aaaa.CP001", "OU_Code": "tenant-a", "Tariff_Name": "Standard", "Start_Tariff": "0.00", "Tariff_kWh": "0.3000",
		"Token_OU_Code": "ABC", "Token_OU_Name": "", "OU_Name": "tenant-a", "Owner": "", "Operator": "", "Sub_Operator": "",
		"MeterStart": "100000", "MeterStop": "110000", "ExternalReference": "", "Charging_Time_Cost": "0.00", "Parking_Time_Cost": "0.00",
		"ConnectorId": "CP001-" + f.assets.evse.Connectors[0].OcpiId, "EnergyCosts": "3.00", "TransactionId": "tx-es", "ApprovalStatus": "APPROVED",
		"FirstSuccessfulSync": "",
	}, rows[0])
	// a session at a charge station without a place, with a token without an issuer
	assert.Equal(t, []string{"CP002", "", "", "2025-12-30T14:00:00+00:00"},
		[]string{rows[5]["Charge_Point_ID"], rows[5]["Timezone"], rows[5]["Location_ID"], rows[5]["LocalStart_datetime"]})
	assert.Equal(t, []string{"DEADBEEF", "", ""}, []string{rows[4]["Authentication_ID"], rows[4]["Service_Provider_ID"], rows[4]["Token_OU_Code"]})

	t.Run("filters", func(t *testing.T) {
		for query, want := range map[string][]string{
			period + "&includeFree=true":                           {f.es.OcpiId, f.nl.OcpiId, f.nlCredit.OcpiId, f.nlAgain.OcpiId, f.plain.OcpiId, f.free.OcpiId, f.second.OcpiId},
			period + "&emsp=NL*TNM":                                {f.nl.OcpiId, f.nlCredit.OcpiId, f.nlAgain.OcpiId},
			period + "&emsp=none":                                  {f.plain.OcpiId},
			period + "&partyRef=cpo-a&financialType=DEBIT":         {f.es.OcpiId, f.nl.OcpiId, f.nlAgain.OcpiId, f.plain.OcpiId},
			period + "&chargeStationId=aaaa.CP002":                 {f.second.OcpiId},
			period + "&contractIdPrefix=nltnm&transactionId=tx-nl": {f.nl.OcpiId, f.nlCredit.OcpiId, f.nlAgain.OcpiId},
			"from=" + at(60) + "&to=" + at(121):                    {f.nl.OcpiId, f.nlCredit.OcpiId, f.nlAgain.OcpiId, f.plain.OcpiId},
			"from=" + at(500) + "&to=" + at(600):                   {},
			// by the time at which the CDRs were stored: the correction is in the period in which it was made
			"periodField=created&from=" + queryTime(f.corrected) + "&to=" + queryTime(f.corrected.Add(time.Hour)):  {f.nlCredit.OcpiId, f.nlAgain.OcpiId},
			"periodField=created&from=" + queryTime(f.corrected.Add(-time.Hour)) + "&to=" + queryTime(f.corrected): {},
		} {
			header, rows := export(t, callerOfA, query)
			assert.Len(t, header, 44, query)
			assert.Equal(t, want, column(rows, "CDR_ID"), "query %q", query)
		}
		_, free := export(t, callerOfA, period+"&includeFree=true&transactionId=tx-free")
		require.Len(t, free, 1)
		assert.Equal(t, []string{"0.00", "1.000", "", ""}, []string{free[0]["Calculated_Cost"], free[0]["Volume"], free[0]["Tariff_Name"], free[0]["Tariff_kWh"]})
	})

	t.Run("the name of the file", func(t *testing.T) {
		for query, want := range map[string]string{
			"from=2025-12-01T00:00:00Z&to=2026-01-01T00:00:00Z":                                   "2025-12-01_2026-01-01_ALL_ALL.csv",
			"from=2025-12-01T00:00:00Z&to=2026-01-01T00:00:00Z&emsp=nl*tnm":                       "2025-12-01_2026-01-01_nltnm_ALL.csv",
			"from=2025-12-01T00:00:00Z&to=2026-01-01T00:00:00Z&emsp=none&partyRef=cpo-a":          "2025-12-01_2026-01-01_none_cpo-a.csv",
			"from=2025-12-01T01:00:00%2B01:00&to=2026-01-01T00:30:00Z&partyRef=a%2Fb%20%22c%22.d": "2025-12-01_2026-01-01T003000Z_ALL_a_b__c_.d.csv",
		} {
			rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/export?"+query, ""))
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, `attachment; filename="`+want+`"`, rr.Header().Get("Content-Disposition"), query)
		}
	})

	t.Run("the period is required, and at most 366 days", func(t *testing.T) {
		for name, query := range map[string]string{
			"no period":                   "",
			"no start":                    "to=" + at(60),
			"no end":                      "from=" + at(0),
			"an empty period":             "from=" + at(60) + "&to=" + at(60),
			"an end before the start":     "from=" + at(60) + "&to=" + at(0),
			"more than 366 days":          "from=2025-01-01T00:00:00Z&to=2026-01-02T00:00:01Z",
			"a start that is no time":     "from=christmas&to=" + at(60),
			"an issuer that is none":      period + "&emsp=ES",
			"a period field that is none": period + "&periodField=end",
		} {
			rr := serve(f.r, as(callerOfA, http.MethodGet, "/cdrs/export?"+query, ""))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
			assert.NotContains(t, rr.Header().Get("Content-Type"), "csv", name)
			assert.Empty(t, rr.Header().Get("Content-Disposition"), name)
		}
		// 366 days are a period
		rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/export?from=2025-01-01T00:00:00Z&to=2026-01-02T00:00:00Z", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	})

	t.Run("the CDRs of the orgs of the caller", func(t *testing.T) {
		_, rows := export(t, callerOf(orgB, tenancy.OrgScopeSelf), period)
		assert.Equal(t, []string{f.ofB.OcpiId}, column(rows, "CDR_ID"))
		assert.Equal(t, []string{"tenant-b"}, column(rows, "OU_Code"))
		_, rows = export(t, callerOf(orgC, tenancy.OrgScopeSubtree), period)
		assert.Empty(t, rows)
		_, rows = export(t, callerOf(orgPartner, tenancy.OrgScopeSubtree), "from="+at(0)+"&to="+at(61))
		assert.ElementsMatch(t, []string{f.es.OcpiId, f.nl.OcpiId, f.nlCredit.OcpiId, f.nlAgain.OcpiId, f.ofB.OcpiId}, column(rows, "CDR_ID"))
		assert.ElementsMatch(t, []string{"tenant-a", "tenant-a", "tenant-a", "tenant-a", "tenant-b"}, column(rows, "OU_Code"))
	})
}

// The sums of the CDRs for each issuer of tokens, which are the sums of the lines of the
// export with the same filters.
func TestSummarizeCdrs(t *testing.T) {
	f := newCdrReads(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	period := "from=" + at(0) + "&to=" + at(24*60)

	rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/summary", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	// the row with the most CDRs first; the credit and the new debit CDR are CDRs too
	assert.JSONEq(t, `{"rows": [
		{"emsp": "NL*TNM", "countryCode": "NL", "partyId": "TNM", "currency": "EUR", "cdrCount": 3, "totalExclVat": 1, "totalInclVat": 1, "totalEnergyKwh": 5},
		{"emsp": "ES*ABC", "countryCode": "ES", "partyId": "ABC", "currency": "EUR", "cdrCount": 2, "totalExclVat": 4.2, "totalInclVat": 4.2, "totalEnergyKwh": 14},
		{"emsp": "none", "currency": "EUR", "cdrCount": 1, "totalExclVat": 0.6, "totalInclVat": 0.6, "totalEnergyKwh": 2}
	]}`, rr.Body.String())

	summary := func(t *testing.T, caller *tenancy.Principal, query string) []api.CdrSummaryRow {
		t.Helper()
		rr := inSpec(t, f.r, as(caller, http.MethodGet, "/cdrs/summary"+query, ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decode[api.CdrSummary](t, rr).Rows
	}
	row := func(emsp string, count int64, excl money.Amount, kwh float64) api.CdrSummaryRow {
		out := api.CdrSummaryRow{Emsp: emsp, Currency: "EUR", CdrCount: count, TotalExclVat: excl, TotalInclVat: excl, TotalEnergyKwh: kwh}
		if countryCode, partyId, found := strings.Cut(emsp, "*"); found {
			out.CountryCode, out.PartyId = &countryCode, &partyId
		}
		return out
	}
	for query, want := range map[string][]api.CdrSummaryRow{
		"?includeFree=true":           {row("ES*ABC", 3, 4_2000, 15), row("NL*TNM", 3, 1_0000, 5), row("none", 1, 6000, 2)},
		"?emsp=nl*tnm":                {row("NL*TNM", 3, 1_0000, 5)},
		"?emsp=none":                  {row("none", 1, 6000, 2)},
		"?financialType=DEBIT":        {row("ES*ABC", 2, 4_2000, 14), row("NL*TNM", 2, 2_5000, 10), row("none", 1, 6000, 2)},
		"?financialType=CREDIT":       {row("NL*TNM", 1, -1_5000, -5)},
		"?chargeStationId=aaaa.CP002": {row("ES*ABC", 1, 1_2000, 4)},
		"?to=" + at(61):               {row("NL*TNM", 3, 1_0000, 5), row("ES*ABC", 1, 3_0000, 10)},
		"?from=" + at(600):            {},
		// what was charged when: the correction took 0.50 off a day later
		"?periodField=created&to=" + queryTime(f.corrected):   {row("ES*ABC", 2, 4_2000, 14), row("NL*TNM", 1, 1_5000, 5), row("none", 1, 6000, 2)},
		"?periodField=created&from=" + queryTime(f.corrected): {row("NL*TNM", 2, -5000, 0)},
	} {
		assert.Equal(t, want, summary(t, callerOfA, query), "query %q", query)
	}
	assert.Equal(t, []api.CdrSummaryRow{row("ES*ABC", 1, 1_5000, 5)}, summary(t, callerOf(orgB, tenancy.OrgScopeSelf), ""))
	assert.Empty(t, summary(t, callerOf(orgC, tenancy.OrgScopeSubtree), ""))
	assert.NotNil(t, summary(t, callerOf(orgC, tenancy.OrgScopeSubtree), ""), "an empty list, not null")

	t.Run("as CSV", func(t *testing.T) {
		rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/summary?format=csv", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "text/csv; charset=utf-8", rr.Header().Get("Content-Type"))
		assert.Equal(t, "emsp;countryCode;partyId;currency;cdrCount;totalExclVat;totalInclVat;totalEnergyKwh\n"+
			"NL*TNM;NL;TNM;EUR;3;1.00;1.00;5.000\n"+
			"ES*ABC;ES;ABC;EUR;2;4.20;4.20;14.000\n"+
			"none;;;EUR;1;0.60;0.60;2.000\n", rr.Body.String())
		rr = inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/summary?format=json&emsp=none", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Header().Get("Content-Type"), "application/json")
		rr = inSpec(t, f.r, as(callerOf(orgC, tenancy.OrgScopeSubtree), http.MethodGet, "/cdrs/summary?format=csv", ""))
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.Equal(t, "emsp;countryCode;partyId;currency;cdrCount;totalExclVat;totalInclVat;totalEnergyKwh\n", rr.Body.String())
	})

	t.Run("the sums are those of the lines of the export", func(t *testing.T) {
		// the period of the sessions and, for the CDRs by the time at which they were stored,
		// the two days in which they were
		created := "from=" + queryTime(f.stored) + "&to=" + queryTime(f.corrected.Add(time.Hour)) + "&periodField=created"
		for _, filters := range []string{period, period + "&includeFree=true", period + "&financialType=DEBIT", period + "&emsp=NL*TNM",
			period + "&partyRef=cpo-a", created, created + "&financialType=CREDIT"} {
			rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/export?"+filters, ""))
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			_, lines := exported(t, rr.Body.Bytes())
			type sums struct {
				count          int64
				cost, energyWh money.Amount
			}
			want := map[string]sums{}
			for _, line := range lines {
				emsp := "none"
				if line["Service_Provider_ID"] != "" {
					emsp = line["Service_Provider_ID"][:2] + "*" + line["Service_Provider_ID"][2:]
				}
				cost, err := money.ParseAmount(line["Calculated_Cost"])
				require.NoError(t, err)
				kwh, err := money.ParseAmount(line["Volume"])
				require.NoError(t, err)
				s := want[emsp]
				want[emsp] = sums{s.count + 1, s.cost + cost, s.energyWh + kwh}
			}
			got := map[string]sums{}
			for _, row := range summary(t, callerOfA, "?"+filters) {
				kwh, err := money.ParseAmount(fmt.Sprintf("%.3f", row.TotalEnergyKwh))
				require.NoError(t, err)
				got[row.Emsp] = sums{row.CdrCount, row.TotalExclVat, kwh}
			}
			assert.Equal(t, want, got, "filters %q", filters)
			assert.NotEmpty(t, got, "filters %q", filters)
		}
	})

	t.Run("parameters that cannot be", func(t *testing.T) {
		for _, query := range []string{"?format=xml", "?emsp=ES", "?periodField=end", "?financialType=REFUND", "?from=yesterday"} {
			rr := serve(f.r, as(callerOfA, http.MethodGet, "/cdrs/summary"+query, ""))
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
		}
	})
}

// A CDR stays with the org of its transaction: after its charge station moved to another
// org, the lists, the export and the sums of the old org still have it, and those of the
// new org do not.
func TestCdrReadsAfterTheChargeStationMoved(t *testing.T) {
	ctx := context.Background()
	f := newCdrReads(t)
	callerOfA, callerOfB := callerOf(orgA, tenancy.OrgScopeSelf), callerOf(orgB, tenancy.OrgScopeSelf)
	before := cdrIdsOf(f.list(t, callerOfA, "?includeFree=true"))
	_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{
		StationKey: stationOfA, FromOrgId: orgA, ToOrgId: orgB, MoveLocation: true, TargetPartyRef: ptr(partyOfB),
	})
	require.NoError(t, err)
	f.scoper.Resolver.Invalidate(orgA)
	period := "from=" + at(0) + "&to=" + at(24*60)

	assert.Equal(t, before, cdrIdsOf(f.list(t, callerOfA, "?includeFree=true")))
	assert.Equal(t, ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain), cdrIdsOf(f.list(t, callerOfA, "?chargeStationId=aaaa.CP001")))
	assert.Equal(t, ids(f.es, f.nl, f.nlCredit, f.nlAgain, f.plain), cdrIdsOf(f.list(t, callerOfA, "?locationId="+f.assets.location.Id)),
		"the place as the CDRs recorded it")
	rr := inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/"+f.es.Id, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = inSpec(t, f.r, as(callerOfA, http.MethodGet, "/cdrs/export?"+period, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	_, rows := exported(t, rr.Body.Bytes())
	assert.Len(t, rows, 6)
	assert.Equal(t, "tenant-a", rows[0]["OU_Code"])
	assert.Equal(t, "BEAAA", rows[0]["Infra_Provider_ID"], "the party of the location when the session took place")

	// the new owner of the charge station has none of them
	assert.Equal(t, ids(f.ofB), cdrIdsOf(f.list(t, callerOfB, "?includeFree=true")))
	assert.Empty(t, f.list(t, callerOfB, "?chargeStationId=aaaa.CP001").Items)
	assert.Empty(t, f.list(t, callerOfB, "?locationId="+f.assets.location.Id).Items)
	rr = inSpec(t, f.r, as(callerOfB, http.MethodGet, "/cdrs/"+f.es.Id, ""))
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	assert.JSONEq(t, notFoundBody, rr.Body.String())
	rr = inSpec(t, f.r, as(callerOfB, http.MethodGet, "/cdrs/export?"+period+"&chargeStationId=aaaa.CP001", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	_, rows = exported(t, rr.Body.Bytes())
	assert.Empty(t, rows)
	rr = inSpec(t, f.r, as(callerOfB, http.MethodGet, "/cdrs/summary?chargeStationId=aaaa.CP001", ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"rows":[]}`, rr.Body.String())
}

// The CDRs are read with cpms.session.read, also those of a suspended tenant.
func TestCdrReadsNeedThePermission(t *testing.T) {
	f := newCdrReads(t)
	var others []string
	for _, permission := range tenancy.AllPermissions {
		if permission != tenancy.PermSessionRead {
			others = append(others, permission)
		}
	}
	without := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: others}
	reader := &tenancy.Principal{Subject: "user:test", OrgId: orgA, OrgScope: tenancy.OrgScopeSelf, Perms: []string{tenancy.PermSessionRead}}
	targets := []string{"/cdrs", "/cdrs/" + f.es.Id, "/cdrs/export?from=" + at(0) + "&to=" + at(60), "/cdrs/summary"}

	for _, target := range targets {
		rr := inSpec(t, f.r, as(without, http.MethodGet, target, ""))
		require.Equal(t, http.StatusForbidden, rr.Code, "%s: %s", target, rr.Body.String())
		assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.session.read"}`, rr.Body.String(), target)
		rr = inSpec(t, f.r, as(nil, http.MethodGet, target, ""))
		require.Equal(t, http.StatusUnauthorized, rr.Code, "%s: %s", target, rr.Body.String())
		rr = inSpec(t, f.r, as(reader, http.MethodGet, target, ""))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", target, rr.Body.String())
	}
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)
	for _, target := range targets {
		rr := inSpec(t, f.r, as(reader, http.MethodGet, target, ""))
		require.Equal(t, http.StatusOK, rr.Code, "%s: %s", target, rr.Body.String())
	}
}

// failingCdrs is a store whose CDRs cannot be read: not at all (failAt 1), or from a page
// of a list on.
type failingCdrs struct {
	store.Engine
	err    error
	failAt int
	pages  *int
}

func (f failingCdrs) ListCdrs(ctx context.Context, filter store.CdrFilter) ([]*store.Cdr, string, error) {
	*f.pages++
	if *f.pages >= f.failAt {
		return nil, "", f.err
	}
	return f.Engine.ListCdrs(ctx, filter)
}

func (f failingCdrs) LookupCdr(context.Context, string) (*store.Cdr, error) {
	return nil, f.err
}

func (f failingCdrs) SummarizeCdrs(context.Context, store.CdrFilter) ([]store.CdrSummaryRow, error) {
	return nil, f.err
}

func (m *multiTenant) withFailingCdrs(t *testing.T, err error, failAt int) http.Handler {
	t.Helper()
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, serverErr := api.NewServer(failingCdrs{Engine: m.engine, err: err, failAt: failAt, pages: new(int)}, m.clock, nil, domainEvents, api.WithScoper(m.scoper))
	require.NoError(t, serverErr)
	return routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})
}

// A manager whose storage engine keeps no CDRs says so, and a store that fails is not
// answered with what it said.
func TestCdrReadsThatFail(t *testing.T) {
	m := newMultiTenant(t)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)
	targets := []string{"/cdrs", "/cdrs/" + unknownCdrId, "/cdrs/export?from=" + at(0) + "&to=" + at(60), "/cdrs/summary", "/cdrs/summary?format=csv"}

	r := m.withFailingCdrs(t, fmt.Errorf("ListCdrs: %w", store.ErrNotImplemented), 1)
	for _, target := range targets {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, target, ""))
		require.Equal(t, http.StatusNotImplemented, rr.Code, "%s: %s", target, rr.Body.String())
		assert.JSONEq(t, `{"status":"Not Implemented","error":"the storage engine of the manager does not keep CDRs"}`, rr.Body.String(), target)
		assert.Empty(t, rr.Header().Get("Content-Disposition"), target)
	}

	r = m.withFailingCdrs(t, errors.New("connection refused to 10.0.0.7"), 1)
	for _, target := range targets {
		rr := inSpec(t, r, as(callerOfA, http.MethodGet, target, ""))
		require.Equal(t, http.StatusInternalServerError, rr.Code, "%s: %s", target, rr.Body.String())
		assert.JSONEq(t, `{"status":"Internal Server Error"}`, rr.Body.String(), target)
		assert.Empty(t, rr.Header().Get("Content-Disposition"), target)
	}
}

// An export that fails after its first lines were sent is cut off: the caller must not
// take what it got for the whole export.
func TestExportCdrsThatFailsHalfWay(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	// more CDRs than an export reads at a time
	for i := 0; i < 250; i++ {
		start := cdrSessionStart.Add(time.Duration(i) * time.Minute)
		require.NoError(t, m.engine.CreateCdr(ctx, &store.Cdr{
			OrgId: orgA, StationKey: stationOfA, TransactionId: fmt.Sprintf("tx-%03d", i), FinancialType: store.CdrFinancialTypeDebit,
			StartDateTime: start, EndDateTime: start.Add(time.Minute), AuthMethod: store.CdrAuthMethodAuthRequest,
			Token: store.CdrToken{Uid: "TAG1", Type: "RFID"}, Currency: "EUR", ChargingPeriods: json.RawMessage(`[]`),
			PriceBreakdown: json.RawMessage(`{}`), RatingInput: json.RawMessage(`{}`), TotalCost: money.Price{ExclVat: 1_0000, InclVat: 1_2100},
		}))
	}
	target := "/cdrs/export?from=" + at(0) + "&to=" + at(1000)
	callerOfA := callerOf(orgA, tenancy.OrgScopeSelf)

	// with a store that works the export has every CDR
	rr := inSpec(t, m.router(t), as(callerOfA, http.MethodGet, target, ""))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	_, rows := exported(t, rr.Body.Bytes())
	assert.Len(t, rows, 250)

	// a store that fails at the second page: the handler gives the connection up
	r := m.withFailingCdrs(t, errors.New("the database is gone"), 2)
	req := as(callerOfA, http.MethodGet, target, "")
	require.NoError(t, specProblem(t, req))
	recorder := serveUntilAbort(t, r, req)
	_, rows = exported(t, recorder.Body.Bytes())
	assert.Len(t, rows, 200, "what was sent before")
}
