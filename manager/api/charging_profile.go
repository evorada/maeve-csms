// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// defaultCompositeScheduleWaitSeconds is how long GetCompositeSchedule waits for the
// answer of the charge station when the request does not say.
const defaultCompositeScheduleWaitSeconds = 10

// SetChargingProfile sets a charging profile on a connector of the charge station. For
// an OCPP 1.6 or 2.0.1 charge station it queues a SetChargingProfile command with the
// profile and answers it: the result handler of SetChargingProfile stores the profile
// when the charge station accepts it. An OCPP 2.0.1 charge station gets the profile on
// the EVSE that the connector of the request names (setChargingProfile201Of). Other
// charge stations get the profile in the store at once.
func (s *Server) SetChargingProfile(w http.ResponseWriter, r *http.Request, csId string) {
	req := new(SetChargingProfileRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}

	profile := chargingProfileOf(csId, req)
	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version == transport.OcppVersion201 {
			return "SetChargingProfile", setChargingProfile201Of(profile), nil
		}
		return "SetChargingProfile", setChargingProfileOf(profile), nil
	}) {
		return
	}

	err := s.store.SetChargingProfile(r.Context(), profile)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// chargingProfileOf is the charging profile of the request as the manager stores it.
func chargingProfileOf(csId string, req *SetChargingProfileRequest) *store.ChargingProfile {
	// Convert API request to store model
	profile := &store.ChargingProfile{
		ChargeStationId:        csId,
		ConnectorId:            int(req.ConnectorId),
		ChargingProfileId:      int(req.CsChargingProfiles.ChargingProfileId),
		StackLevel:             int(req.CsChargingProfiles.StackLevel),
		ChargingProfilePurpose: store.ChargingProfilePurpose(req.CsChargingProfiles.ChargingProfilePurpose),
		ChargingProfileKind:    store.ChargingProfileKind(req.CsChargingProfiles.ChargingProfileKind),
		ChargingSchedule: store.ChargingSchedule{
			ChargingRateUnit: store.ChargingRateUnit(req.CsChargingProfiles.ChargingSchedule.ChargingRateUnit),
		},
	}

	// Optional fields
	if req.CsChargingProfiles.TransactionId != nil {
		txId := int(*req.CsChargingProfiles.TransactionId)
		profile.TransactionId = &txId
	}
	if req.CsChargingProfiles.RecurrencyKind != nil {
		rk := store.RecurrencyKind(*req.CsChargingProfiles.RecurrencyKind)
		profile.RecurrencyKind = &rk
	}
	if req.CsChargingProfiles.ValidFrom != nil {
		profile.ValidFrom = req.CsChargingProfiles.ValidFrom
	}
	if req.CsChargingProfiles.ValidTo != nil {
		profile.ValidTo = req.CsChargingProfiles.ValidTo
	}

	// Charging schedule optional fields
	if req.CsChargingProfiles.ChargingSchedule.Duration != nil {
		duration := int(*req.CsChargingProfiles.ChargingSchedule.Duration)
		profile.ChargingSchedule.Duration = &duration
	}
	if req.CsChargingProfiles.ChargingSchedule.StartSchedule != nil {
		profile.ChargingSchedule.StartSchedule = req.CsChargingProfiles.ChargingSchedule.StartSchedule
	}
	if req.CsChargingProfiles.ChargingSchedule.MinChargingRate != nil {
		profile.ChargingSchedule.MinChargingRate = req.CsChargingProfiles.ChargingSchedule.MinChargingRate
	}

	// Convert charging schedule periods
	for _, period := range req.CsChargingProfiles.ChargingSchedule.ChargingSchedulePeriod {
		storePeriod := store.ChargingSchedulePeriod{
			StartPeriod: int(period.StartPeriod),
			Limit:       period.Limit,
		}
		if period.NumberPhases != nil {
			numPhases := int(*period.NumberPhases)
			storePeriod.NumberPhases = &numPhases
		}
		profile.ChargingSchedule.ChargingSchedulePeriod = append(
			profile.ChargingSchedule.ChargingSchedulePeriod,
			storePeriod,
		)
	}

	return profile
}

// setChargingProfileOf is the SetChargingProfile request of OCPP 1.6 that sets the
// charging profile: what the result handler of SetChargingProfile stores when the
// charge station accepts it is the profile again.
func setChargingProfileOf(profile *store.ChargingProfile) *ocpp16.SetChargingProfileJson {
	schedule := ocpp16.SetChargingProfileJsonChargingSchedule{
		ChargingRateUnit:       ocpp16.SetChargingProfileJsonChargingRateUnit(profile.ChargingSchedule.ChargingRateUnit),
		Duration:               profile.ChargingSchedule.Duration,
		StartSchedule:          optionalOcppDateTime(profile.ChargingSchedule.StartSchedule),
		MinChargingRate:        profile.ChargingSchedule.MinChargingRate,
		ChargingSchedulePeriod: make([]ocpp16.SetChargingProfileJsonChargingSchedulePeriod, 0, len(profile.ChargingSchedule.ChargingSchedulePeriod)),
	}
	for _, period := range profile.ChargingSchedule.ChargingSchedulePeriod {
		schedule.ChargingSchedulePeriod = append(schedule.ChargingSchedulePeriod, ocpp16.SetChargingProfileJsonChargingSchedulePeriod{
			StartPeriod:  period.StartPeriod,
			Limit:        period.Limit,
			NumberPhases: period.NumberPhases,
		})
	}

	chargingProfile := ocpp16.SetChargingProfileJsonCsChargingProfiles{
		ChargingProfileId:      profile.ChargingProfileId,
		TransactionId:          profile.TransactionId,
		StackLevel:             profile.StackLevel,
		ChargingProfilePurpose: ocpp16.SetChargingProfileJsonChargingProfilePurpose(profile.ChargingProfilePurpose),
		ChargingProfileKind:    ocpp16.SetChargingProfileJsonChargingProfileKind(profile.ChargingProfileKind),
		ValidFrom:              optionalOcppDateTime(profile.ValidFrom),
		ValidTo:                optionalOcppDateTime(profile.ValidTo),
		ChargingSchedule:       schedule,
	}
	if profile.RecurrencyKind != nil {
		recurrencyKind := ocpp16.SetChargingProfileJsonRecurrencyKind(*profile.RecurrencyKind)
		chargingProfile.RecurrencyKind = &recurrencyKind
	}

	return &ocpp16.SetChargingProfileJson{
		ConnectorId:        profile.ConnectorId,
		CsChargingProfiles: chargingProfile,
	}
}

func (s *Server) GetChargingProfiles(w http.ResponseWriter, r *http.Request, csId string, params GetChargingProfilesParams) {
	// Build query filters
	var connectorId *int
	var purpose *store.ChargingProfilePurpose
	var stackLevel *int

	if params.ConnectorId != nil {
		cid := int(*params.ConnectorId)
		connectorId = &cid
	}
	if params.ChargingProfilePurpose != nil {
		p := store.ChargingProfilePurpose(*params.ChargingProfilePurpose)
		purpose = &p
	}
	if params.StackLevel != nil {
		sl := int(*params.StackLevel)
		stackLevel = &sl
	}

	// Retrieve profiles from store
	profiles, err := s.store.GetChargingProfiles(r.Context(), csId, connectorId, purpose, stackLevel)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	// Convert to API response format
	var apiProfiles []ChargingProfileWithConnector
	for _, profile := range profiles {
		apiProfile := convertStoreProfileToAPI(profile)
		apiProfiles = append(apiProfiles, apiProfile)
	}

	response := ChargingProfileList{
		Profiles: apiProfiles,
	}

	_ = render.Render(w, r, &response)
}

// ClearChargingProfile clears a charging profile of the charge station. For an OCPP 1.6
// or 2.0.1 charge station it queues a ClearChargingProfile command for the profile id
// and the other criteria of the request and answers it: the result handler of
// ClearChargingProfile clears the matching profiles from the store when the charge
// station accepts. For OCPP 2.0.1 the connector of the request is the EVSE of the
// criteria. Other charge stations get them cleared from the store at once.
func (s *Server) ClearChargingProfile(w http.ResponseWriter, r *http.Request, csId string, profileId int, params ClearChargingProfileParams) {
	// Build filters for clearing
	var connectorId *int
	var purpose *store.ChargingProfilePurpose
	var stackLevel *int

	pid := profileId
	if params.ConnectorId != nil {
		cid := int(*params.ConnectorId)
		connectorId = &cid
	}
	if params.ChargingProfilePurpose != nil {
		p := store.ChargingProfilePurpose(*params.ChargingProfilePurpose)
		purpose = &p
	}
	if params.StackLevel != nil {
		sl := int(*params.StackLevel)
		stackLevel = &sl
	}

	if s.answerThroughVersionQueue(w, r, csId, http.StatusAccepted, func(version transport.OcppVersion) (string, any, error) {
		if version == transport.OcppVersion201 {
			return "ClearChargingProfile", clearChargingProfile201Of(pid, connectorId, purpose, stackLevel), nil
		}
		payload := &ocpp16.ClearChargingProfileJson{Id: &pid, ConnectorId: connectorId, StackLevel: stackLevel}
		if purpose != nil {
			p := ocpp16.ClearChargingProfileJsonChargingProfilePurpose(*purpose)
			payload.ChargingProfilePurpose = &p
		}
		return "ClearChargingProfile", payload, nil
	}) {
		return
	}

	// Clear the charging profile(s)
	_, err := s.store.ClearChargingProfile(r.Context(), csId, &pid, connectorId, purpose, stackLevel)
	if err != nil {
		_ = render.Render(w, r, ErrInternalError(err))
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

// GetCompositeSchedule asks the charge station for the composite schedule of a
// connector: it queues a GetCompositeSchedule command and waits for the answer of the
// charge station (commandWait, 10 seconds by default). The schedule that the charge
// station reported is answered (200); a command that ended otherwise is 409, and one
// that has no final status yet, or without a wait, is answered as it is (202). Only an
// OCPP 1.6 or 2.0.1 charge station whose commands go through the queue is asked; for
// OCPP 2.0.1 the connector of the request is the EVSE (compositeSchedule201Of).
func (s *Server) GetCompositeSchedule(w http.ResponseWriter, r *http.Request, csId string, params GetCompositeScheduleParams) {
	wait, ok := commandWait(w, r, params.WaitSeconds, defaultCompositeScheduleWaitSeconds)
	if !ok {
		return
	}
	version, ok := s.versionQueue(w, r, csId, "only an OCPP 1.6 or 2.0.1 charge station that booted is asked for its composite schedule")
	if !ok {
		return
	}
	duration := 3600
	if params.Duration != nil {
		duration = *params.Duration
	}
	var payload any
	if version == transport.OcppVersion201 {
		request := &ocpp201.GetCompositeScheduleRequestJson{EvseId: params.ConnectorId, Duration: duration}
		if params.ChargingRateUnit != nil {
			unit := ocpp201.ChargingRateUnitEnumType(*params.ChargingRateUnit)
			request.ChargingRateUnit = &unit
		}
		payload = request
	} else {
		request := &ocpp16.GetCompositeScheduleJson{ConnectorId: params.ConnectorId, Duration: duration}
		if params.ChargingRateUnit != nil {
			unit := ocpp16.GetCompositeScheduleJsonChargingRateUnit(*params.ChargingRateUnit)
			request.ChargingRateUnit = &unit
		}
		payload = request
	}
	cmd := s.enqueueWithPermission(w, r, csId, tenancy.PermStationRead, "GetCompositeSchedule", payload)
	if cmd == nil {
		return
	}
	if wait > 0 {
		cmd = s.awaitCommand(r.Context(), cmd, wait)
	}

	switch {
	case wait == 0 || !cmd.Status.IsTerminal():
		s.renderQueued(w, r, http.StatusAccepted, cmd)
	case cmd.Status == store.CommandStatusAccepted:
		// what the charge station did not report is left out; the connector is the one asked for
		schedule := &CompositeSchedule{ConnectorId: int32(params.ConnectorId)}
		var err error
		if version == transport.OcppVersion201 {
			schedule, err = compositeSchedule201Of(cmd.Result, schedule)
		} else {
			err = json.Unmarshal(cmd.Result, schedule)
		}
		if err != nil {
			renderInternalError(w, r, "reading the composite schedule that a charge station reported",
				fmt.Errorf("command %s: %w", cmd.Id, err))
			return
		}
		render.Status(r, http.StatusOK)
		render.JSON(w, r, schedule)
	default:
		setCommandLocation(w, cmd)
		_ = render.Render(w, r, ErrConflict(fmt.Sprintf("%s: command %s is %s", errorCommandNotAccepted, cmd.Id, cmd.Status)))
	}
}

// Helper functions

func convertStoreProfileToAPI(profile *store.ChargingProfile) ChargingProfileWithConnector {
	apiProfile := ChargingProfileWithConnector{
		ChargingProfileId:      int32(profile.ChargingProfileId),
		StackLevel:             int32(profile.StackLevel),
		ChargingProfilePurpose: ChargingProfileWithConnectorChargingProfilePurpose(profile.ChargingProfilePurpose),
		ChargingProfileKind:    ChargingProfileWithConnectorChargingProfileKind(profile.ChargingProfileKind),
		ChargingSchedule:       convertStoreScheduleToAPI(&profile.ChargingSchedule),
		ConnectorId:            int32(profile.ConnectorId),
		Ocpp201TransactionId:   profile.Ocpp201TransactionId,
	}

	if profile.TransactionId != nil {
		txId := int32(*profile.TransactionId)
		apiProfile.TransactionId = &txId
	}
	if profile.RecurrencyKind != nil {
		rk := ChargingProfileWithConnectorRecurrencyKind(*profile.RecurrencyKind)
		apiProfile.RecurrencyKind = &rk
	}
	if profile.ValidFrom != nil {
		apiProfile.ValidFrom = profile.ValidFrom
	}
	if profile.ValidTo != nil {
		apiProfile.ValidTo = profile.ValidTo
	}

	return apiProfile
}

func convertStoreScheduleToAPI(schedule *store.ChargingSchedule) ChargingSchedule {
	apiSchedule := ChargingSchedule{
		ChargingRateUnit:       ChargingScheduleChargingRateUnit(schedule.ChargingRateUnit),
		ChargingSchedulePeriod: make([]ChargingSchedulePeriod, 0),
	}

	if schedule.Duration != nil {
		duration := int32(*schedule.Duration)
		apiSchedule.Duration = &duration
	}
	if schedule.StartSchedule != nil {
		apiSchedule.StartSchedule = schedule.StartSchedule
	}
	if schedule.MinChargingRate != nil {
		apiSchedule.MinChargingRate = schedule.MinChargingRate
	}

	for _, period := range schedule.ChargingSchedulePeriod {
		apiPeriod := ChargingSchedulePeriod{
			StartPeriod: int32(period.StartPeriod),
			Limit:       period.Limit,
		}
		if period.NumberPhases != nil {
			numPhases := int32(*period.NumberPhases)
			apiPeriod.NumberPhases = &numPhases
		}
		apiSchedule.ChargingSchedulePeriod = append(apiSchedule.ChargingSchedulePeriod, apiPeriod)
	}

	return apiSchedule
}

// Implement Renderer interface for responses

func (c *ChargingProfileList) Render(w http.ResponseWriter, r *http.Request) error {
	return nil
}

// Implement Binder interface for requests

func (s *SetChargingProfileRequest) Bind(r *http.Request) error {
	// Validate required fields
	if len(s.CsChargingProfiles.ChargingSchedule.ChargingSchedulePeriod) == 0 {
		return fmt.Errorf("at least one charging schedule period is required")
	}
	return nil
}
