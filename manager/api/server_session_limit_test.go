// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/events"
	ocpp16types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// limitTransaction is the OCPP 1.6 transaction id of the transaction that runs in the
// session limit tests.
const limitTransaction = 42

// limitPath is the path of the limit of a transaction of a charge station.
func limitPath(csId string, transactionId string) string {
	return "/cs/" + csId + "/transaction/" + transactionId + "/limit"
}

// runningTransaction stores a transaction of the charge station that runs on connector
// 2, with the OCPP 1.6 transaction id n.
func runningTransaction(t *testing.T, engine store.Engine, csId string, n int) {
	t.Helper()
	ctx := context.Background()
	id := ocpp16types.ConvertToUUID(n)
	require.NoError(t, engine.CreateTransaction(ctx, csId, id, "DEADBEEF", "ISO14443", nil, 0, false))
	connector := 2
	require.NoError(t, engine.UpdateTransactionDetails(ctx, csId, id, &store.TransactionDetails{ConnectorId: &connector}))
}

// newLimitFixture is the fixture of the command operations with a transaction that runs
// on stationOfA.
func newLimitFixture(t *testing.T) *commandsFixture {
	t.Helper()
	f := newWrappersFixture(t)
	runningTransaction(t, f.engine, stationOfA, limitTransaction)
	return f
}

// The TxProfile of 16 A for the transaction that runs: the profile id is the transaction
// id, at stack level 0, Absolute, with one period from 0.
const txProfileOf16A = `{"connectorId":2,"csChargingProfiles":{"chargingProfileId":42,"transactionId":42,` +
	`"stackLevel":0,"chargingProfilePurpose":"TxProfile","chargingProfileKind":"Absolute",` +
	`"chargingSchedule":{"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":16}]}}}`

func TestSetSessionLimitSendsATxProfileOfTheTransaction(t *testing.T) {
	for name, transactionId := range map[string]string{
		"OCPP transaction id": strconv.Itoa(limitTransaction),
		"id in the manager":   ocpp16types.ConvertToUUID(limitTransaction),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)

			rr := f.call(commandCaller(), http.MethodPut, limitPath(stationOfA, transactionId), `{"limit":16,"unit":"A"}`)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

			calls := f.sentCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, "SetChargingProfile", calls[0].Action)
			assert.JSONEq(t, txProfileOf16A, string(calls[0].RequestPayload))
			got := decodeCommand(t, rr)
			assert.Equal(t, calls[0].MessageId, got.Id.String())
			assert.Equal(t, "/api/v0/commands/"+got.Id.String(), rr.Header().Get("Location"))
			stored := f.stored(t, got.Id.String())
			assert.Equal(t, orgA, stored.OrgId)
			require.NotNil(t, stored.Actor)
			assert.Equal(t, "user:test", *stored.Actor)
		})
	}
}

func TestSetSessionLimitRoundsToOneDecimalAndTakesTheStackLevelOfTheConfig(t *testing.T) {
	f := newLimitFixture(t)
	srv, err := api.NewServer(f.engine, f.clock, nil, events.NopEmitter{}, api.WithScoper(f.scoper),
		api.WithCommands(f.service), api.WithSessionLimitStackLevel(3))
	require.NoError(t, err)
	router := routerOf(t, srv, f.scoper, func(r *http.Request) *tenancy.Principal {
		p, _ := tenancy.FromContext(r.Context())
		return p
	})

	rr := serve(router, as(commandCaller(), http.MethodPut, limitPath(stationOfA, "42"),
		`{"limit":10.04,"unit":"W","numberPhases":1,"minChargingRate":1.26}`))
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

	calls := f.sentCalls()
	require.Len(t, calls, 1)
	assert.JSONEq(t, `{"connectorId":2,"csChargingProfiles":{"chargingProfileId":42,"transactionId":42,`+
		`"stackLevel":3,"chargingProfilePurpose":"TxProfile","chargingProfileKind":"Absolute",`+
		`"chargingSchedule":{"chargingRateUnit":"W","minChargingRate":1.3,`+
		`"chargingSchedulePeriod":[{"startPeriod":0,"limit":10,"numberPhases":1}]}}}`, string(calls[0].RequestPayload))
}

func TestSessionLimitOperationsRefuse(t *testing.T) {
	ctx := context.Background()
	const otherOrgTransaction = 43

	tests := []struct {
		name          string
		method        string
		csId          string
		transactionId string
		body          string
		// settings (may be nil) is the ChargingScheduleAllowedChargingRateUnit of stationOfA
		settings *store.ChargeStationSetting
		prepare  func(t *testing.T, f *commandsFixture)
		code     int
		error    string
	}{
		{name: "an ended transaction", method: http.MethodPut, csId: stationOfA, transactionId: "42", body: `{"limit":16,"unit":"A"}`,
			prepare: func(t *testing.T, f *commandsFixture) {
				require.NoError(t, f.engine.EndTransaction(ctx, stationOfA, ocpp16types.ConvertToUUID(42), "DEADBEEF", "ISO14443", nil, 1))
			},
			code: http.StatusConflict, error: "transaction_not_active"},
		{name: "lifting the limit of an ended transaction", method: http.MethodDelete, csId: stationOfA, transactionId: "42",
			prepare: func(t *testing.T, f *commandsFixture) {
				require.NoError(t, f.engine.EndTransaction(ctx, stationOfA, ocpp16types.ConvertToUUID(42), "DEADBEEF", "ISO14443", nil, 1))
			},
			code: http.StatusConflict, error: "transaction_not_active"},
		{name: "a transaction without a connector", method: http.MethodPut, csId: stationOfA, transactionId: "44", body: `{"limit":16,"unit":"A"}`,
			prepare: func(t *testing.T, f *commandsFixture) {
				require.NoError(t, f.engine.CreateTransaction(ctx, stationOfA, ocpp16types.ConvertToUUID(44), "DEADBEEF", "ISO14443", nil, 0, false))
			},
			code: http.StatusConflict, error: "transaction_not_active"},
		{name: "an unknown transaction", method: http.MethodPut, csId: stationOfA, transactionId: "7", body: `{"limit":16,"unit":"A"}`,
			code: http.StatusNotFound},
		{name: "the limit of an unknown transaction", method: http.MethodGet, csId: stationOfA, transactionId: "7",
			code: http.StatusNotFound},
		{name: "a transaction of another charge station", method: http.MethodDelete, csId: offlineStationOfA, transactionId: "42",
			code: http.StatusNotFound},
		{name: "a charge station outside the scope", method: http.MethodPut, csId: stationOfB, transactionId: "42", body: `{"limit":16,"unit":"A"}`,
			code: http.StatusNotFound},
		{name: "a transaction of another org on the charge station", method: http.MethodPut, csId: stationOfA,
			transactionId: strconv.Itoa(otherOrgTransaction), body: `{"limit":16,"unit":"A"}`,
			prepare: func(t *testing.T, f *commandsFixture) {
				// the transaction started while the charge station belonged to B
				_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{StationKey: stationOfA, FromOrgId: orgA, ToOrgId: orgB})
				require.NoError(t, err)
				runningTransaction(t, f.engine, stationOfA, otherOrgTransaction)
				_, err = f.engine.TransferChargeStation(ctx, store.TransferParams{StationKey: stationOfA, FromOrgId: orgB, ToOrgId: orgA})
				require.NoError(t, err)
			},
			code: http.StatusNotFound},
		{name: "the limit of a transaction of another org", method: http.MethodGet, csId: stationOfA,
			transactionId: strconv.Itoa(otherOrgTransaction),
			prepare: func(t *testing.T, f *commandsFixture) {
				_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{StationKey: stationOfA, FromOrgId: orgA, ToOrgId: orgB})
				require.NoError(t, err)
				runningTransaction(t, f.engine, stationOfA, otherOrgTransaction)
				transactionId := otherOrgTransaction
				require.NoError(t, f.engine.SetChargingProfile(ctx, &store.ChargingProfile{ChargeStationId: stationOfA, ConnectorId: 2,
					ChargingProfileId: otherOrgTransaction, TransactionId: &transactionId, ChargingProfilePurpose: store.ChargingProfilePurposeTxProfile,
					ChargingProfileKind: store.ChargingProfileKindAbsolute, ChargingSchedule: store.ChargingSchedule{ChargingRateUnit: store.ChargingRateUnitA,
						ChargingSchedulePeriod: []store.ChargingSchedulePeriod{{Limit: 6}}}}))
				_, err = f.engine.TransferChargeStation(ctx, store.TransferParams{StationKey: stationOfA, FromOrgId: orgB, ToOrgId: orgA})
				require.NoError(t, err)
			},
			code: http.StatusNotFound},
		{name: "an id that is no transaction id", method: http.MethodPut, csId: stationOfA, transactionId: "tx-1", body: `{"limit":16,"unit":"A"}`,
			code: http.StatusBadRequest, error: "is neither an OCPP 1.6 transaction id"},
		{name: "an id beyond 32 bits", method: http.MethodDelete, csId: stationOfA, transactionId: "4294967338",
			code: http.StatusBadRequest, error: "is neither an OCPP 1.6 transaction id"},
		{name: "the id of an OCPP 2.0.1 transaction", method: http.MethodGet, csId: stationOfA, transactionId: "0193b2c4-0000-7000-8000-00000000002a",
			code: http.StatusBadRequest, error: "is neither an OCPP 1.6 transaction id"},
		{name: "no limit", method: http.MethodPut, csId: stationOfA, transactionId: "42", body: `{"unit":"A"}`,
			code: http.StatusBadRequest},
		{name: "a limit that rounds to 0", method: http.MethodPut, csId: stationOfA, transactionId: "42", body: `{"limit":0.04,"unit":"A"}`,
			code: http.StatusBadRequest},
		{name: "an unknown unit", method: http.MethodPut, csId: stationOfA, transactionId: "42", body: `{"limit":16,"unit":"kW"}`,
			code: http.StatusBadRequest},
		{name: "four phases", method: http.MethodPut, csId: stationOfA, transactionId: "42", body: `{"limit":16,"unit":"A","numberPhases":4}`,
			code: http.StatusBadRequest},
		{name: "watts on a charge station that takes amps only", method: http.MethodPut, csId: stationOfA, transactionId: "42", body: `{"limit":7400,"unit":"W"}`,
			settings: &store.ChargeStationSetting{Value: "Current", Status: store.ChargeStationSettingStatusAccepted},
			code:     http.StatusUnprocessableEntity, error: "unit_not_supported"},
		{name: "amps on a charge station that takes watts only", method: http.MethodPut, csId: stationOfA, transactionId: "42", body: `{"limit":16,"unit":"A"}`,
			settings: &store.ChargeStationSetting{Value: "Power", Status: store.ChargeStationSettingStatusAccepted},
			code:     http.StatusUnprocessableEntity, error: "unit_not_supported"},
		{name: "the limit of an unknown transaction of an OCPP 2.0.1 charge station", method: http.MethodPut, csId: stationOfA201,
			transactionId: "unknown-tx", body: `{"limit":16,"unit":"A"}`, code: http.StatusNotFound},
		{name: "the limit of an OCPP 2.0.1 transaction that has ended", method: http.MethodPut, csId: stationOfA201,
			transactionId: limitTransaction201, body: `{"limit":16,"unit":"A"}`, code: http.StatusConflict, error: "transaction_not_active",
			prepare: func(t *testing.T, f *commandsFixture) {
				runningTransaction201(t, f.engine, 1)
				stopped := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
				require.NoError(t, f.engine.UpdateTransactionDetails(ctx, stationOfA201, limitTransaction201, &store.TransactionDetails{StoppedAt: &stopped}))
			}},
		{name: "the limit of an OCPP 2.0.1 transaction without EVSE", method: http.MethodPut, csId: stationOfA201,
			transactionId: limitTransaction201, body: `{"limit":16,"unit":"A"}`, code: http.StatusConflict, error: "transaction_not_active",
			prepare: func(t *testing.T, f *commandsFixture) { runningTransaction201(t, f.engine, 0) }},
		{name: "the limit of a charge station that never booted", method: http.MethodPut, csId: stationOfAWithoutBoot, transactionId: "42", body: `{"limit":16,"unit":"A"}`,
			code: http.StatusConflict, error: "station_version_unsupported"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newLimitFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			if tc.settings != nil {
				require.NoError(t, f.engine.UpdateChargeStationSettings(ctx, stationOfA, &store.ChargeStationSettings{
					ChargeStationId: stationOfA,
					Settings:        map[string]*store.ChargeStationSetting{"ChargingScheduleAllowedChargingRateUnit": tc.settings},
				}))
			}

			rr := f.call(commandCaller(), tc.method, limitPath(tc.csId, tc.transactionId), tc.body)
			require.Equal(t, tc.code, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), tc.error)
			assert.Zero(t, f.storedCommands(t), "nothing is queued")
			assert.Empty(t, f.sentCalls())
		})
	}
}

func TestSetSessionLimitSendsTheUnitThatTheChargeStationTakes(t *testing.T) {
	ctx := context.Background()
	for name, setting := range map[string]*store.ChargeStationSetting{
		"both units":                       {Value: "Current, Power", Status: store.ChargeStationSettingStatusAccepted},
		"watts in another case":            {Value: "current,power", Status: store.ChargeStationSettingStatusAccepted},
		"a value that the station refused": {Value: "Current", Status: store.ChargeStationSettingStatusRejected},
		"a value that waits to be sent":    {Value: "Current", Status: store.ChargeStationSettingStatusPending},
		"an empty value":                   {Value: "", Status: store.ChargeStationSettingStatusAccepted},
		"not reported":                     nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			if setting != nil {
				require.NoError(t, f.engine.UpdateChargeStationSettings(ctx, stationOfA, &store.ChargeStationSettings{
					ChargeStationId: stationOfA,
					Settings:        map[string]*store.ChargeStationSetting{"ChargingScheduleAllowedChargingRateUnit": setting},
				}))
			}

			rr := f.call(commandCaller(), http.MethodPut, limitPath(stationOfA, "42"), `{"limit":7400,"unit":"W"}`)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			require.Len(t, f.sentCalls(), 1)
			assert.Contains(t, string(f.sentCalls()[0].RequestPayload), `"chargingRateUnit":"W"`)
		})
	}
}

func TestClearSessionLimitClearsTheTxProfileOfTheTransaction(t *testing.T) {
	f := newLimitFixture(t)

	rr := f.call(commandCaller(), http.MethodDelete, limitPath(stationOfA, ocpp16types.ConvertToUUID(limitTransaction)), "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

	calls := f.sentCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "ClearChargingProfile", calls[0].Action)
	assert.JSONEq(t, `{"id":42}`, string(calls[0].RequestPayload))
	got := decodeCommand(t, rr)
	assert.Equal(t, "/api/v0/commands/"+got.Id.String(), rr.Header().Get("Location"))
}

func TestGetSessionLimitAnswersWhatTheChargeStationAccepted(t *testing.T) {
	ctx := context.Background()
	f := newLimitFixture(t)
	router := f.router16()
	get := func() (int, string) {
		rr := f.call(commandCaller(), http.MethodGet, limitPath(stationOfA, "42"), "")
		return rr.Code, rr.Body.String()
	}

	rr := f.call(commandCaller(), http.MethodPut, limitPath(stationOfA, "42"), `{"limit":16,"unit":"A","numberPhases":3}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	set := f.stored(t, decodeCommand(t, rr).Id.String())

	// not before the charge station accepted it
	code, body := get()
	assert.Equal(t, http.StatusNotFound, code, body)

	router.Handle(ctx, stationOfA, answer(set, `{"status":"Accepted"}`))
	code, body = get()
	require.Equal(t, http.StatusOK, code, body)
	assert.JSONEq(t, `{"transactionId":"`+ocpp16types.ConvertToUUID(42)+`","chargingProfileId":42,"limit":16,"unit":"A","numberPhases":3}`, body)

	// the profile is what the charge station accepted through the manager
	profiles, err := f.engine.GetChargingProfiles(ctx, stationOfA, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, profiles, 1)
	assert.Equal(t, store.ChargingProfilePurposeTxProfile, profiles[0].ChargingProfilePurpose)

	// lifted once the charge station accepts the clear
	rr = f.call(commandCaller(), http.MethodDelete, limitPath(stationOfA, "42"), "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	cleared := f.stored(t, decodeCommand(t, rr).Id.String())
	router.Handle(ctx, stationOfA, answer(cleared, `{"status":"Accepted"}`))
	code, body = get()
	assert.Equal(t, http.StatusNotFound, code, body)
}

func TestGetSessionLimitDoesNotAnswerAnotherTxProfile(t *testing.T) {
	ctx := context.Background()
	f := newLimitFixture(t)
	// a TxProfile with the id of the transaction for no transaction in particular
	require.NoError(t, f.engine.SetChargingProfile(ctx, &store.ChargingProfile{ChargeStationId: stationOfA, ConnectorId: 2,
		ChargingProfileId: limitTransaction, ChargingProfilePurpose: store.ChargingProfilePurposeTxProfile,
		ChargingProfileKind: store.ChargingProfileKindAbsolute, ChargingSchedule: store.ChargingSchedule{ChargingRateUnit: store.ChargingRateUnitA,
			ChargingSchedulePeriod: []store.ChargingSchedulePeriod{{Limit: 6}}}}))

	rr := f.call(commandCaller(), http.MethodGet, limitPath(stationOfA, "42"), "")
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
}

func TestSessionLimitOfASuspendedTenant(t *testing.T) {
	// a limit only lowers the power: a suspended tenant sets and lifts it like any other
	f := newLimitFixture(t)
	f.setTenantStatus(t, orgA, store.TenantStatusSuspended)

	rr := f.call(commandCaller(), http.MethodPut, limitPath(stationOfA, "42"), `{"limit":16,"unit":"A"}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	require.Len(t, f.sentCalls(), 1)
	assert.JSONEq(t, txProfileOf16A, string(f.sentCalls()[0].RequestPayload))
	f.router16().Handle(context.Background(), stationOfA, answer(f.stored(t, decodeCommand(t, rr).Id.String()), `{"status":"Accepted"}`))

	rr = f.call(commandCaller(), http.MethodGet, limitPath(stationOfA, "42"), "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	rr = f.call(commandCaller(), http.MethodDelete, limitPath(stationOfA, "42"), "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
}

func TestSessionLimitOfATransactionOfTheNewOwner(t *testing.T) {
	// after a transfer the new owner limits its own sessions on the charge station
	ctx := context.Background()
	f := newLimitFixture(t)
	_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{StationKey: stationOfA, FromOrgId: orgA, ToOrgId: orgB})
	require.NoError(t, err)
	runningTransaction(t, f.engine, stationOfA, 43)
	callerOfB := callerOf(orgB, tenancy.OrgScopeSelf)

	rr := f.call(callerOfB, http.MethodPut, limitPath(stationOfA, "43"), `{"limit":16,"unit":"A"}`)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	assert.Equal(t, orgB, f.stored(t, decodeCommand(t, rr).Id.String()).OrgId)

	// the session of A stays with A
	rr = f.call(callerOfB, http.MethodPut, limitPath(stationOfA, "42"), `{"limit":16,"unit":"A"}`)
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
}

// limitTransaction201 is the id that an OCPP 2.0.1 charge station gave the transaction
// that runs in the session limit tests, and limitProfile201 the id of the TxProfile of
// its limit: the 32-bit FNV-1a hash of the transaction id without its top bit.
const (
	limitTransaction201 = "c6a3e1f0-tx-201"
	limitProfile201     = "957978723"
)

// runningTransaction201 stores limitTransaction201 of stationOfA201, running on the EVSE
// (none for 0).
func runningTransaction201(t *testing.T, engine store.Engine, evseId int) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, engine.CreateTransaction(ctx, stationOfA201, limitTransaction201, "DEADBEEF", "ISO14443", nil, 0, false))
	if evseId > 0 {
		connector := 1
		require.NoError(t, engine.UpdateTransactionDetails(ctx, stationOfA201, limitTransaction201,
			&store.TransactionDetails{EvseId: &evseId, ConnectorId: &connector}))
	}
}

// The TxProfile of 16 A on 3 phases for limitTransaction201 on EVSE 2.
const txProfile201Of16A = `{"evseId":2,"chargingProfile":{"id":` + limitProfile201 + `,"transactionId":"` + limitTransaction201 + `",` +
	`"stackLevel":0,"chargingProfilePurpose":"TxProfile","chargingProfileKind":"Absolute","chargingSchedule":[{"id":` + limitProfile201 + `,` +
	`"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":16,"numberPhases":3}]}]}}`

func TestSessionLimitOfAnOcpp201Transaction(t *testing.T) {
	for _, suspended := range []bool{false, true} {
		t.Run(map[bool]string{false: "active tenant", true: "suspended tenant"}[suspended], func(t *testing.T) {
			ctx := context.Background()
			f := newWrappersFixture(t)
			runningTransaction201(t, f.engine, 2)
			if suspended {
				// a limit only lowers the power: a suspended tenant sets and lifts it like any other
				f.setTenantStatus(t, orgA, store.TenantStatusSuspended)
			}
			router := f.router201()
			path := limitPath(stationOfA201, limitTransaction201)
			get := func() (int, string) {
				rr := f.call(commandCaller(), http.MethodGet, path, "")
				return rr.Code, rr.Body.String()
			}

			rr := f.call(commandCaller(), http.MethodPut, path, `{"limit":16.04,"unit":"A","numberPhases":3}`)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			calls := f.sentCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, "SetChargingProfile", calls[0].Action)
			assert.JSONEq(t, txProfile201Of16A, string(calls[0].RequestPayload))
			set := f.stored(t, decodeCommand(t, rr).Id.String())
			assert.Equal(t, "ocpp2.0.1", set.OcppVersion)

			code, body := get()
			assert.Equal(t, http.StatusNotFound, code, "not before the charge station accepted it: %s", body)
			router.Handle(ctx, stationOfA201, answer(set, `{"status":"Accepted"}`))
			code, body = get()
			require.Equal(t, http.StatusOK, code, body)
			assert.JSONEq(t, `{"transactionId":"`+limitTransaction201+`","chargingProfileId":`+limitProfile201+
				`,"limit":16,"unit":"A","numberPhases":3}`, body)
			rr = f.call(commandCaller(), http.MethodGet, "/cs/"+stationOfA201+"/charging-profile", "")
			assert.Contains(t, rr.Body.String(), `"ocpp201TransactionId":"`+limitTransaction201+`"`)

			// a new limit has the same profile id: it replaces the one before
			rr = f.call(commandCaller(), http.MethodPut, path, `{"limit":10,"unit":"A","numberPhases":3}`)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			assert.JSONEq(t, strings.Replace(txProfile201Of16A, `"limit":16`, `"limit":10`, 1), string(f.sentCalls()[1].RequestPayload))
			router.Handle(ctx, stationOfA201, answer(f.stored(t, decodeCommand(t, rr).Id.String()), `{"status":"Accepted"}`))
			code, body = get()
			require.Equal(t, http.StatusOK, code, body)
			assert.Contains(t, body, `"limit":10`)

			rr = f.call(commandCaller(), http.MethodDelete, path, "")
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			assert.Equal(t, "ClearChargingProfile", f.sentCalls()[2].Action)
			assert.JSONEq(t, `{"chargingProfileId":`+limitProfile201+`}`, string(f.sentCalls()[2].RequestPayload))
			router.Handle(ctx, stationOfA201, answer(f.stored(t, decodeCommand(t, rr).Id.String()), `{"status":"Accepted"}`))
			code, body = get()
			assert.Equal(t, http.StatusNotFound, code, "lifted once the charge station accepts the clear: %s", body)
		})
	}
}

func TestSetSessionLimitOfAnOcpp201TransactionChecksTheRateUnitOfTheDeviceModel(t *testing.T) {
	rateUnit := func(value *string, mutability string) *store.DeviceModelVariable {
		return &store.DeviceModelVariable{
			DeviceModelKey: store.DeviceModelKey{ComponentName: "SmartChargingCtrlr", VariableName: "RateUnit"},
			Value:          value, Mutability: &mutability, Source: store.DeviceModelSourceReport,
		}
	}
	for _, tc := range []struct {
		name string
		// rateUnit (may be nil) is the SmartChargingCtrlr.RateUnit of stationOfA201
		rateUnit *store.DeviceModelVariable
		unit     string
		sent     bool
	}{
		{"W is refused when the charge station takes A only", rateUnit(ptr("A"), "ReadOnly"), "W", false},
		{"A is sent when the charge station takes A only", rateUnit(ptr("A"), "ReadOnly"), "A", true},
		{"W is sent when the charge station takes both", rateUnit(ptr("A, W"), "ReadOnly"), "W", true},
		{"W is sent when the device model has no RateUnit", nil, "W", true},
		{"W is sent when RateUnit has no value", rateUnit(nil, "ReadOnly"), "W", true},
		{"W is sent when RateUnit is empty", rateUnit(ptr(""), "ReadOnly"), "W", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWrappersFixture(t)
			runningTransaction201(t, f.engine, 2)
			// the OCPP 1.6 key is not read for an OCPP 2.0.1 charge station
			require.NoError(t, f.engine.UpdateChargeStationSettings(context.Background(), stationOfA201, &store.ChargeStationSettings{
				ChargeStationId: stationOfA201,
				Settings: map[string]*store.ChargeStationSetting{"ChargingScheduleAllowedChargingRateUnit": {
					Value: "Current", Status: store.ChargeStationSettingStatusAccepted}},
			}))
			if tc.rateUnit != nil {
				require.NoError(t, f.engine.UpsertDeviceModelVariables(context.Background(), orgA, stationOfA201,
					[]*store.DeviceModelVariable{tc.rateUnit}))
			}

			rr := f.call(commandCaller(), http.MethodPut, limitPath(stationOfA201, limitTransaction201), `{"limit":16,"unit":"`+tc.unit+`"}`)
			if !tc.sent {
				require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
				assert.Contains(t, rr.Body.String(), "unit_not_supported")
				assert.Contains(t, rr.Body.String(), "SmartChargingCtrlr.RateUnit")
				assert.Empty(t, f.sentCalls())
				return
			}
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			require.Len(t, f.sentCalls(), 1)
			assert.Contains(t, string(f.sentCalls()[0].RequestPayload), `"chargingRateUnit":"`+tc.unit+`"`)
		})
	}
}
