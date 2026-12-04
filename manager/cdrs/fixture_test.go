// SPDX-License-Identifier: Apache-2.0

package cdrs_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
)

const (
	testOrg  = "0193b2c4-0000-7000-8000-0000000000a1"
	otherOrg = "0193b2c4-0000-7000-8000-0000000000b2"
	// an OCPP 1.6 charge station of testOrg with a connector 1 of 22 kW at a location in
	// Europe/Madrid, which is also the location of the charge station itself
	testStation = "aaaa.CP001"
	// a charge station of which nothing is known
	bareStation = "aaaa.CP002"
	// the register of the connector at the start of the sessions
	meterStartWh = 100_000
	// the token of the sessions, which the token store has
	testToken = "RFID0001"
)

// sessionStart is the start of the sessions of these tests: a Thursday at 10:00 UTC,
// 12:00 in Madrid. A moment of a session is given by its minute.
var sessionStart = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

// generationTime is the time of the manager: the next day, unless a test sets another.
var generationTime = sessionStart.Add(24 * time.Hour)

func minute(m float64) time.Time {
	return sessionStart.Add(time.Duration(m * float64(time.Minute)))
}

func ptr[T any](v T) *T {
	return &v
}

func amount(t *testing.T, s string) money.Amount {
	t.Helper()
	a, err := money.ParseAmount(s)
	require.NoError(t, err)
	return a
}

func price(t *testing.T, excl, incl string) money.Price {
	t.Helper()
	return money.Price{ExclVat: amount(t, excl), InclVat: amount(t, incl)}
}

// fixture is a Generator on an in-memory store with a clock that the test sets.
type fixture struct {
	engine    *inmemory.Store
	clock     *clockTest.FakePassiveClock
	events    *eventstest.Fixture
	service   *sessions.Service
	generator *cdrs.Generator
	site      *store.AssetLocation
	evse      *store.AssetEvse
	// parking is a tariff with energy at 0.30 per kWh and parking at 0.50 per 15 minutes,
	// the first 30 minutes free, VAT 21%
	parking *store.Tariff
}

func parkingVersion(t *testing.T) *store.TariffVersion {
	t.Helper()
	vat := money.Percent(2100)
	v := &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
		{Type: store.PriceComponentEnergy, Price: amount(t, "0.30"), Vat: &vat, StepSize: 1},
		{Type: store.PriceComponentParkingTime, Vat: &vat, StepSize: 900, GracePeriodS: ptr(int32(1800)), PricePerStep: ptr(amount(t, "0.50"))},
	}}}}
	require.Empty(t, tariffs.Validate(v))
	return v
}

func energyVersion(t *testing.T, perKWh string) *store.TariffVersion {
	t.Helper()
	return &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
		{Type: store.PriceComponentEnergy, Price: amount(t, perKWh), StepSize: 1},
	}}}}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	clk := clockTest.NewFakePassiveClock(generationTime)
	engine := inmemory.NewStore(clk)

	// the org is a tenant with a party that publishes its locations
	require.NoError(t, engine.PutTenant(ctx, &store.Tenant{
		OrgId: testOrg, Path: store.OrgPathLabel(testOrg), Slug: "tenant-a", OrgKey: "aaaa", Hostnames: []string{"a.example"},
		Parties: []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "ES", PartyId: "CCM"}},
	}))
	require.NoError(t, engine.SetChargeStationAuth(ctx, testStation, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: testOrg}))
	require.NoError(t, engine.SetChargeStationRuntimeDetails(ctx, testStation, &store.ChargeStationRuntimeDetails{
		OcppVersion: "1.6", MeterSerialNumber: ptr("MTR-77"),
	}))
	site := &store.AssetLocation{
		OrgId: testOrg, PartyRef: "party-a", OcpiId: "LOC-1", Name: ptr("Car park"), Address: "Calle Mayor 1", City: "Madrid",
		PostalCode: ptr("28013"), State: ptr("Madrid"), Country: "ESP", Latitude: "40.416775", Longitude: "-3.703790",
		TimeZone: "Europe/Madrid", ExternalRefs: []string{"site-17"},
	}
	require.NoError(t, engine.CreateAssetLocation(ctx, site))
	evse := &store.AssetEvse{
		OrgId: testOrg, LocationId: site.Id, StationKey: testStation, OcppEvseId: 1, EvseId: ptr("ES*CCM*E1001*1"),
		Connectors: []*store.AssetConnector{{
			OcppConnectorId: 1, Standard: "IEC_62196_T2", Format: "SOCKET", PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32,
			MaxElectricPower: ptr(int32(22_000)),
		}},
	}
	require.NoError(t, engine.CreateAssetEvse(ctx, evse))
	require.NoError(t, engine.MoveChargeStationToLocation(ctx, testStation, site.Id))
	require.NoError(t, engine.SetToken(ctx, &store.Token{
		OrgId: testOrg, CountryCode: "ES", PartyId: "ABC", Type: "RFID", Uid: testToken, ContractId: "ES-ABC-C00000001-X",
		Issuer: "Issuer", Valid: true, CacheMode: store.CacheModeAlways,
	}))

	f := &fixture{engine: engine, clock: clk, site: site, evse: evse, events: eventstest.New(engine, testOrg, clk)}
	f.parking = f.tariff(t, "Parking", parkingVersion(t))
	f.service = &sessions.Service{
		Analyzer: &rating.Analyzer{
			Transactions: engine, MeterValues: engine, Assets: engine, Registry: engine, Tariffs: engine,
			Defaults: rating.DefaultIdleSettings(), Clock: clk,
		},
		Transactions: engine,
		MeterValues:  engine,
		Tariffs:      engine,
		Assets:       engine,
		Registry:     engine,
		Tx:           engine,
		Clock:        clk,
	}
	f.generator = &cdrs.Generator{
		Sessions: f.service,
		Cdrs:     engine,
		Tokens:   engine,
		Groups:   engine,
		Assets:   engine,
		Registry: engine,
		Commands: engine,
		Parties:  assets.TenantParties{Tenants: engine},
		Orgs:     events.StaticOrgResolver{OrgId: testOrg},
		Tx:       f.events.Tx,
		Events:   f.events.Events,
		Currency: "EUR",
		Clock:    clk,
	}
	return f
}

func (f *fixture) tariff(t *testing.T, name string, v *store.TariffVersion) *store.Tariff {
	t.Helper()
	tariff := &store.Tariff{OrgId: testOrg, PartyRef: "party-a", Name: name}
	require.NoError(t, f.engine.CreateTariff(context.Background(), tariff, v))
	return tariff
}

// registerAt is a meter value with a reading of the energy register, the energy of the
// session so far above the meter start, at the minute of the session.
func registerAt(m, sessionWh float64, readingContext string) store.MeterValue {
	return store.MeterValue{
		Timestamp: minute(m).Format(time.RFC3339),
		SampledValues: []store.SampledValue{{
			Context:       &readingContext,
			Measurand:     ptr("Energy.Active.Import.Register"),
			Location:      ptr("Outlet"),
			UnitOfMeasure: &store.UnitOfMeasure{Unit: "Wh"},
			Value:         meterStartWh + sessionWh,
		}},
	}
}

// start stores the start of an OCPP 1.6 transaction as its handler does, at the minute 0
// of the session, with the tariff version that it is charged with (none without a
// tariff).
func (f *fixture) start(t *testing.T, station, transactionId string, connectorId int, tariff *store.Tariff, version int) {
	t.Helper()
	f.startWith(t, station, transactionId, connectorId, tariff, version, testToken, "ISO14443", false)
}

func (f *fixture) startWith(t *testing.T, station, transactionId string, connectorId int, tariff *store.Tariff, version int,
	idToken, tokenType string, offline bool) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.engine.CreateTransaction(ctx, station, transactionId, idToken, tokenType,
		[]store.MeterValue{registerAt(0, 0, "Transaction.Begin")}, 0, offline))
	require.NoError(t, f.engine.UpdateTransactionDetails(ctx, station, transactionId, &store.TransactionDetails{
		ConnectorId: &connectorId, EvseId: &connectorId, StartedAt: &sessionStart, MeterStartWh: ptr(int64(meterStartWh)),
	}))
	if tariff == nil {
		require.NoError(t, f.engine.SetTransactionTariff(ctx, station, transactionId, nil, nil, "none"))
		return
	}
	require.NoError(t, f.engine.SetTransactionTariff(ctx, station, transactionId, &tariff.Id, &version, "connector"))
}

// readings stores meter values that the station sent on their own: the minute of the
// session and the energy of the session so far in Wh.
func (f *fixture) readings(t *testing.T, station, transactionId string, minutesAndWh ...float64) {
	t.Helper()
	var sent []store.MeterValue
	for i := 0; i+1 < len(minutesAndWh); i += 2 {
		sent = append(sent, registerAt(minutesAndWh[i], minutesAndWh[i+1], "Sample.Periodic"))
	}
	require.NoError(t, f.engine.StoreMeterValues(context.Background(), station, 1, transactionId, sent))
}

// stop stores the stop of an OCPP 1.6 transaction as its handler does.
func (f *fixture) stop(t *testing.T, station, transactionId string, m, sessionWh float64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.engine.EndTransaction(ctx, station, transactionId, testToken, "ISO14443",
		[]store.MeterValue{registerAt(m, sessionWh, "Transaction.End")}, 1))
	require.NoError(t, f.engine.UpdateTransactionDetails(ctx, station, transactionId, &store.TransactionDetails{
		StoppedAt: ptr(minute(m)), MeterStopWh: ptr(int64(meterStartWh + sessionWh)), EnergyWh: ptr(int64(sessionWh)),
	}))
}

// chargeAndPark stores an ended transaction of the worked example with the parking
// tariff: 11 kWh in its first hour, then idle until its stop at 12:40 (minute 160).
// Without and with VAT it costs 5.80 and 7.02.
func (f *fixture) chargeAndPark(t *testing.T, transactionId string) {
	t.Helper()
	f.start(t, testStation, transactionId, 1, f.parking, 1)
	f.readings(t, testStation, transactionId, 30, 5500, 60, 11000, 90, 11000, 120, 11000)
	f.stop(t, testStation, transactionId, 160, 11000)
}

// charge stores an ended transaction of the charge station that took 11 kWh in an hour.
func (f *fixture) charge(t *testing.T, station, transactionId string, tariff *store.Tariff) {
	t.Helper()
	f.start(t, station, transactionId, 1, tariff, 1)
	f.readings(t, station, transactionId, 30, 5500)
	f.stop(t, station, transactionId, 60, 11000)
}

func (f *fixture) transaction(t *testing.T, station, transactionId string) *store.Transaction {
	t.Helper()
	transaction, err := f.engine.FindTransaction(context.Background(), station, transactionId)
	require.NoError(t, err)
	require.NotNil(t, transaction)
	return transaction
}

// cdrsOf returns the CDRs of a transaction as they are stored.
func (f *fixture) cdrsOf(t *testing.T, station, transactionId string) []*store.Cdr {
	t.Helper()
	stored, err := f.engine.ListCdrsForTransaction(context.Background(), station, transactionId)
	require.NoError(t, err)
	return stored
}

// generate makes the CDR of a transaction and checks that it is the one that is stored.
func (f *fixture) generate(t *testing.T, station, transactionId string) *store.Cdr {
	t.Helper()
	cdr, err := f.generator.GenerateForTransaction(context.Background(), station, transactionId)
	require.NoError(t, err)
	require.NotNil(t, cdr)
	stored := f.cdrsOf(t, station, transactionId)
	require.Len(t, stored, 1)
	require.Equal(t, stored[0], cdr)
	return cdr
}

// created returns the cdr.created events that reached the outbox since the last call.
func (f *fixture) created(t *testing.T) []*store.OutboxEvent {
	t.Helper()
	var created []*store.OutboxEvent
	for _, ev := range f.events.Take(t) {
		if ev.Type == events.TypeCdrCreated {
			created = append(created, ev)
		}
	}
	return created
}

// periods decodes the charging periods of a CDR.
func periods(t *testing.T, cdr *store.Cdr) []rating.ChargingPeriod {
	t.Helper()
	var decoded []rating.ChargingPeriod
	require.NoError(t, json.Unmarshal(cdr.ChargingPeriods, &decoded))
	return decoded
}

// breakdown decodes the price breakdown of a CDR.
func breakdown(t *testing.T, cdr *store.Cdr) rating.PriceBreakdown {
	t.Helper()
	var decoded rating.PriceBreakdown
	require.NoError(t, json.Unmarshal(cdr.PriceBreakdown, &decoded))
	return decoded
}

// ratingInput decodes the session that a CDR was rated from.
func ratingInput(t *testing.T, cdr *store.Cdr) rating.Session {
	t.Helper()
	var decoded rating.Session
	require.NoError(t, json.Unmarshal(cdr.RatingInput, &decoded))
	return decoded
}
