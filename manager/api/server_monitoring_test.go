// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/api"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// monitorsPerMessage stores how many monitors the charge station takes in a message of
// the action (MonitoringCtrlr.ItemsPerMessage).
func monitorsPerMessage(t *testing.T, engine store.Engine, csId, action string, n int) {
	t.Helper()
	require.NoError(t, engine.UpsertDeviceModelVariables(context.Background(), orgA, csId, []*store.DeviceModelVariable{{
		DeviceModelKey: store.DeviceModelKey{ComponentName: "MonitoringCtrlr", VariableName: "ItemsPerMessage", VariableInstance: &action},
		Value:          ptr(fmt.Sprint(n)), Source: store.DeviceModelSourceReport,
	}}))
}

// monitorsBody is a request body with n monitors of EVSE Power, of severities 0 to n-1.
func monitorsBody(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(`{"type":"UpperThreshold","value":%d,"severity":%d}`, 1000*(i+1), i%10)
	}
	return `{"monitoringData":[{"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"},"variableMonitoring":[` +
		strings.Join(items, ",") + `]}]}`
}

// monitorsOf returns the monitors of the charge station as the API lists them.
func monitorsOf(t *testing.T, f *commandsFixture, csId string) []api.VariableMonitor {
	t.Helper()
	rr := f.call(stationReader(), http.MethodGet, "/cs/"+csId+"/monitoring", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	return decode[api.MonitorsResponse](t, rr).Monitors
}

// answerMonitors answers a SetVariableMonitoring with the statuses, in the order of its
// monitors: an Accepted monitor gets the id 100 + its value / 1000.
func answerMonitors(statuses ...string) func(call *transport.Message) string {
	return func(call *transport.Message) string {
		var request struct {
			SetMonitoringData []struct {
				Value     float64         `json:"value"`
				Type      string          `json:"type"`
				Severity  int             `json:"severity"`
				Component json.RawMessage `json:"component"`
				Variable  json.RawMessage `json:"variable"`
			} `json:"setMonitoringData"`
		}
		_ = json.Unmarshal(call.RequestPayload, &request)
		results := make([]string, len(request.SetMonitoringData))
		for i, d := range request.SetMonitoringData {
			status := statuses[0]
			statuses = statuses[1:]
			id := ""
			if status == "Accepted" {
				id = fmt.Sprintf(`"id":%d,`, 100+int(d.Value)/1000)
			}
			results[i] = fmt.Sprintf(`{%s"status":%q,"type":%q,"severity":%d,"component":%s,"variable":%s}`,
				id, status, d.Type, d.Severity, d.Component, d.Variable)
		}
		return `{"setMonitoringResult":[` + strings.Join(results, ",") + `]}`
	}
}

func TestSetVariableMonitoringQueuesSetVariableMonitoringInChunks(t *testing.T) {
	f := newWrappersFixture(t)
	monitorsPerMessage(t, f.engine, stationOfA201, "SetVariableMonitoring", 2)
	body := `{"monitoringData":[` +
		`{"component":{"name":"EVSE","evse":{"id":1,"connectorId":2}},"variable":{"name":"Power","instance":"max"},"variableMonitoring":[` +
		`{"type":"UpperThreshold","value":1000,"severity":2,"transaction":true},{"id":7,"type":"Delta","value":2000.5,"severity":5}]},` +
		`{"component":{"name":"TempSensor"},"variable":{"name":"Temperature"},"variableMonitoring":[{"type":"UpperThreshold","value":3000,"severity":1}]}]}`

	rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/monitoring", body)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	got := decode[api.SetVariableMonitoringResponse](t, rr)
	require.Len(t, got.Commands, 2)
	assert.Equal(t, []int{2, 1}, []int{got.Commands[0].Monitors, got.Commands[1].Monitors})

	// the monitors are pending with their commands until the charge station answers
	pending := monitorsOf(t, f, stationOfA201)
	require.Len(t, pending, 3)
	for i, m := range pending {
		assert.Equal(t, store.VariableMonitoringPending, m.Status)
		assert.Equal(t, api.VariableMonitorSource("csms"), m.Source)
		assert.Nil(t, m.MonitorId)
		assert.Equal(t, &got.Commands[i/2].Id, m.CommandId)
	}
	assert.Equal(t, ptr(2), pending[0].Component.Evse.ConnectorId)
	assert.True(t, pending[0].Transaction)
	assert.Equal(t, 2000.5, pending[1].Value)

	calls := answerInTurn(t, f, 2, answerMonitors("Accepted", "Accepted", "UnsupportedMonitorType"))
	for i, call := range calls {
		assert.Equal(t, "SetVariableMonitoring", call.Action)
		assert.Equal(t, got.Commands[i].Id.String(), call.MessageId)
	}
	assert.JSONEq(t, `{"setMonitoringData":[`+
		`{"type":"UpperThreshold","value":1000,"severity":2,"transaction":true,"component":{"name":"EVSE","evse":{"id":1,"connectorId":2}},"variable":{"name":"Power","instance":"max"}},`+
		`{"id":7,"type":"Delta","value":2000.5,"severity":5,"component":{"name":"EVSE","evse":{"id":1,"connectorId":2}},"variable":{"name":"Power","instance":"max"}}]}`,
		string(calls[0].RequestPayload))
	assert.Equal(t, ptr("user:test"), f.stored(t, got.Commands[0].Id.String()).Actor)

	monitors := monitorsOf(t, f, stationOfA201)
	require.Len(t, monitors, 3)
	byStatus := map[string][]api.VariableMonitor{}
	for _, m := range monitors {
		byStatus[m.Status] = append(byStatus[m.Status], m)
	}
	require.Len(t, byStatus["Accepted"], 2)
	assert.ElementsMatch(t, []int{101, 102}, []int{*byStatus["Accepted"][0].MonitorId, *byStatus["Accepted"][1].MonitorId})
	require.Len(t, byStatus["UnsupportedMonitorType"], 1)
	assert.Equal(t, "Temperature", byStatus["UnsupportedMonitorType"][0].Variable.Name)
	assert.Nil(t, byStatus["UnsupportedMonitorType"][0].MonitorId)
}

func TestSetVariableMonitoringSendsTenMonitorsInACommandWhenTheChargeStationDoesNotSay(t *testing.T) {
	f := newWrappersFixture(t)
	// the ItemsPerMessage of DeviceDataCtrlr is not the one of the monitors
	itemsPerMessage(t, f.engine, stationOfA201, "SetVariableMonitoring", 1)

	rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/monitoring", monitorsBody(11))
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	got := decode[api.SetVariableMonitoringResponse](t, rr)
	require.Len(t, got.Commands, 2)
	assert.Equal(t, 10, got.Commands[0].Monitors)
	assert.Equal(t, 1, got.Commands[1].Monitors)
}

// Two charge stations that give their monitors the same ids each have their monitors.
func TestTheMonitorsOfTwoChargeStationsWithTheSameIdsDoNotCollide(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	const other = "aaaa.CP202"
	require.NoError(t, f.engine.SetChargeStationAuth(ctx, other, &store.ChargeStationAuth{SecurityProfile: store.TLSWithBasicAuth, OrgId: orgA}))
	require.NoError(t, f.engine.SetChargeStationRuntimeDetails(ctx, other, &store.ChargeStationRuntimeDetails{OcppVersion: "2.0.1"}))
	require.NoError(t, f.engine.UpsertReportedVariableMonitoring(ctx, other, []*store.VariableMonitoringConfig{{
		ChargeStationId: other, MonitorId: ptr(101), ComponentName: "EVSE", VariableName: "Current",
		MonitorType: store.MonitoringTypeDelta, Value: 1, Severity: 9,
	}}))

	rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/monitoring", monitorsBody(1))
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	answerInTurn(t, f, 1, answerMonitors("Accepted"))

	mine := monitorsOf(t, f, stationOfA201)
	require.Len(t, mine, 1)
	assert.Equal(t, ptr(101), mine[0].MonitorId)
	assert.Equal(t, "Power", mine[0].Variable.Name)
	theirs := monitorsOf(t, f, other)
	require.Len(t, theirs, 1)
	assert.Equal(t, ptr(101), theirs[0].MonitorId)
	assert.Equal(t, "Current", theirs[0].Variable.Name)
}

func TestClearVariableMonitoringQueuesClearVariableMonitoring(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	require.NoError(t, f.engine.UpsertReportedVariableMonitoring(ctx, stationOfA201, []*store.VariableMonitoringConfig{
		{ChargeStationId: stationOfA201, MonitorId: ptr(5), ComponentName: "EVSE", VariableName: "Power", MonitorType: store.MonitoringTypeDelta, Value: 1, Severity: 4},
		{ChargeStationId: stationOfA201, MonitorId: ptr(6), ComponentName: "EVSE", VariableName: "Current", MonitorType: store.MonitoringTypeDelta, Value: 1, Severity: 4},
	}))

	rr := f.call(commandCaller(), http.MethodDelete, "/cs/"+stationOfA201+"/monitoring/9", "")
	assert.Equal(t, http.StatusNotFound, rr.Code, "an unknown monitor: %s", rr.Body.String())

	rr = f.call(commandCaller(), http.MethodDelete, "/cs/"+stationOfA201+"/monitoring/5", "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	cleared := decode[api.MonitoringCommandResponse](t, rr)
	assert.Equal(t, api.BasePath+"/commands/"+cleared.CommandId.String(), rr.Header().Get("Location"))
	assert.Nil(t, cleared.RequestId)
	assert.Equal(t, store.VariableMonitoringClearing, monitorsOf(t, f, stationOfA201)[0].Status)

	rr = f.call(commandCaller(), http.MethodDelete, "/cs/"+stationOfA201+"/monitoring/6", "")
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

	calls := answerInTurn(t, f, 2, func(call *transport.Message) string {
		if strings.Contains(string(call.RequestPayload), "5") {
			return `{"clearMonitoringResult":[{"id":5,"status":"Accepted"}]}`
		}
		return `{"clearMonitoringResult":[{"id":6,"status":"Rejected"}]}`
	})
	assert.Equal(t, "ClearVariableMonitoring", calls[0].Action)
	assert.Equal(t, cleared.CommandId.String(), calls[0].MessageId)
	assert.JSONEq(t, `{"id":[5]}`, string(calls[0].RequestPayload))

	monitors := monitorsOf(t, f, stationOfA201)
	require.Len(t, monitors, 1, "the charge station removed monitor 5")
	assert.Equal(t, ptr(6), monitors[0].MonitorId)
	assert.Equal(t, store.VariableMonitoringAccepted, monitors[0].Status, "the charge station kept monitor 6")
}

func TestMonitoringBaseLevelAndReportAreQueued(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	queue := func(path, body string) api.MonitoringCommandResponse {
		t.Helper()
		rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/monitoring"+path, body)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		got := decode[api.MonitoringCommandResponse](t, rr)
		assert.Equal(t, api.BasePath+"/commands/"+got.CommandId.String(), rr.Header().Get("Location"))
		return got
	}

	base := queue("/base", `{"monitoringBase":"FactoryDefault"}`)
	level := queue("/level", `{"severity":4}`)
	report := queue("/report", `{"monitoringCriteria":["ThresholdMonitoring"],"componentVariable":[{"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"}}]}`)
	require.NotNil(t, report.RequestId, "the manager gave the report a request id")
	assert.NotZero(t, *report.RequestId)
	named := queue("/report", `{"requestId":77}`)
	assert.Equal(t, ptr(77), named.RequestId)

	calls := answerInTurn(t, f, 4, func(call *transport.Message) string { return `{"status":"Accepted"}` })
	for i, want := range []struct {
		id      api.MonitoringCommandResponse
		action  string
		payload string
	}{
		{base, "SetMonitoringBase", `{"monitoringBase":"FactoryDefault"}`},
		{level, "SetMonitoringLevel", `{"severity":4}`},
		{report, "GetMonitoringReport", fmt.Sprintf(`{"requestId":%d,"monitoringCriteria":["ThresholdMonitoring"],`+
			`"componentVariable":[{"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"}}]}`, *report.RequestId)},
		{named, "GetMonitoringReport", `{"requestId":77}`},
	} {
		assert.Equal(t, want.action, calls[i].Action)
		assert.Equal(t, want.id.CommandId.String(), calls[i].MessageId)
		assert.JSONEq(t, want.payload, string(calls[i].RequestPayload))
	}

	// the report updates the monitors and is listed with the reports
	router := f.router201()
	router.Handle(ctx, stationOfA201, &transport.Message{MessageType: transport.MessageTypeCall, Action: "NotifyMonitoringReport",
		MessageId: "report-1", RequestPayload: json.RawMessage(fmt.Sprintf(`{"requestId":%d,"seqNo":0,"generatedAt":"2026-12-21T10:00:00Z",`+
			`"monitor":[{"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"},`+
			`"variableMonitoring":[{"id":3,"transaction":false,"value":22000,"type":"UpperThreshold","severity":3}]}]}`, *report.RequestId))})
	monitors := monitorsOf(t, f, stationOfA201)
	require.Len(t, monitors, 1)
	assert.Equal(t, ptr(3), monitors[0].MonitorId)
	assert.Equal(t, api.VariableMonitorSource("report"), monitors[0].Source)
	rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/reports", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	reports := decode[api.ReportsResponse](t, rr)
	require.Len(t, reports.Reports, 1)
	assert.Equal(t, ptr("MonitoringReport"), reports.Reports[0].ReportType)
	assert.Equal(t, *report.RequestId, reports.Reports[0].RequestId)
}

func TestMonitoringCommandsAreOnlyForOcpp201ChargeStationsThatBooted(t *testing.T) {
	for _, op := range []struct{ method, path, body string }{
		{http.MethodPost, "/cs/%s/monitoring", monitorsBody(1)},
		{http.MethodDelete, "/cs/%s/monitoring/1", ""},
		{http.MethodPost, "/cs/%s/monitoring/base", `{"monitoringBase":"All"}`},
		{http.MethodPost, "/cs/%s/monitoring/level", `{"severity":3}`},
		{http.MethodPost, "/cs/%s/monitoring/report", `{}`},
	} {
		t.Run(op.method+" "+op.path, func(t *testing.T) {
			f := newWrappersFixture(t)

			rr := f.call(commandCaller(), op.method, fmt.Sprintf(op.path, stationOfA), op.body)
			require.Equal(t, http.StatusBadRequest, rr.Code, "OCPP 1.6: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "station_version_unsupported")

			rr = f.call(commandCaller(), op.method, fmt.Sprintf(op.path, stationOfAWithoutBoot), op.body)
			require.Equal(t, http.StatusConflict, rr.Code, "never booted: %s", rr.Body.String())
			assert.Contains(t, rr.Body.String(), "station_version_unsupported")

			assert.Empty(t, f.sentCalls())
			assert.Equal(t, 0, f.storedCommands(t))
			for _, station := range []string{stationOfA, stationOfAWithoutBoot} {
				monitors, err := f.engine.ListVariableMonitoring(context.Background(), station, 0, 10)
				require.NoError(t, err)
				assert.Empty(t, monitors)
			}
		})
	}
}

func TestMonitoringOperationsRefuseInvalidRequests(t *testing.T) {
	f := newWrappersFixture(t)
	for _, tc := range []struct{ name, path, body string }{
		{"no monitors", "", `{"monitoringData":[]}`},
		{"a monitor of an unknown type", "", `{"monitoringData":[{"component":{"name":"EVSE"},"variable":{"name":"Power"},` +
			`"variableMonitoring":[{"type":"Sometimes","value":1,"severity":1}]}]}`},
		{"a severity out of range", "", `{"monitoringData":[{"component":{"name":"EVSE"},"variable":{"name":"Power"},` +
			`"variableMonitoring":[{"type":"Delta","value":1,"severity":10}]}]}`},
		{"an EVSE without an id", "", `{"monitoringData":[{"component":{"name":"EVSE","evse":{"connectorId":1}},"variable":{"name":"Power"},` +
			`"variableMonitoring":[{"type":"Delta","value":1,"severity":1}]}]}`},
		{"an unknown monitoring base", "/base", `{"monitoringBase":"Everything"}`},
		{"a level out of range", "/level", `{"severity":10}`},
		{"an unknown criterion", "/report", `{"monitoringCriteria":["SometimesMonitoring"]}`},
		{"not JSON", "/level", `severity`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := f.call(commandCaller(), http.MethodPost, "/cs/"+stationOfA201+"/monitoring"+tc.path, tc.body)
			assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		})
	}
	assert.Empty(t, f.sentCalls())
	assert.Equal(t, 0, f.storedCommands(t))
	assert.Empty(t, monitorsOf(t, f, stationOfA201))
}

func TestListVariableMonitoringOfOtherChargeStations(t *testing.T) {
	f := newWrappersFixture(t)
	rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/monitoring", "")
	assert.Equal(t, http.StatusBadRequest, rr.Code, "OCPP 1.6: %s", rr.Body.String())
	rr = f.call(stationReader(), http.MethodGet, "/cs/aaaa.UNKNOWN/monitoring", "")
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
	assert.Empty(t, monitorsOf(t, f, stationOfAWithoutBoot))
}

func TestGetChargeStationEventsFiltersTheEvents(t *testing.T) {
	ctx := context.Background()
	f := newWrappersFixture(t)
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	add := func(minute int, trigger string, severity *int) {
		t.Helper()
		event := &store.ChargeStationEvent{ChargeStationId: stationOfA201, Timestamp: at.Add(time.Duration(minute) * time.Minute),
			EventType: trigger, Category: store.ChargeStationEventCategoryDevice, EventId: ptr(minute), Trigger: ptr(trigger),
			NotificationType: ptr("CustomMonitor"), ActualValue: ptr("42"), Severity: severity, EvseId: ptr(1), ConnectorId: ptr(2),
			TransactionId: ptr("tx-1"), VariableMonitoringId: ptr(7), ComponentId: ptr("EVSE"), VariableId: ptr("Power;max"),
			Cleared: minute == 2}
		require.NoError(t, f.engine.AddChargeStationEvent(ctx, stationOfA201, event))
	}
	add(0, "Alerting", ptr(1))
	add(1, "Delta", ptr(5))
	add(2, "Alerting", ptr(3))
	add(3, "Periodic", nil)

	list := func(query string) []api.ChargeStationEvent {
		t.Helper()
		rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/events"+query, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decode[api.EventsResponse](t, rr).Events
	}
	eventIds := func(events []api.ChargeStationEvent) []int {
		ids := make([]int, len(events))
		for i, e := range events {
			ids[i] = *e.EventId
		}
		return ids
	}

	all := list("")
	assert.Equal(t, []int{3, 2, 1, 0}, eventIds(all), "the newest first")
	cleared := all[1]
	assert.Equal(t, ptr("Alerting"), cleared.Trigger)
	assert.Equal(t, ptr("CustomMonitor"), cleared.NotificationType)
	assert.Equal(t, ptr("42"), cleared.ActualValue)
	assert.Equal(t, ptr(3), cleared.Severity)
	assert.Equal(t, ptr(1), cleared.EvseId)
	assert.Equal(t, ptr(2), cleared.ConnectorId)
	assert.Equal(t, ptr("tx-1"), cleared.TransactionId)
	assert.Equal(t, ptr(7), cleared.VariableMonitoringId)
	assert.Equal(t, ptr("EVSE"), cleared.ComponentId)
	assert.Equal(t, ptr("Power;max"), cleared.VariableId)
	assert.Equal(t, ptr(true), cleared.Cleared)
	assert.Equal(t, ptr(false), all[0].Cleared)

	assert.Equal(t, []int{2, 0}, eventIds(list("?trigger=Alerting")))
	assert.Equal(t, []int{1}, eventIds(list("?eventType=Delta")))
	assert.Equal(t, []int{2, 0}, eventIds(list("?minSeverity=3")), "at least as severe as 3, without the events of no severity")
	assert.Equal(t, []int{2, 1}, eventIds(list("?startTime=2026-12-21T10:01:00Z&endTime=2026-12-21T10:03:00Z")))
	assert.Equal(t, []int{2}, eventIds(list("?trigger=Alerting&minSeverity=4&startTime=2026-12-21T10:01:00Z")))

	for _, query := range []string{"?trigger=Sometimes", "?minSeverity=10", "?minSeverity=-1"} {
		rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/events"+query, "")
		assert.Equal(t, http.StatusBadRequest, rr.Code, "%s: %s", query, rr.Body.String())
	}
}
