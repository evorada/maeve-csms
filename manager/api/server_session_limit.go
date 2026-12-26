// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"strings"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/devicemodel"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// The errors of the session limit operations start with these codes.
const (
	errorTransactionNotActive = "transaction_not_active"
	errorUnitNotSupported     = "unit_not_supported"
)

// allowedChargingRateUnitKey is the OCPP 1.6 configuration key in which a charge station
// says which units its charging schedules take: "Current", "Power" or both.
const allowedChargingRateUnitKey = "ChargingScheduleAllowedChargingRateUnit"

// SetSessionLimit limits the power of a transaction that runs: it queues a
// SetChargingProfile command with a TxProfile of the transaction (sessionLimitProfile
// for OCPP 1.6, sessionLimitProfile201 for OCPP 2.0.1) and answers the command (202).
// The result handler of SetChargingProfile stores the profile when the charge station
// accepts it. Like the commands, it is not refused because the tenant is suspended.
func (s *Server) SetSessionLimit(w http.ResponseWriter, r *http.Request, csId string, transactionId string) {
	req := new(SessionLimitRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}
	limit, ok := s.limitTransaction(w, r, csId, transactionId, true)
	if !ok {
		return
	}

	supported, unitKey, err := s.unitSupported(r.Context(), csId, limit.version, req.Unit)
	if err != nil {
		renderInternalError(w, r, "reading the charging rate units of a charge station", err)
		return
	}
	if !supported {
		_ = render.Render(w, r, &ErrResponse{
			HTTPStatusCode: http.StatusUnprocessableEntity,
			StatusText:     http.StatusText(http.StatusUnprocessableEntity),
			ErrorText: fmt.Sprintf("%s: the charge station does not allow %s in its charging schedules (%s)",
				errorUnitNotSupported, req.Unit, unitKey),
		})
		return
	}

	var payload any
	if limit.version == transport.OcppVersion201 {
		payload = s.sessionLimitProfile201(limit.profileId, *limit.txn.EvseId, limit.txn.TransactionId, req)
	} else {
		payload = s.sessionLimitProfile(limit.profileId, *limit.txn.ConnectorId, req)
	}
	if cmd := s.enqueueFor(w, r, csId, "SetChargingProfile", payload); cmd != nil {
		s.renderQueued(w, r, http.StatusAccepted, cmd)
	}
}

// sessionLimitProfile is the SetChargingProfile request of the limit of the OCPP 1.6
// transaction n on the connector: a TxProfile whose id is the transaction id, at the
// stack level of the configuration, Absolute, with one period from 0. The limit and the
// minimum charging rate are rounded to one decimal, as OCPP 1.6 takes them.
func (s *Server) sessionLimitProfile(n, connectorId int, req *SessionLimitRequest) *ocpp16.SetChargingProfileJson {
	period := ocpp16.SetChargingProfileJsonChargingSchedulePeriod{Limit: roundToTenth(req.Limit)}
	if req.NumberPhases != nil {
		phases := int(*req.NumberPhases)
		period.NumberPhases = &phases
	}
	var minChargingRate *float64
	if req.MinChargingRate != nil {
		rate := roundToTenth(*req.MinChargingRate)
		minChargingRate = &rate
	}
	return &ocpp16.SetChargingProfileJson{
		ConnectorId: connectorId,
		CsChargingProfiles: ocpp16.SetChargingProfileJsonCsChargingProfiles{
			ChargingProfileId:      n,
			TransactionId:          &n,
			StackLevel:             s.sessionLimitStackLevel,
			ChargingProfilePurpose: ocpp16.SetChargingProfileJsonChargingProfilePurposeTxProfile,
			ChargingProfileKind:    ocpp16.SetChargingProfileJsonChargingProfileKindAbsolute,
			ChargingSchedule: ocpp16.SetChargingProfileJsonChargingSchedule{
				ChargingRateUnit:       ocpp16.SetChargingProfileJsonChargingRateUnit(req.Unit),
				ChargingSchedulePeriod: []ocpp16.SetChargingProfileJsonChargingSchedulePeriod{period},
				MinChargingRate:        minChargingRate,
			},
		},
	}
}

// sessionLimitProfile201 is the SetChargingProfile request of the limit of an OCPP 2.0.1
// transaction on its EVSE: the TxProfile of sessionLimitProfile, whose id (and the id of
// its schedule) is profileId and whose transaction is the transaction id of the charge
// station. OCPP 2.0.1 also takes one decimal of a limit.
func (s *Server) sessionLimitProfile201(profileId, evseId int, transactionId string, req *SessionLimitRequest) *ocpp201.SetChargingProfileRequestJson {
	period := ocpp201.ChargingSchedulePeriodType{Limit: roundToTenth(req.Limit)}
	if req.NumberPhases != nil {
		phases := int(*req.NumberPhases)
		period.NumberPhases = &phases
	}
	var minChargingRate *float64
	if req.MinChargingRate != nil {
		rate := roundToTenth(*req.MinChargingRate)
		minChargingRate = &rate
	}
	return &ocpp201.SetChargingProfileRequestJson{
		EvseId: evseId,
		ChargingProfile: ocpp201.ChargingProfileType{
			Id:                     profileId,
			TransactionId:          &transactionId,
			StackLevel:             s.sessionLimitStackLevel,
			ChargingProfilePurpose: ocpp201.ChargingProfilePurposeEnumTypeTxProfile,
			ChargingProfileKind:    ocpp201.ChargingProfileKindEnumTypeAbsolute,
			ChargingSchedule: []ocpp201.ChargingScheduleType{{
				Id:                     profileId,
				ChargingRateUnit:       ocpp201.ChargingRateUnitEnumType(req.Unit),
				ChargingSchedulePeriod: []ocpp201.ChargingSchedulePeriodType{period},
				MinChargingRate:        minChargingRate,
			}},
		},
	}
}

// sessionLimitProfileId201 is the id of the TxProfile of the limit of an OCPP 2.0.1
// transaction, whose id is a string: the 32-bit FNV-1a hash of the transaction id, less
// its top bit (OCPP ids are 32-bit signed). The same transaction always gets the same id,
// so a new limit replaces the one before on the charge station, as for OCPP 1.6.
func sessionLimitProfileId201(transactionId string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(transactionId))
	return int(h.Sum32() & math.MaxInt32)
}

// roundToTenth rounds to one decimal (OCPP 1.6: multipleOf 0.1).
func roundToTenth(v float64) float64 {
	return math.Round(v*10) / 10
}

// ClearSessionLimit lifts the limit of a transaction that runs: it queues a
// ClearChargingProfile command for the TxProfile of the transaction and answers the
// command (202). The result handler of ClearChargingProfile removes the stored profile
// when the charge station accepts.
func (s *Server) ClearSessionLimit(w http.ResponseWriter, r *http.Request, csId string, transactionId string) {
	limit, ok := s.limitTransaction(w, r, csId, transactionId, true)
	if !ok {
		return
	}
	profileId := limit.profileId
	var payload any = &ocpp16.ClearChargingProfileJson{Id: &profileId}
	if limit.version == transport.OcppVersion201 {
		payload = &ocpp201.ClearChargingProfileRequestJson{ChargingProfileId: &profileId}
	}
	if cmd := s.enqueueFor(w, r, csId, "ClearChargingProfile", payload); cmd != nil {
		s.renderQueued(w, r, http.StatusAccepted, cmd)
	}
}

// GetSessionLimit answers the limit of the transaction that the charge station accepted
// through the manager: the stored TxProfile of the transaction whose id is the id of its
// limit (sessionLimit.matches). Without one it is 404.
func (s *Server) GetSessionLimit(w http.ResponseWriter, r *http.Request, csId string, transactionId string) {
	limit, ok := s.limitTransaction(w, r, csId, transactionId, false)
	if !ok {
		return
	}
	purpose := store.ChargingProfilePurposeTxProfile
	profiles, err := s.store.GetChargingProfiles(r.Context(), csId, nil, &purpose, nil)
	if err != nil {
		renderInternalError(w, r, "reading the limit of a session", err)
		return
	}
	for _, p := range profiles {
		if !limit.matches(p) || len(p.ChargingSchedule.ChargingSchedulePeriod) == 0 {
			continue
		}
		period := p.ChargingSchedule.ChargingSchedulePeriod[0]
		render.Status(r, http.StatusOK)
		render.JSON(w, r, &SessionLimit{
			TransactionId:     limit.txn.TransactionId,
			ChargingProfileId: limit.profileId,
			Limit:             period.Limit,
			Unit:              SessionLimitUnit(p.ChargingSchedule.ChargingRateUnit),
			NumberPhases:      period.NumberPhases,
		})
		return
	}
	_ = render.Render(w, r, ErrNotFound)
}

// sessionLimit is the transaction of a session limit operation.
type sessionLimit struct {
	// version is the OCPP version of the charge station.
	version transport.OcppVersion
	txn     *store.Transaction
	// profileId is the id of the TxProfile of the limit: the OCPP 1.6 transaction id, or
	// sessionLimitProfileId201 of the OCPP 2.0.1 transaction id.
	profileId int
}

// matches reports whether a stored profile is the TxProfile of the limit: its id is the
// id of the limit and its transaction is the transaction of the limit.
func (l sessionLimit) matches(p *store.ChargingProfile) bool {
	if p.ChargingProfileId != l.profileId {
		return false
	}
	if l.version == transport.OcppVersion201 {
		return p.Ocpp201TransactionId != nil && *p.Ocpp201TransactionId == l.txn.TransactionId
	}
	return p.TransactionId != nil && *p.TransactionId == l.profileId
}

// limitTransaction returns the transaction of a session limit operation. When the
// operation cannot go on the request is answered and false is reported: 409
// station_version_unsupported when the commands to the charge station do not go through
// the queue (versionQueue), 400 for an id of an OCPP 1.6 charge station that is neither
// an OCPP 1.6 transaction id nor the id of one in the manager, 404 for a transaction that
// is not known on the charge station or that belongs to another org than the charge
// station (a session stays with the org that owned it), and, when active, 409
// transaction_not_active for one that has ended or has no connector (OCPP 1.6) or EVSE
// (OCPP 2.0.1). The transaction of an OCPP 2.0.1 charge station is named by the id that
// the charge station gave it, which is its id in the manager.
func (s *Server) limitTransaction(w http.ResponseWriter, r *http.Request, csId, transactionId string, active bool) (sessionLimit, bool) {
	version, ok := s.versionQueue(w, r, csId, "only an OCPP 1.6 or 2.0.1 charge station that booted takes the limit of a session")
	if !ok {
		return sessionLimit{}, false
	}
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return sessionLimit{}, false
	}
	limit := sessionLimit{version: version}
	storedId := transactionId
	if version == transport.OcppVersion16 {
		n, ok := ocpp16TransactionId(transactionId)
		// an OCPP 1.6 transaction id has 32 bits, as the stored id (ocpp16.ConvertToUUID)
		if !ok || n != int(int32(n)) {
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf(
				"transactionId %q is neither an OCPP 1.6 transaction id nor the id of one in the manager", transactionId)))
			return sessionLimit{}, false
		}
		limit.profileId = n
		storedId = ocpp16.ConvertToUUID(n)
	}
	txn, err := s.store.FindTransaction(r.Context(), csId, storedId)
	if err != nil {
		renderInternalError(w, r, "reading the transaction of a session limit", err)
		return sessionLimit{}, false
	}
	// a store that keeps no org of a transaction (Firestore) gives none
	if txn == nil || (txn.OrgId != "" && !strings.EqualFold(txn.OrgId, orgId)) {
		_ = render.Render(w, r, ErrNotFound)
		return sessionLimit{}, false
	}
	limit.txn = txn
	placed := txn.ConnectorId != nil
	if version == transport.OcppVersion201 {
		limit.profileId = sessionLimitProfileId201(txn.TransactionId)
		placed = txn.EvseId != nil && *txn.EvseId > 0
	}
	if active && (txn.EndedSeqNo > 0 || txn.StoppedAt != nil || !placed) {
		_ = render.Render(w, r, ErrConflict(errorTransactionNotActive+": the transaction has ended or its connector is not known"))
		return sessionLimit{}, false
	}
	return limit, true
}

// unitSupported reports whether the charge station allows the unit in its charging
// schedules, and the configuration that says so: for OCPP 1.6 the key
// ChargingScheduleAllowedChargingRateUnit ("Current", "Power" or both) that it reported,
// for OCPP 2.0.1 the variable SmartChargingCtrlr.RateUnit ("A", "W" or both) of its device
// model. A unit is allowed when the charge station has not said, or its storage engine
// does not keep what it said.
func (s *Server) unitSupported(ctx context.Context, csId string, version transport.OcppVersion,
	unit SessionLimitRequestUnit) (bool, string, error) {
	if version == transport.OcppVersion201 {
		const key = "SmartChargingCtrlr.RateUnit"
		value, known, err := devicemodel.Lookup(ctx, s.store, csId, "SmartChargingCtrlr", "RateUnit", nil)
		if err != nil || !known {
			return true, key, ignoreNotImplemented(err)
		}
		return listsUnit(*value, string(unit)), key, nil
	}

	settings, err := s.store.LookupChargeStationSettings(ctx, csId)
	if err != nil || settings == nil {
		return true, allowedChargingRateUnitKey, err
	}
	// a value that the charge station has not reported (one that waits to be sent, or
	// that it refused) is not known
	setting := settings.Settings[allowedChargingRateUnitKey]
	if setting == nil || setting.Status != store.ChargeStationSettingStatusAccepted {
		return true, allowedChargingRateUnitKey, nil
	}
	want := "Current"
	if unit == SessionLimitRequestUnitW {
		want = "Power"
	}
	return listsUnit(setting.Value, want), allowedChargingRateUnitKey, nil
}

// listsUnit reports whether the comma separated list of units has the unit; an empty
// list says nothing, so every unit is allowed.
func listsUnit(list, unit string) bool {
	if strings.TrimSpace(list) == "" {
		return true
	}
	for _, allowed := range strings.Split(list, ",") {
		if strings.EqualFold(strings.TrimSpace(allowed), unit) {
			return true
		}
	}
	return false
}

// ignoreNotImplemented is the error, or nil for store.ErrNotImplemented.
func ignoreNotImplemented(err error) error {
	if errors.Is(err, store.ErrNotImplemented) {
		return nil
	}
	return err
}

// Bind takes the request as the spec checked it (ValidationMiddleware): the limit is at
// least 0.1, so it never rounds to 0.
func (l *SessionLimitRequest) Bind(*http.Request) error {
	return nil
}
