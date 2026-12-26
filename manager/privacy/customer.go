// SPDX-License-Identifier: Apache-2.0

package privacy

import "encoding/json"

// MaskedText replaces the free text that a station reports on a customer.
const MaskedText = "[masked]"

// customerInformation is the OCPP 2.0.1 message in which a station reports what it keeps
// on a customer: its data is free text, which can hold anything, the identifiers of the
// customer included.
const customerInformation = "NotifyCustomerInformation"

var maskedText, _ = json.Marshal(MaskedText)

// MaskCustomerInformation returns the payload of a NotifyCustomerInformation with its data
// replaced by MaskedText. A payload without data, or that is not a JSON object, is
// returned as it is. The members of the object that is returned are in the order of their
// names.
func MaskCustomerInformation(payload json.RawMessage) json.RawMessage {
	var members map[string]json.RawMessage
	if json.Unmarshal(payload, &members) != nil {
		return payload
	}
	if _, ok := members["data"]; !ok {
		return payload
	}
	members["data"] = maskedText
	return marshalMasked(members)
}

// MaskReportedCustomerInformation returns the progress of a command (as the commands
// package stores it) with the payload of each of its notifications that is a
// NotifyCustomerInformation masked (MaskCustomerInformation). A progress without one is
// returned as it is.
func MaskReportedCustomerInformation(progress json.RawMessage) json.RawMessage {
	var document map[string]json.RawMessage
	var notifications []map[string]json.RawMessage
	if json.Unmarshal(progress, &document) != nil || json.Unmarshal(document["notifications"], &notifications) != nil {
		return progress
	}
	changed := false
	for _, notification := range notifications {
		var action string
		if json.Unmarshal(notification["action"], &action) != nil || action != customerInformation {
			continue
		}
		notification["payload"] = MaskCustomerInformation(notification["payload"])
		changed = true
	}
	if !changed {
		return progress
	}
	masked, err := json.Marshal(notifications)
	if err != nil {
		return maskedPayload
	}
	document["notifications"] = masked
	return marshalMasked(document)
}

// marshalMasked returns the members, some of them masked, as a JSON object. What cannot
// be written is shown as a payload that is not JSON: nothing of it.
func marshalMasked(members map[string]json.RawMessage) json.RawMessage {
	masked, err := json.Marshal(members)
	if err != nil {
		return maskedPayload
	}
	return masked
}
