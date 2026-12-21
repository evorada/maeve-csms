// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// purpose201Of is the OCPP 2.0.1 purpose of a purpose of the API (OCPP 1.6):
// ChargePointMaxProfile is ChargingStationMaxProfile, the others keep their names.
func purpose201Of(purpose store.ChargingProfilePurpose) ocpp201.ChargingProfilePurposeEnumType {
	if purpose == store.ChargingProfilePurposeChargePointMaxProfile {
		return ocpp201.ChargingProfilePurposeEnumTypeChargingStationMaxProfile
	}
	return ocpp201.ChargingProfilePurposeEnumType(purpose)
}

// chargingProfile201Of is the OCPP 2.0.1 charging profile of a profile as the manager
// stores it. It has one schedule, whose id is the id of the profile. The transaction is
// the OCPP 2.0.1 transaction id of the profile or, for a profile of the API, whose
// transaction id is a number, that number as a string.
func chargingProfile201Of(profile *store.ChargingProfile) ocpp201.ChargingProfileType {
	schedule := ocpp201.ChargingScheduleType{
		Id:                     profile.ChargingProfileId,
		ChargingRateUnit:       ocpp201.ChargingRateUnitEnumType(profile.ChargingSchedule.ChargingRateUnit),
		Duration:               profile.ChargingSchedule.Duration,
		StartSchedule:          optionalOcppDateTime(profile.ChargingSchedule.StartSchedule),
		MinChargingRate:        profile.ChargingSchedule.MinChargingRate,
		ChargingSchedulePeriod: make([]ocpp201.ChargingSchedulePeriodType, 0, len(profile.ChargingSchedule.ChargingSchedulePeriod)),
	}
	for _, period := range profile.ChargingSchedule.ChargingSchedulePeriod {
		schedule.ChargingSchedulePeriod = append(schedule.ChargingSchedulePeriod, ocpp201.ChargingSchedulePeriodType{
			StartPeriod:  period.StartPeriod,
			Limit:        period.Limit,
			NumberPhases: period.NumberPhases,
		})
	}

	chargingProfile := ocpp201.ChargingProfileType{
		Id:                     profile.ChargingProfileId,
		StackLevel:             profile.StackLevel,
		ChargingProfilePurpose: purpose201Of(profile.ChargingProfilePurpose),
		ChargingProfileKind:    ocpp201.ChargingProfileKindEnumType(profile.ChargingProfileKind),
		ValidFrom:              optionalOcppDateTime(profile.ValidFrom),
		ValidTo:                optionalOcppDateTime(profile.ValidTo),
		ChargingSchedule:       []ocpp201.ChargingScheduleType{schedule},
		TransactionId:          profile.Ocpp201TransactionId,
	}
	if chargingProfile.TransactionId == nil && profile.TransactionId != nil {
		transactionId := strconv.Itoa(*profile.TransactionId)
		chargingProfile.TransactionId = &transactionId
	}
	if profile.RecurrencyKind != nil {
		recurrencyKind := ocpp201.RecurrencyKindEnumType(*profile.RecurrencyKind)
		chargingProfile.RecurrencyKind = &recurrencyKind
	}
	return chargingProfile
}

// setChargingProfile201Of is the SetChargingProfile request of OCPP 2.0.1 that sets the
// charging profile: the connector of the profile is the EVSE (0: the charge station).
// What the result handler of SetChargingProfile stores when the charge station accepts
// it is the profile again.
func setChargingProfile201Of(profile *store.ChargingProfile) *ocpp201.SetChargingProfileRequestJson {
	return &ocpp201.SetChargingProfileRequestJson{
		EvseId:          profile.ConnectorId,
		ChargingProfile: chargingProfile201Of(profile),
	}
}

// clearChargingProfile201Of is the ClearChargingProfile request of OCPP 2.0.1 for the
// profile id and the criteria that are given; the connector is the EVSE.
func clearChargingProfile201Of(profileId int, evseId *int, purpose *store.ChargingProfilePurpose, stackLevel *int) *ocpp201.ClearChargingProfileRequestJson {
	request := &ocpp201.ClearChargingProfileRequestJson{ChargingProfileId: &profileId}
	if evseId == nil && purpose == nil && stackLevel == nil {
		return request
	}
	criteria := &ocpp201.ClearChargingProfileType{EvseId: evseId, StackLevel: stackLevel}
	if purpose != nil {
		p := purpose201Of(*purpose)
		criteria.ChargingProfilePurpose = &p
	}
	request.ChargingProfileCriteria = criteria
	return request
}

// compositeSchedule201Of fills the composite schedule of the API from the answer of an
// OCPP 2.0.1 charge station to GetCompositeSchedule: the EVSE of the schedule is the
// connector, and its start is the start of the schedule. Without a schedule in the answer
// the composite schedule is left as it is.
func compositeSchedule201Of(result json.RawMessage, schedule *CompositeSchedule) (*CompositeSchedule, error) {
	var response ocpp201.GetCompositeScheduleResponseJson
	if err := json.Unmarshal(result, &response); err != nil {
		return nil, err
	}
	reported := response.Schedule
	if reported == nil {
		return schedule, nil
	}
	start, err := time.Parse(time.RFC3339, reported.ScheduleStart)
	if err != nil {
		return nil, fmt.Errorf("reading scheduleStart: %w", err)
	}
	duration := int32(reported.Duration)
	chargingSchedule := ChargingSchedule{
		ChargingRateUnit:       ChargingScheduleChargingRateUnit(reported.ChargingRateUnit),
		Duration:               &duration,
		ChargingSchedulePeriod: make([]ChargingSchedulePeriod, 0, len(reported.ChargingSchedulePeriod)),
	}
	for _, period := range reported.ChargingSchedulePeriod {
		p := ChargingSchedulePeriod{StartPeriod: int32(period.StartPeriod), Limit: period.Limit}
		if period.NumberPhases != nil {
			phases := int32(*period.NumberPhases)
			p.NumberPhases = &phases
		}
		chargingSchedule.ChargingSchedulePeriod = append(chargingSchedule.ChargingSchedulePeriod, p)
	}
	schedule.ConnectorId = int32(reported.EvseId)
	schedule.ScheduleStart = &start
	schedule.ChargingSchedule = &chargingSchedule
	return schedule, nil
}
