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

// itemsPerMessage stores how many items the charge station takes in a message of the
// action (DeviceDataCtrlr.ItemsPerMessage).
func itemsPerMessage(t *testing.T, engine store.Engine, csId, action string, n int) {
	t.Helper()
	require.NoError(t, engine.UpsertDeviceModelVariables(context.Background(), orgA, csId, []*store.DeviceModelVariable{{
		DeviceModelKey: store.DeviceModelKey{ComponentName: "DeviceDataCtrlr", VariableName: "ItemsPerMessage", VariableInstance: &action},
		Value:          ptr(fmt.Sprint(n)), Source: store.DeviceModelSourceReport,
	}}))
}

// variablesBody is a request body with n variables of TestCtrlr: Variable<i> with the
// value v<i>.
func variablesBody(n int, withValue bool) string {
	items := make([]string, n)
	for i := range items {
		item := fmt.Sprintf(`{"component":{"name":"TestCtrlr"},"variable":{"name":"Variable%d"}`, i)
		if withValue {
			item += fmt.Sprintf(`,"attributeValue":"v%d"`, i)
		}
		items[i] = item + "}"
	}
	return `{"variables":[` + strings.Join(items, ",") + `]}`
}

// answerInTurn answers the first n calls that the OCPP 2.0.1 charge station of A gets with
// what answerOf gives, each once the charge station got it (it gets one command at a
// time), and returns the calls.
func answerInTurn(t *testing.T, f *commandsFixture, n int, answerOf func(call *transport.Message) string) []*transport.Message {
	t.Helper()
	router := f.router201()
	for i := 0; i < n; i++ {
		require.Eventually(t, func() bool { return len(f.sentCalls()) > i }, 5*time.Second, 10*time.Millisecond, "call %d", i)
		call := f.sentCalls()[i]
		router.Handle(context.Background(), stationOfA201, &transport.Message{MessageType: transport.MessageTypeCallResult,
			Action: call.Action, MessageId: call.MessageId, RequestPayload: call.RequestPayload,
			ResponsePayload: json.RawMessage(answerOf(call))})
	}
	calls := f.sentCalls()
	require.Len(t, calls, n)
	return calls
}

// acceptVariables answers a SetVariables: every variable is Accepted.
func acceptVariables(call *transport.Message) string {
	var request struct {
		SetVariableData []struct {
			Component json.RawMessage `json:"component"`
			Variable  json.RawMessage `json:"variable"`
		} `json:"setVariableData"`
	}
	_ = json.Unmarshal(call.RequestPayload, &request)
	results := make([]string, len(request.SetVariableData))
	for i, d := range request.SetVariableData {
		results[i] = fmt.Sprintf(`{"attributeStatus":"Accepted","component":%s,"variable":%s}`, d.Component, d.Variable)
	}
	return `{"setVariableResult":[` + strings.Join(results, ",") + `]}`
}

func TestGetChargeStationVariablesServesTheDeviceModel(t *testing.T) {
	f := newWrappersFixture(t)
	ctx := context.Background()
	evse := 1
	require.NoError(t, f.engine.UpsertDeviceModelVariables(ctx, orgA, stationOfA201, []*store.DeviceModelVariable{
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "OCPPCommCtrlr", VariableName: "HeartbeatInterval"},
			Value: ptr("300"), Mutability: ptr("ReadWrite"), DataType: ptr("integer"), Unit: ptr("s"), MinLimit: ptr(1.0),
			SupportsMonitoring: ptr(true), Source: store.DeviceModelSourceReport, ReportRequestId: ptr(7)},
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "OCPPCommCtrlr", VariableName: "HeartbeatInterval", AttributeType: store.DeviceModelAttributeTarget},
			Value: ptr("600"), Source: store.DeviceModelSourceSet, ValueStatus: ptr("Accepted")},
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "EVSE", EvseId: &evse, VariableName: "Power"},
			Value: ptr("22000"), Source: store.DeviceModelSourceGet, ValueStatus: ptr("Accepted")},
		{DeviceModelKey: store.DeviceModelKey{ComponentName: "SecurityCtrlr", VariableName: "BasicAuthPassword"},
			Mutability: ptr("WriteOnly"), Source: store.DeviceModelSourceReport},
	}))
	list := func(query string) api.VariablesResponse {
		t.Helper()
		rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/variables"+query, "")
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		return decode[api.VariablesResponse](t, rr)
	}

	all := list("")
	assert.Equal(t, 4, all.Total)
	assert.Equal(t, 200, all.Limit)
	assert.Equal(t, 0, all.Offset)
	require.Len(t, all.Variables, 4)
	// ordered by component, EVSE, variable and attribute type
	names := make([]string, len(all.Variables))
	for i, v := range all.Variables {
		names[i] = v.Component.Name + "." + v.Variable.Name + "/" + string(v.AttributeType)
	}
	assert.Equal(t, []string{"EVSE.Power/Actual", "OCPPCommCtrlr.HeartbeatInterval/Actual",
		"OCPPCommCtrlr.HeartbeatInterval/Target", "SecurityCtrlr.BasicAuthPassword/Actual"}, names)

	evseItem := all.Variables[0]
	require.NotNil(t, evseItem.Component.Evse)
	assert.Equal(t, 1, evseItem.Component.Evse.Id)
	assert.Equal(t, api.DeviceModelVariableSource("get"), evseItem.Source)

	heartbeat := all.Variables[1]
	require.Len(t, heartbeat.VariableAttribute, 1)
	assert.Equal(t, ptr("300"), heartbeat.VariableAttribute[0].Value)
	assert.Equal(t, ptr(api.DeviceModelAttributeType("Actual")), heartbeat.VariableAttribute[0].Type)
	assert.Equal(t, ptr(api.DeviceModelVariableAttributeMutability("ReadWrite")), heartbeat.VariableAttribute[0].Mutability)
	assert.Equal(t, ptr("integer"), heartbeat.DataType)
	assert.Equal(t, ptr("s"), heartbeat.Unit)
	assert.Equal(t, ptr(1.0), heartbeat.MinLimit)
	assert.Equal(t, ptr(true), heartbeat.SupportsMonitoring)
	assert.Equal(t, api.DeviceModelVariableSource("report"), heartbeat.Source)
	assert.False(t, heartbeat.UpdatedAt.IsZero())

	assert.Equal(t, ptr("Accepted"), all.Variables[2].ValueStatus)

	// the password of the charge station is never shown
	password := all.Variables[3]
	assert.Nil(t, password.VariableAttribute[0].Value)
	rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/variables", "")
	assert.NotContains(t, rr.Body.String(), `"value":null`)

	// filters and pages
	filtered := list("?component=OCPPCommCtrlr")
	assert.Equal(t, 2, filtered.Total)
	assert.Len(t, filtered.Variables, 2)
	filtered = list("?variable=Power&evseId=1")
	assert.Equal(t, 1, filtered.Total)
	filtered = list("?evseId=2")
	assert.Equal(t, 0, filtered.Total)
	assert.NotNil(t, filtered.Variables, "an empty page is a list")
	page := list("?limit=1&offset=1")
	assert.Equal(t, 4, page.Total)
	assert.Equal(t, 1, page.Limit)
	assert.Equal(t, 1, page.Offset)
	require.Len(t, page.Variables, 1)
	assert.Equal(t, "HeartbeatInterval", page.Variables[0].Variable.Name)

	for _, query := range []string{"?limit=0", "?limit=1001", "?offset=-1"} {
		rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/variables"+query, "")
		assert.Equal(t, http.StatusBadRequest, rr.Code, query)
	}
}

func TestGetChargeStationVariablesOfOtherChargeStations(t *testing.T) {
	f := newWrappersFixture(t)

	// an OCPP 1.6 charge station has a configuration, not a device model
	rr := f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA+"/variables", "")
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "station_version_unsupported")

	rr = f.call(stationReader(), http.MethodGet, "/cs/aaaa.UNKNOWN/variables", "")
	assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())

	// a charge station that never booted has an empty device model
	rr = f.call(stationReader(), http.MethodGet, "/cs/"+stationOfAWithoutBoot+"/variables", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 0, decode[api.VariablesResponse](t, rr).Total)
}

func TestSetChargeStationVariablesQueuesSetVariablesInChunks(t *testing.T) {
	f := newWrappersFixture(t)
	itemsPerMessage(t, f.engine, stationOfA201, "SetVariables", 2)
	body := `{"variables":[` +
		`{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},"attributeValue":"300"},` +
		`{"component":{"name":"EVSE","evse":{"id":1,"connectorId":2}},"variable":{"name":"Power","instance":"max"},"attributeType":"MaxSet","attributeValue":"11000"},` +
		`{"component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"},"attributeValue":"0123456789abcdef"},` +
		`{"component":{"name":"TxCtrlr"},"variable":{"name":"EVConnectionTimeOut"},"attributeValue":"60"},` +
		`{"component":{"name":"SampledDataCtrlr"},"variable":{"name":"TxUpdatedInterval"},"attributeValue":"30"}]}`

	rr := f.call(commandCaller(), http.MethodPatch, "/cs/"+stationOfA201+"/variables", body)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	got := decode[api.VariablesQueuedResponse](t, rr)
	require.Len(t, got.Commands, 3)
	assert.Equal(t, []int{2, 2, 1}, []int{got.Commands[0].Variables, got.Commands[1].Variables, got.Commands[2].Variables})

	// sent in the order of the request, one after the other
	calls := answerInTurn(t, f, 3, acceptVariables)
	for i, call := range calls {
		assert.Equal(t, "SetVariables", call.Action)
		assert.Equal(t, got.Commands[i].Id.String(), call.MessageId)
	}
	assert.JSONEq(t, `{"setVariableData":[`+
		`{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},"attributeValue":"300"},`+
		`{"component":{"name":"EVSE","evse":{"id":1,"connectorId":2}},"variable":{"name":"Power","instance":"max"},"attributeType":"MaxSet","attributeValue":"11000"}]}`,
		string(calls[0].RequestPayload))
	assert.Contains(t, string(calls[1].RequestPayload), "0123456789abcdef", "the charge station gets the password")
	assert.JSONEq(t, `{"setVariableData":[{"component":{"name":"SampledDataCtrlr"},"variable":{"name":"TxUpdatedInterval"},"attributeValue":"30"}]}`,
		string(calls[2].RequestPayload))

	// the commands record who queued them, and the password is not kept
	secret := f.stored(t, got.Commands[1].Id.String())
	assert.Equal(t, orgA, secret.OrgId)
	assert.Equal(t, ptr("user:test"), secret.Actor)
	assert.Equal(t, []string{"setVariableData.0.attributeValue"}, secret.RedactPaths)
	assert.NotContains(t, string(secret.Payload), "0123456789abcdef")
	assert.Empty(t, f.stored(t, got.Commands[0].Id.String()).RedactPaths)
	rr = f.call(commandCaller(), http.MethodGet, "/commands/"+secret.Id, "")
	assert.NotContains(t, rr.Body.String(), "0123456789abcdef")

	// the answers go to the device model, without the password
	rr = f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/variables", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 5, decode[api.VariablesResponse](t, rr).Total)
	assert.NotContains(t, rr.Body.String(), "0123456789abcdef")
	stored, err := f.engine.GetDeviceModelVariable(context.Background(), stationOfA201,
		store.DeviceModelKey{ComponentName: "SecurityCtrlr", VariableName: "BasicAuthPassword"})
	require.NoError(t, err)
	assert.Nil(t, stored.Value)
	assert.Equal(t, ptr("Accepted"), stored.ValueStatus)
}

func TestSetChargeStationVariablesSendsTenVariablesInACommandWhenTheChargeStationDoesNotSay(t *testing.T) {
	f := newWrappersFixture(t)

	rr := f.call(commandCaller(), http.MethodPatch, "/cs/"+stationOfA201+"/variables", variablesBody(11, true))
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	got := decode[api.VariablesQueuedResponse](t, rr)
	require.Len(t, got.Commands, 2)
	assert.Equal(t, 10, got.Commands[0].Variables)
	assert.Equal(t, 1, got.Commands[1].Variables)
	answerInTurn(t, f, 2, acceptVariables)
}

func TestSetChargeStationVariablesChecksEveryCommandBeforeQueueingOne(t *testing.T) {
	f := newWrappersFixture(t)
	itemsPerMessage(t, f.engine, stationOfA201, "SetVariables", 1)
	// the second variable is longer than OCPP 2.0.1 takes (50)
	body := `{"variables":[{"component":{"name":"TestCtrlr"},"variable":{"name":"A"},"attributeValue":"1"},` +
		`{"component":{"name":"TestCtrlr"},"variable":{"name":"` + strings.Repeat("x", 51) + `"},"attributeValue":"2"}]}`

	rr := f.call(commandCaller(), http.MethodPatch, "/cs/"+stationOfA201+"/variables", body)
	require.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
	assert.Empty(t, f.sentCalls())
	assert.Equal(t, 0, f.storedCommands(t))
}

func TestGetChargeStationVariablesFromStationQueuesGetVariablesInChunks(t *testing.T) {
	f := newWrappersFixture(t)
	itemsPerMessage(t, f.engine, stationOfA201, "GetVariables", 3)
	body := `{"variables":[{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}},` +
		`{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},"attributeType":"Target"},` +
		`{"component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"}},` +
		`{"component":{"name":"SmartChargingCtrlr"},"variable":{"name":"RateUnit"}}]}`

	// reading the variables of a charge station only needs the permission to read it
	rr := f.call(stationReader(), http.MethodPost, "/cs/"+stationOfA201+"/variables:get", body)
	require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
	got := decode[api.VariablesQueuedResponse](t, rr)
	require.Len(t, got.Commands, 2)
	assert.Equal(t, 3, got.Commands[0].Variables)
	assert.Equal(t, 1, got.Commands[1].Variables)
	assert.Equal(t, ptr("user:reader"), f.stored(t, got.Commands[0].Id.String()).Actor)

	// the results go to the device model
	calls := answerInTurn(t, f, 2, func(call *transport.Message) string {
		if strings.Contains(string(call.RequestPayload), "RateUnit") {
			return `{"getVariableResult":[{"attributeStatus":"Accepted","component":{"name":"SmartChargingCtrlr"},"variable":{"name":"RateUnit"},"attributeValue":"A,W"}]}`
		}
		return `{"getVariableResult":[{"attributeStatus":"UnknownVariable","component":{"name":"EVSE","evse":{"id":1}},"variable":{"name":"Power"}}]}`
	})
	assert.Equal(t, "GetVariables", calls[0].Action)
	assert.JSONEq(t, `{"getVariableData":[{"component":{"name":"SmartChargingCtrlr"},"variable":{"name":"RateUnit"}}]}`,
		string(calls[1].RequestPayload))
	rr = f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/variables?component=SmartChargingCtrlr", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	variables := decode[api.VariablesResponse](t, rr)
	require.Len(t, variables.Variables, 1)
	assert.Equal(t, ptr("A,W"), variables.Variables[0].VariableAttribute[0].Value)
	assert.Equal(t, api.DeviceModelVariableSource("get"), variables.Variables[0].Source)
}

func TestDeviceModelCommandsAreOnlyForOcpp201ChargeStationsThatBooted(t *testing.T) {
	for _, op := range []struct{ method, path, body string }{
		{http.MethodPatch, "/cs/%s/variables", variablesBody(1, true)},
		{http.MethodPost, "/cs/%s/variables:get", variablesBody(1, false)},
		{http.MethodPost, "/cs/%s/device-model:refresh", `{"reportBase":"FullInventory"}`},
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
		})
	}
}

func TestDeviceModelOperationsRefuseInvalidRequests(t *testing.T) {
	f := newWrappersFixture(t)
	for _, tc := range []struct{ name, method, path, body string }{
		{"no variables to set", http.MethodPatch, "/variables", `{"variables":[]}`},
		{"too many variables to set", http.MethodPatch, "/variables", variablesBody(1001, true)},
		{"an unknown attribute type", http.MethodPatch, "/variables",
			`{"variables":[{"component":{"name":"A"},"variable":{"name":"B"},"attributeType":"Minimum","attributeValue":"1"}]}`},
		{"no variables to get", http.MethodPost, "/variables:get", `{"variables":[]}`},
		{"a variable to get without a component", http.MethodPost, "/variables:get", `{"variables":[{"variable":{"name":"B"}}]}`},
		{"a report with neither a base nor criteria", http.MethodPost, "/device-model:refresh", `{}`},
		{"a report with a base and criteria", http.MethodPost, "/device-model:refresh",
			`{"reportBase":"FullInventory","componentCriteria":["Problem"]}`},
		{"an unknown report base", http.MethodPost, "/device-model:refresh", `{"reportBase":"Everything"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := f.call(commandCaller(), tc.method, "/cs/"+stationOfA201+tc.path, tc.body)
			assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
		})
	}
	assert.Empty(t, f.sentCalls())
	assert.Equal(t, 0, f.storedCommands(t))
}

func TestRefreshChargeStationDeviceModel(t *testing.T) {
	for _, suspended := range []bool{false, true} {
		t.Run(map[bool]string{false: "active tenant", true: "suspended tenant"}[suspended], func(t *testing.T) {
			ctx := context.Background()
			f := newWrappersFixture(t)
			if suspended {
				// asking a charge station for its device model changes nothing that the tenant owns
				f.setTenantStatus(t, orgA, store.TenantStatusSuspended)
			}
			router := f.router201()
			report := func(requestId int) api.DeviceModelReportRequest {
				t.Helper()
				rr := f.call(stationReader(), http.MethodGet, fmt.Sprintf("/cs/%s/device-model/reports/%d", stationOfA201, requestId), "")
				require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
				return decode[api.DeviceModelReportRequest](t, rr)
			}

			rr := f.call(stationReader(), http.MethodPost, "/cs/"+stationOfA201+"/device-model:refresh", `{"reportBase":"FullInventory"}`)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			got := decode[api.DeviceModelRefreshResponse](t, rr)
			assert.Equal(t, "/api/v0/commands/"+got.CommandId.String(), rr.Header().Get("Location"))
			assert.NotZero(t, got.RequestId)
			calls := f.sentCalls()
			require.Len(t, calls, 1)
			assert.Equal(t, "GetBaseReport", calls[0].Action)
			assert.Equal(t, got.CommandId.String(), calls[0].MessageId)
			assert.JSONEq(t, fmt.Sprintf(`{"reportBase":"FullInventory","requestId":%d}`, got.RequestId), string(calls[0].RequestPayload))

			requested := report(got.RequestId)
			assert.Equal(t, api.DeviceModelReportRequestStatus("Requested"), requested.Status)
			assert.Equal(t, api.DeviceModelReportRequestKind("base"), requested.Kind)
			assert.Equal(t, ptr("FullInventory"), requested.ReportBase)
			assert.Equal(t, &got.CommandId, requested.CommandId)
			assert.Equal(t, 0, requested.Frames)

			router.Handle(ctx, stationOfA201, answer(f.stored(t, got.CommandId.String()), `{"status":"Accepted"}`))
			assert.Equal(t, api.DeviceModelReportRequestStatus("Accepted"), report(got.RequestId).Status)

			router.Handle(ctx, stationOfA201, &transport.Message{MessageType: transport.MessageTypeCall, Action: "NotifyReport",
				MessageId: "report-0", RequestPayload: json.RawMessage(fmt.Sprintf(`{"requestId":%d,"generatedAt":"2026-11-27T12:00:00Z",`+
					`"seqNo":0,"tbc":false,"reportData":[{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},`+
					`"variableAttribute":[{"value":"300"}]}]}`, got.RequestId))})
			complete := report(got.RequestId)
			assert.Equal(t, api.DeviceModelReportRequestStatus("Complete"), complete.Status)
			assert.Equal(t, 1, complete.Frames)
			assert.Equal(t, ptr(0), complete.LastSeqNo)
			assert.NotNil(t, complete.CompletedAt)
			rr = f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/variables", "")
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			assert.Equal(t, 1, decode[api.VariablesResponse](t, rr).Total)

			// a custom report
			rr = f.call(stationReader(), http.MethodPost, "/cs/"+stationOfA201+"/device-model:refresh",
				`{"componentCriteria":["Problem"],"componentVariables":[{"component":{"name":"EVSE","evse":{"id":1}}},`+
					`{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}}]}`)
			require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
			custom := decode[api.DeviceModelRefreshResponse](t, rr)
			calls = f.sentCalls()
			require.Len(t, calls, 2)
			assert.Equal(t, "GetReport", calls[1].Action)
			assert.JSONEq(t, fmt.Sprintf(`{"requestId":%d,"componentCriteria":["Problem"],"componentVariable":[`+
				`{"component":{"name":"EVSE","evse":{"id":1}}},{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"}}]}`,
				custom.RequestId), string(calls[1].RequestPayload))
			customReport := report(custom.RequestId)
			assert.Equal(t, api.DeviceModelReportRequestKind("custom"), customReport.Kind)
			assert.Nil(t, customReport.ReportBase)

			rr = f.call(stationReader(), http.MethodGet, "/cs/"+stationOfA201+"/device-model/reports/1", "")
			assert.Equal(t, http.StatusNotFound, rr.Code, rr.Body.String())
		})
	}
}
