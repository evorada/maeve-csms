// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// correctCdrOperation is the operation that corrects a CDR.
const correctCdrOperation = "POST /cdrs/{cdrId}/corrections"

// unknownCdrId is a UUID that no CDR of the tests has.
const unknownCdrId = "0193b2c6-ffff-7000-8000-000000000000"

// cdrSessionStart is the start of the sessions of the CDR tests.
var cdrSessionStart = time.Date(2025, 12, 30, 10, 0, 0, 0, time.UTC)

func correctionPath(cdrId string) string {
	return "/cdrs/" + cdrId + "/corrections"
}

// cdrOf stores an ended transaction of the charge station and returns its CDR, which
// belongs to the org of the charge station: 11 kWh in an hour, then 100 minutes idle, with
// a tariff of that org of 0.30 per kWh and 0.50 per 15 minutes of parking after 30 free
// minutes, VAT 21%. It costs 5.80 without and 7.02 with VAT, of which 2.50 and 3.03 are
// for parking.
func (m *multiTenant) cdrOf(t *testing.T, stationKey, transactionId string) *store.Cdr {
	t.Helper()
	ctx := context.Background()
	auth, err := m.engine.LookupChargeStationAuth(ctx, stationKey)
	require.NoError(t, err)
	require.NotNil(t, auth)

	vat := money.Percent(2100)
	tariff := &store.Tariff{OrgId: auth.OrgId, PartyRef: map[string]string{orgA: partyOfA, orgB: partyOfB}[auth.OrgId], Name: "Parking"}
	require.NoError(t, m.engine.CreateTariff(ctx, tariff, &store.TariffVersion{
		Currency: "EUR", CreatedBy: "user:test",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
			{Type: store.PriceComponentEnergy, Price: 3000, Vat: &vat, StepSize: 1},
			{Type: store.PriceComponentParkingTime, Vat: &vat, StepSize: 900, GracePeriodS: ptr(int32(1800)), PricePerStep: ptr(money.Amount(5000))},
		}}},
	}))

	const meterStartWh = 100_000
	reading := func(minute int, sessionWh float64, readingContext string) store.MeterValue {
		return store.MeterValue{
			Timestamp: cdrSessionStart.Add(time.Duration(minute) * time.Minute).Format(time.RFC3339),
			SampledValues: []store.SampledValue{{
				Context: &readingContext, Measurand: ptr("Energy.Active.Import.Register"), Location: ptr("Outlet"),
				UnitOfMeasure: &store.UnitOfMeasure{Unit: "Wh"}, Value: meterStartWh + sessionWh,
			}},
		}
	}
	require.NoError(t, m.engine.CreateTransaction(ctx, stationKey, transactionId, "RFID0001", "ISO14443",
		[]store.MeterValue{reading(0, 0, "Transaction.Begin")}, 0, false))
	require.NoError(t, m.engine.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		ConnectorId: ptr(1), EvseId: ptr(1), StartedAt: &cdrSessionStart, MeterStartWh: ptr(int64(meterStartWh)),
	}))
	require.NoError(t, m.engine.SetTransactionTariff(ctx, stationKey, transactionId, &tariff.Id, ptr(1), "connector"))
	require.NoError(t, m.engine.StoreMeterValues(ctx, stationKey, 1, transactionId, []store.MeterValue{
		reading(30, 5500, "Sample.Periodic"), reading(60, 11000, "Sample.Periodic"),
		reading(90, 11000, "Sample.Periodic"), reading(120, 11000, "Sample.Periodic"),
	}))
	require.NoError(t, m.engine.EndTransaction(ctx, stationKey, transactionId, "RFID0001", "ISO14443",
		[]store.MeterValue{reading(160, 11000, "Transaction.End")}, 1))
	require.NoError(t, m.engine.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{
		StoppedAt: ptr(cdrSessionStart.Add(160 * time.Minute)), MeterStopWh: ptr(int64(meterStartWh + 11000)), EnergyWh: ptr(int64(11000)),
	}))

	cdr, err := newCdrGenerator(m.engine, m.clock, events.NopEmitter{}, m.scoper).GenerateForTransaction(ctx, stationKey, transactionId)
	require.NoError(t, err)
	require.Equal(t, auth.OrgId, cdr.OrgId)
	require.Equal(t, money.Price{ExclVat: 5_8000, InclVat: 7_0200}, cdr.TotalCost)
	return cdr
}

// withCdrs returns the router of the API server of m with what corrects the CDRs, and the
// fixture that records its domain events.
func (m *multiTenant) withCdrs(t *testing.T) (*chi.Mux, *eventstest.Fixture) {
	t.Helper()
	fixture := eventstest.New(m.engine, "", m.clock)
	engine := fixture.Engine(m.engine)
	srv, err := api.NewServer(engine, m.clock, nil, fixture.Events, api.WithScoper(m.scoper),
		api.WithCdrs(newCdrGenerator(engine, m.clock, fixture.Events, m.scoper)))
	require.NoError(t, err)
	return routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	}), fixture
}

func (m *multiTenant) cdrsOfTransaction(t *testing.T, stationKey, transactionId string) []*store.Cdr {
	t.Helper()
	stored, err := m.engine.ListCdrsForTransaction(context.Background(), stationKey, transactionId)
	require.NoError(t, err)
	return stored
}

// correct sends a correction of the CDR and returns the answer.
func correct(r http.Handler, p *tenancy.Principal, cdrId, query, body string) *httptest.ResponseRecorder {
	return serve(r, as(p, http.MethodPost, correctionPath(cdrId)+query, body))
}

func apiPrice(excl, incl money.Amount) api.Price {
	return api.Price{ExclVat: excl, InclVat: incl}
}

// jsonKeys returns the names of the fields of a JSON document, at every depth.
func jsonKeys(t *testing.T, document []byte) []string {
	t.Helper()
	var value any
	require.NoError(t, json.Unmarshal(document, &value))
	var keys []string
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for key, child := range v {
				keys = append(keys, key)
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(value)
	require.NotEmpty(t, keys)
	return keys
}

// A correction through the API: the start of the idle time is moved, so that all of it is
// in the grace period. The answer has the CDR, its credit CDR and the new debit CDR, as
// they are stored, and the events follow.
func TestCorrectCdr(t *testing.T) {
	m := newMultiTenant(t)
	asset := m.assetsOf(t, orgA, stationOfA)
	require.NoError(t, m.engine.SetChargeStationRuntimeDetails(context.Background(), stationOfA, &store.ChargeStationRuntimeDetails{OcppVersion: "1.6"}))
	original := m.cdrOf(t, stationOfA, "tx-1")
	r, fixture := m.withCdrs(t)
	caller := callerOf(orgA, tenancy.OrgScopeSelf)

	rr := correct(r, caller, original.Id, "", `{"mode":"rerate","reason":"idle counted too early","idleStartedAt":"2025-12-30T12:15:00Z"}`)

	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	assert.Equal(t, "application/json; charset=utf-8", rr.Header().Get("Content-Type"))
	result := decode[api.CdrCorrectionResult](t, rr)
	stored := m.cdrsOfTransaction(t, stationOfA, "tx-1")
	require.Len(t, stored, 3)
	credit, debit := stored[1], stored[2]

	// the CDR that was corrected, as it is
	assert.Equal(t, &original.Id, result.Original.Id)
	assert.Equal(t, api.CdrFinancialTypeDebit, result.Original.FinancialType)
	assert.Equal(t, 0, result.Original.Revision)
	assert.Equal(t, apiPrice(5_8000, 7_0200), result.Original.TotalCost)
	assert.Nil(t, result.Original.Correction)
	assert.Nil(t, result.Original.CreditReferenceId)

	// its credit CDR
	correction := &api.CdrCorrection{
		Mode: api.CdrCorrectionModeRerate, Reason: "idle counted too early", Actor: "user:test", OriginalCdrId: original.Id, At: m.clock.Now(),
	}
	assert.Equal(t, &credit.Id, result.Credit.Id)
	assert.Equal(t, &credit.OcpiId, result.Credit.OcpiId)
	assert.Equal(t, api.CdrFinancialTypeCredit, result.Credit.FinancialType)
	assert.Equal(t, &original.Id, result.Credit.CreditReferenceId)
	assert.Equal(t, 0, result.Credit.Revision)
	assert.Equal(t, apiPrice(-5_8000, -7_0200), result.Credit.TotalCost)
	assert.Equal(t, apiPrice(-3_3000, -3_9900), result.Credit.TotalEnergyCost)
	assert.Equal(t, apiPrice(-2_5000, -3_0300), result.Credit.TotalParkingCost)
	assert.Equal(t, apiPrice(-2_5000, -3_0300), result.Credit.PriceBreakdown.Parking.Cost)
	assert.Equal(t, int64(5), result.Credit.PriceBreakdown.Parking.Steps)
	assert.Equal(t, correction, result.Credit.Correction)
	assert.Equal(t, ptr(m.clock.Now()), result.Credit.CreatedAt)

	// the new debit CDR, with everything that a CDR says
	want := api.Cdr{
		Id: &debit.Id, OcpiId: &debit.OcpiId, OrgId: orgA,
		PartyRef: ptr(partyOfA), CountryCode: ptr("BE"), PartyId: ptr("AAA"),
		ChargeStationId: stationOfA, TransactionId: "tx-1", Revision: 1, FinancialType: api.CdrFinancialTypeDebit,
		StartDateTime: cdrSessionStart, EndDateTime: cdrSessionStart.Add(160 * time.Minute),
		AuthMethod: "AUTH_REQUEST",
		Token:      api.CdrToken{Uid: "RFID0001", Type: "RFID", ContractId: "RFID0001"},
		Location:   result.Original.Location, LocationId: original.LocationId, EvseUid: original.EvseUid, ConnectorUid: original.ConnectorUid,
		MeterStartWh: ptr(int64(100_000)), MeterStopWh: ptr(int64(111_000)),
		Currency: "EUR", TariffId: original.TariffId, TariffVersion: ptr(1), TariffSource: ptr("connector"),
		ChargingPeriods: []api.CdrChargingPeriod{
			{StartDateTime: cdrSessionStart, TariffId: original.TariffId, Dimensions: []api.CdrDimension{{Type: "ENERGY", Volume: 11}, {Type: "TIME", Volume: 2.25}}},
			{StartDateTime: cdrSessionStart.Add(135 * time.Minute), TariffId: original.TariffId, Dimensions: []api.CdrDimension{{Type: "PARKING_TIME", Volume: 0.4167}}},
		},
		PriceBreakdown: api.CdrPriceBreakdown{
			Energy:  api.CdrEnergyBreakdown{Wh: 11000, BilledWh: 11000, Cost: apiPrice(3_3000, 3_9900)},
			Time:    api.CdrTimeBreakdown{TotalS: 8100, Minutes: 135},
			Parking: api.CdrTimeBreakdown{TotalS: 1500, GraceS: 1500, Minutes: 25},
			Total:   apiPrice(3_3000, 3_9900),
		},
		TotalEnergyWh: 11000, TotalTimeS: 9600, TotalChargingS: 8100, TotalParkingS: 1500,
		TotalCost: apiPrice(3_3000, 3_9900), TotalEnergyCost: apiPrice(3_3000, 3_9900),
		Correction: correction, CreatedAt: ptr(m.clock.Now()),
	}
	require.NotNil(t, result.Debit)
	// the tariff version that it was rated with, as it was, and its price as a flat list
	require.NotNil(t, result.Debit.Tariff)
	tariffDocument, err := json.Marshal(result.Debit.Tariff)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"tariffId": "`+*original.TariffId+`", "version": 1, "currency": "EUR", "createdAt": "2026-01-02T03:04:05Z", "createdBy": "user:test",
		"elements": [{"priceComponents": [
			{"type": "ENERGY", "price": 0.3, "vat": 21, "stepSize": 1},
			{"type": "PARKING_TIME", "price": 0, "vat": 21, "stepSize": 900, "gracePeriodS": 1800, "pricePerStep": 0.5}
		]}]
	}`, string(tariffDocument), "the tariff as the test stored it, with a price per step alone")
	require.NotNil(t, result.Debit.PriceInfo)
	assert.JSONEq(t, `{
		"startPrice": 0, "energyPrice": 3.3, "chargingTimePrice": 0, "parkingTimePrice": 0, "totalPrice": 3.3,
		"totalChargingTimeInMinutes": 135, "totalChargingTimeSteps": 0, "totalParkingTimeInMinutes": 25, "totalParkingTimeSteps": 0
	}`, string(*result.Debit.PriceInfo))
	want.Tariff, want.PriceInfo = result.Debit.Tariff, result.Debit.PriceInfo
	assert.Equal(t, want, *result.Debit)
	require.NotNil(t, result.Original.Location)
	assert.Equal(t, &api.CdrLocation{
		Id: "LOC-" + stationOfA, Name: ptr("Location of " + stationOfA), Address: "Calle Mayor 1", City: "Madrid", Country: "ESP",
		Latitude: "40.416775", Longitude: "-3.703790", EvseUid: asset.evse.Id, ConnectorStandard: "IEC_62196_T2",
		ConnectorFormat: "SOCKET", ConnectorPowerType: "AC_3_PHASE", ConnectorId: asset.evse.Connectors[0].OcpiId,
		TimeZone: "Europe/Madrid", StationId: "CP001",
	}, result.Original.Location)
	assert.Equal(t, &asset.location.Id, result.Debit.LocationId)
	assert.Equal(t, &asset.evse.Id, result.Debit.EvseUid)
	assert.Equal(t, &asset.evse.Connectors[0].Id, result.Debit.ConnectorUid)
	assert.Equal(t, apiPrice(-2_5000, -3_0300), result.Delta)

	// the JSON of the answer: the names of the API, amounts as numbers
	var document map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &document))
	assert.JSONEq(t, `{"exclVat":-2.5,"inclVat":-3.03}`, string(document["delta"]))
	var creditDocument map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(document["credit"], &creditDocument))
	assert.JSONEq(t, `{"exclVat":-5.8,"inclVat":-7.02}`, string(creditDocument["totalCost"]))
	assert.JSONEq(t, `"CREDIT"`, string(creditDocument["financialType"]))
	assert.JSONEq(t, `"`+original.Id+`"`, string(creditDocument["creditReferenceId"]))
	assert.JSONEq(t, `{"uid":"RFID0001","type":"RFID","contractId":"RFID0001","countryCode":"","partyId":""}`, string(creditDocument["token"]))
	assert.JSONEq(t, `{"mode":"rerate","reason":"idle counted too early","actor":"user:test","originalCdrId":"`+original.Id+`","at":"2026-01-02T03:04:05Z"}`,
		string(creditDocument["correction"]))
	for _, key := range jsonKeys(t, rr.Body.Bytes()) {
		assert.NotContains(t, key, "_", "the fields of the answer have the names of the API")
	}

	// the events, in the org of the CDR, with the caller as their actor
	emitted := fixture.Take(t)
	require.Equal(t, []string{"cdr.created", "cdr.created", "cdr.corrected"}, eventstest.Types(emitted))
	for _, ev := range emitted {
		assert.Equal(t, orgA, ev.OrgId)
		assert.Equal(t, "user:test", ev.Actor)
	}
	corrected := eventstest.Data[events.CdrCorrectedData](t, emitted[2])
	assert.Equal(t, original.Id, corrected.OriginalCdrId)
	assert.Equal(t, credit.Id, corrected.CreditCdrId)
	assert.Equal(t, &debit.Id, corrected.DebitCdrId)
	assert.Equal(t, money.Price{ExclVat: -2_5000, InclVat: -3_0300}, corrected.Delta)
	assert.Equal(t, "user:test", corrected.Actor)
	assert.Equal(t, "idle counted too early", corrected.Reason)

	// the cost of the transaction is that of the new debit CDR
	transaction, err := m.engine.FindTransaction(context.Background(), stationOfA, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, money.Price{ExclVat: 3_3000, InclVat: 3_9900}, transaction.Cost.Total)
}

// The other ways to correct: amounts that are set by hand, a session that was never idle,
// another tariff, and taking the CDR back.
func TestCorrectCdrModes(t *testing.T) {
	ctx := context.Background()

	t.Run("manual", func(t *testing.T) {
		m := newMultiTenant(t)
		original := m.cdrOf(t, stationOfA, "tx-1")
		r, _ := m.withCdrs(t)

		rr := correct(r, callerOf(orgA, tenancy.OrgScopeSelf), original.Id, "",
			`{"mode":"manual","reason":"agreed with the driver","remark":"ticket 4711","components":{"parking":{"exclVat":1.25,"vat":10},"flat":{"exclVat":0.50}}}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		result := decode[api.CdrCorrectionResult](t, rr)
		assert.Equal(t, apiPrice(1_2500, 1_3800), result.Debit.TotalParkingCost, "1.375 is rounded as the rating rounds")
		assert.Equal(t, apiPrice(5000, 5000), result.Debit.TotalFixedCost)
		assert.Equal(t, apiPrice(3_3000, 3_9900), result.Debit.TotalEnergyCost)
		assert.Equal(t, apiPrice(5_0500, 5_8700), result.Debit.TotalCost)
		assert.Equal(t, apiPrice(-7500, -1_1500), result.Delta)
		assert.Equal(t, api.CdrCorrectionModeManual, result.Debit.Correction.Mode)
		assert.Equal(t, ptr("ticket 4711"), result.Debit.Remark)
		assert.Equal(t, ptr("ticket 4711"), result.Credit.Remark)
		assert.Equal(t, int64(5), result.Debit.PriceBreakdown.Parking.Steps, "how the session was charged stays")
		assert.Equal(t, apiPrice(1_2500, 1_3800), result.Debit.PriceBreakdown.Parking.Cost)
	})

	t.Run("a session that was never idle", func(t *testing.T) {
		m := newMultiTenant(t)
		original := m.cdrOf(t, stationOfA, "tx-1")
		r, _ := m.withCdrs(t)

		rr := correct(r, callerOf(orgA, tenancy.OrgScopeSelf), original.Id, "", `{"mode":"rerate","reason":"it charged to the end","idleStartedAt":null}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		result := decode[api.CdrCorrectionResult](t, rr)
		assert.Equal(t, apiPrice(3_3000, 3_9900), result.Debit.TotalCost)
		assert.Zero(t, result.Debit.TotalParkingS)
		assert.Equal(t, int64(9600), result.Debit.TotalChargingS)

		// without the field the start of the idle time stays: the session costs the same
		rr = correct(r, callerOf(orgA, tenancy.OrgScopeSelf), *result.Debit.Id, "", `{"mode":"rerate","reason":"again"}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		again := decode[api.CdrCorrectionResult](t, rr)
		assert.Equal(t, apiPrice(3_3000, 3_9900), again.Debit.TotalCost)
		assert.Zero(t, again.Debit.TotalParkingS)
		assert.Equal(t, 2, again.Debit.Revision)
	})

	t.Run("another tariff of the org", func(t *testing.T) {
		m := newMultiTenant(t)
		original := m.cdrOf(t, stationOfA, "tx-1")
		other := m.createTariff(t, orgA, "")
		require.NoError(t, m.engine.AddTariffVersion(ctx, other, 1, &store.TariffVersion{Currency: "EUR", CreatedBy: "user:test",
			Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 5000, StepSize: 1}}}}}))
		r, _ := m.withCdrs(t)

		rr := correct(r, callerOf(orgA, tenancy.OrgScopeSelf), original.Id, "", `{"mode":"rerate","reason":"the wrong tariff","tariffId":"`+other+`","tariffVersion":1}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		result := decode[api.CdrCorrectionResult](t, rr)
		assert.Equal(t, &other, result.Debit.TariffId)
		assert.Equal(t, ptr(1), result.Debit.TariffVersion)
		assert.Equal(t, ptr("correction"), result.Debit.TariffSource)
		assert.Equal(t, apiPrice(3_3000, 3_3000), result.Debit.TotalCost)

		// its current version when none is named
		rr = correct(r, callerOf(orgA, tenancy.OrgScopeSelf), *result.Debit.Id, "", `{"mode":"rerate","reason":"its new version"}`)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Equal(t, apiPrice(5_5000, 5_5000), decode[api.CdrCorrectionResult](t, rr).Debit.TotalCost)
	})

	t.Run("taking back only", func(t *testing.T) {
		m := newMultiTenant(t)
		original := m.cdrOf(t, stationOfA, "tx-1")
		r, fixture := m.withCdrs(t)

		rr := correct(r, callerOf(orgA, tenancy.OrgScopeSelf), original.Id, "", `{"mode":"credit_only","reason":"charged by mistake"}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		result := decode[api.CdrCorrectionResult](t, rr)
		assert.Nil(t, result.Debit)
		assert.Equal(t, apiPrice(-5_8000, -7_0200), result.Delta)
		assert.Equal(t, apiPrice(-5_8000, -7_0200), result.Credit.TotalCost)
		var document map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &document))
		assert.JSONEq(t, `null`, string(document["debit"]), "the field is there, and null")
		assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 2)
		assert.Equal(t, []string{"cdr.created", "cdr.corrected"}, eventstest.Types(fixture.Take(t)))
	})

	t.Run("somebody who acts for the caller", func(t *testing.T) {
		m := newMultiTenant(t)
		original := m.cdrOf(t, stationOfA, "tx-1")
		r, fixture := m.withCdrs(t)
		caller := callerOf(orgA, tenancy.OrgScopeSelf)
		caller.Actor = "svc:support"

		rr := correct(r, caller, original.Id, "", `{"mode":"credit_only","reason":"charged by mistake"}`)

		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		assert.Equal(t, "user:test;act=svc:support", decode[api.CdrCorrectionResult](t, rr).Credit.Correction.Actor)
		emitted := fixture.Take(t)
		assert.Equal(t, "user:test;act=svc:support", eventstest.Data[events.CdrCorrectedData](t, emitted[1]).Actor)
	})
}

// A dry run answers the correction and stores nothing.
func TestCorrectCdrDryRun(t *testing.T) {
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	r, fixture := m.withCdrs(t)
	caller := callerOf(orgA, tenancy.OrgScopeSelf)
	const body = `{"mode":"manual","reason":"no parking fee","components":{"parking":{"exclVat":0}}}`

	rr := correct(r, caller, original.Id, "?dryRun=true", body)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	tried := decode[api.CdrCorrectionResult](t, rr)
	assert.Equal(t, apiPrice(3_3000, 3_9900), tried.Debit.TotalCost)
	assert.Equal(t, apiPrice(-5_8000, -7_0200), tried.Credit.TotalCost)
	assert.Equal(t, apiPrice(-2_5000, -3_0300), tried.Delta)
	assert.Equal(t, 1, tried.Debit.Revision)
	assert.Equal(t, &original.Id, tried.Credit.CreditReferenceId)
	for _, cdr := range []*api.Cdr{&tried.Credit, tried.Debit} {
		assert.Nil(t, cdr.Id, "a CDR that is not stored has no id")
		assert.Nil(t, cdr.OcpiId)
		assert.Nil(t, cdr.CreatedAt)
	}
	assert.Equal(t, &original.Id, tried.Original.Id)
	assert.NotContains(t, rr.Body.String(), `"id":""`)
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1, "nothing is stored")
	assert.Empty(t, fixture.Take(t), "nothing is emitted")

	// dryRun=false, and no dryRun, store
	rr = correct(r, caller, original.Id, "?dryRun=false", body)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	done := decode[api.CdrCorrectionResult](t, rr)
	assert.NotNil(t, done.Debit.Id)
	assert.Equal(t, tried.Debit.TotalCost, done.Debit.TotalCost)
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 3)
	assert.Len(t, fixture.Take(t), 3)

	// a dry run of what cannot be done is refused like the correction itself
	rr = correct(r, caller, original.Id, "?dryRun=true", body)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	rr = correct(r, caller, original.Id, "?dryRun=maybe", body)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
}

// Correcting a CDR needs its own permission: neither the permission to change tariffs
// nor the one to read sessions is enough.
func TestCorrectCdrNeedsThePermission(t *testing.T) {
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	r, fixture := m.withCdrs(t)
	const body = `{"mode":"credit_only","reason":"charged by mistake"}`

	caller := callerOf(orgA, tenancy.OrgScopeSelf)
	caller.Perms = nil
	for _, perm := range tenancy.AllPermissions {
		if perm != tenancy.PermCdrWrite {
			caller.Perms = append(caller.Perms, perm)
		}
	}
	for _, query := range []string{"", "?dryRun=true"} {
		rr := correct(r, caller, original.Id, query, body)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Forbidden","error":"missing permission cpms.cdr.write"}`, rr.Body.String())
		// the same for a CDR that does not exist: nothing is told to a caller without it
		rr = correct(r, caller, unknownCdrId, query, body)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
	}
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1)
	assert.Empty(t, fixture.Take(t))

	// without a caller
	rr := correct(r, nil, original.Id, "", body)
	require.Equal(t, http.StatusUnauthorized, rr.Code, rr.Body.String())
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1)

	// with the permission, and no other
	caller.Perms = []string{tenancy.PermCdrWrite}
	rr = correct(r, caller, original.Id, "", body)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	assert.Equal(t, "cpms.cdr.write", tenancy.PermCdrWrite)
}

// A CDR of an org that the caller may not reach is answered exactly like a CDR that does
// not exist, whatever the request says. A caller whose scope has the org corrects it, and
// the correction belongs to the org of the CDR, not to the org of the caller.
func TestCorrectCdrOfAnotherOrgIsNotFound(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	r, fixture := m.withCdrs(t)

	for name, caller := range map[string]*tenancy.Principal{
		"a caller of another tenant":               callerOf(orgB, tenancy.OrgScopeSelf),
		"with the tenants below it":                callerOf(orgB, tenancy.OrgScopeSubtree),
		"a caller of a tenant elsewhere":           callerOf(orgC, tenancy.OrgScopeSubtree),
		"the partner above, with its own org only": callerOf(orgPartner, tenancy.OrgScopeSelf),
	} {
		for _, request := range []struct {
			query, body string
			status      int
		}{
			{"", `{"mode":"credit_only","reason":"charged by mistake"}`, http.StatusNotFound},
			{"?dryRun=true", `{"mode":"credit_only","reason":"charged by mistake"}`, http.StatusNotFound},
			// also when the correction itself would be refused
			{"", `{"mode":"rerate","reason":"r","tariffId":"` + unknownAssetId + `"}`, http.StatusNotFound},
			// a request that breaks the API spec is refused before the CDR is looked
			// up: the answer depends on the request only
			{"", `{"mode":"refund"}`, http.StatusBadRequest},
		} {
			other := correct(r, caller, original.Id, request.query, request.body)
			unknown := correct(r, caller, unknownCdrId, request.query, request.body)
			require.Equal(t, request.status, other.Code, "%s: %s", name, other.Body.String())
			if request.status == http.StatusNotFound {
				assert.JSONEq(t, notFoundBody, other.Body.String(), name)
			}
			assert.Equal(t, unknown.Code, other.Code, name)
			assert.Equal(t, unknown.Body.String(), other.Body.String(), name)
			assert.Equal(t, unknown.Header(), other.Header(), name)
		}
	}
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1, "nothing was corrected")
	assert.Empty(t, fixture.Take(t))

	// the partner above the tenant, with the tenants below it
	partner := &tenancy.Principal{Subject: "user:partner-admin", OrgId: orgPartner, OrgScope: tenancy.OrgScopeSubtree, Perms: tenancy.AllPermissions}
	rr := correct(r, partner, original.Id, "", `{"mode":"manual","reason":"no parking fee","components":{"parking":{"exclVat":0}}}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	result := decode[api.CdrCorrectionResult](t, rr)
	assert.Equal(t, orgA, result.Credit.OrgId)
	assert.Equal(t, orgA, result.Debit.OrgId)
	assert.Equal(t, "user:partner-admin", result.Debit.Correction.Actor)
	emitted := fixture.Take(t)
	require.Len(t, emitted, 3)
	for _, ev := range emitted {
		assert.Equal(t, orgA, ev.OrgId, "the events are those of the org of the CDR")
		assert.Equal(t, "user:partner-admin", ev.Actor)
	}
	for _, orgId := range []string{orgB, orgPartner} {
		listed, _, err := m.engine.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgId}, IncludeFree: true})
		require.NoError(t, err)
		assert.Empty(t, listed)
	}

	// a tariff of another org is not a tariff that a correction can name, also for a caller
	// that reaches both orgs
	foreign := m.createTariff(t, orgB, "")
	rr = correct(r, partner, *result.Debit.Id, "", `{"mode":"rerate","reason":"the tariff of B","tariffId":"`+foreign+`"}`)
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"invalid","errors":[{"field":"tariffId","reason":"is not a tariff of the org of the CDR"}]}`, rr.Body.String())
}

// A session stays with the org that owned it: after its charge station has moved to
// another org, the CDR is still corrected by the org of the session, for that org, and
// the new org of the charge station cannot reach it.
func TestCorrectCdrAfterTheChargeStationMoved(t *testing.T) {
	ctx := context.Background()
	m := newMultiTenant(t)
	asset := m.assetsOf(t, orgA, stationOfA)
	require.NoError(t, m.engine.MoveChargeStationToLocation(ctx, stationOfA, asset.location.Id))
	original := m.cdrOf(t, stationOfA, "tx-1")
	_, err := m.engine.TransferChargeStation(ctx, store.TransferParams{
		StationKey: stationOfA, FromOrgId: orgA, ToOrgId: orgB, MoveLocation: true, TargetPartyRef: ptr(partyOfB),
	})
	require.NoError(t, err)
	r, fixture := m.withCdrs(t)
	const body = `{"mode":"manual","reason":"no parking fee","components":{"parking":{"exclVat":0}}}`

	rr := correct(r, callerOf(orgB, tenancy.OrgScopeSelf), original.Id, "", body)
	require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	assert.JSONEq(t, notFoundBody, rr.Body.String())
	assert.Empty(t, fixture.Take(t))

	rr = correct(r, callerOf(orgA, tenancy.OrgScopeSelf), original.Id, "", body)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	result := decode[api.CdrCorrectionResult](t, rr)
	assert.Equal(t, orgA, result.Credit.OrgId)
	assert.Equal(t, orgA, result.Debit.OrgId)
	assert.Equal(t, ptr(partyOfA), result.Debit.PartyRef, "the place as the CDR recorded it")
	assert.Equal(t, result.Original.Location, result.Debit.Location)
	emitted := fixture.Take(t)
	require.Len(t, emitted, 3)
	for _, ev := range emitted {
		assert.Equal(t, orgA, ev.OrgId)
	}
	listed, _, err := m.engine.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgB}, IncludeFree: true})
	require.NoError(t, err)
	assert.Empty(t, listed)
}

// A CDR is corrected once: the answer to another correction names the CDR that can be
// corrected. A credit CDR is not corrected at all.
func TestCorrectCdrThatCannotBeCorrected(t *testing.T) {
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	r, fixture := m.withCdrs(t)
	caller := callerOf(orgA, tenancy.OrgScopeSelf)
	rr := correct(r, caller, original.Id, "", `{"mode":"manual","reason":"no parking fee","components":{"parking":{"exclVat":0}}}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	first := decode[api.CdrCorrectionResult](t, rr)
	fixture.Take(t)

	for _, query := range []string{"", "?dryRun=true"} {
		rr = correct(r, caller, original.Id, query, `{"mode":"credit_only","reason":"again"}`)
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Conflict","error":"already_corrected: the CDR was corrected before","currentCdrId":"`+*first.Debit.Id+`"}`, rr.Body.String())

		rr = correct(r, caller, *first.Credit.Id, query, `{"mode":"credit_only","reason":"again"}`)
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Conflict","error":"not_a_debit: a credit CDR cannot be corrected","currentCdrId":"`+*first.Debit.Id+`"}`, rr.Body.String())
	}
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 3)
	assert.Empty(t, fixture.Take(t))

	// the CDR that the answer names can be corrected; after it is only taken back, none can
	rr = correct(r, caller, *first.Debit.Id, "", `{"mode":"credit_only","reason":"charged by mistake"}`)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	rr = correct(r, caller, *first.Debit.Id, "", `{"mode":"credit_only","reason":"again"}`)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"status":"Conflict","error":"already_corrected: the CDR was corrected before"}`, rr.Body.String())
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 4)
}

// What a correction must say: a request that breaks a rule that the API spec cannot state
// is answered with the fields that break it (422), a request that breaks the spec with
// one message (400, before the operation runs), and nothing is stored.
func TestCorrectCdrValidation(t *testing.T) {
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	r, fixture := m.withCdrs(t)
	caller := callerOf(orgA, tenancy.OrgScopeSelf)
	long := strings.Repeat("x", 256)

	for name, tc := range map[string]struct {
		body string
		want string // the fields that are refused
	}{
		"an empty reason":                 {`{"mode":"credit_only","reason":"  "}`, "reason"},
		"a tariff that is not known":      {`{"mode":"rerate","reason":"r","tariffId":"` + unknownAssetId + `"}`, "tariffId"},
		"a tariff id that is no id":       {`{"mode":"rerate","reason":"r","tariffId":"standard"}`, "tariffId"},
		"a version that there is not":     {`{"mode":"rerate","reason":"r","tariffVersion":7}`, "tariffVersion"},
		"version 0":                       {`{"mode":"rerate","reason":"r","tariffVersion":0}`, "tariffVersion"},
		"an idle time before the session": {`{"mode":"rerate","reason":"r","idleStartedAt":"2025-12-30T09:59:59Z"}`, "idleStartedAt"},
		"an idle time after the session":  {`{"mode":"rerate","reason":"r","idleStartedAt":"2025-12-30T12:40:01Z"}`, "idleStartedAt"},
		"a tariff for taking back":        {`{"mode":"credit_only","reason":"r","tariffVersion":1,"idleStartedAt":null}`, "tariffVersion,idleStartedAt"},
		"amounts for a rerate":            {`{"mode":"rerate","reason":"r","components":{"energy":{"exclVat":1}}}`, "components"},
		"no amounts":                      {`{"mode":"manual","reason":"r"}`, "components"},
		"no part":                         {`{"mode":"manual","reason":"r","components":{}}`, "components"},
		"an amount of three decimals":     {`{"mode":"manual","reason":"r","components":{"time":{"exclVat":1.005}}}`, "components.time.exclVat"},
	} {
		for _, query := range []string{"", "?dryRun=true"} {
			rr := correct(r, caller, original.Id, query, tc.body)
			require.Equal(t, http.StatusUnprocessableEntity, rr.Code, "%s: %s", name, rr.Body.String())
			invalid := decode[api.ValidationErrors](t, rr)
			assert.Equal(t, api.Invalid, invalid.Status, name)
			var refused []string
			for _, e := range invalid.Errors {
				refused = append(refused, e.Field)
				assert.NotEmpty(t, e.Reason, name)
			}
			assert.Equal(t, tc.want, strings.Join(refused, ","), name)
		}
	}

	// rules that the API spec states: the request is refused before the operation runs
	for name, body := range map[string]string{
		"no mode":                       `{"reason":"r"}`,
		"an unknown mode":               `{"mode":"refund","reason":"r"}`,
		"no reason":                     `{"mode":"credit_only"}`,
		"a reason that is too long":     `{"mode":"credit_only","reason":"` + long + `"}`,
		"a remark that is too long":     `{"mode":"credit_only","reason":"r","remark":"` + long + `"}`,
		"nothing":                       `{}`,
		"an idle time that is no time":  `{"mode":"rerate","reason":"r","idleStartedAt":"at noon"}`,
		"an idle time that is a number": `{"mode":"rerate","reason":"r","idleStartedAt":1767096000}`,
		"a negative amount":             `{"mode":"manual","reason":"r","components":{"energy":{"exclVat":-1}}}`,
		"a VAT above 100":               `{"mode":"manual","reason":"r","components":{"flat":{"exclVat":1,"vat":100.01}}}`,
		"a negative VAT":                `{"mode":"manual","reason":"r","components":{"parking":{"exclVat":1,"vat":-1}}}`,
	} {
		for _, query := range []string{"", "?dryRun=true"} {
			rr := correct(r, caller, original.Id, query, body)
			require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
			assert.Contains(t, rr.Body.String(), `"status":"Bad Request"`, name)
		}
	}

	// a body that is not a JSON document of the operation
	for name, body := range map[string]string{
		"not JSON":                        `{"mode":`,
		"no body":                         ``,
		"a mode that is no string":        `{"mode":7,"reason":"r"}`,
		"an amount that is no number":     `{"mode":"manual","reason":"r","components":{"energy":{"exclVat":"a lot"}}}`,
		"an amount of five decimals":      `{"mode":"manual","reason":"r","components":{"energy":{"exclVat":1.00001}}}`,
		"a VAT of three decimals":         `{"mode":"manual","reason":"r","components":{"energy":{"exclVat":1,"vat":21.005}}}`,
		"a tariff version that is no int": `{"mode":"rerate","reason":"r","tariffVersion":"two"}`,
	} {
		rr := correct(r, caller, original.Id, "", body)
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
		assert.Contains(t, rr.Body.String(), `"status":"Bad Request"`, name)
	}
	// a CDR id that is not an id
	rr := correct(r, caller, "cdr-1", "", `{"mode":"credit_only","reason":"r"}`)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())

	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1, "nothing was corrected")
	assert.Empty(t, fixture.Take(t))
}

// While a tenant is suspended its CDRs are not corrected, not even as a dry run: a
// correction changes what the tenant owns. Only a caller that may reach the tenant learns
// that it is suspended.
func TestCorrectCdrOfASuspendedTenant(t *testing.T) {
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	r, fixture := m.withCdrs(t)
	const body = `{"mode":"credit_only","reason":"charged by mistake"}`
	m.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	for _, query := range []string{"", "?dryRun=true"} {
		rr := correct(r, callerOf(orgA, tenancy.OrgScopeSelf), original.Id, query, body)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.JSONEq(t, suspendedBody, rr.Body.String())
		rr = correct(r, callerOf(orgPartner, tenancy.OrgScopeSubtree), original.Id, query, body)
		require.Equal(t, http.StatusForbidden, rr.Code, rr.Body.String())
		assert.JSONEq(t, suspendedBody, rr.Body.String())
		rr = correct(r, callerOf(orgB, tenancy.OrgScopeSelf), original.Id, query, body)
		require.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		assert.JSONEq(t, notFoundBody, rr.Body.String())
	}
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1)
	assert.Empty(t, fixture.Take(t))

	m.setTenantStatus(t, orgA, store.TenantStatusActive)
	rr := correct(r, callerOf(orgA, tenancy.OrgScopeSelf), original.Id, "", body)
	require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
}

// A manager whose storage engine keeps no CDRs answers that it cannot correct them.
func TestCorrectCdrWithoutCdrs(t *testing.T) {
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	domainEvents := &events.OutboxEmitter{Store: m.engine, Orgs: m.scoper.Resolver, Clock: m.clock, Product: events.Product}
	srv, err := api.NewServer(m.engine, m.clock, nil, domainEvents, api.WithScoper(m.scoper), api.WithCdrs(nil))
	require.NoError(t, err)
	r := routerOf(t, srv, m.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})

	for _, cdrId := range []string{original.Id, unknownCdrId} {
		rr := correct(r, callerOf(orgA, tenancy.OrgScopeSelf), cdrId, "", `{"mode":"credit_only","reason":"charged by mistake"}`)
		require.Equal(t, http.StatusNotImplemented, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"status":"Not Implemented","error":"the storage engine of the manager does not keep CDRs"}`, rr.Body.String())
	}
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1)
}

// The requests of the operation as the spec describes them: a correction that the spec
// allows passes the validation of the requests, and one that it does not allow is refused
// before the operation runs.
func TestCorrectCdrRequestsMatchTheSpec(t *testing.T) {
	m := newMultiTenant(t)
	original := m.cdrOf(t, stationOfA, "tx-1")
	fixture := eventstest.New(m.engine, "", m.clock)
	engine := fixture.Engine(m.engine)
	srv, err := api.NewServer(engine, m.clock, nil, fixture.Events, api.WithScoper(m.scoper),
		api.WithCdrs(newCdrGenerator(engine, m.clock, fixture.Events, m.scoper)))
	require.NoError(t, err)
	caller := callerOf(orgA, tenancy.OrgScopeSelf)
	r := routerOf(t, srv, m.scoper, func(*http.Request) *tenancy.Principal { return caller })

	for name, body := range map[string]string{
		"an unknown mode":              `{"mode":"refund","reason":"r"}`,
		"no reason":                    `{"mode":"credit_only"}`,
		"a reason that is too long":    `{"mode":"credit_only","reason":"` + strings.Repeat("x", 256) + `"}`,
		"a negative amount":            `{"mode":"manual","reason":"r","components":{"energy":{"exclVat":-1}}}`,
		"a VAT above 100":              `{"mode":"manual","reason":"r","components":{"energy":{"exclVat":1,"vat":101}}}`,
		"an idle time that is no time": `{"mode":"rerate","reason":"r","idleStartedAt":"at noon"}`,
	} {
		rr := correct(r, nil, original.Id, "", body)
		require.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", name, rr.Body.String())
	}
	assert.Len(t, m.cdrsOfTransaction(t, stationOfA, "tx-1"), 1)

	for _, body := range []string{
		`{"mode":"rerate","reason":"it charged to the end","idleStartedAt":null}`,
		`{"mode":"rerate","reason":"idle counted too early","idleStartedAt":"2025-12-30T12:15:00Z","tariffVersion":1}`,
		`{"mode":"manual","reason":"agreed with the driver","remark":"ticket 4711","components":{"parking":{"exclVat":1.25,"vat":21},"flat":{"exclVat":0}}}`,
		`{"mode":"credit_only","reason":"charged by mistake"}`,
	} {
		cdrId := original.Id
		if stored := m.cdrsOfTransaction(t, stationOfA, "tx-1"); len(stored) > 1 {
			cdrId = stored[len(stored)-1].Id
		}
		rr := correct(r, nil, cdrId, "", body)
		require.Equal(t, http.StatusCreated, rr.Code, "%s: %s", body, rr.Body.String())
	}
}
