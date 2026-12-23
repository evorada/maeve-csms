// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/handlers"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/schemas"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/testutil"
	"github.com/thoughtworks/maeve-csms/manager/transport"
	"go.opentelemetry.io/otel/codes"
	"k8s.io/utils/clock"
)

// newResultRouter is the router of OCPP 2.0.1 on an in-memory store, without the optional
// services.
func newResultRouter(t *testing.T, engine *inmemory.Store) *handlers.Router {
	t.Helper()
	router, ok := ocpp201.NewRouter(&fakeEmitter{}, clock.RealClock{}, engine, &tenancy.Resolver{Stations: engine}, nil,
		&fakeCertValidationService{}, &fakeChargeStationCertProvider{}, &fakeContractCertProvider{},
		5*time.Minute, schemas.OcppSchemas, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil).(*handlers.Router)
	require.True(t, ok)
	return router
}

// Every call that the CSMS can make has the route of its result, with the request type
// and the schemas of the action, and every OCPP 2.0.1 action of the command queue can be
// made: a command whose result has no route is never completed by its handler, and one
// that the CallMaker does not know is never sent.
func TestEveryCallOfTheCsmsHasTheRouteOfItsResult(t *testing.T) {
	router := newResultRouter(t, inmemory.NewStore(clock.RealClock{}))
	maker := ocpp201.NewCallMaker(&fakeEmitter{})

	made := map[string]bool{}
	for requestType, action := range maker.Actions {
		made[action] = true
		route, ok := router.CallResultRoutes[action]
		if !assert.True(t, ok, "%s has no result route", action) {
			continue
		}
		assert.Equal(t, requestType, reflect.TypeOf(route.NewRequest()), action)
		assert.Equal(t, "ocpp201/"+action+"Request.json", route.RequestSchema, action)
		assert.Equal(t, "ocpp201/"+action+"Response.json", route.ResponseSchema, action)
		assert.NotNil(t, route.NewResponse(), action)
		assert.NotNil(t, route.Handler, action)
	}

	actions := commands.Actions(transport.OcppVersion201)
	require.NotEmpty(t, actions)
	for _, action := range actions {
		spec, _ := commands.Lookup(transport.OcppVersion201, action)
		assert.True(t, made[action], "%s of the command queue is not known to the CallMaker", action)
		route, ok := router.CallResultRoutes[action]
		if assert.True(t, ok, "%s of the command queue has no result route", action) {
			assert.Equal(t, spec.RequestSchema, route.RequestSchema, action)
			assert.Equal(t, spec.ResponseSchema, route.ResponseSchema, action)
		}
	}
}

// Every schema that a route of the router names is a file of the OCPP schemas.
func TestEverySchemaOfTheRouterExists(t *testing.T) {
	router := newResultRouter(t, inmemory.NewStore(clock.RealClock{}))
	exists := func(name, action string) {
		t.Helper()
		_, err := fs.Stat(schemas.OcppSchemas, name)
		assert.NoError(t, err, "%s: %s", action, name)
	}
	for action, route := range router.CallRoutes {
		exists(route.RequestSchema, action)
		exists(route.ResponseSchema, action)
	}
	for action, route := range router.CallResultRoutes {
		exists(route.RequestSchema, action)
		exists(route.ResponseSchema, action)
	}
}

// routeResult has the router handle the result of a call and checks that it was handled
// without error. It returns the attributes that the handler set.
func routeResult(t *testing.T, router *handlers.Router, action string, request ocpp.Request, response ocpp.Response) {
	t.Helper()
	requestPayload, err := json.Marshal(request)
	require.NoError(t, err)
	responsePayload, err := json.Marshal(response)
	require.NoError(t, err)

	tracer, exporter := testutil.GetTracer()
	func() {
		ctx, span := tracer.Start(context.Background(), "test")
		defer span.End()
		router.Handle(ctx, "cs001", &transport.Message{
			MessageType:     transport.MessageTypeCallResult,
			Action:          action,
			MessageId:       "0193b2c4-0000-7000-8000-00000000c001",
			RequestPayload:  requestPayload,
			ResponsePayload: responsePayload,
		})
	}()
	spans := exporter.GetSpans()
	require.NotEmpty(t, spans)
	assert.Equal(t, codes.Ok, spans[0].Status.Code, action)
	assert.Empty(t, spans[0].Events, action)
}

func TestReservationResultsAreRoutedAndStored(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	router := newResultRouter(t, engine)

	routeResult(t, router, "ReserveNow", &types.ReserveNowRequestJson{
		Id: 12, ExpiryDateTime: "2026-12-20T12:00:00Z", EvseId: makePtr(2),
		IdToken: types.IdTokenType{IdToken: "DEADBEEF", Type: types.IdTokenEnumTypeISO14443},
	}, &types.ReserveNowResponseJson{Status: types.ReserveNowStatusEnumTypeAccepted})

	reservation, err := engine.GetReservation(ctx, 12)
	require.NoError(t, err)
	require.NotNil(t, reservation, "the accepted reservation is stored")
	assert.Equal(t, "cs001", reservation.ChargeStationId)
	assert.Equal(t, "DEADBEEF", reservation.IdTag)
	assert.Equal(t, store.ReservationStatusAccepted, reservation.Status)

	routeResult(t, router, "ReserveNow", &types.ReserveNowRequestJson{
		Id: 13, ExpiryDateTime: "2026-12-20T12:00:00Z",
		IdToken: types.IdTokenType{IdToken: "DEADBEEF", Type: types.IdTokenEnumTypeISO14443},
	}, &types.ReserveNowResponseJson{Status: types.ReserveNowStatusEnumTypeOccupied})
	rejected, err := engine.GetReservation(ctx, 13)
	require.NoError(t, err)
	assert.Nil(t, rejected, "a reservation that the station did not accept is not stored")

	routeResult(t, router, "CancelReservation", &types.CancelReservationRequestJson{ReservationId: 12},
		&types.CancelReservationResponseJson{Status: types.CancelReservationStatusEnumTypeRejected})
	reservation, err = engine.GetReservation(ctx, 12)
	require.NoError(t, err)
	assert.Equal(t, store.ReservationStatusAccepted, reservation.Status, "a rejected cancellation leaves it")

	routeResult(t, router, "CancelReservation", &types.CancelReservationRequestJson{ReservationId: 12},
		&types.CancelReservationResponseJson{Status: types.CancelReservationStatusEnumTypeAccepted})
	reservation, err = engine.GetReservation(ctx, 12)
	require.NoError(t, err)
	assert.Equal(t, store.ReservationStatusCancelled, reservation.Status)
}

func TestADataTransferResultWithoutVendorRouteIsLeftAlone(t *testing.T) {
	router := newResultRouter(t, inmemory.NewStore(clock.RealClock{}))
	routeResult(t, router, "DataTransfer", &types.DataTransferRequestJson{VendorId: "com.example", MessageId: makePtr("Ping")},
		&types.DataTransferResponseJson{Status: types.DataTransferStatusEnumTypeUnknownVendorId})
}

func TestAGetLocalListVersionResultStoresTheVersion(t *testing.T) {
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	router := newResultRouter(t, engine)

	routeResult(t, router, "GetLocalListVersion", &types.GetLocalListVersionRequestJson{},
		&types.GetLocalListVersionResponseJson{VersionNumber: 7})

	version, err := engine.GetLocalListVersion(ctx, "cs001")
	require.NoError(t, err)
	assert.Equal(t, 7, version)
}

// The result of a SetVariableMonitoring that the command queue sent (the id of the call
// is the id of the command) gives the pending monitors of the command their monitor ids.
func TestSetVariableMonitoringResultsAreRoutedToThePendingMonitorsOfTheCommand(t *testing.T) {
	const commandId = "0193b2c4-0000-7000-8000-00000000c001" // the id of the call of routeResult
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	router := newResultRouter(t, engine)
	req := &types.SetVariableMonitoringRequestJson{SetMonitoringData: []types.SetMonitoringDataType{
		setMonitoringData("EVSE", "Current", 2), setMonitoringData("EVSE", "Power", 3),
	}}
	storePending(t, engine, "cs001", commandId, req)

	routeResult(t, router, "SetVariableMonitoring", req, &types.SetVariableMonitoringResponseJson{
		SetMonitoringResult: []types.SetMonitoringResultType{
			setMonitoringResult(types.SetMonitoringStatusEnumTypeDuplicate, nil),
			setMonitoringResult(types.SetMonitoringStatusEnumTypeAccepted, makePtr(12)),
		},
	})

	monitors, err := engine.ListVariableMonitoringByCommand(ctx, "cs001", commandId)
	require.NoError(t, err)
	require.Len(t, monitors, 2)
	assert.Equal(t, "Current", monitors[0].VariableName)
	assert.Equal(t, "Duplicate", monitors[0].Status)
	assert.Equal(t, "Power", monitors[1].VariableName)
	assert.Equal(t, makePtr(12), monitors[1].MonitorId)
	assert.Equal(t, store.VariableMonitoringAccepted, monitors[1].Status)
}

// The results of the display message commands are routed to their handlers with the
// store: a SetDisplayMessage settles the pending message of its command, a
// ClearDisplayMessage removes the message.
func TestDisplayMessageResultsAreRoutedToTheStore(t *testing.T) {
	const commandId = "0193b2c4-0000-7000-8000-00000000c001" // the id of the call of routeResult
	ctx := context.Background()
	engine := inmemory.NewStore(clock.RealClock{})
	router := newResultRouter(t, engine)
	storeDisplayMessage(t, engine, "cs001", 7, "Welcome", store.DisplayMessagePending, store.DisplayMessageSourceCsms, makePtr(commandId))
	storeDisplayMessage(t, engine, "cs001", 8, "Bye", store.DisplayMessageClearing, store.DisplayMessageSourceCsms, makePtr("0193b2c4-0000-7000-8000-00000000c0ff"))

	routeResult(t, router, "SetDisplayMessage", &types.SetDisplayMessageRequestJson{Message: messageInfo(7, "Welcome")},
		&types.SetDisplayMessageResponseJson{Status: types.DisplayMessageStatusEnumTypeNotSupportedState})
	routeResult(t, router, "ClearDisplayMessage", &types.ClearDisplayMessageRequestJson{Id: 8},
		&types.ClearDisplayMessageResponseJson{Status: types.ClearMessageStatusEnumTypeAccepted})

	set, err := engine.GetDisplayMessage(ctx, "cs001", 7)
	require.NoError(t, err)
	assert.Equal(t, store.DisplayMessageRejected, set.SyncStatus)
	assert.Equal(t, makePtr("NotSupportedState"), set.SyncError)
	cleared, err := engine.GetDisplayMessage(ctx, "cs001", 8)
	require.NoError(t, err)
	assert.Nil(t, cleared)
	assert.NotNil(t, router.CallResultRoutes["ClearDisplayMessage"].ErrorHandler, "a refused clearing restores the message")
}
