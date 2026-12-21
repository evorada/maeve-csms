// SPDX-License-Identifier: Apache-2.0

// Package devicemodel maps what an OCPP 2.0.1 charge station says about its device model
// (NotifyReport, GetVariables and SetVariables results) to the rows of the
// store.DeviceModelStore, and reads values back from it.
package devicemodel

import (
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The password of the charge station (security profiles 1 and 2): its value is never stored.
const (
	SecurityCtrlr     = "SecurityCtrlr"
	BasicAuthPassword = "BasicAuthPassword"
)

// SecretVariable reports whether the value of the variable is a secret that is never
// stored: the password of the charge station and whatever is named like a secret
// (store.SecretSettingName).
func SecretVariable(variable string) bool {
	return variable == BasicAuthPassword || store.SecretSettingName(variable)
}

// Key returns the key of an attribute of a variable of a component. A nil attribute type
// is Actual.
func Key(c ocpp201.ComponentType, v ocpp201.VariableType, attributeType *ocpp201.AttributeEnumType) store.DeviceModelKey {
	key := store.DeviceModelKey{
		ComponentName:     c.Name,
		ComponentInstance: c.Instance,
		VariableName:      v.Name,
		VariableInstance:  v.Instance,
		AttributeType:     store.DeviceModelAttributeActual,
	}
	if c.Evse != nil {
		evseId := c.Evse.Id
		key.EvseId, key.ConnectorId = &evseId, c.Evse.ConnectorId
	}
	if attributeType != nil && *attributeType != "" {
		key.AttributeType = store.DeviceModelAttributeType(*attributeType)
	}
	return key
}

// withoutSecret clears the value of a variable when it is a secret or WriteOnly.
func withoutSecret(v *store.DeviceModelVariable) *store.DeviceModelVariable {
	if SecretVariable(v.VariableName) || (v.Mutability != nil && *v.Mutability == store.DeviceModelWriteOnly) {
		v.Value = nil
	}
	return v
}

// FromReportData returns a row for each attribute of a variable of a report, with the
// characteristics of the variable on each row.
func FromReportData(d ocpp201.ReportDataType, requestId int) []*store.DeviceModelVariable {
	rows := make([]*store.DeviceModelVariable, 0, len(d.VariableAttribute))
	for _, a := range d.VariableAttribute {
		persistent, constant := a.Persistent, a.Constant
		v := &store.DeviceModelVariable{
			DeviceModelKey:  Key(d.Component, d.Variable, a.Type),
			Value:           a.Value,
			Persistent:      &persistent,
			Constant:        &constant,
			Source:          store.DeviceModelSourceReport,
			ReportRequestId: &requestId,
		}
		if a.Mutability != nil {
			mutability := string(*a.Mutability)
			v.Mutability = &mutability
		}
		if c := d.VariableCharacteristics; c != nil {
			dataType, supportsMonitoring := string(c.DataType), c.SupportsMonitoring
			v.DataType, v.SupportsMonitoring = &dataType, &supportsMonitoring
			v.Unit, v.MinLimit, v.MaxLimit, v.ValuesList = c.Unit, c.MinLimit, c.MaxLimit, c.ValuesList
		}
		rows = append(rows, withoutSecret(v))
	}
	return rows
}

// FromGetVariableResult returns the row of a GetVariables result: its status, and its
// value when the status is Accepted.
func FromGetVariableResult(r ocpp201.GetVariableResultType) *store.DeviceModelVariable {
	status := string(r.AttributeStatus)
	v := &store.DeviceModelVariable{
		DeviceModelKey: Key(r.Component, r.Variable, r.AttributeType),
		Source:         store.DeviceModelSourceGet,
		ValueStatus:    &status,
	}
	if r.AttributeStatus == ocpp201.GetVariableStatusEnumTypeAccepted {
		v.Value = r.AttributeValue
	}
	return withoutSecret(v)
}

// FromSetVariableResult returns the row of a SetVariables result: its status, and the value
// that was set when the status is Accepted or RebootRequired.
func FromSetVariableResult(req ocpp201.SetVariableDataType, r ocpp201.SetVariableResultType) *store.DeviceModelVariable {
	status := string(r.AttributeStatus)
	v := &store.DeviceModelVariable{
		DeviceModelKey: Key(r.Component, r.Variable, r.AttributeType),
		Source:         store.DeviceModelSourceSet,
		ValueStatus:    &status,
	}
	if r.AttributeStatus == ocpp201.SetVariableStatusEnumTypeAccepted || r.AttributeStatus == ocpp201.SetVariableStatusEnumTypeRebootRequired {
		value := req.AttributeValue
		v.Value = &value
	}
	return withoutSecret(v)
}

// SetVariableResults pairs each result of a SetVariables with the item of the request that
// it answers, by key. A result that answers no item is left out.
func SetVariableResults(req *ocpp201.SetVariablesRequestJson, resp *ocpp201.SetVariablesResponseJson) []SetVariableResult {
	if req == nil || resp == nil {
		return nil
	}
	items := make(map[string]ocpp201.SetVariableDataType, len(req.SetVariableData))
	for _, d := range req.SetVariableData {
		items[Key(d.Component, d.Variable, d.AttributeType).String()] = d
	}
	out := make([]SetVariableResult, 0, len(resp.SetVariableResult))
	for _, r := range resp.SetVariableResult {
		if d, ok := items[Key(r.Component, r.Variable, r.AttributeType).String()]; ok {
			out = append(out, SetVariableResult{Data: d, Result: r})
		}
	}
	return out
}

// SetVariableResult is an item of a SetVariables request and its result.
type SetVariableResult struct {
	Data   ocpp201.SetVariableDataType
	Result ocpp201.SetVariableResultType
}
