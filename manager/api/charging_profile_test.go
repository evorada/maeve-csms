// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// compositeSchedulePath asks for the composite schedule of connector 1 of the charge
// station.
func compositeSchedulePath(csId, query string) string {
	return "/cs/" + csId + "/composite-schedule?connectorId=1" + query
}

// askCompositeSchedule asks for the composite schedule of the OCPP 1.6 charge station in
// the background and returns the call that the charge station got, and where the answer
// arrives.
func askCompositeSchedule(t *testing.T, f *commandsFixture, query string) (*transport.Message, <-chan *httptest.ResponseRecorder) {
	t.Helper()
	return askCompositeScheduleOf(t, f, stationOfA, query)
}

// askCompositeScheduleOf is askCompositeSchedule of the charge station.
func askCompositeScheduleOf(t *testing.T, f *commandsFixture, csId, query string) (*transport.Message, <-chan *httptest.ResponseRecorder) {
	t.Helper()
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		answered <- f.call(commandCaller(), http.MethodGet, compositeSchedulePath(csId, query), "")
	}()
	var calls []*transport.Message
	require.Eventually(t, func() bool { calls = f.sentCalls(); return len(calls) == 1 }, 2*time.Second, 5*time.Millisecond)
	return calls[0], answered
}

func received(t *testing.T, answered <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rr := <-answered:
		return rr
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
		return nil
	}
}

func TestGetCompositeScheduleAnswersWhatTheChargeStationReported(t *testing.T) {
	f := newWrappersFixture(t)
	started := time.Now()

	call, answered := askCompositeSchedule(t, f, "&duration=600&chargingRateUnit=W")
	assert.Equal(t, "GetCompositeSchedule", call.Action)
	assert.JSONEq(t, `{"connectorId":1,"duration":600,"chargingRateUnit":"W"}`, string(call.RequestPayload))
	// the station answers through the OCPP router, with a limit that is a multiple of 0.1
	f.router16().Handle(context.Background(), stationOfA, answer(f.stored(t, call.MessageId), `{"status":"Accepted",`+
		`"connectorId":1,"scheduleStart":"2026-01-02T03:04:05Z","chargingSchedule":{"duration":600,"chargingRateUnit":"W",`+
		`"chargingSchedulePeriod":[{"startPeriod":0,"limit":7400.3,"numberPhases":3},{"startPeriod":300,"limit":3680}]}}`))

	rr := received(t, answered)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Less(t, time.Since(started), 3*time.Second, "answered as soon as the charge station answered")
	assert.JSONEq(t, `{"connectorId":1,"scheduleStart":"2026-01-02T03:04:05Z","chargingSchedule":{"duration":600,`+
		`"chargingRateUnit":"W","chargingSchedulePeriod":[{"startPeriod":0,"limit":7400.3,"numberPhases":3},`+
		`{"startPeriod":300,"limit":3680}]}}`, rr.Body.String())
	assert.Equal(t, store.CommandStatusAccepted, f.stored(t, call.MessageId).Status)
}

func TestGetCompositeScheduleWithoutASchedule(t *testing.T) {
	f := newWrappersFixture(t)

	call, answered := askCompositeSchedule(t, f, "")
	// without a duration or a unit the station chooses the unit
	assert.JSONEq(t, `{"connectorId":1,"duration":3600}`, string(call.RequestPayload))
	f.observeResult(t, call, `{"status":"Accepted"}`)

	rr := received(t, answered)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.JSONEq(t, `{"connectorId":1}`, rr.Body.String())
}

func TestGetCompositeScheduleThatTheChargeStationRejects(t *testing.T) {
	f := newWrappersFixture(t)

	call, answered := askCompositeSchedule(t, f, "&waitSeconds=5")
	f.observeResult(t, call, `{"status":"Rejected"}`)

	rr := received(t, answered)
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "command_not_accepted: command "+call.MessageId+" is rejected")
	assert.Equal(t, "/api/v0/commands/"+call.MessageId, rr.Header().Get("Location"))
}

func TestGetCompositeScheduleWithoutAnAnswer(t *testing.T) {
	f := newWrappersFixture(t)

	t.Run("within the wait", func(t *testing.T) {
		started := time.Now()
		rr := f.call(commandCaller(), http.MethodGet, compositeSchedulePath(stationOfA, "&waitSeconds=1"), "")
		elapsed := time.Since(started)

		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		assert.GreaterOrEqual(t, elapsed, time.Second)
		assert.Less(t, elapsed, 2*time.Second)
		got := decodeCommand(t, rr)
		assert.Equal(t, "GetCompositeSchedule", got.Action)
		assert.Equal(t, api.CommandStatusSent, got.Status)
		assert.Equal(t, "/api/v0/commands/"+got.Id.String(), rr.Header().Get("Location"))
	})

	t.Run("without a wait", func(t *testing.T) {
		started := time.Now()
		rr := f.call(commandCaller(), http.MethodGet, compositeSchedulePath(offlineStationOfA, "&waitSeconds=0"), "")

		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		assert.Less(t, time.Since(started), 500*time.Millisecond)
		assert.Equal(t, api.CommandStatusQueued, decodeCommand(t, rr).Status)
	})
}

func TestGetCompositeScheduleOfAnOcpp201ChargeStation(t *testing.T) {
	t.Run("with a schedule", func(t *testing.T) {
		f := newWrappersFixture(t)
		call, answered := askCompositeScheduleOf(t, f, stationOfA201, "&duration=600&chargingRateUnit=A")
		assert.Equal(t, "GetCompositeSchedule", call.Action)
		// the connector is the EVSE
		assert.JSONEq(t, `{"evseId":1,"duration":600,"chargingRateUnit":"A"}`, string(call.RequestPayload))
		f.router201().Handle(context.Background(), stationOfA201, answer(f.stored(t, call.MessageId), `{"status":"Accepted",`+
			`"schedule":{"evseId":1,"duration":600,"scheduleStart":"2026-01-02T03:04:05Z","chargingRateUnit":"A",`+
			`"chargingSchedulePeriod":[{"startPeriod":0,"limit":16,"numberPhases":3},{"startPeriod":300,"limit":10.5,"numberPhases":1,"phaseToUse":2}]}}`))

		rr := received(t, answered)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"connectorId":1,"scheduleStart":"2026-01-02T03:04:05Z","chargingSchedule":{"duration":600,`+
			`"chargingRateUnit":"A","chargingSchedulePeriod":[{"startPeriod":0,"limit":16,"numberPhases":3},`+
			`{"startPeriod":300,"limit":10.5,"numberPhases":1}]}}`, rr.Body.String())
		assert.Equal(t, store.CommandStatusAccepted, f.stored(t, call.MessageId).Status)
	})

	t.Run("without a schedule", func(t *testing.T) {
		f := newWrappersFixture(t)
		call, answered := askCompositeScheduleOf(t, f, stationOfA201, "")
		assert.JSONEq(t, `{"evseId":1,"duration":3600}`, string(call.RequestPayload))
		f.router201().Handle(context.Background(), stationOfA201, answer(f.stored(t, call.MessageId), `{"status":"Accepted"}`))

		rr := received(t, answered)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"connectorId":1}`, rr.Body.String())
	})

	t.Run("rejected", func(t *testing.T) {
		f := newWrappersFixture(t)
		call, answered := askCompositeScheduleOf(t, f, stationOfA201, "")
		f.router201().Handle(context.Background(), stationOfA201, answer(f.stored(t, call.MessageId), `{"status":"Rejected"}`))

		rr := received(t, answered)
		require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		assert.Contains(t, rr.Body.String(), "command_not_accepted: command "+call.MessageId+" is rejected")
	})
}

func TestGetCompositeScheduleOfAChargeStationThatNeverBooted(t *testing.T) {
	f := newWrappersFixture(t)

	rr := f.call(commandCaller(), http.MethodGet, compositeSchedulePath(stationOfAWithoutBoot, ""), "")
	require.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "station_version_unsupported")
	assert.Zero(t, f.storedCommands(t))
}
