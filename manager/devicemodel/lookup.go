// SPDX-License-Identifier: Apache-2.0

package devicemodel

import (
	"context"
	"errors"
	"strconv"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"golang.org/x/exp/slog"
)

// Lookup returns the Actual value of the variable (with its instance, nil for none) of the
// component (no instance, no EVSE) of the charge station, and whether the device model has
// one. A variable that the device model does not have, or has without a value, is no
// value and no error.
func Lookup(ctx context.Context, st store.DeviceModelStore, stationKey, component, variable string, instance *string) (*string, bool, error) {
	v, err := st.GetDeviceModelVariable(ctx, stationKey, store.DeviceModelKey{
		ComponentName: component, VariableName: variable, VariableInstance: instance,
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v.Value, v.Value != nil, nil
}

// DefaultItemsPerMessage is how many items a GetVariables, SetVariables,
// SetVariableMonitoring or ClearVariableMonitoring holds when the device model of the
// charge station does not say.
const DefaultItemsPerMessage = 10

// ItemsPerMessage is how many items a GetVariables, SetVariables, SetVariableMonitoring or
// ClearVariableMonitoring (action) to the charge station may hold: ItemsPerMessage of
// DeviceDataCtrlr (MonitoringCtrlr for the two monitoring actions, as OCPP 2.0.1 places
// them) with the action as instance, or DefaultItemsPerMessage when the device model has
// no usable value or cannot be read.
func ItemsPerMessage(ctx context.Context, st store.DeviceModelStore, stationKey, action string) int {
	component := "DeviceDataCtrlr"
	if action == "SetVariableMonitoring" || action == "ClearVariableMonitoring" {
		component = "MonitoringCtrlr"
	}
	value, ok, err := Lookup(ctx, st, stationKey, component, "ItemsPerMessage", &action)
	if err != nil {
		slog.Warn("reading how many items a message holds, the default is used", "stationKey", stationKey,
			"action", action, "default", DefaultItemsPerMessage, "err", err)
		return DefaultItemsPerMessage
	}
	if !ok {
		return DefaultItemsPerMessage
	}
	n, err := strconv.Atoi(*value)
	if err != nil || n < 1 {
		return DefaultItemsPerMessage
	}
	return n
}
