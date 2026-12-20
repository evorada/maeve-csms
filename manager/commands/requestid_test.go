// SPDX-License-Identifier: Apache-2.0

package commands_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/commands"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func preprocess(t *testing.T, version, action, payload string) (*store.Command, error) {
	t.Helper()
	cmd := &store.Command{OcppVersion: version, Action: action, Payload: json.RawMessage(payload)}
	err := commands.RequestIds{}.Preprocess(context.Background(), cmd)
	return cmd, err
}

func payloadInt(t *testing.T, payload json.RawMessage, field string) *int {
	t.Helper()
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload, &body))
	raw, ok := body[field]
	if !ok {
		return nil
	}
	var value int
	require.NoError(t, json.Unmarshal(raw, &value))
	return &value
}

func TestRequestIdsFillsAMissingOrZeroRequestId(t *testing.T) {
	for _, action := range []string{"GetBaseReport", "GetReport", "GetMonitoringReport", "GetLog", "UpdateFirmware",
		"PublishFirmware", "CustomerInformation", "GetDisplayMessages", "GetChargingProfiles"} {
		for _, payload := range []string{`{}`, `{"requestId":0}`} {
			cmd, err := preprocess(t, "ocpp2.0.1", action, payload)
			require.NoError(t, err, action)
			require.NotNil(t, cmd.RequestId, action)
			assert.GreaterOrEqual(t, *cmd.RequestId, 0, action)
			assert.Equal(t, cmd.RequestId, payloadInt(t, cmd.Payload, "requestId"), "%s %s", action, payload)
		}
	}
}

func TestRequestIdsKeepsTheRequestIdOfTheCaller(t *testing.T) {
	payload := `{"reportBase":"FullInventory","requestId":-12}`
	cmd, err := preprocess(t, "ocpp2.0.1", "GetBaseReport", payload)
	require.NoError(t, err)
	assert.Equal(t, ptr(-12), cmd.RequestId)
	assert.Equal(t, payload, string(cmd.Payload), "the payload is not rewritten")
}

func TestRequestIdsGivesARequestStartTransactionItsRemoteStartId(t *testing.T) {
	cmd, err := preprocess(t, "ocpp2.0.1", "RequestStartTransaction", `{"idToken":{"idToken":"A","type":"Central"}}`)
	require.NoError(t, err)
	require.NotNil(t, cmd.RequestId)
	assert.Equal(t, cmd.RequestId, payloadInt(t, cmd.Payload, "remoteStartId"))
	assert.Nil(t, payloadInt(t, cmd.Payload, "requestId"))

	cmd, err = preprocess(t, "ocpp2.0.1", "RequestStartTransaction", `{"idToken":{"idToken":"A","type":"Central"},"remoteStartId":9}`)
	require.NoError(t, err)
	assert.Equal(t, ptr(9), cmd.RequestId)
}

func TestRequestIdsCopiesTheIdOfAReservation(t *testing.T) {
	cmd, err := preprocess(t, "ocpp2.0.1", "ReserveNow", `{"id":0,"expiryDateTime":"2026-11-27T13:00:00Z"}`)
	require.NoError(t, err)
	assert.Equal(t, ptr(0), cmd.RequestId, "0 is the id of a reservation like any other")
	assert.Equal(t, ptr(0), payloadInt(t, cmd.Payload, "id"))

	cmd, err = preprocess(t, "ocpp2.0.1", "ReserveNow", `{"expiryDateTime":"2026-11-27T13:00:00Z"}`)
	require.NoError(t, err)
	assert.Nil(t, cmd.RequestId, "no id is made up: the schema refuses the payload")
	assert.JSONEq(t, `{"expiryDateTime":"2026-11-27T13:00:00Z"}`, string(cmd.Payload))
}

func TestRequestIdsLeavesOtherCommandsAlone(t *testing.T) {
	for _, tc := range []struct{ version, action, payload string }{
		{"ocpp1.6", "GetLog", `{"logType":"DiagnosticsLog","requestId":0,"log":{"remoteLocation":"ftp://x/"}}`},
		{"ocpp1.6", "ReserveNow", `{"reservationId":3}`},
		{"ocpp2.0.1", "Reset", `{"type":"Immediate"}`},
		{"ocpp2.0.1", "GetLog", `[1,2]`},
		{"ocpp2.0.1", "GetLog", `not json`},
		{"ocpp2.0.1", "GetLog", `{"requestId":"7"}`},
		{"ocpp2.0.1", "GetLog", `{"requestId":1.5}`},
	} {
		cmd, err := preprocess(t, tc.version, tc.action, tc.payload)
		require.NoError(t, err, "%+v", tc)
		assert.Nil(t, cmd.RequestId, "%+v", tc)
		assert.Equal(t, tc.payload, string(cmd.Payload), "%+v", tc)
	}
}

func TestRequestIdsRefusesARequestIdBeyond32Bits(t *testing.T) {
	_, err := preprocess(t, "ocpp2.0.1", "GetLog", `{"requestId":2147483648}`)
	assert.ErrorIs(t, err, commands.ErrInvalidPayload)

	cmd, err := preprocess(t, "ocpp2.0.1", "GetLog", `{"requestId":2147483647}`)
	require.NoError(t, err)
	assert.Equal(t, ptr(2147483647), cmd.RequestId)
}
