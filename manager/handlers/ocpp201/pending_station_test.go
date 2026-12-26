// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/services"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	clockTest "k8s.io/utils/clock/testing"
)

// A charge station that connected without being registered is pending: it boots Pending
// and may not charge until it is approved. A decommissioned one boots Rejected and may
// not charge either. An active station is not affected.

const (
	pendingOrg       = "0193b2c4-0000-7000-8000-0000000000a1"
	pending201       = "aaaa.CP050"
	active201        = "aaaa.CP001"
	retired201       = "aaaa.CP002"
	pendingHeartbeat = 300
	pendingCard      = "MYRFIDCARD"
)

var pendingBootAt = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)

// pendingFixture is the BootNotification handler on an in-memory store with tenant A (org
// key aaaa) that has a pending, an active and a decommissioned station.
type pendingFixture struct {
	clock    *clockTest.FakePassiveClock
	engine   *inmemory.Store
	resolver *tenancy.Resolver
	events   *eventstest.Fixture
	reports  *recordingQueue
	syncs    *recordingSync
	handler  handlers.BootNotificationHandler
}

func newPendingFixture(t *testing.T, tenantConfig string) *pendingFixture {
	t.Helper()
	ctx := context.Background()
	clk := clockTest.NewFakePassiveClock(pendingBootAt)
	engine := inmemory.NewStore(clk)
	require.NoError(t, engine.PutTenant(ctx, &store.Tenant{
		OrgId: pendingOrg, Path: store.OrgPathLabel(pendingOrg), Slug: "tenant-a", OrgKey: "aaaa",
		Hostnames: []string{"a.example"}, ConfigVersion: 1, Config: json.RawMessage(tenantConfig),
	}))
	created, err := engine.RecordOnboardingConnection(ctx, pending201, pendingOrg, store.OnboardingTransportWs,
		store.OnboardingCredentialOpen, 50, pendingBootAt.Add(-time.Minute))
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, engine.SetChargeStationAuth(ctx, active201, &store.ChargeStationAuth{OrgId: pendingOrg}))
	require.NoError(t, engine.SetChargeStationAuth(ctx, retired201, &store.ChargeStationAuth{OrgId: pendingOrg}))
	require.NoError(t, engine.DecommissionChargeStation(ctx, retired201, nil))
	tok := &store.Token{OrgId: pendingOrg, CountryCode: "ES", PartyId: "CPO", Type: "RFID", Uid: pendingCard,
		ContractId: "ESCPO012345678V", Issuer: "CPO", Valid: true, CacheMode: store.CacheModeAlways}
	require.NoError(t, engine.SetToken(ctx, tok))

	domainEvents := eventstest.New(engine, pendingOrg, clk)
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
	f := &pendingFixture{clock: clk, engine: engine, resolver: resolver, events: domainEvents,
		reports: &recordingQueue{}, syncs: &recordingSync{}}
	f.handler = handlers.BootNotificationHandler{
		Clock:               clk,
		RuntimeDetailsStore: engine,
		StatusStore:         engine,
		RegistryStore:       engine,
		Tx:                  domainEvents.Tx,
		Events:              domainEvents.Events,
		HeartbeatInterval:   pendingHeartbeat,
		TenantConfig:        &tenancy.ConfigProvider{Resolver: resolver},
		BaseReports:         &handlers.BaseReports{Store: engine, Commands: f.reports, Orgs: resolver, Clock: clk},
		TariffSync:          f.syncs,
	}
	return f
}

func pendingBootRequest() *types.BootNotificationRequestJson {
	return &types.BootNotificationRequestJson{
		ChargingStation: types.ChargingStationType{
			VendorName:      "Acme",
			Model:           "Volt 22",
			SerialNumber:    makePtr("SN-50"),
			FirmwareVersion: makePtr("1.2.3"),
			Modem:           &types.ModemType{Iccid: makePtr("89340711000000000019"), Imsi: makePtr("214070000000001")},
		},
		Reason: types.BootReasonEnumTypePowerUp,
	}
}

func (f *pendingFixture) boot(t *testing.T, stationKey string) *types.BootNotificationResponseJson {
	t.Helper()
	resp, err := f.handler.HandleCall(context.Background(), stationKey, pendingBootRequest())
	require.NoError(t, err)
	got, ok := resp.(*types.BootNotificationResponseJson)
	require.True(t, ok, "unexpected response type %T", resp)
	return got
}

// reportsAsked returns the GetBaseReport commands that were queued.
func (f *pendingFixture) reportsAsked() int {
	f.reports.mu.Lock()
	defer f.reports.mu.Unlock()
	return len(f.reports.commands)
}

func TestBootNotificationOfAPendingOcpp201Station(t *testing.T) {
	ctx := context.Background()
	f := newPendingFixture(t, `{"version":1,"heartbeat_interval_s":120,"onboarding_boot_interval_s":90}`)

	got := f.boot(t, pending201)
	assert.Equal(t, &types.BootNotificationResponseJson{
		CurrentTime: "2026-12-21T09:00:00Z",
		Interval:    90,
		Status:      types.RegistrationStatusEnumTypePending,
		StatusInfo:  &types.StatusInfoType{ReasonCode: "PendingApproval"},
	}, got)

	evs := f.events.Take(t)
	require.Len(t, evs, 1)
	assert.Equal(t, events.TypeStationPending, evs[0].Type)
	assert.Equal(t, pendingOrg, evs[0].OrgId)
	assert.Equal(t, "urn:cpms:"+pendingOrg+":station/"+pending201, evs[0].Subject)
	assert.Equal(t, events.StationPendingData{
		StationKey:      pending201,
		StationId:       "CP050",
		Vendor:          "Acme",
		Model:           "Volt 22",
		SerialNumber:    makePtr("SN-50"),
		FirmwareVersion: makePtr("1.2.3"),
		Iccid:           makePtr("89340711000000000019"),
		Imsi:            makePtr("214070000000001"),
		FirstSeenAt:     pendingBootAt.Add(-time.Minute),
		Transport:       "ws",
		Credential:      "open",
	}, eventstest.Data[events.StationPendingData](t, evs[0]))

	// it is still pending, it was seen, and what it reported is recorded as for any station
	record, err := f.engine.LookupChargeStation(ctx, pending201)
	require.NoError(t, err)
	assert.Equal(t, store.StationStatePending, record.State)
	assert.Equal(t, pendingBootAt, record.Onboarding.LastSeenAt)
	assert.Equal(t, &pendingBootAt, record.Onboarding.NotifiedAt)
	require.NotNil(t, record.Runtime)
	assert.Equal(t, "2.0.1", record.Runtime.OcppVersion)
	assert.Equal(t, makePtr("Acme"), record.Runtime.Vendor)
	assert.Equal(t, makePtr("89340711000000000019"), record.Runtime.Iccid)
	status, err := f.engine.GetChargeStationStatus(ctx, pending201)
	require.NoError(t, err)
	assert.True(t, status.Connected)

	// it is not configured while it is pending
	assert.Zero(t, f.reportsAsked(), "no base report")
	assert.Empty(t, f.syncs.synced(), "no tariff configuration")

	t.Run("one station.pending while the station is pending", func(t *testing.T) {
		f.clock.SetTime(pendingBootAt.Add(90 * time.Second))
		got := f.boot(t, pending201)
		assert.Equal(t, types.RegistrationStatusEnumTypePending, got.Status)
		assert.Equal(t, 90, got.Interval)
		assert.Empty(t, f.events.Take(t))

		record, err := f.engine.LookupChargeStation(ctx, pending201)
		require.NoError(t, err)
		assert.Equal(t, pendingBootAt.Add(90*time.Second), record.Onboarding.LastSeenAt)
		assert.Equal(t, &pendingBootAt, record.Onboarding.NotifiedAt)
	})
}

func TestBootNotificationOfAPendingOcpp201StationHasTheDefaultInterval(t *testing.T) {
	for name, config := range map[string]string{
		"a tenant without a config":                   `{}`,
		"a tenant that has not set a boot interval":   `{"version":1,"heartbeat_interval_s":120}`,
		"a tenant whose config cannot be read at all": `{"version":1,"onboarding_mode":"open"}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := newPendingFixture(t, config).boot(t, pending201)
			assert.Equal(t, types.RegistrationStatusEnumTypePending, got.Status)
			assert.Equal(t, 60, got.Interval)
		})
	}
}

func TestBootNotificationOfADecommissionedOcpp201Station(t *testing.T) {
	f := newPendingFixture(t, `{"version":1,"heartbeat_interval_s":120}`)

	got := f.boot(t, retired201)
	assert.Equal(t, &types.BootNotificationResponseJson{
		CurrentTime: "2026-12-21T09:00:00Z",
		Interval:    120,
		Status:      types.RegistrationStatusEnumTypeRejected,
	}, got)
	assert.Empty(t, f.events.Take(t))
	assert.Zero(t, f.reportsAsked())
	assert.Empty(t, f.syncs.synced())
}

func TestBootNotificationOfAnActiveOcpp201StationIsAcceptedAndConfigured(t *testing.T) {
	f := newPendingFixture(t, `{"version":1,"heartbeat_interval_s":120,"onboarding_boot_interval_s":90}`)

	got := f.boot(t, active201)
	assert.Equal(t, &types.BootNotificationResponseJson{
		CurrentTime: "2026-12-21T09:00:00Z",
		Interval:    120,
		Status:      types.RegistrationStatusEnumTypeAccepted,
	}, got)
	assert.Eventually(t, func() bool { return f.reportsAsked() == 1 }, 5*time.Second, 10*time.Millisecond, "base report")
	assert.Equal(t, []string{active201}, f.syncs.synced(), "tariff configuration")

	// the base report is asked once
	got = f.boot(t, active201)
	assert.Equal(t, types.RegistrationStatusEnumTypeAccepted, got.Status)
	assert.Never(t, func() bool { return f.reportsAsked() > 1 }, 200*time.Millisecond, 10*time.Millisecond)

	// so is a station without a record, as before there was a registry
	got = f.boot(t, "aaaa.CP099")
	assert.Equal(t, types.RegistrationStatusEnumTypeAccepted, got.Status)
	assert.Equal(t, 120, got.Interval)
	assert.Empty(t, f.events.Take(t))
}

// registry201WithoutRecords is a storage backend without a registry, like Firestore.
type registry201WithoutRecords struct {
	store.ChargeStationRegistryStore
}

func (registry201WithoutRecords) LookupChargeStation(context.Context, string) (*store.ChargeStation, error) {
	return nil, fmt.Errorf("LookupChargeStation: %w", store.ErrNotImplemented)
}

func TestBootNotificationOfAnOcpp201StationWithoutARegistryIsAccepted(t *testing.T) {
	f := newPendingFixture(t, `{}`)
	f.handler.RegistryStore = registry201WithoutRecords{}
	got := f.boot(t, pending201)
	assert.Equal(t, types.RegistrationStatusEnumTypeAccepted, got.Status)
	assert.Equal(t, pendingHeartbeat, got.Interval)

	f.handler.RegistryStore = nil
	got = f.boot(t, pending201)
	assert.Equal(t, types.RegistrationStatusEnumTypeAccepted, got.Status)
	assert.Empty(t, f.events.Take(t))
}

// failingRegistry201 cannot read the registry.
type failingRegistry201 struct {
	store.ChargeStationRegistryStore
	err error
}

func (r failingRegistry201) LookupChargeStation(context.Context, string) (*store.ChargeStation, error) {
	return nil, r.err
}

// As the OCPP 1.6 BootNotification: a state that cannot be read fails the boot, and the
// station boots again. What it reported is recorded first.
func TestBootNotificationOfAnOcpp201StationFailsWhenTheStateCannotBeRead(t *testing.T) {
	f := newPendingFixture(t, `{}`)
	registryErr := errors.New("database is down")
	f.handler.RegistryStore = failingRegistry201{err: registryErr}

	resp, err := f.handler.HandleCall(context.Background(), "aaaa.CP077", pendingBootRequest())
	assert.ErrorIs(t, err, registryErr)
	assert.Nil(t, resp)
	details, err := f.engine.LookupChargeStationRuntimeDetails(context.Background(), "aaaa.CP077")
	require.NoError(t, err)
	require.NotNil(t, details)
	assert.Equal(t, "2.0.1", details.OcppVersion)
}

// kicks records the stations whose queued commands are sent.
type kicks chan string

func (k kicks) Kick(_ context.Context, stationKey string) error {
	k <- stationKey
	return nil
}

func TestBootNotificationOfAnOcpp201StationSendsItsQueuedCommands(t *testing.T) {
	for station, wantKick := range map[string]bool{pending201: true, active201: true, retired201: false} {
		t.Run(station, func(t *testing.T) {
			f := newPendingFixture(t, `{}`)
			kicked := make(kicks, 1)
			f.handler.CommandKicker = kicked
			f.boot(t, station)
			select {
			case got := <-kicked:
				assert.True(t, wantKick, "kicked %s", got)
				assert.Equal(t, station, got)
			case <-time.After(200 * time.Millisecond):
				assert.False(t, wantKick, "not kicked")
			}
		})
	}
}

func TestAuthorizeAtAnOcpp201StationThatMayNotCharge(t *testing.T) {
	f := newPendingFixture(t, `{}`)
	handler := handlers.AuthorizeHandler{TokenAuthService: &services.OcppTokenAuthService{
		Clock: f.clock, TokenStore: f.engine, OrgResolver: f.resolver, Registry: f.engine, AllowAnyToken: true,
	}}
	authorize := func(stationKey string) types.AuthorizationStatusEnumType {
		t.Helper()
		resp, err := handler.HandleCall(context.Background(), stationKey, &types.AuthorizeRequestJson{
			IdToken: types.IdTokenType{IdToken: pendingCard, Type: types.IdTokenEnumTypeISO14443},
		})
		require.NoError(t, err)
		return resp.(*types.AuthorizeResponseJson).IdTokenInfo.Status
	}

	assert.Equal(t, types.AuthorizationStatusEnumTypeInvalid, authorize(pending201))
	assert.Equal(t, types.AuthorizationStatusEnumTypeInvalid, authorize(retired201))
	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, authorize(active201))
}

// A station that may not charge starts no transaction: whatever the events of a
// transaction that is not stored say, nothing of it is stored, a token is Invalid, and the
// station gets an answer (no CallError, which it would send again and again).
func TestTransactionEventsOfAStationThatMayNotChargeStartNoTransaction(t *testing.T) {
	ctx := context.Background()
	for _, state := range []store.StationState{store.StationStatePending, store.StationStateDecommissioned} {
		t.Run(string(state), func(t *testing.T) {
			queue := &recordingQueue{}
			f := withCostUpdates(newCostFixture(t), queue)
			evs := withEvents(f)
			cdrs := &recordingCdrs{}
			f.handler.Sessions.Cdrs = cdrs
			require.NoError(t, f.engine.SetChargeStationState(ctx, tariffStation, state, nil))

			started := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
			assert.Equal(t, &types.TransactionEventResponseJson{
				IdTokenInfo: &types.IdTokenInfoType{Status: types.AuthorizationStatusEnumTypeInvalid},
			}, started)
			updated := f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1))
			assert.Equal(t, &types.TransactionEventResponseJson{}, updated)
			ended := f.answer(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1))
			assert.Equal(t, &types.TransactionEventResponseJson{}, ended)

			transaction, err := f.engine.FindTransaction(ctx, tariffStation, "tx-1")
			require.NoError(t, err)
			assert.Nil(t, transaction, "no transaction")
			assert.Empty(t, evs.Take(t), "no session event")
			assert.Zero(t, queue.calls, "no CostUpdated")
			assert.Empty(t, cdrs.transactions, "no CDR")
		})
	}
}

// A transaction that runs when its station is decommissioned is recorded to its end, as
// in OCPP 1.6, where only StartTransaction is refused: its meter values, its cost and its
// CDR are not lost.
func TestATransactionOfAStationThatIsDecommissionedIsRecordedToItsEnd(t *testing.T) {
	ctx := context.Background()
	f := newCostFixture(t)
	evs := withEvents(f)
	cdrs := &recordingCdrs{}
	f.handler.Sessions.Cdrs = cdrs

	started := f.answer(t, withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
	assert.Equal(t, types.AuthorizationStatusEnumTypeAccepted, started.IdTokenInfo.Status)
	require.NoError(t, f.engine.DecommissionChargeStation(ctx, tariffStation, nil))

	f.answer(t, analysisEvent(types.TransactionEventEnumTypeUpdated, "tx-1", 1, 30, 105_500, 1, 1))
	ended := f.answer(t, analysisEvent(types.TransactionEventEnumTypeEnded, "tx-1", 2, 60, 111_000, 1, 1))

	assert.Equal(t, makePtr(3.3), ended.TotalCost)
	transaction := f.stored(t, "tx-1")
	assert.Equal(t, makePtr(int64(11_000)), transaction.EnergyWh)
	assert.NotEmpty(t, transaction.MeterValues, "its meter values")
	require.NotNil(t, transaction.Cost)
	assert.True(t, transaction.Cost.Final)
	assert.Equal(t, []string{"tx-1"}, cdrs.transactions)
	assert.Equal(t, []string{events.TypeSessionStarted, events.TypeSessionUpdated, events.TypeSessionCompleted},
		eventstest.Types(evs.Take(t)))
}

// failingTransactionRegistry is the store of the fixture whose registry cannot be read.
type failingTransactionRegistry struct {
	store.Engine
	err error
}

func (r failingTransactionRegistry) LookupChargeStation(context.Context, string) (*store.ChargeStation, error) {
	return nil, r.err
}

// As the OCPP 1.6 StartTransaction: a state that cannot be read fails the event, and the
// station sends it again.
func TestATransactionEventFailsWhenTheStateOfTheStationCannotBeRead(t *testing.T) {
	f := newCostFixture(t)
	registryErr := errors.New("database is down")
	f.handler.Store = failingTransactionRegistry{Engine: f.engine, err: registryErr}

	resp, err := f.handler.HandleCall(context.Background(), tariffStation,
		withToken(analysisEvent(types.TransactionEventEnumTypeStarted, "tx-1", 0, 0, 100_000, 1, 1), "RFID0001"))
	assert.ErrorIs(t, err, registryErr)
	assert.Nil(t, resp)
	transaction, err := f.engine.FindTransaction(context.Background(), tariffStation, "tx-1")
	require.NoError(t, err)
	assert.Nil(t, transaction)
}
