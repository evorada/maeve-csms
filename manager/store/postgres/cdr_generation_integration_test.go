// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clockTest "k8s.io/utils/clock/testing"

	"github.com/thoughtworks/maeve-csms/manager/assets"
	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/money"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	types201 "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/postgres"
)

// The tests below make the CDRs of the transactions that the OCPP handlers record, with
// the tables of PostgreSQL: the generator reads the transaction, its rating, its place,
// its token and its tariff version, and writes the CDR with its event.

// cdrGenerationFixture is the session service and the CDR generator of the manager on the
// tables of the tariff selection fixture: an OCPP 1.6 charge station of org A with two
// EVSEs at a location in Europe/Madrid, whose party is ES*CCM.
type cdrGenerationFixture struct {
	*tariffSelectionFixture
	clock     *clockTest.FakePassiveClock
	events    *eventstest.Fixture
	service   *sessions.Service
	generator *cdrs.Generator
	start     ocpp16.StartTransactionHandler
	meter     ocpp16.MeterValuesHandler
	stop      ocpp16.StopTransactionHandler
	// begin is the start of the sessions: a Friday at 18:30 in Madrid
	begin time.Time
}

func newCdrGenerationFixture(t *testing.T) *cdrGenerationFixture {
	t.Helper()
	ctx := context.Background()
	f := &cdrGenerationFixture{tariffSelectionFixture: newTariffSelectionFixture(t), begin: time.Date(2026, 10, 2, 16, 30, 0, 0, time.UTC)}
	require.NoError(t, testStore.SetChargeStationRuntimeDetails(ctx, tariffSelectionStation, &store.ChargeStationRuntimeDetails{
		OcppVersion: "1.6", MeterSerialNumber: ptr("MTR-77"),
	}))
	// the charge station is at the location of its EVSEs
	evse, err := testStore.LookupAssetEvseByOcpp(ctx, tariffSelectionStation, 1)
	require.NoError(t, err)
	require.NoError(t, testStore.MoveChargeStationToLocation(ctx, tariffSelectionStation, evse.LocationId))
	tenant, err := testStore.GetTenant(ctx, testOrgA)
	require.NoError(t, err)
	tenant.Parties = []store.TenantParty{{Id: "party-a", Role: "CPO", CountryCode: "ES", PartyId: "CCM"}}
	require.NoError(t, testStore.PutTenant(ctx, tenant))
	// energy at 0.30 per kWh; parking at 0.50 per 15 minutes, the first 30 minutes free;
	// VAT 21%
	vat := money.Percent(2100)
	require.NoError(t, testStore.AddTariffVersion(ctx, f.regular.Id, 1, validTestVersion(t, &store.TariffVersion{
		Currency: "EUR", CreatedBy: "user:alice",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
			{Type: store.PriceComponentEnergy, Price: 3000, Vat: &vat, StepSize: 1},
			{Type: store.PriceComponentParkingTime, Vat: &vat, StepSize: 900, GracePeriodS: ptr(int32(1800)), PricePerStep: ptr(money.Amount(5000))},
		}}},
	})))

	f.clock = clockTest.NewFakePassiveClock(f.begin)
	f.events = eventstest.New(testStore, testOrgA, f.clock)
	f.events.Events.Emitter = &events.OutboxEmitter{Store: testStore, Orgs: f.orgs, Clock: f.clock, Product: events.Product}
	f.service = newTestSessions(f.clock)
	f.generator = &cdrs.Generator{
		Sessions: f.service, Cdrs: testStore, Tokens: testStore, Groups: testStore, Assets: testStore, Registry: testStore,
		Commands: testStore, Parties: assets.TenantParties{Tenants: testStore}, Orgs: f.orgs,
		Tx: f.events.Tx, Events: f.events.Events, Currency: "EUR",
	}
	f.service.Cdrs = f.generator
	f.start = ocpp16.StartTransactionHandler{
		Clock: f.clock, TokenStore: testStore, RegistryStore: testStore, OrgResolver: f.orgs, TransactionStore: testStore,
		ReservationStore: testStore, Tx: f.events.Tx, Events: f.events.Events, TariffSelector: f.selector,
	}
	f.meter = ocpp16.MeterValuesHandler{
		TransactionStore: testStore, MeterValuesStore: testStore, Tx: f.events.Tx, Events: f.events.Events, Sessions: f.service,
	}
	f.stop = ocpp16.StopTransactionHandler{
		Clock: f.clock, TokenStore: testStore, RegistryStore: testStore, OrgResolver: f.orgs, TransactionStore: testStore,
		Tx: f.events.Tx, Events: f.events.Events, Analyzer: f.service.Analyzer, Sessions: f.service,
	}
	return f
}

func (f *cdrGenerationFixture) at(minute int) time.Time {
	return f.begin.Add(time.Duration(minute) * time.Minute)
}

// begun starts a transaction at connector 1 with the token, at the minute, with the
// register at 200 kWh, and returns the id that it is stored with and its OCPP id.
func (f *cdrGenerationFixture) begun(t *testing.T, idTag string, minute int) (string, int) {
	t.Helper()
	f.clock.SetTime(f.at(minute))
	resp, err := f.start.HandleCall(context.Background(), tariffSelectionStation, &types.StartTransactionJson{
		ConnectorId: 1, IdTag: idTag, MeterStart: 200_000, Timestamp: f.at(minute).Format(time.RFC3339),
	})
	require.NoError(t, err)
	transactionId := resp.(*types.StartTransactionResponseJson).TransactionId
	return ocpp16.ConvertToUUID(transactionId), transactionId
}

func (f *cdrGenerationFixture) reading(t *testing.T, transactionId, minute, registerWh int) {
	t.Helper()
	f.clock.SetTime(f.at(minute))
	wh := types.MeterValuesJsonMeterValueElemSampledValueElemUnitWh
	_, err := f.meter.HandleCall(context.Background(), tariffSelectionStation, &types.MeterValuesJson{
		ConnectorId: 1, TransactionId: &transactionId,
		MeterValue: []types.MeterValuesJsonMeterValueElem{{
			Timestamp:    f.at(minute).Format(time.RFC3339),
			SampledValue: []types.MeterValuesJsonMeterValueElemSampledValueElem{{Value: strconv.Itoa(registerWh), Unit: &wh}},
		}},
	})
	require.NoError(t, err)
}

func (f *cdrGenerationFixture) stopped(t *testing.T, transactionId, minute, meterStop int) {
	t.Helper()
	f.clock.SetTime(f.at(minute))
	_, err := f.stop.HandleCall(context.Background(), tariffSelectionStation, &types.StopTransactionJson{
		TransactionId: transactionId, MeterStop: meterStop, Timestamp: f.at(minute).Format(time.RFC3339),
	})
	require.NoError(t, err)
}

// chargedAndParked is the worked example: 11 kWh in an hour, then idle until the stop
// after 160 minutes. 5.80 without and 7.02 with VAT.
func (f *cdrGenerationFixture) chargedAndParked(t *testing.T) string {
	t.Helper()
	id, transactionId := f.begun(t, "RFID0001", 0)
	f.reading(t, transactionId, 30, 205_500)
	f.reading(t, transactionId, 60, 211_000)
	f.reading(t, transactionId, 90, 211_000)
	f.reading(t, transactionId, 120, 211_000)
	f.stopped(t, transactionId, 160, 211_000)
	return id
}

func cdrsOfTransaction(t *testing.T, stationKey, transactionId string) []*store.Cdr {
	t.Helper()
	stored, err := testStore.ListCdrsForTransaction(context.Background(), stationKey, transactionId)
	require.NoError(t, err)
	return stored
}

func createdCdrEvents(t *testing.T, f *eventstest.Fixture) []*store.OutboxEvent {
	t.Helper()
	var created []*store.OutboxEvent
	for _, ev := range f.Take(t) {
		if ev.Type == events.TypeCdrCreated {
			created = append(created, ev)
		}
	}
	return created
}

// An OCPP 1.6 transaction gets its CDR with its StopTransaction.req: one row, with the
// price of its final rating, its place, its token and its tariff version, and the
// cdr.created event in the org of the transaction.
func TestCdrGeneration_StopTransaction(t *testing.T) {
	ctx := context.Background()
	f := newCdrGenerationFixture(t)
	f.events.Take(t)

	id := f.chargedAndParked(t)

	stored := cdrsOfTransaction(t, tariffSelectionStation, id)
	require.Len(t, stored, 1)
	cdr := stored[0]
	assert.Equal(t, testOrgA, cdr.OrgId)
	assert.Equal(t, tariffSelectionStation, cdr.StationKey)
	assert.Zero(t, cdr.Revision)
	assert.Equal(t, store.CdrFinancialTypeDebit, cdr.FinancialType)
	assert.Equal(t, f.at(0), cdr.StartDateTime)
	assert.Equal(t, f.at(160), cdr.EndDateTime)
	assert.Equal(t, money.Price{ExclVat: 5_8000, InclVat: 7_0200}, cdr.TotalCost)
	assert.Equal(t, money.Price{ExclVat: 3_3000, InclVat: 3_9900}, cdr.TotalEnergyCost)
	assert.Equal(t, money.Price{ExclVat: 2_5000, InclVat: 3_0300}, cdr.TotalParkingCost)
	assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
	assert.Equal(t, int64(9600), cdr.TotalTimeS)
	assert.Equal(t, int64(3600), cdr.TotalChargingS)
	assert.Equal(t, int64(6000), cdr.TotalParkingS)
	assert.False(t, cdr.Unpriced)
	assert.Nil(t, cdr.Remark)
	assert.Equal(t, &f.regular.Id, cdr.TariffId)
	assert.Equal(t, ptr(2), cdr.TariffVersion)
	assert.Equal(t, ptr("connector"), cdr.TariffSource)
	require.NotNil(t, cdr.Tariff)
	assert.Equal(t, 2, cdr.Tariff.Version)
	assert.Len(t, cdr.Tariff.Elements[0].PriceComponents, 2)
	require.NotNil(t, cdr.Location)
	assert.Equal(t, "Madrid", cdr.Location.City)
	assert.Equal(t, "Europe/Madrid", cdr.Location.TimeZone)
	assert.Equal(t, "cs001", cdr.Location.StationId)
	assert.Equal(t, "IEC_62196_T2", cdr.Location.ConnectorStandard)
	assert.NotNil(t, cdr.LocationId)
	assert.NotNil(t, cdr.EvseUid)
	assert.NotNil(t, cdr.ConnectorUid)
	assert.Equal(t, ptr("party-a"), cdr.PartyRef)
	assert.Equal(t, ptr("ES"), cdr.CountryCode)
	assert.Equal(t, ptr("CCM"), cdr.PartyId)
	assert.Equal(t, store.CdrToken{Uid: "RFID0001", Type: "RFID", ContractId: "ESCPOCRFID0001", CountryCode: "ES", PartyId: "CPO"}, cdr.Token)
	assert.Equal(t, store.CdrAuthMethodAuthRequest, cdr.AuthMethod)
	assert.Equal(t, ptr("MTR-77"), cdr.MeterId)
	assert.Equal(t, ptr(int64(200_000)), cdr.MeterStartWh)
	assert.Equal(t, ptr(int64(211_000)), cdr.MeterStopWh)

	// the transaction has the same cost, and the columns of the row hold it
	transaction, err := testStore.FindTransaction(ctx, tariffSelectionStation, id)
	require.NoError(t, err)
	assert.Equal(t, cdr.TotalCost, transaction.Cost.Total)
	var total, issuer, periods string
	require.NoError(t, testPool.QueryRow(ctx,
		`SELECT total_cost_incl_vat::text, emsp_country_code || '*' || emsp_party_id, jsonb_array_length(charging_periods)::text FROM cdrs`).
		Scan(&total, &issuer, &periods))
	assert.Equal(t, "7.0200", total)
	assert.Equal(t, "ES*CPO", issuer)
	assert.Equal(t, "3", periods)

	// the events of the stop: the session, then its CDR, both in the org of the transaction
	evs := f.events.Take(t)
	var last []*store.OutboxEvent
	for _, ev := range evs {
		if ev.Type == events.TypeSessionCompleted || ev.Type == events.TypeCdrCreated {
			last = append(last, ev)
		}
	}
	require.Equal(t, []string{events.TypeSessionCompleted, events.TypeCdrCreated}, eventstest.Types(last))
	assert.Equal(t, testOrgA, last[1].OrgId)
	assert.Equal(t, "urn:cpms:"+testOrgA+":cdr/"+cdr.Id, last[1].Subject)
	data := eventstest.Data[events.CdrCreatedData](t, last[1])
	assert.Equal(t, cdr.Id, data.CdrId)
	assert.Equal(t, cdr.OcpiId, data.OcpiId)
	assert.Equal(t, cdr.TotalCost, data.TotalCost)
	assert.Equal(t, 11.0, data.TotalEnergyKwh)
	assert.Equal(t, 1.6667, data.TotalParkingTimeH)
	assert.Equal(t, cdr.StartDateTime, data.StartDateTime)
	assert.Equal(t, eventstest.Data[events.SessionCompletedData](t, last[0]).Cost.InclVat, data.TotalCost.InclVat)
	assert.Zero(t, f.events.Events.OutsideTx())
	requireNoOpenTransaction(t)

	// the sweep finds nothing left to do, and a second call returns the CDR as it is
	sweeper := &cdrs.Sweeper{Generator: f.generator, Transactions: testStore, Clock: f.clock, Interval: time.Minute}
	f.clock.SetTime(f.at(200))
	require.NoError(t, sweeper.Sweep(ctx))
	again, err := f.generator.GenerateForTransaction(ctx, tariffSelectionStation, id)
	require.NoError(t, err)
	assert.Equal(t, cdr, again)
	assert.Equal(t, 1, countCdrs(t))
	assert.Empty(t, createdCdrEvents(t, f.events))
	requireNoOpenTransaction(t)
}

// The CDR and its event are stored in one database transaction: when one of them cannot
// be stored, neither is. The stop of the transaction is stored and answered all the same,
// and the sweep makes the CDR later.
func TestCdrGeneration_StoredWithItsEvent(t *testing.T) {
	ctx := context.Background()
	f := newCdrGenerationFixture(t)
	sweeper := &cdrs.Sweeper{Generator: f.generator, Transactions: testStore, Clock: f.clock, Interval: time.Minute}
	storeErr := errors.New("the store is down")

	// the CDR store fails after the event was written in the transaction
	f.generator.Cdrs = failingCdrCreate{CdrStore: testStore, err: storeErr}
	id := f.chargedAndParked(t)
	assert.Zero(t, countCdrs(t))
	assert.Empty(t, createdCdrEvents(t, f.events), "the event went with the transaction")
	transaction, err := testStore.FindTransaction(ctx, tariffSelectionStation, id)
	require.NoError(t, err)
	assert.Equal(t, ptr(f.at(160)), transaction.StoppedAt)
	assert.True(t, transaction.Cost.Final, "the stop and the final cost are stored")
	_, err = f.generator.GenerateForTransaction(ctx, tariffSelectionStation, id)
	require.ErrorIs(t, err, storeErr)
	assert.Empty(t, createdCdrEvents(t, f.events))
	requireNoOpenTransaction(t)

	// a CDR that the table refuses: the statement fails in the database, and the event
	// that was written before it is rolled back with it
	f.generator.Cdrs = refusedByTheTable{CdrStore: testStore}
	_, err = f.generator.GenerateForTransaction(ctx, tariffSelectionStation, id)
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Zero(t, countCdrs(t))
	assert.Empty(t, createdCdrEvents(t, f.events))
	requireNoOpenTransaction(t)

	// the sweep makes it once the store works
	f.generator.Cdrs = testStore
	f.clock.SetTime(f.at(200))
	require.NoError(t, sweeper.Sweep(ctx))
	stored := cdrsOfTransaction(t, tariffSelectionStation, id)
	require.Len(t, stored, 1)
	assert.Equal(t, money.Price{ExclVat: 5_8000, InclVat: 7_0200}, stored[0].TotalCost)
	created := createdCdrEvents(t, f.events)
	require.Len(t, created, 1)
	assert.Equal(t, stored[0].Id, eventstest.Data[events.CdrCreatedData](t, created[0]).CdrId)

	// an event that cannot be stored leaves no CDR
	f.service.Cdrs = nil
	second := f.chargedAndParked(t)
	f.events.Take(t)
	f.events.Events.Err = storeErr
	_, err = f.generator.GenerateForTransaction(ctx, tariffSelectionStation, second)
	require.ErrorIs(t, err, storeErr)
	assert.Empty(t, cdrsOfTransaction(t, tariffSelectionStation, second))
	assert.Equal(t, 1, countCdrs(t))
	f.events.Events.Err = nil
	f.clock.SetTime(f.at(400))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Len(t, cdrsOfTransaction(t, tariffSelectionStation, second), 1)
	assert.Equal(t, 2, countCdrs(t))
	assert.Len(t, createdCdrEvents(t, f.events), 1)
	requireNoOpenTransaction(t)
}

type failingCdrCreate struct {
	store.CdrStore
	err error
}

func (s failingCdrCreate) CreateCdr(context.Context, *store.Cdr) error {
	return s.err
}

// refusedByTheTable turns every CDR into one that the table refuses with a failed
// statement: a credit CDR for a CDR that does not exist.
type refusedByTheTable struct {
	store.CdrStore
}

func (s refusedByTheTable) CreateCdr(ctx context.Context, cdr *store.Cdr) error {
	refused := *cdr
	refused.FinancialType = store.CdrFinancialTypeCredit
	refused.CreditReferenceId = ptr("0193b2c6-0000-7000-8000-00000000dead")
	return s.CdrStore.CreateCdr(ctx, &refused)
}

// The sweep makes the CDRs of the ended transactions that have none, the one that ended
// first first, and leaves the running ones alone. A transaction that the manager never
// saw start cannot be rated: it gets a CDR that says so, once.
func TestCdrGeneration_Sweep(t *testing.T) {
	ctx := context.Background()
	f := newCdrGenerationFixture(t)
	// the handlers make no CDR: every CDR is the sweep's
	f.service.Cdrs = nil
	f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: 2500}
	sweeper := &cdrs.Sweeper{Generator: f.generator, Transactions: testStore, Clock: f.clock, Interval: time.Minute, BatchSize: 2}

	first := f.chargedAndParked(t)
	secondId, second := f.begun(t, "DEADBEEF", 170)
	f.stopped(t, second, 200, 204_000)
	runningId, _ := f.begun(t, "RFID0001", 210)
	// a stop of a transaction that was never started here, which names a stop time before
	// the time at which it arrives
	f.clock.SetTime(f.at(300))
	_, err := f.stop.HandleCall(ctx, tariffSelectionStation, &types.StopTransactionJson{
		TransactionId: 4242, MeterStop: 250_000, Timestamp: f.at(250).Format(time.RFC3339),
	})
	require.NoError(t, err)
	unknownId := ocpp16.ConvertToUUID(4242)
	assert.Zero(t, countCdrs(t))
	f.events.Take(t)

	// the first run: the two that ended first
	f.clock.SetTime(f.at(301))
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, 2, countCdrs(t))
	require.Len(t, cdrsOfTransaction(t, tariffSelectionStation, first), 1)
	swept := cdrsOfTransaction(t, tariffSelectionStation, secondId)
	require.Len(t, swept, 1)
	// an idTag that the token store does not have, at a charge station that does not
	// accept it: the transaction is recorded all the same, with the tariff of the connector
	assert.Equal(t, store.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"}, swept[0].Token)
	assert.Equal(t, int64(4000), swept[0].TotalEnergyWh)
	assert.Equal(t, money.Price{ExclVat: 1_2000, InclVat: 1_4500}, swept[0].TotalCost)
	assert.WithinDuration(t, time.Now(), swept[0].CreatedAt, time.Minute, "the time of the database")

	// the second run: the transaction that cannot be rated
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, 3, countCdrs(t))
	unknown := cdrsOfTransaction(t, tariffSelectionStation, unknownId)
	require.Len(t, unknown, 1)
	assert.True(t, unknown[0].Unpriced)
	assert.Equal(t, ptr("no EVSE in the asset model; not rated: the transaction ends before its start"), unknown[0].Remark)
	assert.Equal(t, money.Price{}, unknown[0].TotalCost)
	assert.Equal(t, f.at(250), unknown[0].EndDateTime)
	assert.True(t, unknown[0].StartDateTime.After(unknown[0].EndDateTime), "its start is the time at which the stop arrived")
	assert.Equal(t, "EUR", unknown[0].Currency)
	assert.Equal(t, ptr(int64(250_000)), unknown[0].MeterStopWh)
	assert.Equal(t, testOrgA, unknown[0].OrgId)
	assert.Empty(t, cdrsOfTransaction(t, tariffSelectionStation, runningId))

	// the later runs find nothing to do
	for run := 0; run < 3; run++ {
		f.clock.SetTime(f.at(302 + run))
		require.NoError(t, sweeper.Sweep(ctx))
	}
	assert.Equal(t, 3, countCdrs(t))
	assert.Len(t, createdCdrEvents(t, f.events), 3)
	requireNoOpenTransaction(t)
}

// Of the callers that make the CDR of a transaction at the same time one stores it: all
// of them return that CDR, and it has one event.
func TestCdrGeneration_Concurrent(t *testing.T) {
	ctx := context.Background()
	f := newCdrGenerationFixture(t)
	f.service.Cdrs = nil
	id := f.chargedAndParked(t)
	f.events.Take(t)

	const callers = 8
	var wg sync.WaitGroup
	generated := make([]*store.Cdr, callers)
	errs := make([]error, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			generated[i], errs[i] = f.generator.GenerateForTransaction(ctx, tariffSelectionStation, id)
		}(i)
	}
	close(start)
	wg.Wait()

	stored := cdrsOfTransaction(t, tariffSelectionStation, id)
	require.Len(t, stored, 1)
	for i := range generated {
		require.NoError(t, errs[i])
		assert.Equal(t, stored[0], generated[i])
	}
	assert.Len(t, createdCdrEvents(t, f.events), 1)
	requireNoOpenTransaction(t)
}

// A CDR belongs to the org of its transaction, also when the charge station has moved to
// another org before the CDR is made: it is listed and emitted there, without the
// location, which is a record of the new org by now.
func TestCdrGeneration_AfterATransfer(t *testing.T) {
	ctx := context.Background()
	f := newCdrGenerationFixture(t)
	f.service.Cdrs = nil
	id := f.chargedAndParked(t)
	f.events.Take(t)
	require.NoError(t, testStore.PutTenant(ctx, &store.Tenant{
		OrgId: testOrgB, Path: store.OrgPathLabel(testOrgB), Slug: "tenant-b", OrgKey: "bbbb",
		Parties: []store.TenantParty{{Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "OTH"}},
	}))
	_, err := testStore.TransferChargeStation(ctx, store.TransferParams{
		StationKey: tariffSelectionStation, FromOrgId: testOrgA, ToOrgId: testOrgB, MoveLocation: true, TargetPartyRef: ptr("party-b"),
	})
	require.NoError(t, err)

	cdr, err := f.generator.GenerateForTransaction(ctx, tariffSelectionStation, id)

	require.NoError(t, err)
	assert.Equal(t, testOrgA, cdr.OrgId)
	assert.Nil(t, cdr.Location)
	assert.Nil(t, cdr.LocationId)
	assert.Nil(t, cdr.PartyRef)
	assert.Equal(t, ptr(cdrs.RemarkOtherOrg), cdr.Remark)
	assert.Equal(t, money.Price{ExclVat: 5_8000, InclVat: 7_0200}, cdr.TotalCost)
	assert.Equal(t, "ES", cdr.Token.CountryCode, "the token of the org of the session")
	assert.Equal(t, "CPO", cdr.Token.PartyId)
	assert.Equal(t, ptr("MTR-77"), cdr.MeterId)
	created := createdCdrEvents(t, f.events)
	require.Len(t, created, 1)
	assert.Equal(t, testOrgA, created[0].OrgId)
	ofA, _, err := testStore.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{testOrgA}})
	require.NoError(t, err)
	assert.Len(t, ofA, 1)
	ofB, _, err := testStore.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{testOrgB}, IncludeFree: true})
	require.NoError(t, err)
	assert.Empty(t, ofB)
	requireNoOpenTransaction(t)
}

// An OCPP 2.0.1 transaction gets its CDR with its Ended event.
func TestCdrGeneration_TransactionEvent(t *testing.T) {
	ctx := context.Background()
	f := newCdrGenerationFixture(t)
	require.NoError(t, testStore.SetChargeStationRuntimeDetails(ctx, tariffSelectionStation, &store.ChargeStationRuntimeDetails{OcppVersion: "2.0.1"}))
	handler := ocpp201.TransactionEventHandler{
		Store:            f.events.Engine(testStore),
		TokenAuthService: &services.OcppTokenAuthService{Clock: f.clock, TokenStore: testStore, OrgResolver: f.orgs, Registry: testStore},
		TariffSelector:   f.selector,
		OrgResolver:      f.orgs,
		Clock:            f.clock,
		Analyzer:         f.service.Analyzer,
		Sessions:         f.service,
	}
	event := func(eventType types201.TransactionEventEnumType, seqNo, minute int, registerWh float64) *float64 {
		t.Helper()
		f.clock.SetTime(f.at(minute))
		sampled := types201.SampledValueType{Value: registerWh, Measurand: ptr(types201.MeasurandEnumTypeEnergyActiveImportRegister)}
		request := &types201.TransactionEventRequestJson{
			EventType: eventType, TriggerReason: types201.TriggerReasonEnumTypeMeterValuePeriodic, Timestamp: f.at(minute).Format(time.RFC3339),
			SeqNo: seqNo, Evse: &types201.EVSEType{Id: 1, ConnectorId: ptr(1)},
			TransactionInfo: types201.TransactionType{TransactionId: "tx-201"},
			MeterValue:      []types201.MeterValueType{{Timestamp: f.at(minute).Format(time.RFC3339), SampledValue: []types201.SampledValueType{sampled}}},
		}
		if eventType == types201.TransactionEventEnumTypeStarted {
			request.IdToken = &types201.IdTokenType{IdToken: "RFID0001", Type: types201.IdTokenEnumTypeISO14443}
		}
		resp, err := handler.HandleCall(ctx, tariffSelectionStation, request)
		require.NoError(t, err)
		return resp.(*types201.TransactionEventResponseJson).TotalCost
	}

	event(types201.TransactionEventEnumTypeStarted, 0, 0, 200_000)
	event(types201.TransactionEventEnumTypeUpdated, 1, 30, 205_500)
	event(types201.TransactionEventEnumTypeUpdated, 2, 60, 211_000)
	event(types201.TransactionEventEnumTypeUpdated, 3, 120, 211_000)
	assert.Zero(t, countCdrs(t))
	f.events.Take(t)

	total := event(types201.TransactionEventEnumTypeEnded, 4, 160, 211_000)

	assert.Equal(t, ptr(7.02), total)
	stored := cdrsOfTransaction(t, tariffSelectionStation, "tx-201")
	require.Len(t, stored, 1)
	cdr := stored[0]
	assert.Equal(t, testOrgA, cdr.OrgId)
	assert.Equal(t, money.Price{ExclVat: 5_8000, InclVat: 7_0200}, cdr.TotalCost)
	assert.Equal(t, int64(11000), cdr.TotalEnergyWh)
	assert.Equal(t, f.at(0), cdr.StartDateTime)
	assert.Equal(t, f.at(160), cdr.EndDateTime)
	assert.Equal(t, ptr(2), cdr.TariffVersion)
	assert.Equal(t, "RFID0001", cdr.Token.Uid)
	assert.Equal(t, "ES", cdr.Token.CountryCode)
	created := createdCdrEvents(t, f.events)
	require.Len(t, created, 1)
	assert.Equal(t, testOrgA, created[0].OrgId)
	assert.Equal(t, cdr.Id, eventstest.Data[events.CdrCreatedData](t, created[0]).CdrId)
	requireNoOpenTransaction(t)
}

// CDRs are made for the transactions that end after the upgrade of the database, and for
// no other. A database of the version before, with transactions that have ended and one
// that runs, is upgraded; then the manager runs on it:
//
//   - the transactions that had ended get no CDR and no cdr.created event: not from the
//     job that makes the missing CDRs, and not when the charge station sends the stop
//     once more;
//   - the transaction that ran gets its CDR when it ends, also when its charge station
//     (which was offline) times the stop before the upgrade;
//   - a transaction that the manager first hears of with its stop gets its CDR too,
//     however long ago the stop was;
//   - a CDR that was made before the upgrade stays as it is;
//   - a transaction whose mark is cleared by hand gets its CDR from the job.
func TestCdrGeneration_OnlyAfterTheUpgrade(t *testing.T) {
	ctx := context.Background()
	const cdrId = "0193b2c6-0000-7000-8000-0000000000c1"
	oldId, runningId, unknownId := ocpp16.ConvertToUUID(1), ocpp16.ConvertToUUID(2), ocpp16.ConvertToUUID(4242)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_cdrs_after_upgrade")
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	count := func() int {
		t.Helper()
		var cdrs int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM cdrs`).Scan(&cdrs))
		return cdrs
	}
	marked := func(transactionId string) bool {
		t.Helper()
		var noCdr bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT no_cdr FROM transactions WHERE charge_station_id = $1 AND id = $2`,
			cdrTestStation, transactionId).Scan(&noCdr))
		return noCdr
	}

	// 1. before the upgrade: a transaction that has ended (10 kWh in an hour), one that has
	// ended and has a CDR (a database that made CDRs for the transactions of the past), and
	// one that runs
	migrateTo(t, migrationConnString, 50)
	exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ($1, 1, $2)`, cdrTestStation, testOrgA)
	exec(`INSERT INTO transactions (id, charge_station_id, token_uid, token_type, meter_start, meter_stop, energy_wh,
	                                start_timestamp, stop_timestamp, org_id)
	      VALUES ($2, $1, 'TAG1', 'ISO14443', 90000, 100000, 10000, '2026-11-27 09:00:00', '2026-11-27 10:00:00', $4),
	             ('tx-ended', $1, 'TAG1', 'ISO14443', 100000, 111000, 11000, '2026-11-28 09:00:00', '2026-11-28 11:30:00', $4),
	             ($3, $1, 'TAG2', 'ISO14443', 111000, NULL, NULL, '2026-11-28 12:00:00', NULL, $4)`,
		cdrTestStation, oldId, runningId, testOrgA)
	exec(`INSERT INTO transaction_meter_values (charge_station_id, transaction_id, timestamp, sampled_values)
	      VALUES ($1, $2, '2026-11-27 09:00:00', '[{"value": 90000}]'),
	             ($1, $2, '2026-11-27 10:00:00', '[{"value": 100000}]'),
	             ($1, $3, '2026-11-28 12:00:00', '[{"value": 111000}]')`, cdrTestStation, oldId, runningId)
	exec(insertCdr, cdrId, testOrgA, "CDR-1", "DEBIT", nil, 5.80, 7.02)

	// 2. the upgrade, and the manager on the upgraded database: a session costs 0.25 per kWh
	migrateUp(t, migrationConnString)
	upgraded, err := postgres.NewStore(ctx, migrationConnString)
	require.NoError(t, err)
	defer upgraded.Close()
	clk := clockTest.NewFakePassiveClock(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	evs := eventstest.New(upgraded, testOrgA, clk)
	orgs := events.StaticOrgResolver{OrgId: testOrgA}
	service := &sessions.Service{
		Analyzer: &rating.Analyzer{
			Transactions: upgraded, MeterValues: upgraded, Assets: upgraded, Registry: upgraded, Tariffs: upgraded,
			Defaults: rating.DefaultIdleSettings(), Clock: clk,
		},
		Transactions: upgraded, MeterValues: upgraded, Tariffs: upgraded, Assets: upgraded, Registry: upgraded, Tx: upgraded,
		Clock:    clk,
		Fallback: &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: 2500},
	}
	generator := &cdrs.Generator{
		Sessions: service, Cdrs: upgraded, Tokens: upgraded, Groups: upgraded, Assets: upgraded, Registry: upgraded,
		Commands: upgraded, Parties: assets.TenantParties{Tenants: upgraded}, Orgs: orgs,
		Tx: evs.Tx, Events: evs.Events, Currency: "EUR",
	}
	service.Cdrs = generator
	sweeper := &cdrs.Sweeper{Generator: generator, Transactions: upgraded, Clock: clk, Interval: time.Minute}
	stop := ocpp16.StopTransactionHandler{
		Clock: clk, TokenStore: upgraded, RegistryStore: upgraded, OrgResolver: orgs, TransactionStore: upgraded,
		Tx: evs.Tx, Events: evs.Events, Analyzer: service.Analyzer, Sessions: service,
	}
	stopped := func(transactionId, meterStop int, at string) {
		t.Helper()
		_, err := stop.HandleCall(ctx, cdrTestStation, &types.StopTransactionJson{TransactionId: transactionId, MeterStop: meterStop, Timestamp: at})
		require.NoError(t, err)
	}
	cdrsOf := func(transactionId string) []*store.Cdr {
		t.Helper()
		stored, err := upgraded.ListCdrsForTransaction(ctx, cdrTestStation, transactionId)
		require.NoError(t, err)
		return stored
	}
	sweep := func() {
		t.Helper()
		clk.SetTime(clk.Now().Add(time.Minute))
		require.NoError(t, sweeper.Sweep(ctx))
	}
	assert.True(t, marked(oldId))
	assert.True(t, marked("tx-ended"))
	assert.False(t, marked(runningId))

	// 3. the first runs of the job: nothing is made for the transactions of the past
	sweep()
	sweep()
	assert.Equal(t, 1, count(), "the CDR that was there")
	assert.Empty(t, evs.Take(t))
	pending, err := upgraded.ListEndedTransactionsWithoutCdr(ctx, clk.Now(), 0, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)

	// 4. neither when the charge station sends the stop of such a transaction once more,
	// nor when its CDR is asked for; the CDR that was there is returned as it is
	stopped(1, 100_000, "2026-11-27T10:00:00Z")
	assert.Equal(t, []string{events.TypeSessionCompleted}, eventstest.Types(evs.Take(t)), "the stop is handled, without a CDR")
	_, err = generator.GenerateForTransaction(ctx, cdrTestStation, oldId)
	require.ErrorIs(t, err, cdrs.ErrNoCdr)
	existing, err := generator.GenerateForTransaction(ctx, cdrTestStation, "tx-ended")
	require.NoError(t, err)
	assert.Equal(t, cdrId, existing.Id)
	sweep()
	assert.Empty(t, cdrsOf(oldId))
	assert.Equal(t, 1, count())
	assert.Empty(t, evs.Take(t))

	// 5. the transaction that ran at the upgrade ends. Its charge station was offline and
	// times the stop before the upgrade: the CDR is made at its end all the same
	stopped(2, 115_000, "2026-11-28T13:00:00Z")
	assert.False(t, marked(runningId))
	ended := cdrsOf(runningId)
	require.Len(t, ended, 1)
	assert.Equal(t, time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC), ended[0].EndDateTime)
	assert.Equal(t, int64(4000), ended[0].TotalEnergyWh)
	assert.Equal(t, money.Price{ExclVat: 1_0000, InclVat: 1_0000}, ended[0].TotalCost)
	assert.False(t, ended[0].Unpriced)
	assert.Equal(t, testOrgA, ended[0].OrgId)
	created := createdCdrEvents(t, evs)
	require.Len(t, created, 1)
	assert.Equal(t, runningId, eventstest.Data[events.CdrCreatedData](t, created[0]).TransactionId)

	// 6. a stop of a transaction that the manager never saw, timed long before the
	// upgrade: it cannot be rated at its end, and the job gives it its unpriced CDR
	stopped(4242, 250_000, "2026-11-20T08:00:00Z")
	assert.False(t, marked(unknownId))
	assert.Empty(t, cdrsOf(unknownId))
	sweep()
	late := cdrsOf(unknownId)
	require.Len(t, late, 1)
	assert.True(t, late[0].Unpriced)
	require.NotNil(t, late[0].Remark)
	assert.Contains(t, *late[0].Remark, "not rated: the transaction ends before its start")
	assert.Equal(t, time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC), late[0].EndDateTime)
	assert.Len(t, createdCdrEvents(t, evs), 1)
	assert.Equal(t, 3, count())

	// 7. the later runs make nothing more
	sweep()
	sweep()
	assert.Equal(t, 3, count())
	assert.Empty(t, createdCdrEvents(t, evs))

	// 8. an operator who wants the CDR of one of the transactions of the past clears its
	// mark by hand: the job makes the CDR at its next run, with its event
	exec(`UPDATE transactions SET no_cdr = false WHERE charge_station_id = $1 AND id = $2`, cdrTestStation, oldId)
	sweep()
	wanted := cdrsOf(oldId)
	require.Len(t, wanted, 1)
	assert.Equal(t, int64(10000), wanted[0].TotalEnergyWh)
	assert.Equal(t, money.Price{ExclVat: 2_5000, InclVat: 2_5000}, wanted[0].TotalCost)
	created = createdCdrEvents(t, evs)
	require.Len(t, created, 1)
	assert.Equal(t, oldId, eventstest.Data[events.CdrCreatedData](t, created[0]).TransactionId)
	assert.Equal(t, 4, count())
	assert.Equal(t, cdrId, cdrsOf("tx-ended")[0].Id, "the CDR that was there is as it was")
}
