// SPDX-License-Identifier: Apache-2.0

package ocpp201

import (
	"math"
	"time"

	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The measurands and units of the readings of a session besides the energy register.
const (
	measurandPowerActiveImport = string(types.MeasurandEnumTypePowerActiveImport)
	measurandSoC               = string(types.MeasurandEnumTypeSoC)
	locationOutlet             = string(types.LocationEnumTypeOutlet)
	unitW                      = "W"
	unitKW                     = "kW"
	unitPercent                = "Percent"
)

// newestReadings returns, for each reading of a session, the value of the newest meter
// value that has it; of two meter values with the same time the later one in the message
// wins. ok is false when no meter value has a time that can be read. The energy register
// is read as the store reads it (store.SampledValue.EnergyRegisterWh); it and the power
// are the totals of the connector: samples at another location than the outlet or of one
// phase are not used. A reading that no meter value has, or not in a unit that can be
// converted, stays nil.
func newestReadings(meterValues []store.MeterValue) (readings sessions.Readings, ok bool) {
	var meterAt, powerAt, socAt time.Time
	for _, mv := range meterValues {
		at, err := time.Parse(time.RFC3339, mv.Timestamp)
		if err != nil {
			continue
		}
		if !ok || !at.Before(readings.SampledAt) {
			readings.SampledAt, ok = at, true
		}
		for _, sv := range mv.SampledValues {
			if reading, isRegister := sv.EnergyRegisterWh(); isRegister {
				if wh, whole := store.RoundWh(reading); whole && !at.Before(meterAt) {
					meterAt, readings.MeterWh = at, &wh
				}
			}
			if w, isPower := connectorPowerW(sv); isPower && !at.Before(powerAt) {
				powerAt, readings.PowerW = at, &w
			}
			if percent, isSoC := stateOfChargePercent(sv); isSoC && !at.Before(socAt) {
				socAt, readings.SocPercent = at, &percent
			}
		}
	}
	return readings, ok
}

// connectorPowerW returns the active power imported by the connector in W.
func connectorPowerW(sv store.SampledValue) (float64, bool) {
	if sv.Phase != nil || (sv.Location != nil && *sv.Location != locationOutlet) ||
		sv.Measurand == nil || *sv.Measurand != measurandPowerActiveImport {
		return 0, false
	}
	w := sv.Value
	if unit := sv.UnitOfMeasure; unit != nil {
		switch unit.Unit {
		case "", unitW:
		case unitKW:
			w *= 1000
		default:
			return 0, false
		}
		w *= math.Pow10(unit.Multipler)
	}
	// a reading too large for the conversion could not be encoded as JSON
	if math.IsInf(w, 0) || math.IsNaN(w) {
		return 0, false
	}
	return w, true
}

// stateOfChargePercent returns the state of charge of the EV in percent.
func stateOfChargePercent(sv store.SampledValue) (float64, bool) {
	if sv.Measurand == nil || *sv.Measurand != measurandSoC {
		return 0, false
	}
	if sv.UnitOfMeasure != nil && sv.UnitOfMeasure.Unit != "" && sv.UnitOfMeasure.Unit != unitPercent {
		return 0, false
	}
	return sv.Value, true
}
