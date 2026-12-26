// SPDX-License-Identifier: Apache-2.0

package ocpp16_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/entitlements"
	"github.com/thoughtworks/maeve-csms/manager/events"
	msghandlers "github.com/thoughtworks/maeve-csms/manager/handlers"
	handlers "github.com/thoughtworks/maeve-csms/manager/handlers/ocpp16"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/status"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	clockTest "k8s.io/utils/clock/testing"
)

// A limit on the connectors of a tenant refuses a new registration, never what a charge
// station that is registered reports or does.
func TestStationOfATenantAtItsConnectorLimitStillReportsAndCharges(t *testing.T) {
	const orgA = "0193b2c4-0000-7000-8000-0000000000a1"
	const chargeStationId = "aaaa.cs001"
	ctx := context.Background()
	now, err := time.Parse(time.RFC3339, authorizeClockTime)
	require.NoError(t, err)
	clk := clockTest.NewFakePassiveClock(now)
	engine := inmemory.NewStore(clk)
	require.NoError(t, engine.PutTenant(ctx, &store.Tenant{
		OrgId: orgA, Path: store.OrgPathLabel(orgA), Slug: "tenant-a", OrgKey: "aaaa", Hostnames: []string{"a.example"},
		EntitlementsVersion: 1,
		Entitlements:        json.RawMessage(`{"version":1,"limits":{"cpms.connectors.max":{"value":1,"enforcement":"hard","scope":"org"}}}`),
	}))
	token := rfidToken("MYRFIDCARD")
	token.OrgId = orgA
	require.NoError(t, engine.SetToken(ctx, token))
	require.NoError(t, engine.SetChargeStationAuth(ctx, chargeStationId, &store.ChargeStationAuth{OrgId: orgA}))
	resolver := &tenancy.Resolver{Mode: tenancy.ModeMulti, Tenants: engine, Stations: engine}
	enforcer := &entitlements.Enforcer{Tenants: engine, Counter: engine, Mode: tenancy.ModeMulti}

	report := func(connectorId int) {
		t.Helper()
		resp, err := handlers.StatusNotificationHandler{Recorder: &status.Recorder{Status: engine, Clock: clk, Events: events.NopEmitter{}, Tx: engine}}.HandleCall(ctx, chargeStationId, &types.StatusNotificationJson{
			ConnectorId: connectorId,
			ErrorCode:   types.StatusNotificationJsonErrorCodeNoError,
			Status:      types.StatusNotificationJsonStatusAvailable,
		})
		require.NoError(t, err)
		assert.Equal(t, &types.StatusNotificationResponseJson{}, resp)
	}
	// what a new registration for the tenant would be answered with
	connectorsCounted := func() int64 {
		t.Helper()
		var exceeded *entitlements.LimitExceededError
		require.ErrorAs(t, enforcer.CheckConnectors(ctx, orgA, 1), &exceeded)
		return exceeded.Current
	}

	report(0)
	report(1)
	require.Equal(t, int64(1), connectorsCounted(), "the limit of the tenant is used up")

	// connectors beyond the limit are taken like any other
	report(2)
	report(3)
	statuses, err := engine.ListConnectorStatuses(ctx, chargeStationId)
	require.NoError(t, err)
	assert.Len(t, statuses, 4)
	assert.Equal(t, int64(3), connectorsCounted())

	// and the charge station authorizes and charges on one of them
	idTag := "MYRFIDCARD"
	resp, err := handlers.AuthorizeHandler{TokenStore: engine, OrgResolver: resolver, Clock: clk}.
		HandleCall(ctx, chargeStationId, &types.AuthorizeJson{IdTag: idTag})
	require.NoError(t, err)
	assert.Equal(t, types.AuthorizeResponseJsonIdTagInfoStatusAccepted, resp.(*types.AuthorizeResponseJson).IdTagInfo.Status)

	started := startTransaction(t, handlers.StartTransactionHandler{
		Clock: clk, TokenStore: engine, OrgResolver: resolver, TransactionStore: engine, ReservationStore: engine,
		Tx: engine, Events: events.NopEmitter{},
	}, chargeStationId, startTransactionRequest(idTag))
	assert.Equal(t, types.StartTransactionResponseJsonIdTagInfoStatusAccepted, started.IdTagInfo.Status)
}

func TestStatusNotificationHandler(t *testing.T) {
	// TODO: Update test with proper mock StatusStore
	t.Skip("Skipping until StatusStore mock is implemented")

	/*
		timestamp := "2023-05-01T01:00:00+01:00"
		req := &types.StatusNotificationJson{
			Timestamp:   &timestamp,
			ConnectorId: 2,
			ErrorCode:   types.StatusNotificationJsonErrorCodeNoError,
			Status:      types.StatusNotificationJsonStatusPreparing,
		}

		handler := handlers.StatusNotificationHandler{
			StatusStore: mockStore,
		}

		got, err := handler.HandleCall(context.Background(), "cs001", req)
		assert.NoError(t, err)

		want := &types.StatusNotificationResponseJson{}

		assert.Equal(t, want, got)
	*/
}

// connectorStatusRecorder records the connector status that a handler stores.
type connectorStatusRecorder struct {
	store.StatusStore
	got *store.ConnectorStatus
}

func (r *connectorStatusRecorder) SetConnectorStatus(_ context.Context, _ string, _ int, status *store.ConnectorStatus) error {
	r.got = status
	return nil
}

// The PostgreSQL store writes the UpdatedAt it is given: a status without one was stored
// as 0001-01-01. A 1.6 StatusNotification may also come without a timestamp.
func TestStatusNotificationSetsUpdatedAt(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	clk := clockTest.NewFakePassiveClock(now)
	engine := inmemory.NewStore(clk)
	recorder := &connectorStatusRecorder{StatusStore: engine}

	handler := handlers.StatusNotificationHandler{Recorder: &status.Recorder{Status: recorder, Clock: clk, Events: events.NopEmitter{}, Tx: engine}}
	resp, err := handler.HandleCall(context.Background(), "cs001", &types.StatusNotificationJson{
		ConnectorId: 1,
		ErrorCode:   types.StatusNotificationJsonErrorCodeNoError,
		Status:      types.StatusNotificationJsonStatusAvailable,
	})
	require.NoError(t, err)
	assert.Equal(t, &types.StatusNotificationResponseJson{}, resp)

	require.NotNil(t, recorder.got)
	assert.Nil(t, recorder.got.Timestamp)
	assert.Equal(t, now, recorder.got.UpdatedAt, "UpdatedAt is the time of the call")
}

// historyOrgs gives every charge station to one org.
type historyOrgs string

func (o historyOrgs) OrgIdForStationKey(context.Context, string) (string, error) {
	return string(o), nil
}

// A StatusNotification goes through the recorder of the statuses: a status that differs
// from the one before gets exactly one entry in the status history, a repeated one none.
func TestStatusNotificationIsRecordedInTheStatusHistory(t *testing.T) {
	const orgA = "0193b2c4-0000-7000-8000-0000000000a1"
	const chargeStationId = "aaaa.cs001"
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	clk := clockTest.NewFakePassiveClock(now)
	engine := inmemory.NewStore(clk)
	handler := handlers.StatusNotificationHandler{Recorder: &status.Recorder{
		Status: engine, History: engine, Orgs: historyOrgs(orgA), Clock: clk, Events: events.NopEmitter{}, Tx: engine,
	}}
	notify := func(req *types.StatusNotificationJson) {
		t.Helper()
		resp, err := handler.HandleCall(ctx, chargeStationId, req)
		require.NoError(t, err)
		assert.Equal(t, &types.StatusNotificationResponseJson{}, resp)
	}
	stationTime := "2026-12-01T11:00:30+01:00"
	vendorId, vendorErrorCode, info, groundFailure := "Acme", "E42", "door open", "GroundFailure"

	notify(&types.StatusNotificationJson{ConnectorId: 1, Status: types.StatusNotificationJsonStatusAvailable,
		ErrorCode: types.StatusNotificationJsonErrorCodeNoError})
	// the station repeats itself
	notify(&types.StatusNotificationJson{ConnectorId: 1, Status: types.StatusNotificationJsonStatusAvailable,
		ErrorCode: types.StatusNotificationJsonErrorCodeNoError})
	clk.SetTime(now.Add(time.Minute))
	notify(&types.StatusNotificationJson{ConnectorId: 1, Status: types.StatusNotificationJsonStatusFaulted,
		ErrorCode: types.StatusNotificationJsonErrorCodeGroundFailure, Info: &info, VendorId: &vendorId,
		VendorErrorCode: &vendorErrorCode, Timestamp: &stationTime})
	// the same status with another error code, and the station as a whole
	notify(&types.StatusNotificationJson{ConnectorId: 1, Status: types.StatusNotificationJsonStatusFaulted,
		ErrorCode: types.StatusNotificationJsonErrorCodeOverVoltage})
	notify(&types.StatusNotificationJson{ConnectorId: 0, Status: types.StatusNotificationJsonStatusUnavailable,
		ErrorCode: types.StatusNotificationJsonErrorCodeNoError})

	entries, err := engine.ListStatusHistoryRange(ctx, orgA, chargeStationId, store.StatusHistoryKindConnector, 0, 1, now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, entries, 3, "one entry for each change of connector 1")
	assert.Equal(t, "Available", entries[0].Status)
	assert.Equal(t, now, entries[0].EffectiveAt, "without a time of the station: the time of the manager")
	wantStationTime := time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC)
	assert.Equal(t, &store.StatusHistoryEntry{
		Id:               entries[1].Id,
		OrgId:            orgA,
		StationKey:       chargeStationId,
		ConnectorId:      1,
		Kind:             store.StatusHistoryKindConnector,
		Status:           "Faulted",
		ErrorCode:        &groundFailure,
		Info:             &info,
		VendorId:         &vendorId,
		VendorErrorCode:  &vendorErrorCode,
		StationTimestamp: &wantStationTime,
		EffectiveAt:      wantStationTime,
		RecordedAt:       now.Add(time.Minute),
	}, entries[1])
	assert.Equal(t, "OverVoltage", *entries[2].ErrorCode)

	whole, err := engine.ListStatusHistoryRange(ctx, orgA, chargeStationId, store.StatusHistoryKindConnector, 0, 0, now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, whole, 1)
	assert.Equal(t, "Unavailable", whole[0].Status)

	// the current status is the last one that was reported
	current, err := engine.GetConnectorStatus(ctx, chargeStationId, 1)
	require.NoError(t, err)
	assert.Equal(t, store.ConnectorStatusFaulted, current.Status)
	assert.Equal(t, store.ConnectorErrorCodeOverVoltage, current.ErrorCode)
}

// The router gives its recorder to the handler of the StatusNotification; without one the
// statuses are stored and no history is kept.
func TestNewRouterGivesTheStatusRecorderToTheHandler(t *testing.T) {
	clk := clockTest.NewFakePassiveClock(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	engine := inmemory.NewStore(clk)
	recorderOf := func(recorder *status.Recorder) *status.Recorder {
		t.Helper()
		router, ok := handlers.NewRouter(&FakeEmitter{}, clk, engine, events.NopEmitter{}, &tenancy.Resolver{Stations: engine},
			nil, nil, nil, nil, time.Minute, schemas.OcppSchemas, nil, nil, nil, nil, nil, nil, recorder, nil, nil).(*msghandlers.Router)
		require.True(t, ok)
		handler, ok := router.CallRoutes["StatusNotification"].Handler.(handlers.StatusNotificationHandler)
		require.True(t, ok)
		return handler.Recorder
	}

	recorder := &status.Recorder{Status: engine, History: engine, Clock: clk, Events: events.NopEmitter{}, Tx: engine}
	assert.Same(t, recorder, recorderOf(recorder))

	withoutHistory := recorderOf(nil)
	require.NotNil(t, withoutHistory)
	assert.Nil(t, withoutHistory.History)
	assert.Nil(t, withoutHistory.Orgs)
	changed, err := withoutHistory.RecordConnectorStatus(context.Background(), "cs001", status.ConnectorStatusUpdate{
		ConnectorId: 1, Status: store.ConnectorStatusAvailable, ErrorCode: store.ConnectorErrorCodeNoError,
	})
	require.NoError(t, err)
	assert.True(t, changed)
	current, err := engine.GetConnectorStatus(context.Background(), "cs001", 1)
	require.NoError(t, err)
	assert.Equal(t, store.ConnectorStatusAvailable, current.Status)
}
