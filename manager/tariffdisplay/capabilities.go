// SPDX-License-Identifier: Apache-2.0

package tariffdisplay

import (
	"context"
	"errors"
	"strings"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"golang.org/x/exp/slog"
)

// The component of the device model of an OCPP 2.0.1 charge station that shows tariffs
// and costs, its variables and the instances of Available and Enabled.
const (
	Component                 = "TariffCostCtrlr"
	VariableAvailable         = "Available"
	VariableEnabled           = "Enabled"
	VariableCurrency          = "Currency"
	VariableTariffFallback    = "TariffFallbackMessage"
	VariableTotalCostFallback = "TotalCostFallbackMessage"
	InstanceTariff            = "Tariff"
	InstanceCost              = "Cost"
)

// Capabilities is what the device model says of the TariffCostCtrlr of a charge station.
type Capabilities struct {
	// TariffAvailable and TariffEnabled are Available and Enabled with the instance
	// Tariff, CostAvailable and CostEnabled those with the instance Cost.
	TariffAvailable, TariffEnabled bool
	CostAvailable, CostEnabled     bool
	// Currency is the currency that the station shows costs in; nil when not known.
	Currency *string
	// Known says that the device model of the station tells what it shows: it has a row of
	// TariffCostCtrlr, or its last complete FullInventory report, with all its parts, had
	// none (then the station shows neither tariffs nor costs).
	Known bool
}

// ShowsTariff reports whether the station gets the tariff texts: it shows them, or its
// device model does not say.
func (c Capabilities) ShowsTariff() bool {
	return !c.Known || c.TariffEnabled
}

// ShowsCost reports whether the station gets the costs (CostUpdated and the cost texts):
// it shows them, or its device model does not say.
func (c Capabilities) ShowsCost() bool {
	return !c.Known || c.CostEnabled
}

// variableKey names a variable of TariffCostCtrlr with its instance.
func variableKey(variable string, instance *string) string {
	if instance == nil {
		return variable
	}
	return variable + "/" + *instance
}

// tariffCostRows returns the Actual attributes of the variables of TariffCostCtrlr
// (without component instance and EVSE) of the station by variableKey, and whether the
// device model has any row of the component.
func tariffCostRows(ctx context.Context, dm store.DeviceModelStore, stationKey string) (map[string]*store.DeviceModelVariable, bool, error) {
	component := Component
	rows, total, err := dm.ListDeviceModelVariables(ctx, stationKey, store.DeviceModelFilter{ComponentName: &component})
	if err != nil {
		return nil, false, err
	}
	byKey := make(map[string]*store.DeviceModelVariable, len(rows))
	for _, row := range rows {
		if row.ComponentInstance != nil || row.EvseId != nil || row.Normalized().AttributeType != store.DeviceModelAttributeActual {
			continue
		}
		byKey[variableKey(row.VariableName, row.VariableInstance)] = row
	}
	return byKey, total > 0, nil
}

// StationCapabilities reads the capabilities of the charge station from its device model.
// A store without a device model (store.ErrNotImplemented) gives Known false, no error.
func StationCapabilities(ctx context.Context, dm store.DeviceModelStore, stationKey string) (Capabilities, error) {
	rows, known, err := tariffCostRows(ctx, dm, stationKey)
	if errors.Is(err, store.ErrNotImplemented) {
		return Capabilities{}, nil
	}
	if err != nil {
		return Capabilities{}, err
	}
	if !known {
		full, err := dm.FindCompleteFullInventoryReportRequest(ctx, stationKey)
		if errors.Is(err, store.ErrNotImplemented) {
			return Capabilities{}, nil
		}
		if err != nil {
			return Capabilities{}, err
		}
		// a lost part could have had the component: the same rule as removing what a full
		// inventory did not report
		whole := full != nil && full.LastSeqNo != nil && full.Frames == *full.LastSeqNo+1
		return Capabilities{Known: whole}, nil
	}
	isTrue := func(variable, instance string) bool {
		row := rows[variableKey(variable, &instance)]
		return row != nil && row.Value != nil && strings.EqualFold(*row.Value, "true")
	}
	c := Capabilities{
		TariffAvailable: isTrue(VariableAvailable, InstanceTariff),
		TariffEnabled:   isTrue(VariableEnabled, InstanceTariff),
		CostAvailable:   isTrue(VariableAvailable, InstanceCost),
		CostEnabled:     isTrue(VariableEnabled, InstanceCost),
		Known:           known,
	}
	if row := rows[VariableCurrency]; row != nil {
		c.Currency = row.Value
	}
	return c, nil
}

// ReadCapabilities is StationCapabilities for what decides whether a message goes to the
// station: a device model that cannot be read is logged and is not known, so the station
// gets what it got before it had a device model.
func ReadCapabilities(ctx context.Context, dm store.DeviceModelStore, stationKey string) Capabilities {
	c, err := StationCapabilities(ctx, dm, stationKey)
	if err != nil {
		slog.Warn("reading the TariffCostCtrlr of a charge station, it counts as not known", "chargeStationId", stationKey, "err", err)
		return Capabilities{}
	}
	return c
}
