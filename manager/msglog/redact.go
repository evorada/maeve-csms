// SPDX-License-Identifier: Apache-2.0

package msglog

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// RedactedValue replaces a secret in the payload of a frame.
const RedactedValue = "***"

// redactionFailed is what is kept of a payload that may hold a secret and cannot be read.
const redactionFailed = `{"_redaction_failed":true}`

// The names of the settings and fields that hold a secret. The names of OCPP settings and
// variables are case-insensitive, so they are compared that way.
const (
	ocpp16AuthorizationKey = "AuthorizationKey"
	ocpp201BasicAuth       = "BasicAuthPassword"
	exiResponseField       = "exiResponse"
)

// redactionKey names the payloads of one kind: an action of an OCPP version, as a Call or
// as its CallResult.
type redactionKey struct {
	version transport.OcppVersion
	action  string
	typ     transport.MessageType
}

// redactions are the payloads that can hold a secret, each with what replaces the secret
// in the decoded payload and reports whether it found one.
//
// Only secrets are replaced: the passwords of the charge stations (AuthorizationKey,
// BasicAuthPassword), the passwords and keys of their network profiles, the answer of an
// ISO 15118 certificate installation, which carries the private key of the contract
// certificate, and the URLs from which a station downloads its firmware and to which it
// uploads its diagnostics and logs, which carry a token, a signature or an FTP password.
// Token identifiers are not secrets here: they are stored as they are and masked when
// they are read.
var redactions = map[redactionKey]func(doc map[string]any) bool{
	{transport.OcppVersion16, "UpdateFirmware", transport.MessageTypeCall}: func(doc map[string]any) bool {
		return redactPath(doc, "location")
	},
	{transport.OcppVersion16, "SignedUpdateFirmware", transport.MessageTypeCall}: func(doc map[string]any) bool {
		return redactPath(doc, "firmware", "location")
	},
	{transport.OcppVersion16, "GetDiagnostics", transport.MessageTypeCall}: func(doc map[string]any) bool {
		return redactPath(doc, "location")
	},
	{transport.OcppVersion16, "GetLog", transport.MessageTypeCall}: func(doc map[string]any) bool {
		return redactPath(doc, "log", "remoteLocation")
	},
	{transport.OcppVersion201, "UpdateFirmware", transport.MessageTypeCall}: func(doc map[string]any) bool {
		return redactPath(doc, "firmware", "location")
	},
	{transport.OcppVersion201, "GetLog", transport.MessageTypeCall}: func(doc map[string]any) bool {
		return redactPath(doc, "log", "remoteLocation")
	},
	{transport.OcppVersion16, "ChangeConfiguration", transport.MessageTypeCall}: func(doc map[string]any) bool {
		return isName(doc["key"], ocpp16AuthorizationKey) && redactField(doc, "value")
	},
	{transport.OcppVersion16, "GetConfiguration", transport.MessageTypeCallResult}: func(doc map[string]any) bool {
		changed := false
		for _, setting := range objects(doc["configurationKey"]) {
			if isName(setting["key"], ocpp16AuthorizationKey) && redactField(setting, "value") {
				changed = true
			}
		}
		return changed
	},
	// the answer to a DataTransfer does not say which vendor and message it answers: an
	// exiResponse in its data is always the answer of a certificate installation
	{transport.OcppVersion16, "DataTransfer", transport.MessageTypeCallResult}: redactDataTransferResult,
	{transport.OcppVersion201, "SetVariables", transport.MessageTypeCall}: func(doc map[string]any) bool {
		changed := false
		for _, item := range objects(doc["setVariableData"]) {
			if isVariable(item, ocpp201BasicAuth) && redactField(item, "attributeValue") {
				changed = true
			}
		}
		return changed
	},
	{transport.OcppVersion201, "GetVariables", transport.MessageTypeCallResult}: func(doc map[string]any) bool {
		changed := false
		for _, item := range objects(doc["getVariableResult"]) {
			if isVariable(item, ocpp201BasicAuth) && redactField(item, "attributeValue") {
				changed = true
			}
		}
		return changed
	},
	{transport.OcppVersion201, "NotifyReport", transport.MessageTypeCall}: func(doc map[string]any) bool {
		changed := false
		for _, item := range objects(doc["reportData"]) {
			if !isVariable(item, ocpp201BasicAuth) {
				continue
			}
			for _, attribute := range objects(item["variableAttribute"]) {
				if redactField(attribute, "value") {
					changed = true
				}
			}
		}
		return changed
	},
	{transport.OcppVersion201, "SetNetworkProfile", transport.MessageTypeCall}: func(doc map[string]any) bool {
		connection, _ := doc["connectionData"].(map[string]any)
		changed := false
		if apn, ok := connection["apn"].(map[string]any); ok && redactField(apn, "apnPassword") {
			changed = true
		}
		if vpn, ok := connection["vpn"].(map[string]any); ok {
			if redactField(vpn, "password") {
				changed = true
			}
			if redactField(vpn, "key") {
				changed = true
			}
		}
		return changed
	},
	{transport.OcppVersion201, "Get15118EVCertificate", transport.MessageTypeCallResult}: func(doc map[string]any) bool {
		return redactField(doc, exiResponseField)
	},
}

// Redact returns the payload of a frame as the message log keeps it: with each secret
// replaced by RedactedValue. The payload of a Call is its request, that of a CallResult
// its response; action is the action of the call in both cases. A payload without a
// secret is returned as it is. A payload that can hold a secret and is not a JSON object
// is replaced as a whole by {"_redaction_failed":true}.
func Redact(version transport.OcppVersion, action string, typ transport.MessageType, payload json.RawMessage) json.RawMessage {
	redacted, _ := redact(version, action, typ, payload)
	return redacted
}

// redact is Redact, and reports whether it returns something else than the payload.
func redact(version transport.OcppVersion, action string, typ transport.MessageType, payload json.RawMessage) (json.RawMessage, bool) {
	rule, ok := redactions[redactionKey{version, action, typ}]
	if !ok || len(payload) == 0 {
		return payload, false
	}
	doc, ok := decodeObject(payload)
	if !ok {
		return json.RawMessage(redactionFailed), true
	}
	if !rule(doc) {
		return payload, false
	}
	redacted, err := json.Marshal(doc)
	if err != nil {
		return json.RawMessage(redactionFailed), true
	}
	return redacted, true
}

// decodeObject reads a JSON object, keeping its numbers as they are written. It reports
// false for anything else.
func decodeObject(payload []byte) (map[string]any, bool) {
	if !json.Valid(payload) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil || doc == nil {
		return nil, false
	}
	return doc, true
}

// redactDataTransferResult replaces every exiResponse in the data of the answer to an
// OCPP 1.6 DataTransfer, which is a JSON document in a string. Data that is not a JSON
// document is left as it is, unless it names an exiResponse: it is then replaced as a
// whole.
func redactDataTransferResult(doc map[string]any) bool {
	data, ok := doc["data"].(string)
	if !ok {
		return false
	}
	if !json.Valid([]byte(data)) {
		if !strings.Contains(data, exiResponseField) {
			return false
		}
		doc["data"] = RedactedValue
		return true
	}
	decoder := json.NewDecoder(strings.NewReader(data))
	decoder.UseNumber()
	var inner any
	if err := decoder.Decode(&inner); err != nil {
		return false
	}
	if !redactEverywhere(inner, exiResponseField) {
		return false
	}
	redacted, err := json.Marshal(inner)
	if err != nil {
		doc["data"] = RedactedValue
		return true
	}
	doc["data"] = string(redacted)
	return true
}

// redactEverywhere replaces the value of every field with the name, at any depth, and
// reports whether there was one.
func redactEverywhere(node any, field string) bool {
	changed := false
	switch node := node.(type) {
	case map[string]any:
		for key, value := range node {
			if key == field {
				node[key] = RedactedValue
				changed = true
			} else if redactEverywhere(value, field) {
				changed = true
			}
		}
	case []any:
		for _, value := range node {
			if redactEverywhere(value, field) {
				changed = true
			}
		}
	}
	return changed
}

// redactField replaces the value of a field of the object and reports whether the object
// has the field.
func redactField(object map[string]any, field string) bool {
	if _, ok := object[field]; !ok {
		return false
	}
	object[field] = RedactedValue
	return true
}

// redactPath replaces the value at the path of nested objects and reports whether there
// is one.
func redactPath(doc map[string]any, path ...string) bool {
	for _, name := range path[:len(path)-1] {
		doc, _ = doc[name].(map[string]any)
	}
	return doc != nil && redactField(doc, path[len(path)-1])
}

// isName reports whether a value is the name, in any case.
func isName(value any, name string) bool {
	text, ok := value.(string)
	return ok && strings.EqualFold(text, name)
}

// isVariable reports whether an item of an OCPP 2.0.1 list is about the variable with the
// name: {"variable": {"name": ...}}.
func isVariable(item map[string]any, name string) bool {
	variable, _ := item["variable"].(map[string]any)
	return isName(variable["name"], name)
}

// objects returns the JSON objects of a list; it is empty for anything else.
func objects(value any) []map[string]any {
	list, _ := value.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if object, ok := item.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}
