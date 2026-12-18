// SPDX-License-Identifier: Apache-2.0

package cdrs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// The session of the worked example: 11 kWh in an hour, then 100 minutes idle, of which
// 30 are free and 70 are charged as 5 steps. Its CDR has the price and the periods of the
// rating, and the place, the token and the tariff version of the session.
func TestGenerateTheCdrOfTheWorkedExample(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	rated, session, err := f.service.Rate(ctx, testStation, "tx-1", true)
	require.NoError(t, err)
	f.clock.SetTime(generationTime.Add(time.Hour))

	cdr := f.generate(t, testStation, "tx-1")

	// the first CDR of the transaction, in its org
	assert.Len(t, cdr.Id, 36)
	assert.Equal(t, strings.ReplaceAll(cdr.Id, "-", ""), cdr.OcpiId)
	assert.Len(t, cdr.OcpiId, 32)
	assert.Equal(t, testOrg, cdr.OrgId)
	assert.Equal(t, testStation, cdr.StationKey)
	assert.Equal(t, "tx-1", cdr.TransactionId)
	assert.Zero(t, cdr.Revision)
	assert.Equal(t, store.CdrFinancialTypeDebit, cdr.FinancialType)
	assert.Nil(t, cdr.CreditReferenceId)
	assert.Nil(t, cdr.Correction)
	assert.Equal(t, generationTime.Add(time.Hour), cdr.CreatedAt)
	assert.Equal(t, sessionStart, cdr.StartDateTime)
	assert.Equal(t, minute(160), cdr.EndDateTime)

	// the price of the rating: 5.80 without and 7.02 with VAT
	assert.Equal(t, "EUR", cdr.Currency)
	assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost)
	assert.Equal(t, price(t, "3.30", "3.99"), cdr.TotalEnergyCost)
	assert.Equal(t, price(t, "2.50", "3.03"), cdr.TotalParkingCost)
	assert.Equal(t, money.Price{}, cdr.TotalFixedCost)
	assert.Equal(t, money.Price{}, cdr.TotalTimeCost)
	assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
	assert.Equal(t, int64(9600), cdr.TotalTimeS)
	assert.Equal(t, int64(3600), cdr.TotalChargingS)
	assert.Equal(t, int64(6000), cdr.TotalParkingS)
	assert.False(t, cdr.Unpriced)
	assert.Nil(t, cdr.Remark)
	assert.Equal(t, rated.Breakdown.Total, cdr.TotalCost)
	assert.Equal(t, rated.Breakdown, breakdown(t, cdr))
	assert.Equal(t, rating.TimeBreakdown{
		TotalS: 6000, GraceS: 1800, BillableS: 4200, StepSizeS: 900, Steps: 5, Minutes: 100, Cost: price(t, "2.50", "3.03"),
	}, breakdown(t, cdr).Parking)

	// its periods: an hour of charging, the grace period, and the parking that is charged
	assert.Equal(t, rated.ChargingPeriods, periods(t, cdr))
	assert.Equal(t, []rating.ChargingPeriod{
		{StartDateTime: minute(0), TariffId: f.parking.Id, Dimensions: []rating.Dimension{
			{Type: rating.DimensionEnergy, Volume: 11}, {Type: rating.DimensionTime, Volume: 1}}},
		{StartDateTime: minute(60), TariffId: f.parking.Id, Dimensions: []rating.Dimension{{Type: rating.DimensionParkingTime, Volume: 0.5}}},
		{StartDateTime: minute(90), TariffId: f.parking.Id, Dimensions: []rating.Dimension{{Type: rating.DimensionParkingTime, Volume: 1.1667}}},
	}, periods(t, cdr))

	// what it was rated from, for rating it again
	input := ratingInput(t, cdr)
	assert.Equal(t, *session, input)
	again, err := f.service.Rater.Rate(f.parking.Id, cdr.Tariff, input)
	require.NoError(t, err)
	assert.Equal(t, rated, again)

	// the tariff version of the session, as it is stored
	assert.Equal(t, &f.parking.Id, cdr.TariffId)
	assert.Equal(t, ptr(1), cdr.TariffVersion)
	assert.Equal(t, ptr("connector"), cdr.TariffSource)
	version, err := f.engine.LookupTariffVersion(ctx, f.parking.Id, 1)
	require.NoError(t, err)
	require.NotNil(t, cdr.Tariff)
	assert.Equal(t, version.Elements, cdr.Tariff.Elements)
	assert.Equal(t, f.parking.Id, cdr.Tariff.TariffId)
	assert.Equal(t, 1, cdr.Tariff.Version)
	assert.Equal(t, "EUR", cdr.Tariff.Currency)
	assert.Equal(t, "user:alice", cdr.Tariff.CreatedBy)
	assert.Equal(t, version.CreatedAt, cdr.Tariff.CreatedAt)

	// where it took place, and whose location that is
	connector := f.evse.Connectors[0]
	assert.Equal(t, &store.CdrLocation{
		Id: "LOC-1", Name: ptr("Car park"), Address: "Calle Mayor 1", City: "Madrid", PostalCode: ptr("28013"), State: ptr("Madrid"),
		Country: "ESP", Latitude: "40.416775", Longitude: "-3.703790",
		EvseUid: f.evse.Id, EvseId: "ES*CCM*E1001*1", ConnectorId: "1",
		ConnectorStandard: "IEC_62196_T2", ConnectorFormat: "SOCKET", ConnectorPowerType: "AC_3_PHASE",
		TimeZone: "Europe/Madrid", StationId: "CP001", ExternalRefs: []string{"site-17"},
	}, cdr.Location)
	assert.Equal(t, &f.site.Id, cdr.LocationId)
	assert.Equal(t, &f.evse.Id, cdr.EvseUid)
	assert.Equal(t, &connector.Id, cdr.ConnectorUid)
	assert.Equal(t, ptr("party-a"), cdr.PartyRef)
	assert.Equal(t, ptr("ES"), cdr.CountryCode)
	assert.Equal(t, ptr("CCM"), cdr.PartyId)

	// for whom, and how it was measured
	assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"}, cdr.Token)
	assert.Equal(t, store.CdrAuthMethodAuthRequest, cdr.AuthMethod)
	assert.Nil(t, cdr.AuthorizationReference)
	assert.Equal(t, ptr("MTR-77"), cdr.MeterId)
	assert.Equal(t, ptr(int64(100_000)), cdr.MeterStartWh)
	assert.Equal(t, ptr(int64(111_000)), cdr.MeterStopWh)

	// the event, in the org of the CDR and about the CDR
	created := f.created(t)
	require.Len(t, created, 1)
	ev := created[0]
	assert.Equal(t, testOrg, ev.OrgId)
	assert.Equal(t, "urn:cpms:"+testOrg+":cdr/"+cdr.Id, ev.Subject)
	assert.Equal(t, events.DefaultActor, ev.Actor, "a CDR is made by the manager, not by its charge station")
	assert.Equal(t, generationTime.Add(time.Hour), ev.Time)
	assert.Equal(t, events.CdrCreatedData{
		CdrId: cdr.Id, OcpiId: cdr.OcpiId, Revision: 0, FinancialType: "DEBIT",
		PartyRef: ptr("party-a"), CountryCode: ptr("ES"), PartyId: ptr("CCM"),
		StationKey: testStation, StationId: "CP001", TransactionId: "tx-1",
		LocationId: &f.site.Id, EvseUid: &f.evse.Id,
		StartDateTime: sessionStart, EndDateTime: minute(160),
		Token:    events.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"},
		Currency: "EUR", TotalCost: price(t, "5.80", "7.02"), TotalEnergyKwh: 11, TotalParkingTimeH: 1.6667,
	}, eventstest.Data[events.CdrCreatedData](t, ev))
	assert.JSONEq(t, `{"excl_vat":5.8,"incl_vat":7.02}`, string(jsonField(t, ev.Data, "total_cost")))

	// nothing is done twice: the CDR that is there is returned as it is
	f.clock.SetTime(generationTime.Add(2 * time.Hour))
	second, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, cdr, second)
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
	assert.Empty(t, f.created(t), "no second event")
}

func jsonField(t *testing.T, document json.RawMessage, name string) json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(document, &fields))
	return fields[name]
}

// A transaction that was not analysed when it ended gets its analysis with its CDR, so
// that both say how long it was idle. An analysis that is there is left as it is.
func TestGenerateStoresAMissingAnalysis(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	require.Nil(t, f.transaction(t, testStation, "tx-1").Analysis)

	cdr := f.generate(t, testStation, "tx-1")

	analysis := f.transaction(t, testStation, "tx-1").Analysis
	require.NotNil(t, analysis)
	assert.Equal(t, ptr(minute(60)), analysis.IdleStartedAt)
	assert.Equal(t, int64(6000), analysis.IdleS)
	assert.Equal(t, generationTime, analysis.AnalysedAt)
	assert.Equal(t, int64(6000), cdr.TotalParkingS)
	assert.Equal(t, ptr(minute(60)), ratingInput(t, cdr).IdleStartedAt)

	// an analysis that was stored at the end of the transaction is what the CDR is made with
	f.chargeAndPark(t, "tx-2")
	stored := store.TransactionAnalysis{IdleStartedAt: ptr(minute(100)), IdleS: 3600, ChargingS: 6000, AnalysedAt: minute(161)}
	require.NoError(t, f.engine.SetTransactionAnalysis(ctx, testStation, "tx-2", stored))
	cdr = f.generate(t, testStation, "tx-2")
	assert.Equal(t, &stored, f.transaction(t, testStation, "tx-2").Analysis)
	assert.Equal(t, int64(3600), cdr.TotalParkingS)
	assert.Equal(t, int64(6000), cdr.TotalChargingS)

	// without an Analyzer nothing is analysed: the transaction has no idle time
	f.chargeAndPark(t, "tx-3")
	f.service.Analyzer = nil
	cdr = f.generate(t, testStation, "tx-3")
	assert.Nil(t, f.transaction(t, testStation, "tx-3").Analysis)
	assert.Zero(t, cdr.TotalParkingS)
	assert.Equal(t, int64(9600), cdr.TotalChargingS)
}

// A token that the token store does not have (a charge station that accepts any token, a
// session that started offline) is recorded by its UID, with the OCPI type that follows
// from its OCPP type and no issuer.
func TestGenerateTheTokenOfTheCdr(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)

	n := 0
	tokenOf := func(t *testing.T, idToken, tokenType string) store.CdrToken {
		t.Helper()
		n++
		id := "tx-" + string(rune('a'+n))
		f.startWith(t, testStation, id, 1, f.parking, 1, idToken, tokenType, false)
		f.stop(t, testStation, id, 60, 11000)
		return f.generate(t, testStation, id).Token
	}

	for ocppType, want := range map[string]string{
		"ISO14443":        "RFID", // also every id tag of OCPP 1.6
		"ISO15693":        "RFID",
		"KeyCode":         "RFID",
		"Local":           "RFID",
		"Central":         "APP_USER",
		"eMAID":           "OTHER",
		"MacAddress":      "OTHER",
		"NoAuthorization": "OTHER",
		"":                "OTHER",
		"Something":       "OTHER",
	} {
		assert.Equal(t, store.CdrToken{Uid: "DEADBEEF", Type: want, ContractId: "DEADBEEF"}, tokenOf(t, "DEADBEEF", ocppType), ocppType)
	}
	assert.Equal(t, store.CdrToken{Type: "OTHER"}, tokenOf(t, "", ""), "a transaction without a token")

	// the token of the org of the transaction, whatever its OCPP type
	assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"},
		tokenOf(t, testToken, "Central"))
	// a token of another org with the UID is not the token of the session
	require.NoError(t, f.engine.SetToken(ctx, &store.Token{
		OrgId: otherOrg, CountryCode: "DE", PartyId: "XYZ", Type: "APP_USER", Uid: "04OTHER", ContractId: "DE-XYZ-C1", Valid: true,
		CacheMode: store.CacheModeAlways,
	}))
	assert.Equal(t, store.CdrToken{Uid: "04OTHER", Type: "RFID", ContractId: "04OTHER"}, tokenOf(t, "04OTHER", "ISO14443"))
	// a stored token without a type gets the type of its OCPP type
	require.NoError(t, f.engine.SetToken(ctx, &store.Token{
		OrgId: testOrg, CountryCode: "ES", PartyId: "ABC", Uid: "04NOTYPE", ContractId: "ES-ABC-C2", Valid: true, CacheMode: store.CacheModeAlways,
	}))
	assert.Equal(t, store.CdrToken{Uid: "04NOTYPE", Type: "APP_USER", ContractId: "ES-ABC-C2", CountryCode: "ES", PartyId: "ABC"},
		tokenOf(t, "04NOTYPE", "Central"))

	// the token group of the token, and of a UID that starts with a token of a prefix group
	group := &store.TokenGroup{OrgId: testOrg, Name: "Fleet"}
	require.NoError(t, f.engine.CreateTokenGroup(ctx, group))
	require.NoError(t, f.engine.SetTokenGroup(ctx, testOrg, testToken, &group.Id))
	assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC", TokenGroupId: &group.Id},
		tokenOf(t, testToken, "ISO14443"))
	prefixes := &store.TokenGroup{OrgId: testOrg, Name: "Cards 04A1", PrefixMatch: true}
	require.NoError(t, f.engine.CreateTokenGroup(ctx, prefixes))
	require.NoError(t, f.engine.SetToken(ctx, &store.Token{
		OrgId: testOrg, CountryCode: "ES", PartyId: "ABC", Type: "RFID", Uid: "04A1", ContractId: "ES-ABC-C3", Valid: true, CacheMode: store.CacheModeAlways,
	}))
	require.NoError(t, f.engine.SetTokenGroup(ctx, testOrg, "04A1", &prefixes.Id))
	assert.Equal(t, store.CdrToken{Uid: "04A1B2C3D4", Type: "RFID", ContractId: "04A1B2C3D4", TokenGroupId: &prefixes.Id},
		tokenOf(t, "04A1B2C3D4", "ISO14443"))

	// the events have the token without its group
	created := f.created(t)
	last := eventstest.Data[events.CdrCreatedData](t, created[len(created)-1])
	assert.Equal(t, events.CdrToken{Uid: "04A1B2C3D4", Type: "RFID", ContractId: "04A1B2C3D4"}, last.Token)
}

// The place of a session is what the asset model of the org says: the EVSE and the
// connector of the transaction and their location, else the location of the charge
// station, else nothing.
func TestGenerateThePlaceOfTheCdr(t *testing.T) {
	ctx := context.Background()

	t.Run("a charge station that the asset model does not have", func(t *testing.T) {
		f := newFixture(t)
		f.charge(t, bareStation, "tx-1", f.parking)

		cdr := f.generate(t, bareStation, "tx-1")

		assert.Nil(t, cdr.Location)
		assert.Nil(t, cdr.LocationId)
		assert.Nil(t, cdr.EvseUid)
		assert.Nil(t, cdr.ConnectorUid)
		assert.Nil(t, cdr.PartyRef)
		assert.Nil(t, cdr.CountryCode)
		assert.Nil(t, cdr.PartyId)
		assert.Nil(t, cdr.MeterId)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), cdr.Remark)
		assert.Equal(t, "no asset mapping", cdrs.RemarkNoAssetMapping)
		// it is a CDR all the same, in the org of its transaction, rated in UTC
		assert.Equal(t, price(t, "3.30", "3.99"), cdr.TotalCost)
		assert.False(t, cdr.Unpriced)
		data := eventstest.Data[events.CdrCreatedData](t, f.created(t)[0])
		assert.Nil(t, data.PartyRef)
		assert.Nil(t, data.LocationId)
		assert.Nil(t, data.EvseUid)
		assert.Equal(t, "CP002", data.StationId)
	})

	t.Run("a registered charge station without a place", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.engine.SetChargeStationAuth(ctx, bareStation, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: testOrg}))
		require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, bareStation, &store.ChargeStationRuntimeDetails{OcppVersion: "1.6", MeterSerialNumber: ptr("MTR-2")}))
		f.charge(t, bareStation, "tx-1", f.parking)

		cdr := f.generate(t, bareStation, "tx-1")

		assert.Nil(t, cdr.Location)
		assert.Nil(t, cdr.PartyRef)
		assert.Equal(t, ptr("MTR-2"), cdr.MeterId, "the meter is known without a place")
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), cdr.Remark)
	})

	t.Run("a connector that the asset model does not have, at a charge station with a location", func(t *testing.T) {
		f := newFixture(t)
		f.start(t, testStation, "tx-1", 2, f.parking, 1)
		f.stop(t, testStation, "tx-1", 60, 11000)

		cdr := f.generate(t, testStation, "tx-1")

		assert.Equal(t, &store.CdrLocation{
			Id: "LOC-1", Name: ptr("Car park"), Address: "Calle Mayor 1", City: "Madrid", PostalCode: ptr("28013"), State: ptr("Madrid"),
			Country: "ESP", Latitude: "40.416775", Longitude: "-3.703790", TimeZone: "Europe/Madrid", StationId: "CP001",
			ExternalRefs: []string{"site-17"},
		}, cdr.Location, "the location of the charge station, without an EVSE and a connector")
		assert.Equal(t, &f.site.Id, cdr.LocationId)
		assert.Nil(t, cdr.EvseUid)
		assert.Nil(t, cdr.ConnectorUid)
		assert.Equal(t, ptr("party-a"), cdr.PartyRef)
		assert.Equal(t, ptr("ES"), cdr.CountryCode)
		assert.Equal(t, ptr(cdrs.RemarkNoEvse), cdr.Remark)
	})

	t.Run("a transaction that does not say where it ran (OCPP 2.0.1)", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, testStation, &store.ChargeStationRuntimeDetails{OcppVersion: "2.0.1"}))
		require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-1", testToken, "ISO14443",
			[]store.MeterValue{registerAt(0, 0, "Transaction.Begin")}, 0, false))
		require.NoError(t, f.engine.SetTransactionTariff(ctx, testStation, "tx-1", &f.parking.Id, ptr(1), "location"))
		require.NoError(t, f.engine.EndTransaction(ctx, testStation, "tx-1", testToken, "ISO14443",
			[]store.MeterValue{registerAt(60, 11000, "Transaction.End")}, 1))

		cdr := f.generate(t, testStation, "tx-1")

		require.NotNil(t, cdr.Location)
		assert.Equal(t, "LOC-1", cdr.Location.Id)
		assert.Empty(t, cdr.Location.EvseUid)
		assert.Equal(t, &f.site.Id, cdr.LocationId)
		assert.Nil(t, cdr.EvseUid)
		assert.Equal(t, ptr("party-a"), cdr.PartyRef)
		assert.Equal(t, ptr(cdrs.RemarkNoEvse), cdr.Remark)
		assert.Nil(t, cdr.MeterId, "the charge station reported no meter")
		assert.Equal(t, sessionStart, cdr.StartDateTime, "the times of the first and the last meter value")
		assert.Equal(t, minute(60), cdr.EndDateTime)
		assert.Nil(t, cdr.MeterStartWh)
		assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
		assert.Equal(t, price(t, "3.30", "3.99"), cdr.TotalCost)
	})

	t.Run("the EVSE and the connector that an OCPP 2.0.1 transaction names", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, testStation, &store.ChargeStationRuntimeDetails{OcppVersion: "2.0.1"}))
		second := &store.AssetConnector{EvseUid: f.evse.Id, OcppConnectorId: 2, Standard: "IEC_62196_T2_COMBO", Format: "CABLE", PowerType: "DC",
			MaxVoltage: 800, MaxAmperage: 200}
		require.NoError(t, f.engine.CreateAssetConnector(ctx, second))
		f.start(t, testStation, "tx-1", 1, f.parking, 1)
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{EvseId: ptr(1), ConnectorId: ptr(2)}))
		f.stop(t, testStation, "tx-1", 60, 11000)

		cdr := f.generate(t, testStation, "tx-1")

		assert.Equal(t, &f.evse.Id, cdr.EvseUid)
		assert.Equal(t, &second.Id, cdr.ConnectorUid)
		assert.Equal(t, "2", cdr.Location.ConnectorId)
		assert.Equal(t, "IEC_62196_T2_COMBO", cdr.Location.ConnectorStandard)
		assert.Equal(t, "CABLE", cdr.Location.ConnectorFormat)
		assert.Equal(t, "DC", cdr.Location.ConnectorPowerType)
		assert.Nil(t, cdr.Remark)

		// a connector that the EVSE does not have: the EVSE alone
		f.start(t, testStation, "tx-2", 1, f.parking, 1)
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-2", &store.TransactionDetails{EvseId: ptr(1), ConnectorId: ptr(3)}))
		f.stop(t, testStation, "tx-2", 60, 11000)
		cdr = f.generate(t, testStation, "tx-2")
		assert.Equal(t, &f.evse.Id, cdr.EvseUid)
		assert.Nil(t, cdr.ConnectorUid)
		assert.Empty(t, cdr.Location.ConnectorId)
		assert.Equal(t, "ES*CCM*E1001*1", cdr.Location.EvseId)
		assert.Nil(t, cdr.Remark)
	})

	t.Run("a charge station whose OCPP version is not known", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, testStation, &store.ChargeStationRuntimeDetails{OcppVersion: "1.5"}))
		f.charge(t, testStation, "tx-1", f.parking)

		cdr := f.generate(t, testStation, "tx-1")

		assert.Equal(t, &f.evse.Id, cdr.EvseUid, "the EVSE id of a transaction names the EVSE for every version")
		assert.Nil(t, cdr.ConnectorUid, "which connector the transaction names depends on the version")
		assert.Equal(t, "ES*CCM*E1001*1", cdr.Location.EvseId)
		assert.Nil(t, cdr.Remark)
	})

	t.Run("a location whose party the org does not have", func(t *testing.T) {
		f := newFixture(t)
		tenant, err := f.engine.GetTenant(ctx, testOrg)
		require.NoError(t, err)
		tenant.Parties = []store.TenantParty{{Id: "party-b", Role: "CPO", CountryCode: "ES", PartyId: "OTH"}}
		require.NoError(t, f.engine.PutTenant(ctx, tenant))
		f.charge(t, testStation, "tx-1", f.parking)

		cdr := f.generate(t, testStation, "tx-1")

		assert.Equal(t, ptr("party-a"), cdr.PartyRef, "the party of the location, by its reference")
		assert.Nil(t, cdr.CountryCode)
		assert.Nil(t, cdr.PartyId)
		assert.NotNil(t, cdr.Location)
		assert.Nil(t, cdr.Remark)
	})

	t.Run("an org that is no tenant, and a generator without a party resolver", func(t *testing.T) {
		f := newFixture(t)
		f.generator.Parties = partiesStub{err: store.ErrNotFound}
		f.charge(t, testStation, "tx-1", f.parking)
		cdr := f.generate(t, testStation, "tx-1")
		assert.Equal(t, ptr("party-a"), cdr.PartyRef)
		assert.Nil(t, cdr.CountryCode)

		f.generator.Parties = nil
		f.charge(t, testStation, "tx-2", f.parking)
		cdr = f.generate(t, testStation, "tx-2")
		assert.Equal(t, ptr("party-a"), cdr.PartyRef)
		assert.Nil(t, cdr.PartyId)

		// ids that are not those of an OCPP party are left out
		f.generator.Parties = partiesStub{countryCode: "ESP", partyId: "CCM"}
		f.charge(t, testStation, "tx-3", f.parking)
		cdr = f.generate(t, testStation, "tx-3")
		assert.Nil(t, cdr.CountryCode)
		assert.Nil(t, cdr.PartyId)
		f.generator.Parties = partiesStub{countryCode: "ES", partyId: "LONG"}
		f.charge(t, testStation, "tx-4", f.parking)
		cdr = f.generate(t, testStation, "tx-4")
		assert.Nil(t, cdr.CountryCode)
		assert.Nil(t, cdr.PartyId)
	})
}

// A place that is half there: a location that the asset model does not have any more, a
// location without a party, and a charge station that is registered without an org.
func TestGenerateThePlaceOfTheCdrFromWhatIsThere(t *testing.T) {
	ctx := context.Background()

	t.Run("a location that is not there", func(t *testing.T) {
		f := newFixture(t)
		f.charge(t, testStation, "tx-1", f.parking)
		f.generator.Assets = locationFailing{AssetStore: f.engine}

		cdr := f.generate(t, testStation, "tx-1")

		assert.Nil(t, cdr.Location)
		assert.Nil(t, cdr.EvseUid)
		assert.Nil(t, cdr.PartyRef)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), cdr.Remark)
	})

	t.Run("a location without a party", func(t *testing.T) {
		f := newFixture(t)
		f.site.PartyRef = ""
		require.NoError(t, f.engine.UpdateAssetLocation(ctx, f.site))
		f.generator.Parties = partiesStub{countryCode: "ES", partyId: "CCM"}
		f.charge(t, testStation, "tx-1", f.parking)

		cdr := f.generate(t, testStation, "tx-1")

		require.NotNil(t, cdr.Location)
		assert.Nil(t, cdr.PartyRef, "no party, and none is asked for")
		assert.Nil(t, cdr.CountryCode)
		assert.Nil(t, cdr.PartyId)
		assert.Nil(t, cdr.Remark)
	})

	t.Run("a charge station that is registered without an org", func(t *testing.T) {
		f := newFixture(t)
		// its records belong to the legacy org, which is not an org of its own: they are
		// records of the org that the resolver gives the charge station
		require.NoError(t, f.engine.SetChargeStationAuth(ctx, bareStation, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth}))
		record, err := f.engine.LookupChargeStation(ctx, bareStation)
		require.NoError(t, err)
		require.Equal(t, store.LegacyOrgId, record.OrgId)
		f.charge(t, bareStation, "tx-1", f.parking)

		cdr := f.generate(t, bareStation, "tx-1")

		assert.Equal(t, testOrg, cdr.OrgId)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), cdr.Remark, "not a charge station of another org")
	})
}

type partiesStub struct {
	countryCode, partyId string
	err                  error
}

func (p partiesStub) ResolveParty(context.Context, string, string) (string, string, error) {
	return p.countryCode, p.partyId, p.err
}

// A CDR belongs to the org of its transaction. When the charge station has moved to
// another org since, the CDR is still made for the org of the session, with what that org
// still has: its token and its tariff version. The location, the EVSE and the connector
// are records of the new org by now, so the CDR has no location and no party.
func TestGenerateForAChargeStationThatMovedToAnotherOrg(t *testing.T) {
	ctx := context.Background()
	for name, moveLocation := range map[string]bool{"with its location": true, "to a location of the other org": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.chargeAndPark(t, "tx-1")
			require.NoError(t, f.engine.PutTenant(ctx, &store.Tenant{
				OrgId: otherOrg, Path: store.OrgPathLabel(otherOrg), Slug: "tenant-b", OrgKey: "bbbb", Hostnames: []string{"b.example"},
				Parties: []store.TenantParty{{Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "OTH"}},
			}))
			params := store.TransferParams{StationKey: testStation, FromOrgId: testOrg, ToOrgId: otherOrg}
			if moveLocation {
				params.MoveLocation, params.TargetPartyRef = true, ptr("party-b")
			} else {
				target := &store.AssetLocation{OrgId: otherOrg, PartyRef: "party-b", OcpiId: "LOC-B", Address: "Hauptstrasse 1", City: "Berlin",
					Country: "DEU", Latitude: "52.520008", Longitude: "13.404954", TimeZone: "Europe/Berlin"}
				require.NoError(t, f.engine.CreateAssetLocation(ctx, target))
				params.TargetLocationId = &target.Id
			}
			_, err := f.engine.TransferChargeStation(ctx, params)
			require.NoError(t, err)
			require.Equal(t, testOrg, f.transaction(t, testStation, "tx-1").OrgId, "the transaction stays with its org")
			// the org of the charge station is the other org now
			f.generator.Orgs = events.StaticOrgResolver{OrgId: otherOrg}

			cdr := f.generate(t, testStation, "tx-1")

			assert.Equal(t, testOrg, cdr.OrgId)
			assert.Nil(t, cdr.Location)
			assert.Nil(t, cdr.LocationId)
			assert.Nil(t, cdr.EvseUid)
			assert.Nil(t, cdr.ConnectorUid)
			assert.Nil(t, cdr.PartyRef)
			assert.Nil(t, cdr.CountryCode)
			assert.Nil(t, cdr.PartyId)
			assert.Equal(t, ptr(cdrs.RemarkOtherOrg), cdr.Remark)
			// what the org of the session still has, and what the hardware says
			assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"}, cdr.Token)
			assert.Equal(t, &f.parking.Id, cdr.TariffId)
			require.NotNil(t, cdr.Tariff)
			assert.Equal(t, ptr("MTR-77"), cdr.MeterId)
			assert.Equal(t, sessionStart, cdr.StartDateTime)
			assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
			assert.False(t, cdr.Unpriced)
			if moveLocation {
				// the location is still in Madrid: the session is rated on its clock
				assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost)
			}

			created := f.created(t)
			require.Len(t, created, 1)
			assert.Equal(t, testOrg, created[0].OrgId, "the event is emitted in the org of the CDR")
			assert.Equal(t, "urn:cpms:"+testOrg+":cdr/"+cdr.Id, created[0].Subject)
			listed, _, err := f.engine.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{otherOrg}, IncludeFree: true})
			require.NoError(t, err)
			assert.Empty(t, listed, "the new org of the charge station has no CDR of the session")
		})
	}
}

// A transaction of the legacy org is not a transaction of an org of its own: its CDR
// belongs to the org of its charge station, as its events do.
func TestGenerateForATransactionOfTheLegacyOrg(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	// a charge station that is not registered: its transactions get the legacy org
	f.charge(t, bareStation, "tx-1", f.parking)
	require.Equal(t, store.LegacyOrgId, f.transaction(t, bareStation, "tx-1").OrgId)

	cdr := f.generate(t, bareStation, "tx-1")
	assert.Equal(t, testOrg, cdr.OrgId, "the org that the resolver gives the charge station")
	assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"}, cdr.Token,
		"the token of that org")
	assert.Equal(t, testOrg, f.created(t)[0].OrgId)

	// without a resolver, and with one that knows no org, the CDR is one of the legacy org
	f.charge(t, bareStation, "tx-2", f.parking)
	f.generator.Orgs = nil
	cdr = f.generate(t, bareStation, "tx-2")
	assert.Equal(t, store.LegacyOrgId, cdr.OrgId)
	assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: testToken}, cdr.Token)
	assert.Equal(t, store.LegacyOrgId, f.created(t)[0].OrgId)

	// a resolver that fails fails the CDR
	f.charge(t, bareStation, "tx-3", f.parking)
	f.generator.Orgs = failingOrgs{}
	_, err := f.generator.GenerateForTransaction(ctx, bareStation, "tx-3")
	require.ErrorIs(t, err, errStore)
	assert.Empty(t, f.cdrsOf(t, bareStation, "tx-3"))

	// the org of a transaction that has one is never asked for
	f.charge(t, testStation, "tx-4", f.parking)
	cdr = f.generate(t, testStation, "tx-4")
	assert.Equal(t, testOrg, cdr.OrgId)
}

var errStore = errors.New("the store is down")

type failingOrgs struct{}

func (failingOrgs) OrgIdForStation(context.Context, string) (string, error) {
	return "", errStore
}

// A transaction without a tariff has a CDR too. Without a price for such transactions it
// says what happened at no cost and is marked unpriced; with one it has that price.
func TestGenerateForATransactionWithoutATariff(t *testing.T) {
	f := newFixture(t)
	f.generator.Currency = "SEK"
	f.start(t, testStation, "tx-1", 1, nil, 0)
	f.readings(t, testStation, "tx-1", 30, 5500, 60, 11000, 90, 11000, 120, 11000)
	f.stop(t, testStation, "tx-1", 160, 11000)

	cdr := f.generate(t, testStation, "tx-1")

	assert.True(t, cdr.Unpriced)
	assert.Equal(t, money.Price{}, cdr.TotalCost)
	assert.Equal(t, money.Price{}, cdr.TotalEnergyCost)
	assert.Equal(t, money.Price{}, cdr.TotalParkingCost)
	assert.Equal(t, "SEK", cdr.Currency, "the currency of the CDRs of the transactions without a price")
	assert.Nil(t, cdr.TariffId)
	assert.Nil(t, cdr.TariffVersion)
	assert.Nil(t, cdr.Tariff)
	assert.Equal(t, ptr("none"), cdr.TariffSource)
	assert.Nil(t, cdr.Remark)
	// what happened in it
	assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
	assert.Equal(t, int64(9600), cdr.TotalTimeS)
	assert.Equal(t, int64(3600), cdr.TotalChargingS)
	assert.Equal(t, int64(6000), cdr.TotalParkingS)
	assert.Equal(t, []rating.ChargingPeriod{
		{StartDateTime: minute(0), Dimensions: []rating.Dimension{{Type: rating.DimensionEnergy, Volume: 11}, {Type: rating.DimensionTime, Volume: 1}}},
		{StartDateTime: minute(60), Dimensions: []rating.Dimension{{Type: rating.DimensionParkingTime, Volume: 1.6667}}},
	}, periods(t, cdr))
	assert.Equal(t, int64(11000), breakdown(t, cdr).Energy.Wh)
	assert.Equal(t, ptr(minute(160)), ratingInput(t, cdr).Stop)
	assert.NotNil(t, cdr.Location, "the place is known all the same")
	data := eventstest.Data[events.CdrCreatedData](t, f.created(t)[0])
	assert.True(t, data.Unpriced)
	assert.Equal(t, "SEK", data.Currency)
	assert.Equal(t, 11.0, data.TotalEnergyKwh)
	assert.Equal(t, 1.6667, data.TotalParkingTimeH)

	// a generator that names no currency has the default one
	f.generator.Currency = ""
	f.start(t, testStation, "tx-2", 1, nil, 0)
	f.stop(t, testStation, "tx-2", 60, 11000)
	assert.Equal(t, "EUR", f.generate(t, testStation, "tx-2").Currency)

	// the price of the manager for the transactions without a tariff: 0.25 per kWh, no VAT
	f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.25")}
	f.generator.Currency = "SEK"
	f.start(t, testStation, "tx-3", 1, nil, 0)
	f.stop(t, testStation, "tx-3", 60, 11000)
	cdr = f.generate(t, testStation, "tx-3")
	assert.False(t, cdr.Unpriced)
	assert.Equal(t, "EUR", cdr.Currency, "the currency of the price")
	assert.Equal(t, price(t, "2.75", "2.75"), cdr.TotalCost)
	assert.Nil(t, cdr.TariffId)
	assert.Nil(t, cdr.TariffVersion)
	assert.Equal(t, &store.TariffVersion{Currency: "EUR", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
		{Type: store.PriceComponentEnergy, Price: amount(t, "0.25"), StepSize: 1},
	}}}}, cdr.Tariff, "the price that it was rated with")
}

// A session with 0 kWh, and one that costs nothing, get their CDR like any other.
func TestGenerateForASessionWithoutEnergyOrCost(t *testing.T) {
	f := newFixture(t)
	f.start(t, testStation, "tx-1", 1, f.parking, 1)
	f.stop(t, testStation, "tx-1", 10, 0)

	cdr := f.generate(t, testStation, "tx-1")

	assert.Zero(t, cdr.TotalEnergyWh)
	assert.Equal(t, money.Price{}, cdr.TotalCost)
	assert.False(t, cdr.Unpriced, "it has a price, which is nothing")
	assert.Equal(t, int64(600), cdr.TotalTimeS)
	assert.Equal(t, &f.parking.Id, cdr.TariffId)
	assert.Len(t, f.created(t), 1)

	// a session without a duration
	f.start(t, testStation, "tx-2", 1, f.parking, 1)
	f.stop(t, testStation, "tx-2", 0, 0)
	cdr = f.generate(t, testStation, "tx-2")
	assert.Zero(t, cdr.TotalTimeS)
	assert.Equal(t, cdr.StartDateTime, cdr.EndDateTime)
	assert.False(t, cdr.Unpriced)
}

// How a session was authorised: by the charge station on its own when the transaction is
// one that took place offline, by a command when a remote start began it, and by asking
// the CSMS otherwise.
func TestGenerateTheAuthMethodOfTheCdr(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	end := func(id string, offline bool) {
		f.startWith(t, testStation, id, 1, f.parking, 1, testToken, "ISO14443", offline)
		f.stop(t, testStation, id, 60, 11000)
	}
	// remoteStart stores a remote start that began the transaction of the charge station
	remoteStart := func(station, transactionId string) {
		id := "0193b2c7-0000-7000-8000-" + strings.Repeat("0", 11) + string(rune('0'+len(transactionId)%10))
		command := &store.Command{
			Id: id, OrgId: testOrg, StationKey: station, OcppVersion: "ocpp1.6", Action: "RemoteStartTransaction",
			Payload: json.RawMessage(`{"idTag":"RFID0001"}`), Status: store.CommandStatusQueued, CreatedAt: sessionStart, ExpiresAt: minute(5),
		}
		require.NoError(t, f.engine.CreateCommand(ctx, command))
		progress, err := json.Marshal(commands.Progress{State: commands.ProgressTransactionStarted, TransactionId: transactionId})
		require.NoError(t, err)
		stored, err := f.engine.SetCommandProgress(ctx, id, progress, sessionStart, nil)
		require.NoError(t, err)
		require.NotNil(t, stored)
	}

	end("tx-1", false)
	assert.Equal(t, store.CdrAuthMethodAuthRequest, f.generate(t, testStation, "tx-1").AuthMethod)

	end("tx-22", true)
	assert.Equal(t, store.CdrAuthMethodWhitelist, f.generate(t, testStation, "tx-22").AuthMethod)

	end("tx-333", false)
	remoteStart(testStation, "tx-333")
	assert.Equal(t, store.CdrAuthMethodCommand, f.generate(t, testStation, "tx-333").AuthMethod)

	// a remote start of the transaction with the same id at another charge station is not one of this transaction
	end("tx-4444", false)
	remoteStart(bareStation, "tx-4444")
	assert.Equal(t, store.CdrAuthMethodAuthRequest, f.generate(t, testStation, "tx-4444").AuthMethod)

	// a transaction that took place offline was not authorised by the command that asked for it
	end("tx-55555", true)
	remoteStart(testStation, "tx-55555")
	assert.Equal(t, store.CdrAuthMethodWhitelist, f.generate(t, testStation, "tx-55555").AuthMethod)

	// without a command store no command is known
	f.generator.Commands = nil
	end("tx-666666", false)
	remoteStart(testStation, "tx-666666")
	assert.Equal(t, store.CdrAuthMethodAuthRequest, f.generate(t, testStation, "tx-666666").AuthMethod)
}

// The tariff of a CDR is the version that the session started under: a tariff that got a
// new version since, or was deleted, changes neither the price nor what the CDR keeps.
func TestGenerateWithTheTariffVersionOfTheStart(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	require.NoError(t, f.engine.AddTariffVersion(ctx, f.parking.Id, 1, energyVersion(t, "0.99")))

	cdr := f.generate(t, testStation, "tx-1")

	assert.Equal(t, ptr(1), cdr.TariffVersion)
	assert.Equal(t, 1, cdr.Tariff.Version)
	assert.Equal(t, parkingVersion(t).Elements, cdr.Tariff.Elements)
	assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost)

	// a session that started under the new version has that one
	f.start(t, testStation, "tx-2", 1, f.parking, 2)
	f.stop(t, testStation, "tx-2", 60, 11000)
	require.NoError(t, f.engine.DeleteAssetEvse(ctx, f.evse.Id))
	require.NoError(t, f.engine.DeleteTariff(ctx, f.parking.Id))
	cdr = f.generate(t, testStation, "tx-2")
	assert.Equal(t, ptr(2), cdr.TariffVersion)
	assert.Equal(t, energyVersion(t, "0.99").Elements, cdr.Tariff.Elements)
	assert.Equal(t, price(t, "10.89", "10.89"), cdr.TotalCost)
}

// A transaction whose record does not describe a session that can be rated gets a CDR
// without costs, marked unpriced, that says why: every transaction that ends gets a CDR,
// which a correction can put right. Nothing is tried again and again.
func TestGenerateForATransactionThatCannotBeRated(t *testing.T) {
	ctx := context.Background()

	t.Run("it ends before its start", func(t *testing.T) {
		f := newFixture(t)
		// a stop of a transaction that the manager never saw start: the transaction is
		// recorded when its stop arrives, and that is its start
		arrived := minute(200)
		require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-1", testToken, "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{StartedAt: &arrived, EvseId: ptr(1), ConnectorId: ptr(1)}))
		require.NoError(t, f.engine.SetTransactionTariff(ctx, testStation, "tx-1", &f.parking.Id, ptr(1), "connector"))
		f.stop(t, testStation, "tx-1", 160, 11000)
		_, _, err := f.service.Rate(ctx, testStation, "tx-1", true)
		require.Error(t, err, "the rating refuses it")

		cdr := f.generate(t, testStation, "tx-1")

		assert.True(t, cdr.Unpriced)
		assert.Equal(t, ptr("not rated: the transaction ends before its start"), cdr.Remark)
		assert.Equal(t, money.Price{}, cdr.TotalCost)
		assert.Equal(t, arrived, cdr.StartDateTime, "the times as they are recorded")
		assert.Equal(t, minute(160), cdr.EndDateTime)
		assert.Zero(t, cdr.TotalTimeS)
		assert.Zero(t, cdr.TotalChargingS)
		assert.Zero(t, cdr.TotalParkingS)
		assert.Equal(t, int64(11000), cdr.TotalEnergyWh, "the energy that its record has")
		assert.Empty(t, periods(t, cdr))
		assert.JSONEq(t, `[]`, string(cdr.ChargingPeriods))
		assert.Equal(t, "EUR", cdr.Currency, "the currency of its tariff")
		// the tariff that it would have been rated with, for a correction
		assert.Equal(t, &f.parking.Id, cdr.TariffId)
		assert.Equal(t, ptr(1), cdr.TariffVersion)
		require.NotNil(t, cdr.Tariff)
		input := ratingInput(t, cdr)
		assert.Equal(t, arrived, input.Start)
		assert.Equal(t, ptr(minute(160)), input.Stop)
		assert.Equal(t, ptr(11000.0), input.TotalEnergyWh)
		// the place and the token are those of any CDR
		assert.NotNil(t, cdr.Location)
		assert.Equal(t, ptr("party-a"), cdr.PartyRef)
		assert.Equal(t, "RFID", cdr.Token.Type)

		created := f.created(t)
		require.Len(t, created, 1)
		assert.True(t, eventstest.Data[events.CdrCreatedData](t, created[0]).Unpriced)
		// and that is the end of it
		again, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
		require.NoError(t, err)
		assert.Equal(t, cdr, again)
		assert.Empty(t, f.created(t))
	})

	t.Run("it ends before its start, without a tariff and at a place that is not known", func(t *testing.T) {
		f := newFixture(t)
		arrived := minute(200)
		require.NoError(t, f.engine.CreateTransaction(ctx, bareStation, "tx-1", "", "", nil, 0, false))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, bareStation, "tx-1", &store.TransactionDetails{StartedAt: &arrived}))
		require.NoError(t, f.engine.EndTransaction(ctx, bareStation, "tx-1", "", "", []store.MeterValue{registerAt(160, 11000, "Transaction.End")}, 1))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, bareStation, "tx-1", &store.TransactionDetails{
			StoppedAt: ptr(minute(160)), MeterStopWh: ptr(int64(111_000)),
		}))

		cdr := f.generate(t, bareStation, "tx-1")

		assert.True(t, cdr.Unpriced)
		assert.Equal(t, ptr("no asset mapping; not rated: the transaction ends before its start"), cdr.Remark)
		assert.Zero(t, cdr.TotalEnergyWh, "its record has no energy: the meter start is not known")
		assert.Equal(t, ptr(int64(111_000)), cdr.MeterStopWh)
		assert.Nil(t, cdr.MeterStartWh)
		assert.Nil(t, cdr.Tariff)
		assert.Equal(t, "EUR", cdr.Currency)
		assert.Equal(t, store.CdrToken{Type: "OTHER"}, cdr.Token)
	})

	t.Run("its start is not known", func(t *testing.T) {
		f := newFixture(t)
		// ended with a stop time, and without a start or a meter value to tell it from
		require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-1", testToken, "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.EndTransaction(ctx, testStation, "tx-1", testToken, "ISO14443", nil, 1))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{StoppedAt: ptr(minute(160))}))

		cdr := f.generate(t, testStation, "tx-1")

		assert.True(t, cdr.Unpriced)
		assert.Equal(t, ptr("no EVSE in the asset model; not rated: the start of the transaction is not known"), cdr.Remark)
		assert.Equal(t, minute(160), cdr.StartDateTime, "its end stands in for its start")
		assert.Equal(t, minute(160), cdr.EndDateTime)
		assert.Zero(t, cdr.TotalTimeS)
		assert.Nil(t, f.transaction(t, testStation, "tx-1").Analysis, "nothing to analyse")
	})
}

// What has not ended, or does not exist, has no CDR.
func TestGenerateOnlyForEndedTransactions(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.start(t, testStation, "tx-running", 1, f.parking, 1)
	f.readings(t, testStation, "tx-running", 30, 5500)

	cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-running")
	require.ErrorIs(t, err, store.ErrInvalidState)
	assert.Nil(t, cdr)
	assert.ErrorContains(t, err, "generate the CDR of transaction aaaa.CP001/tx-running")

	cdr, err = f.generator.GenerateForTransaction(ctx, testStation, "tx-none")
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Nil(t, cdr)

	// the same id at another charge station is another transaction
	f.charge(t, testStation, "tx-1", f.parking)
	cdr, err = f.generator.GenerateForTransaction(ctx, bareStation, "tx-1")
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Nil(t, cdr)

	// without an Analyzer the answers are the same
	f.service.Analyzer = nil
	_, err = f.generator.GenerateForTransaction(ctx, testStation, "tx-running")
	require.ErrorIs(t, err, store.ErrInvalidState)
	_, err = f.generator.GenerateForTransaction(ctx, testStation, "tx-none")
	require.ErrorIs(t, err, store.ErrNotFound)

	assert.Empty(t, f.created(t))
	listed, _, err := f.engine.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{testOrg, store.LegacyOrgId}, IncludeFree: true})
	require.NoError(t, err)
	assert.Empty(t, listed)
}

// The CDR and its event are stored together or not at all.
func TestGenerateStoresTheCdrAndItsEventTogether(t *testing.T) {
	ctx := context.Background()

	t.Run("an event that cannot be stored leaves no CDR", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		f.events.Events.Err = errStore

		cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")

		require.ErrorIs(t, err, errStore)
		assert.Nil(t, cdr)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))
		assert.Empty(t, f.created(t))

		// the next attempt makes both
		f.events.Events.Err = nil
		cdr = f.generate(t, testStation, "tx-1")
		created := f.created(t)
		require.Len(t, created, 1)
		assert.Equal(t, cdr.Id, eventstest.Data[events.CdrCreatedData](t, created[0]).CdrId)
	})

	t.Run("a CDR that cannot be stored leaves no event", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		f.generator.Cdrs = failingCdrs{CdrStore: f.engine, createErr: errStore}

		cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")

		require.ErrorIs(t, err, errStore)
		assert.Nil(t, cdr)
		assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))
		assert.Empty(t, f.created(t))
	})

	t.Run("in one database transaction", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		cdrStore := &recordingCdrs{CdrStore: f.engine}
		f.generator.Cdrs = cdrStore

		f.generate(t, testStation, "tx-1")

		assert.Equal(t, []bool{true}, cdrStore.createdInTx, "the CDR is created in a database transaction")
		assert.Zero(t, f.events.Events.OutsideTx(), "and so is its event")
		assert.Len(t, f.created(t), 1)
	})

	t.Run("without a transactor and an emitter", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		f.generator.Tx, f.generator.Events = nil, nil

		f.generate(t, testStation, "tx-1")

		assert.Empty(t, f.created(t))
	})
}

// failingCdrs is a CDR store that cannot create a CDR.
type failingCdrs struct {
	store.CdrStore
	createErr error
}

func (c failingCdrs) CreateCdr(context.Context, *store.Cdr) error {
	return c.createErr
}

// recordingCdrs notes whether each CDR was created in a database transaction of the
// fixture.
type recordingCdrs struct {
	store.CdrStore
	createdInTx []bool
}

func (c *recordingCdrs) CreateCdr(ctx context.Context, cdr *store.Cdr) error {
	c.createdInTx = append(c.createdInTx, eventstest.InTx(ctx))
	return c.CdrStore.CreateCdr(ctx, cdr)
}

// lateCdrs is a CDR store in which the CDR of a transaction appears between the look for
// it and its creation: someone else made it in the meantime.
type lateCdrs struct {
	store.CdrStore
	other *store.Cdr
	// lists counts the looks for the CDRs of a transaction
	lists int
}

func (c *lateCdrs) ListCdrsForTransaction(ctx context.Context, stationKey, transactionId string) ([]*store.Cdr, error) {
	c.lists++
	if c.lists == 1 {
		return nil, nil
	}
	return c.CdrStore.ListCdrsForTransaction(ctx, stationKey, transactionId)
}

func (c *lateCdrs) CreateCdr(ctx context.Context, cdr *store.Cdr) error {
	if c.other == nil {
		// the other one is stored first
		other := *cdr
		other.Id, other.OcpiId = "", ""
		other.Remark = ptr("made by someone else")
		if err := c.CdrStore.CreateCdr(ctx, &other); err != nil {
			return err
		}
		c.other = &other
	}
	return c.CdrStore.CreateCdr(ctx, cdr)
}

// The end of a transaction and the sweep can make the CDR of a transaction at the same
// time: one of them stores it, and the other one returns that CDR and emits nothing.
func TestGenerateWhenSomeoneElseMadeTheCdrInTheMeantime(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	late := &lateCdrs{CdrStore: f.engine}
	f.generator.Cdrs = late

	cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")

	require.NoError(t, err)
	require.NotNil(t, late.other)
	assert.Equal(t, late.other, cdr, "the CDR that was stored first")
	assert.Equal(t, ptr("made by someone else"), cdr.Remark)
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1, "the transaction has one CDR")
	assert.Empty(t, f.created(t), "the one that lost emits no event")

	// an id that is taken is not a CDR of the transaction: that is an error
	f.chargeAndPark(t, "tx-2")
	f.generator.Cdrs = failingCdrs{CdrStore: f.engine, createErr: store.ErrAlreadyExists}
	_, err = f.generator.GenerateForTransaction(ctx, testStation, "tx-2")
	require.ErrorIs(t, err, store.ErrAlreadyExists)
	assert.Empty(t, f.created(t))
}

// failing is a store of which every method fails that the Generator reads from.
type failing struct {
	store.Engine
	err error
}

func (s failing) LookupTokenForOrg(context.Context, string, string) (*store.Token, error) {
	return nil, s.err
}

func (s failing) FindTokenGroupForUid(context.Context, string, string) (*store.TokenGroup, error) {
	return nil, s.err
}

func (s failing) LookupAssetEvseByOcpp(context.Context, string, int) (*store.AssetEvse, error) {
	return nil, s.err
}

func (s failing) LookupAssetLocation(context.Context, string) (*store.AssetLocation, error) {
	return nil, s.err
}

func (s failing) LookupChargeStation(context.Context, string) (*store.ChargeStation, error) {
	return nil, s.err
}

func (s failing) ListCommands(context.Context, store.CommandFilter) ([]*store.Command, int, error) {
	return nil, 0, s.err
}

func (s failing) ListCdrsForTransaction(context.Context, string, string) ([]*store.Cdr, error) {
	return nil, s.err
}

// locationFailing fails only the read of the location: the EVSE is found.
type locationFailing struct {
	store.AssetStore
	err error
}

func (s locationFailing) LookupAssetLocation(context.Context, string) (*store.AssetLocation, error) {
	return nil, s.err
}

// A store that fails makes no CDR: a CDR is not written without something that could not
// be read. The transaction keeps no CDR, and a later attempt makes it.
func TestGenerateFailsWhenAStoreFails(t *testing.T) {
	ctx := context.Background()
	for name, breakIt := range map[string]func(f *fixture, s failing){
		"the tokens":       func(f *fixture, s failing) { f.generator.Tokens = s },
		"the token groups": func(f *fixture, s failing) { f.generator.Groups = s },
		"the EVSEs":        func(f *fixture, s failing) { f.generator.Assets = s },
		"the locations":    func(f *fixture, s failing) { f.generator.Assets = locationFailing{AssetStore: f.engine, err: s.err} },
		"the registry":     func(f *fixture, s failing) { f.generator.Registry = s },
		"the commands":     func(f *fixture, s failing) { f.generator.Commands = s },
		"the parties":      func(f *fixture, s failing) { f.generator.Parties = partiesStub{err: s.err} },
		"the CDRs":         func(f *fixture, s failing) { f.generator.Cdrs = s },
		"the rating": func(f *fixture, s failing) {
			f.service.Tariffs = failingTariffs{TariffStore: f.engine, err: s.err}
		},
		"the analysis": func(f *fixture, s failing) {
			f.service.Analyzer.MeterValues = failingMeterValues{MeterValuesStore: f.engine, err: s.err}
		},
		"the transactions": func(f *fixture, s failing) {
			f.service.Transactions = failingTransactions{TransactionStore: f.engine, err: s.err}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.chargeAndPark(t, "tx-1")
			working := *f.generator
			breakIt(f, failing{Engine: f.engine, err: errStore})

			cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")

			require.ErrorIs(t, err, errStore)
			assert.ErrorContains(t, err, "generate the CDR of transaction aaaa.CP001/tx-1")
			assert.Nil(t, cdr)
			assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))
			assert.Empty(t, f.created(t))

			// once the store works again the CDR is made
			f.service.Tariffs, f.service.Transactions, f.service.Analyzer.MeterValues = f.engine, f.engine, f.engine
			*f.generator = working
			f.generate(t, testStation, "tx-1")
			assert.Len(t, f.created(t), 1)
		})
	}
}

type failingTariffs struct {
	store.TariffStore
	err error
}

func (s failingTariffs) LookupTariffVersion(context.Context, string, int) (*store.TariffVersion, error) {
	return nil, s.err
}

type failingMeterValues struct {
	store.MeterValuesStore
	err error
}

func (s failingMeterValues) QueryMeterValues(context.Context, store.MeterValuesFilter) (*store.MeterValuesResult, error) {
	return nil, s.err
}

type failingTransactions struct {
	store.TransactionStore
	err error
}

func (s failingTransactions) FindTransactionSummary(context.Context, string, string) (*store.Transaction, error) {
	return nil, s.err
}

func (s failingTransactions) FindTransaction(context.Context, string, string) (*store.Transaction, error) {
	return nil, s.err
}

// A storage backend that does not have what a CDR is made from: what it does not have is
// not known, and the CDR is made without it. A backend without CDRs makes none, and says
// so with the error of a backend that does not implement something.
func TestGenerateWithABackendThatDoesNotImplementAStore(t *testing.T) {
	ctx := context.Background()
	notImplemented := failing{err: store.ErrNotImplemented}

	t.Run("no tokens, token groups, assets, registry and commands", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		notImplemented.Engine = f.engine
		f.generator.Tokens, f.generator.Groups, f.generator.Commands = notImplemented, notImplemented, notImplemented
		f.generator.Assets, f.generator.Registry = notImplemented, notImplemented
		f.generator.Parties = partiesStub{err: store.ErrNotImplemented}

		cdr := f.generate(t, testStation, "tx-1")

		assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: testToken}, cdr.Token)
		assert.Equal(t, store.CdrAuthMethodAuthRequest, cdr.AuthMethod)
		assert.Nil(t, cdr.Location)
		assert.Nil(t, cdr.MeterId)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), cdr.Remark)
		assert.Equal(t, price(t, "5.80", "7.02"), cdr.TotalCost)
	})

	t.Run("locations that are not implemented, and a party resolver without tenants", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		f.generator.Assets = locationFailing{AssetStore: f.engine, err: store.ErrNotImplemented}
		cdr := f.generate(t, testStation, "tx-1")
		assert.Nil(t, cdr.Location)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), cdr.Remark)

		f.chargeAndPark(t, "tx-2")
		f.generator.Assets = f.engine
		f.generator.Parties = partiesStub{err: store.ErrNotImplemented}
		cdr = f.generate(t, testStation, "tx-2")
		assert.NotNil(t, cdr.Location)
		assert.Equal(t, ptr("party-a"), cdr.PartyRef)
		assert.Nil(t, cdr.CountryCode)
	})

	t.Run("no stores at all but the CDRs", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		f.generator.Tokens, f.generator.Groups, f.generator.Commands = nil, nil, nil
		f.generator.Assets, f.generator.Registry, f.generator.Parties, f.generator.Orgs = nil, nil, nil, nil

		cdr := f.generate(t, testStation, "tx-1")

		assert.Equal(t, testOrg, cdr.OrgId)
		assert.Equal(t, store.CdrToken{Uid: testToken, Type: "RFID", ContractId: testToken}, cdr.Token)
		assert.Nil(t, cdr.Location)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), cdr.Remark)
	})

	t.Run("no CDRs", func(t *testing.T) {
		f := newFixture(t)
		f.chargeAndPark(t, "tx-1")
		notImplemented.Engine = f.engine
		f.generator.Cdrs = notImplemented

		cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
		require.ErrorIs(t, err, store.ErrNotImplemented)
		assert.Nil(t, cdr)
		assert.Nil(t, f.transaction(t, testStation, "tx-1").Analysis, "nothing was done for a CDR that cannot be stored")

		err = f.generator.GenerateAtEnd(ctx, testStation, "tx-1", nil)
		require.ErrorIs(t, err, store.ErrNotImplemented)
		assert.Empty(t, f.created(t))
	})
}

// A generator that panics gives an error: neither the end of a transaction nor the sweep
// stops for it.
func TestGenerateTurnsAPanicIntoAnError(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	f.generator.Parties = panickingParties{}

	cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, "generate the CDR of transaction aaaa.CP001/tx-1: panic: the parties broke")
	assert.Nil(t, cdr)

	err = f.generator.GenerateAtEnd(ctx, testStation, "tx-1", nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "panic: the parties broke")
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))
}

type panickingParties struct{}

func (panickingParties) ResolveParty(context.Context, string, string) (string, string, error) {
	panic("the parties broke")
}

// The first CDR of a transaction is its debit CDR with revision 0: other CDRs of the
// transaction do not stand in for it.
func TestGenerateLooksForTheFirstCdrOfTheTransaction(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	f.chargeAndPark(t, "tx-2")
	other := f.generate(t, testStation, "tx-2")
	f.created(t)
	// a debit CDR with a later revision, and a credit CDR with revision 0
	later := *other
	later.Id, later.OcpiId, later.TransactionId, later.Revision = "", "", "tx-1", 1
	require.NoError(t, f.engine.CreateCdr(ctx, &later))
	credit := *other
	credit.Id, credit.OcpiId, credit.TransactionId = "", "", "tx-1"
	credit.FinancialType, credit.CreditReferenceId = store.CdrFinancialTypeCredit, &other.Id
	require.NoError(t, f.engine.CreateCdr(ctx, &credit))

	cdr, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")

	require.NoError(t, err)
	assert.Zero(t, cdr.Revision)
	assert.Equal(t, store.CdrFinancialTypeDebit, cdr.FinancialType)
	assert.NotEqual(t, later.Id, cdr.Id)
	assert.NotEqual(t, credit.Id, cdr.Id)
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 3)
	assert.Len(t, f.created(t), 1)

	again, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
	require.NoError(t, err)
	assert.Equal(t, cdr, again)
	assert.Empty(t, f.created(t))
}

type noOrgs struct{}

func (noOrgs) OrgIdForStation(context.Context, string) (string, error) {
	return "", nil
}

// A resolver that knows no org of the charge station of a transaction of the legacy org
// leaves the CDR with the legacy org.
func TestGenerateForATransactionOfTheLegacyOrgWithoutAnOrgOfItsStation(t *testing.T) {
	f := newFixture(t)
	f.charge(t, bareStation, "tx-1", f.parking)
	f.generator.Orgs = noOrgs{}

	cdr := f.generate(t, bareStation, "tx-1")

	assert.Equal(t, store.LegacyOrgId, cdr.OrgId)
	assert.Equal(t, store.LegacyOrgId, f.created(t)[0].OrgId)
}

// Each record of the place counts for itself: the charge station, the EVSE and the
// location must all belong to the org of the CDR, or the CDR has no location.
func TestGenerateThePlaceOnlyFromRecordsOfTheOrgOfTheCdr(t *testing.T) {
	ctx := context.Background()
	otherTenant := func(t *testing.T, f *fixture) *store.AssetLocation {
		t.Helper()
		require.NoError(t, f.engine.PutTenant(ctx, &store.Tenant{
			OrgId: otherOrg, Path: store.OrgPathLabel(otherOrg), Slug: "tenant-b", OrgKey: "bbbb", Hostnames: []string{"b.example"},
			Parties: []store.TenantParty{{Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "OTH"}},
		}))
		location := &store.AssetLocation{OrgId: otherOrg, PartyRef: "party-b", OcpiId: "LOC-B", Address: "Hauptstrasse 1", City: "Berlin",
			Country: "DEU", Latitude: "52.520008", Longitude: "13.404954", TimeZone: "Europe/Berlin"}
		require.NoError(t, f.engine.CreateAssetLocation(ctx, location))
		return location
	}
	requireNoPlace := func(t *testing.T, cdr *store.Cdr) {
		t.Helper()
		assert.Nil(t, cdr.Location)
		assert.Nil(t, cdr.LocationId)
		assert.Nil(t, cdr.EvseUid)
		assert.Nil(t, cdr.ConnectorUid)
		assert.Nil(t, cdr.PartyRef)
		assert.Nil(t, cdr.CountryCode)
		assert.Equal(t, ptr(cdrs.RemarkOtherOrg), cdr.Remark)
		assert.Equal(t, testOrg, cdr.OrgId)
	}

	t.Run("a charge station of another org, for a session without an EVSE in the asset model", func(t *testing.T) {
		f := newFixture(t)
		target := otherTenant(t, f)
		f.start(t, testStation, "tx-1", 2, f.parking, 1)
		f.stop(t, testStation, "tx-1", 60, 11000)
		_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{
			StationKey: testStation, FromOrgId: testOrg, ToOrgId: otherOrg, TargetLocationId: &target.Id,
		})
		require.NoError(t, err)

		requireNoPlace(t, f.generate(t, testStation, "tx-1"))
	})

	t.Run("a charge station of another org that has no location there", func(t *testing.T) {
		f := newFixture(t)
		otherTenant(t, f)
		f.start(t, testStation, "tx-1", 1, f.parking, 1)
		f.stop(t, testStation, "tx-1", 60, 11000)
		// a charge station without EVSEs can move without a location
		require.NoError(t, f.engine.DeleteAssetEvse(ctx, f.evse.Id))
		result, err := f.engine.TransferChargeStation(ctx, store.TransferParams{StationKey: testStation, FromOrgId: testOrg, ToOrgId: otherOrg})
		require.NoError(t, err)
		require.Nil(t, result.LocationId)

		requireNoPlace(t, f.generate(t, testStation, "tx-1"))
	})

	t.Run("an EVSE of another org at a location of the org", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.engine.CreateAssetEvse(ctx, &store.AssetEvse{
			OrgId: otherOrg, LocationId: f.site.Id, StationKey: testStation, OcppEvseId: 3,
			Connectors: []*store.AssetConnector{{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE",
				MaxVoltage: 400, MaxAmperage: 32}},
		}))
		f.start(t, testStation, "tx-1", 3, f.parking, 1)
		f.stop(t, testStation, "tx-1", 60, 11000)

		requireNoPlace(t, f.generate(t, testStation, "tx-1"))
	})

	t.Run("a location of another org", func(t *testing.T) {
		f := newFixture(t)
		target := otherTenant(t, f)
		require.NoError(t, f.engine.CreateAssetEvse(ctx, &store.AssetEvse{
			OrgId: testOrg, LocationId: target.Id, StationKey: testStation, OcppEvseId: 3,
			Connectors: []*store.AssetConnector{{OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE",
				MaxVoltage: 400, MaxAmperage: 32}},
		}))
		f.start(t, testStation, "tx-1", 3, f.parking, 1)
		f.stop(t, testStation, "tx-1", 60, 11000)

		requireNoPlace(t, f.generate(t, testStation, "tx-1"))
	})
}

// purgingOrgs says which orgs are tenants that are being purged, or fails.
type purgingOrgs struct {
	purged map[string]bool
	err    error
}

func (p purgingOrgs) OrgPurged(_ context.Context, orgId string) (bool, error) {
	return p.purged[orgId], p.err
}

// purgedStations says that every charge station belongs to a tenant that is being purged.
type purgedStations struct{}

func (purgedStations) OrgIdForStation(_ context.Context, stationKey string) (string, error) {
	return "", fmt.Errorf("charge station %s: %w", stationKey, tenancy.ErrTenantPurged)
}

// No CDR, and no event, is made for a transaction of a tenant that is being purged; a
// tenant that is active, suspended or cancelled gets its CDRs.
func TestGenerateNoCdrForATenantThatIsBeingPurged(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.charge(t, testStation, "tx-1", f.parking)
	f.charge(t, bareStation, "tx-2", f.parking)
	f.created(t)

	f.generator.Purges = purgingOrgs{purged: map[string]bool{testOrg: true}}
	_, err := f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
	require.ErrorIs(t, err, cdrs.ErrTenantPurged)
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))
	assert.Empty(t, f.created(t))

	// a station of the legacy org whose org key is that of such a tenant
	f.generator.Purges = nil
	f.generator.Orgs = purgedStations{}
	_, err = f.generator.GenerateForTransaction(ctx, bareStation, "tx-2")
	require.ErrorIs(t, err, cdrs.ErrTenantPurged)
	assert.Empty(t, f.cdrsOf(t, bareStation, "tx-2"))

	// the sweep leaves them for the purge and goes on with the others
	f.endedAt(t, "tx-3", 60)
	f.generator.Purges = purgingOrgs{purged: map[string]bool{testOrg: true}}
	require.NoError(t, f.sweeper().Sweep(ctx))
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-3"))
	assert.Empty(t, f.created(t))

	// the status of the tenant cannot be read: no CDR either, and the error says so
	f.generator.Purges = purgingOrgs{err: errStore}
	_, err = f.generator.GenerateForTransaction(ctx, testStation, "tx-1")
	require.ErrorIs(t, err, errStore)
	assert.Empty(t, f.cdrsOf(t, testStation, "tx-1"))

	// a tenant that is not being purged gets them
	f.generator.Purges = purgingOrgs{}
	f.generate(t, testStation, "tx-1")
	f.generate(t, testStation, "tx-3")
	assert.Len(t, f.created(t), 2)
}
