// SPDX-License-Identifier: Apache-2.0

package msglog_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/msglog"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

const (
	v16  = transport.OcppVersion16
	v201 = transport.OcppVersion201
)

func TestRedactReplacesTheSecrets(t *testing.T) {
	for name, tc := range map[string]struct {
		version transport.OcppVersion
		action  string
		typ     transport.MessageType
		payload string
		want    string
	}{
		"1.6 ChangeConfiguration of AuthorizationKey": {
			v16, "ChangeConfiguration", transport.MessageTypeCall,
			`{"key":"AuthorizationKey","value":"0123456789abcdef"}`,
			`{"key":"AuthorizationKey","value":"***"}`,
		},
		"1.6 ChangeConfiguration of AuthorizationKey in another case": {
			v16, "ChangeConfiguration", transport.MessageTypeCall,
			`{"key":"authorizationkey","value":"0123456789abcdef"}`,
			`{"key":"authorizationkey","value":"***"}`,
		},
		"1.6 GetConfiguration result with AuthorizationKey": {
			v16, "GetConfiguration", transport.MessageTypeCallResult,
			`{"configurationKey":[{"key":"HeartbeatInterval","readonly":false,"value":"300"},{"key":"AuthorizationKey","readonly":false,"value":"s3cret"}],"unknownKey":["Nope"]}`,
			`{"configurationKey":[{"key":"HeartbeatInterval","readonly":false,"value":"300"},{"key":"AuthorizationKey","readonly":false,"value":"***"}],"unknownKey":["Nope"]}`,
		},
		"1.6 DataTransfer result of a certificate installation": {
			v16, "DataTransfer", transport.MessageTypeCallResult,
			`{"status":"Accepted","data":"{\"status\":\"Accepted\",\"exiResponse\":\"QUJDREVG\"}"}`,
			`{"status":"Accepted","data":"{\"exiResponse\":\"***\",\"status\":\"Accepted\"}"}`,
		},
		"1.6 DataTransfer result with an exiResponse deeper in its data": {
			v16, "DataTransfer", transport.MessageTypeCallResult,
			`{"status":"Accepted","data":"{\"results\":[{\"exiResponse\":\"QUJDREVG\",\"n\":1}]}"}`,
			`{"status":"Accepted","data":"{\"results\":[{\"exiResponse\":\"***\",\"n\":1}]}"}`,
		},
		"1.6 DataTransfer result whose data names an exiResponse and is not JSON": {
			v16, "DataTransfer", transport.MessageTypeCallResult,
			`{"status":"Accepted","data":"exiResponse=QUJDREVG"}`,
			`{"status":"Accepted","data":"***"}`,
		},
		"2.0.1 SetVariables of BasicAuthPassword": {
			v201, "SetVariables", transport.MessageTypeCall,
			`{"setVariableData":[{"component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"},"attributeValue":"s3cret"},{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},"attributeValue":"300"}]}`,
			`{"setVariableData":[{"component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"},"attributeValue":"***"},{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},"attributeValue":"300"}]}`,
		},
		"2.0.1 GetVariables result with BasicAuthPassword": {
			v201, "GetVariables", transport.MessageTypeCallResult,
			`{"getVariableResult":[{"attributeStatus":"Accepted","component":{"name":"SecurityCtrlr"},"variable":{"name":"basicauthpassword"},"attributeValue":"s3cret"},{"attributeStatus":"Accepted","component":{"name":"SecurityCtrlr"},"variable":{"name":"Identity"},"attributeValue":"cs001"}]}`,
			`{"getVariableResult":[{"attributeStatus":"Accepted","component":{"name":"SecurityCtrlr"},"variable":{"name":"basicauthpassword"},"attributeValue":"***"},{"attributeStatus":"Accepted","component":{"name":"SecurityCtrlr"},"variable":{"name":"Identity"},"attributeValue":"cs001"}]}`,
		},
		"2.0.1 NotifyReport with BasicAuthPassword": {
			v201, "NotifyReport", transport.MessageTypeCall,
			`{"requestId":7,"seqNo":0,"generatedAt":"2026-12-05T10:00:00Z","reportData":[{"component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"},"variableAttribute":[{"type":"Actual","value":"s3cret"},{"type":"Target","value":"other"}]},{"component":{"name":"SecurityCtrlr"},"variable":{"name":"Identity"},"variableAttribute":[{"value":"cs001"}]}]}`,
			`{"requestId":7,"seqNo":0,"generatedAt":"2026-12-05T10:00:00Z","reportData":[{"component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"},"variableAttribute":[{"type":"Actual","value":"***"},{"type":"Target","value":"***"}]},{"component":{"name":"SecurityCtrlr"},"variable":{"name":"Identity"},"variableAttribute":[{"value":"cs001"}]}]}`,
		},
		"2.0.1 SetNetworkProfile with the passwords and the key": {
			v201, "SetNetworkProfile", transport.MessageTypeCall,
			`{"configurationSlot":1,"connectionData":{"ocppCsmsUrl":"wss://csms.example.com","apn":{"apn":"internet","apnUserName":"user","apnPassword":"apn-secret","apnAuthentication":"AUTO"},"vpn":{"server":"vpn.example.com","user":"vpn-user","password":"vpn-secret","key":"vpn-key","type":"IPSec"}}}`,
			`{"configurationSlot":1,"connectionData":{"ocppCsmsUrl":"wss://csms.example.com","apn":{"apn":"internet","apnUserName":"user","apnPassword":"***","apnAuthentication":"AUTO"},"vpn":{"server":"vpn.example.com","user":"vpn-user","password":"***","key":"***","type":"IPSec"}}}`,
		},
		"2.0.1 Get15118EVCertificate result": {
			v201, "Get15118EVCertificate", transport.MessageTypeCallResult,
			`{"status":"Accepted","exiResponse":"QUJDREVG"}`,
			`{"status":"Accepted","exiResponse":"***"}`,
		},
		"1.6 UpdateFirmware with a download URL": {
			v16, "UpdateFirmware", transport.MessageTypeCall,
			`{"location":"https://files.example.com/d/s3cret","retrieveDate":"2026-12-05T10:00:00Z","retries":3}`,
			`{"location":"***","retrieveDate":"2026-12-05T10:00:00Z","retries":3}`,
		},
		"1.6 SignedUpdateFirmware with an FTP URL": {
			v16, "SignedUpdateFirmware", transport.MessageTypeCall,
			`{"requestId":7,"firmware":{"location":"ftp://d1234:s3cret@ftp.example.com/fw.bin","retrieveDateTime":"2026-12-05T10:00:00Z","signingCertificate":"PEM","signature":"SIG"}}`,
			`{"requestId":7,"firmware":{"location":"***","retrieveDateTime":"2026-12-05T10:00:00Z","signingCertificate":"PEM","signature":"SIG"}}`,
		},
		"1.6 GetDiagnostics with an upload URL": {
			v16, "GetDiagnostics", transport.MessageTypeCall,
			`{"location":"ftp://u1234:s3cret@ftp.example.com/","retries":1}`,
			`{"location":"***","retries":1}`,
		},
		"1.6 GetLog with an upload URL": {
			v16, "GetLog", transport.MessageTypeCall,
			`{"logType":"DiagnosticsLog","requestId":7,"log":{"remoteLocation":"https://files.example.com/u/s3cret"}}`,
			`{"logType":"DiagnosticsLog","requestId":7,"log":{"remoteLocation":"***"}}`,
		},
		"2.0.1 UpdateFirmware with a download URL": {
			v201, "UpdateFirmware", transport.MessageTypeCall,
			`{"requestId":7,"firmware":{"location":"https://user:s3cret@fw.example.com/fw.bin","retrieveDateTime":"2026-12-05T10:00:00Z"}}`,
			`{"requestId":7,"firmware":{"location":"***","retrieveDateTime":"2026-12-05T10:00:00Z"}}`,
		},
		"2.0.1 GetLog with an upload URL": {
			v201, "GetLog", transport.MessageTypeCall,
			`{"logType":"DiagnosticsLog","requestId":7,"log":{"remoteLocation":"ftp://user:s3cret@logs.example.com/"}}`,
			`{"logType":"DiagnosticsLog","requestId":7,"log":{"remoteLocation":"***"}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := msglog.Redact(tc.version, tc.action, tc.typ, json.RawMessage(tc.payload))
			require.True(t, json.Valid(got), string(got))
			assert.JSONEq(t, tc.want, string(got))
			assert.NotContains(t, string(got), "s3cret")
			assert.NotContains(t, string(got), "QUJDREVG")
		})
	}
}

func TestRedactLeavesTheRestAsItIs(t *testing.T) {
	for name, tc := range map[string]struct {
		version transport.OcppVersion
		action  string
		typ     transport.MessageType
		payload string
	}{
		"1.6 ChangeConfiguration of another key": {
			v16, "ChangeConfiguration", transport.MessageTypeCall, `{"key":"HeartbeatInterval","value":"300"}`},
		"1.6 ChangeConfiguration result": {
			v16, "ChangeConfiguration", transport.MessageTypeCallResult, `{"status":"Accepted"}`},
		"1.6 GetConfiguration result without the key": {
			v16, "GetConfiguration", transport.MessageTypeCallResult, `{"configurationKey":[{"key":"HeartbeatInterval","readonly":false,"value":"300"}]}`},
		"1.6 GetConfiguration call": {
			v16, "GetConfiguration", transport.MessageTypeCall, `{"key":["AuthorizationKey"]}`},
		"1.6 DataTransfer result without data": {
			v16, "DataTransfer", transport.MessageTypeCallResult, `{"status":"Accepted"}`},
		"1.6 DataTransfer result with other data": {
			v16, "DataTransfer", transport.MessageTypeCallResult, `{"status":"Accepted","data":"{\"status\":\"Accepted\"}"}`},
		"1.6 DataTransfer result with data that is not JSON": {
			v16, "DataTransfer", transport.MessageTypeCallResult, `{"status":"Accepted","data":"plain text"}`},
		"1.6 DataTransfer call": {
			v16, "DataTransfer", transport.MessageTypeCall, `{"vendorId":"org.openchargealliance.iso15118pnc","messageId":"Get15118EVCertificate","data":"{\"exiRequest\":\"QUJD\"}"}`},
		"1.6 GetDiagnostics result": {
			v16, "GetDiagnostics", transport.MessageTypeCallResult, `{"fileName":"diag.zip"}`},
		"1.6 GetLog without a log": {
			v16, "GetLog", transport.MessageTypeCall, `{"logType":"DiagnosticsLog","requestId":7}`},
		"2.0.1 SetVariables of another variable": {
			v201, "SetVariables", transport.MessageTypeCall, `{"setVariableData":[{"component":{"name":"OCPPCommCtrlr"},"variable":{"name":"HeartbeatInterval"},"attributeValue":"300"}]}`},
		"2.0.1 SetVariables result": {
			v201, "SetVariables", transport.MessageTypeCallResult, `{"setVariableResult":[{"attributeStatus":"Accepted","component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"}}]}`},
		"2.0.1 GetVariables result without a value": {
			v201, "GetVariables", transport.MessageTypeCallResult, `{"getVariableResult":[{"attributeStatus":"Rejected","component":{"name":"SecurityCtrlr"},"variable":{"name":"BasicAuthPassword"}}]}`},
		"2.0.1 NotifyReport of other variables": {
			v201, "NotifyReport", transport.MessageTypeCall, `{"requestId":7,"seqNo":0,"reportData":[{"component":{"name":"SecurityCtrlr"},"variable":{"name":"Identity"},"variableAttribute":[{"value":"cs001"}]}]}`},
		"2.0.1 SetNetworkProfile without apn and vpn": {
			v201, "SetNetworkProfile", transport.MessageTypeCall, `{"configurationSlot":1,"connectionData":{"ocppCsmsUrl":"wss://csms.example.com"}}`},
		"2.0.1 Get15118EVCertificate call": {
			v201, "Get15118EVCertificate", transport.MessageTypeCall, `{"iso15118SchemaVersion":"urn:iso:15118:2:2013:MsgDef","action":"Install","exiRequest":"QUJD"}`},
		"the 1.6 rule is not applied to 2.0.1": {
			v201, "ChangeConfiguration", transport.MessageTypeCall, `{"key":"AuthorizationKey","value":"x"}`},
		"an action without a rule, not even JSON": {
			v16, "Heartbeat", transport.MessageTypeCall, `{not json`},
	} {
		t.Run(name, func(t *testing.T) {
			payload := json.RawMessage(tc.payload)
			got := msglog.Redact(tc.version, tc.action, tc.typ, payload)
			assert.Equal(t, tc.payload, string(got))
			if len(payload) > 0 {
				assert.Same(t, &payload[0], &got[0], "the same memory: nothing was copied")
			}
		})
	}

	t.Run("no payload", func(t *testing.T) {
		assert.Nil(t, msglog.Redact(v16, "ChangeConfiguration", transport.MessageTypeCall, nil))
		assert.Empty(t, msglog.Redact(v16, "ChangeConfiguration", transport.MessageTypeCall, json.RawMessage{}))
	})
}

// The token identifiers are stored as they are: they are masked when they are read.
func TestRedactKeepsTheTokenIdentifiers(t *testing.T) {
	for name, tc := range map[string]struct {
		version transport.OcppVersion
		action  string
		typ     transport.MessageType
		payload string
	}{
		"1.6 Authorize":          {v16, "Authorize", transport.MessageTypeCall, `{"idTag":"04A2B3C4D5"}`},
		"1.6 StartTransaction":   {v16, "StartTransaction", transport.MessageTypeCall, `{"connectorId":1,"idTag":"04A2B3C4D5","meterStart":0,"timestamp":"2026-12-05T10:00:00Z"}`},
		"1.6 Authorize result":   {v16, "Authorize", transport.MessageTypeCallResult, `{"idTagInfo":{"status":"Accepted","parentIdTag":"04A2B3C4D5"}}`},
		"2.0.1 Authorize":        {v201, "Authorize", transport.MessageTypeCall, `{"idToken":{"idToken":"04A2B3C4D5","type":"ISO14443"}}`},
		"2.0.1 TransactionEvent": {v201, "TransactionEvent", transport.MessageTypeCall, `{"eventType":"Started","idToken":{"idToken":"DE-ABC-C12345678-9","type":"eMAID"}}`},
		// a setting that holds a token is not a secret of the station either
		"1.6 ChangeConfiguration with an idTag": {v16, "ChangeConfiguration", transport.MessageTypeCall, `{"key":"FreeVendIdTag","value":"04A2B3C4D5"}`},
	} {
		t.Run(name, func(t *testing.T) {
			got := msglog.Redact(tc.version, tc.action, tc.typ, json.RawMessage(tc.payload))
			assert.Equal(t, tc.payload, string(got))
		})
	}
}

func TestRedactReplacesAPayloadItCannotRead(t *testing.T) {
	for name, payload := range map[string]string{
		"not JSON":              `{"key":"AuthorizationKey","value":"s3cret"`,
		"JSON and more":         `{"key":"AuthorizationKey","value":"s3cret"} trailing`,
		"two objects":           `{"key":"HeartbeatInterval"}{"key":"AuthorizationKey","value":"s3cret"}`,
		"a list":                `[{"key":"AuthorizationKey","value":"s3cret"}]`,
		"a string":              `"AuthorizationKey=s3cret"`,
		"null":                  `null`,
		"bytes that are not it": "\xff\xfe",
	} {
		t.Run(name, func(t *testing.T) {
			got := msglog.Redact(v16, "ChangeConfiguration", transport.MessageTypeCall, json.RawMessage(payload))
			assert.JSONEq(t, `{"_redaction_failed":true}`, string(got))
		})
	}
}

// What is replaced is replaced whatever its type, and the numbers of the rest are kept
// as they are written.
func TestRedactKeepsNumbersAndReplacesAnyValue(t *testing.T) {
	got := msglog.Redact(v16, "GetConfiguration", transport.MessageTypeCallResult, json.RawMessage(
		`{"configurationKey":[{"key":"AuthorizationKey","value":{"nested":["s3cret"]}},{"key":"Big","value":12345678901234567890.5,"n":1e400},"not an object",null]}`))
	assert.Equal(t,
		`{"configurationKey":[{"key":"AuthorizationKey","value":"***"},{"key":"Big","n":1e400,"value":12345678901234567890.5},"not an object",null]}`,
		string(got))

	// fields of other types than expected are not followed
	for _, payload := range []string{
		`{"configurationKey":"AuthorizationKey"}`,
		`{"configurationKey":{"key":"AuthorizationKey","value":"x"}}`,
	} {
		assert.Equal(t, payload, string(msglog.Redact(v16, "GetConfiguration", transport.MessageTypeCallResult, json.RawMessage(payload))))
	}
	for _, payload := range []string{
		`{"connectionData":"none"}`,
		`{"connectionData":{"apn":"none","vpn":["none"]}}`,
	} {
		assert.Equal(t, payload, string(msglog.Redact(v201, "SetNetworkProfile", transport.MessageTypeCall, json.RawMessage(payload))))
	}
	for _, payload := range []string{
		`{"setVariableData":[{"variable":"BasicAuthPassword","attributeValue":"x"}]}`,
		`{"setVariableData":[{"attributeValue":"x"}]}`,
	} {
		assert.Equal(t, payload, string(msglog.Redact(v201, "SetVariables", transport.MessageTypeCall, json.RawMessage(payload))))
	}
}
