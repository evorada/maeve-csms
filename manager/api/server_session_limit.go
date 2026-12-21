// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/go-chi/render"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/store"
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
// SetChargingProfile command with a TxProfile of the transaction (sessionLimitProfile)
// and answers the command (202). The result handler of SetChargingProfile stores the
// profile when the charge station accepts it. Like the commands, it is not refused
// because the tenant is suspended.
func (s *Server) SetSessionLimit(w http.ResponseWriter, r *http.Request, csId string, transactionId string) {
	req := new(SessionLimitRequest)
	if err := render.Bind(r, req); err != nil {
		_ = render.Render(w, r, ErrInvalidRequest(err))
		return
	}
	n, txn, ok := s.limitTransaction(w, r, csId, transactionId, true)
	if !ok {
		return
	}

	supported, err := s.unitSupported(r.Context(), csId, req.Unit)
	if err != nil {
		renderInternalError(w, r, "reading the charging rate units of a charge station", err)
		return
	}
	if !supported {
		_ = render.Render(w, r, &ErrResponse{
			HTTPStatusCode: http.StatusUnprocessableEntity,
			StatusText:     http.StatusText(http.StatusUnprocessableEntity),
			ErrorText: fmt.Sprintf("%s: the charge station does not allow %s in its charging schedules (%s)",
				errorUnitNotSupported, req.Unit, allowedChargingRateUnitKey),
		})
		return
	}

	if cmd := s.enqueueFor(w, r, csId, "SetChargingProfile", s.sessionLimitProfile(n, *txn.ConnectorId, req)); cmd != nil {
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

// roundToTenth rounds to one decimal (OCPP 1.6: multipleOf 0.1).
func roundToTenth(v float64) float64 {
	return math.Round(v*10) / 10
}

// ClearSessionLimit lifts the limit of a transaction that runs: it queues a
// ClearChargingProfile command for the TxProfile of the transaction and answers the
// command (202). The result handler of ClearChargingProfile removes the stored profile
// when the charge station accepts.
func (s *Server) ClearSessionLimit(w http.ResponseWriter, r *http.Request, csId string, transactionId string) {
	n, _, ok := s.limitTransaction(w, r, csId, transactionId, true)
	if !ok {
		return
	}
	if cmd := s.enqueueFor(w, r, csId, "ClearChargingProfile", &ocpp16.ClearChargingProfileJson{Id: &n}); cmd != nil {
		s.renderQueued(w, r, http.StatusAccepted, cmd)
	}
}

// GetSessionLimit answers the limit of the transaction that the charge station accepted
// through the manager: the stored TxProfile whose id and transaction id are the OCPP
// transaction id. Without one it is 404.
func (s *Server) GetSessionLimit(w http.ResponseWriter, r *http.Request, csId string, transactionId string) {
	n, txn, ok := s.limitTransaction(w, r, csId, transactionId, false)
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
		if p.ChargingProfileId != n || p.TransactionId == nil || *p.TransactionId != n || len(p.ChargingSchedule.ChargingSchedulePeriod) == 0 {
			continue
		}
		period := p.ChargingSchedule.ChargingSchedulePeriod[0]
		render.Status(r, http.StatusOK)
		render.JSON(w, r, &SessionLimit{
			TransactionId:     txn.TransactionId,
			ChargingProfileId: n,
			Limit:             period.Limit,
			Unit:              SessionLimitUnit(p.ChargingSchedule.ChargingRateUnit),
			NumberPhases:      period.NumberPhases,
		})
		return
	}
	_ = render.Render(w, r, ErrNotFound)
}

// limitTransaction returns the OCPP 1.6 transaction id and the stored transaction of a
// session limit operation. When the operation cannot go on the request is answered and
// false is reported: 409 station_version_unsupported when the commands to the charge
// station do not go through the queue (ocpp16Queue), 400 for an id that is neither an
// OCPP 1.6 transaction id nor the id of one in the manager, 404 for a transaction that
// is not known on the charge station or that belongs to another org than the charge
// station (a session stays with the org that owned it), and, when active, 409
// transaction_not_active for one that has ended or has no connector.
func (s *Server) limitTransaction(w http.ResponseWriter, r *http.Request, csId, transactionId string, active bool) (int, *store.Transaction, bool) {
	if !s.ocpp16Queue(w, r, csId, "only an OCPP 1.6 charge station takes the limit of a session") {
		return 0, nil, false
	}
	orgId, ok := s.stationOrg(w, r, csId)
	if !ok {
		return 0, nil, false
	}
	n, ok := ocpp16TransactionId(transactionId)
	// an OCPP 1.6 transaction id has 32 bits, as the stored id (ocpp16.ConvertToUUID)
	if !ok || n != int(int32(n)) {
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf(
			"transactionId %q is neither an OCPP 1.6 transaction id nor the id of one in the manager", transactionId)))
		return 0, nil, false
	}
	txn, err := s.store.FindTransaction(r.Context(), csId, ocpp16.ConvertToUUID(n))
	if err != nil {
		renderInternalError(w, r, "reading the transaction of a session limit", err)
		return 0, nil, false
	}
	// a store that keeps no org of a transaction (Firestore) gives none
	if txn == nil || (txn.OrgId != "" && !strings.EqualFold(txn.OrgId, orgId)) {
		_ = render.Render(w, r, ErrNotFound)
		return 0, nil, false
	}
	if active && (txn.EndedSeqNo > 0 || txn.StoppedAt != nil || txn.ConnectorId == nil) {
		_ = render.Render(w, r, ErrConflict(errorTransactionNotActive+": the transaction has ended or its connector is not known"))
		return 0, nil, false
	}
	return n, txn, true
}

// unitSupported reports whether the charge station takes the unit in its charging
// schedules, as it reported in ChargingScheduleAllowedChargingRateUnit (GetConfiguration).
// When that is not known the unit is taken: it is sent as requested.
func (s *Server) unitSupported(ctx context.Context, csId string, unit SessionLimitRequestUnit) (bool, error) {
	settings, err := s.store.LookupChargeStationSettings(ctx, csId)
	if err != nil || settings == nil {
		return true, err
	}
	// a value that the charge station has not reported (one that waits to be sent, or
	// that it refused) is not known
	setting := settings.Settings[allowedChargingRateUnitKey]
	if setting == nil || setting.Status != store.ChargeStationSettingStatusAccepted || strings.TrimSpace(setting.Value) == "" {
		return true, nil
	}
	want := "Current"
	if unit == SessionLimitRequestUnitW {
		want = "Power"
	}
	for _, allowed := range strings.Split(setting.Value, ",") {
		if strings.EqualFold(strings.TrimSpace(allowed), want) {
			return true, nil
		}
	}
	return false, nil
}

// Bind takes the request as the spec checked it (ValidationMiddleware): the limit is at
// least 0.1, so it never rounds to 0.
func (l *SessionLimitRequest) Bind(*http.Request) error {
	return nil
}
