// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The errors of the answers to a correction of a CDR that cannot be corrected start with
// these codes.
const (
	errorAlreadyCorrected = "already_corrected"
	errorNotADebit        = "not_a_debit"
)

// errCdrsNotAvailable answers a CDR operation of a manager whose storage engine does not
// keep CDRs.
var errCdrsNotAvailable = &ErrResponse{
	HTTPStatusCode: http.StatusNotImplemented,
	StatusText:     http.StatusText(http.StatusNotImplemented),
	ErrorText:      "the storage engine of the manager does not keep CDRs",
}

// correctionConflict answers a correction of a CDR that cannot be corrected (409), with
// the CDR of the transaction that can.
type correctionConflict struct {
	CdrCorrectionConflict
}

func (c *correctionConflict) Render(_ http.ResponseWriter, r *http.Request) error {
	render.Status(r, http.StatusConflict)
	return nil
}

// correctionInvalid answers a correction with fields that break a rule (422).
func correctionInvalid(invalid cdrs.ValidationErrors) render.Renderer {
	errs := make([]ValidationError, len(invalid))
	for i, e := range invalid {
		errs[i] = ValidationError{Field: e.Field, Reason: e.Reason}
	}
	return &validationFailed{ValidationErrors{Status: Invalid, Errors: errs}}
}

// CorrectCdr corrects a CDR of an org that the caller may reach: a CDR of another org is
// answered like one that does not exist. The correction, its CDRs and its events belong
// to the org of the CDR. It is refused while the tenant of that org is suspended, also as
// a dry run.
func (s *Server) CorrectCdr(w http.ResponseWriter, r *http.Request, cdrId openapi_types.UUID, params CorrectCdrParams) {
	if s.cdrs == nil {
		_ = render.Render(w, r, errCdrsNotAvailable)
		return
	}
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	in := new(CdrCorrectionRequest)
	if !decodeBody(w, r, in) {
		return
	}
	req, err := correctionRequest(in)
	if err != nil {
		renderCorrectionError(w, r, err)
		return
	}
	req.CdrId = cdrId.String()
	req.DryRun = params.DryRun != nil && *params.DryRun
	if actor := commandActor(p); actor != nil {
		req.Actor = *actor
	}

	// in one store transaction: the CDR is read where a correction of a moment ago is
	var result *cdrs.CorrectionResult
	err = s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		cdr, err := s.store.LookupCdr(ctx, req.CdrId)
		if err != nil {
			return fmt.Errorf("look up CDR %s: %w", req.CdrId, err)
		}
		if cdr == nil {
			return answerWith(ErrNotFound)
		}
		if err := s.visible(ctx, p, cdr.OrgId); err != nil {
			return err
		}
		if err := s.writable(ctx, cdr.OrgId); err != nil {
			return err
		}
		result, err = s.cdrs.Correct(ctx, req)
		return err
	})
	if err != nil {
		renderCorrectionError(w, r, err)
		return
	}

	answer, err := apiCorrectionResult(result)
	if err != nil {
		renderCorrectionError(w, r, err)
		return
	}
	if req.DryRun {
		render.Status(r, http.StatusOK)
	} else {
		render.Status(r, http.StatusCreated)
	}
	render.JSON(w, r, answer)
}

// correctionRequest returns the correction that the body of a request asks for. The rules
// of a correction are checked when it is made: here only what the JSON cannot say is
// refused.
func correctionRequest(in *CdrCorrectionRequest) (cdrs.CorrectionRequest, error) {
	req := cdrs.CorrectionRequest{
		Mode:          cdrs.CorrectionMode(in.Mode),
		Reason:        in.Reason,
		Remark:        in.Remark,
		TariffId:      in.TariffId,
		TariffVersion: in.TariffVersion,
	}
	// a start of the idle time that is given as null says that the session was never
	// idle; one that is left out says nothing
	if len(in.IdleStartedAt) > 0 {
		var idleStartedAt *time.Time
		if err := json.Unmarshal(in.IdleStartedAt, &idleStartedAt); err != nil {
			return req, cdrs.ValidationErrors{{Field: "idleStartedAt", Reason: "must be a date and time (RFC 3339) or null"}}
		}
		req.IdleStartedAt = &idleStartedAt
	}
	if components := in.Components; components != nil {
		req.Flat = manualComponent(components.Flat)
		req.Energy = manualComponent(components.Energy)
		req.Time = manualComponent(components.Time)
		req.Parking = manualComponent(components.Parking)
	}
	return req, nil
}

func manualComponent(in *CdrManualComponent) *cdrs.ManualComponent {
	if in == nil {
		return nil
	}
	return &cdrs.ManualComponent{ExclVat: in.ExclVat, Vat: in.Vat}
}

// renderCorrectionError answers a correction that failed with err.
func renderCorrectionError(w http.ResponseWriter, r *http.Request, err error) {
	var answer *assetAnswer
	var invalid cdrs.ValidationErrors
	var notCorrectable *cdrs.NotCorrectableError
	switch {
	case errors.As(err, &answer):
		_ = render.Render(w, r, answer.answer)
	case errors.As(err, &invalid):
		_ = render.Render(w, r, correctionInvalid(invalid))
	case errors.As(err, &notCorrectable):
		conflict := CdrCorrectionConflict{
			Status: http.StatusText(http.StatusConflict),
			Error:  errorNotADebit + ": a credit CDR cannot be corrected",
		}
		if notCorrectable.Corrected {
			conflict.Error = errorAlreadyCorrected + ": the CDR was corrected before"
		}
		if notCorrectable.CurrentCdrId != "" {
			conflict.CurrentCdrId = &notCorrectable.CurrentCdrId
		}
		_ = render.Render(w, r, &correctionConflict{conflict})
	case errors.Is(err, store.ErrNotFound):
		_ = render.Render(w, r, ErrNotFound)
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errCdrsNotAvailable)
	default:
		slog.Error("correcting a CDR", "method", r.Method, "path", r.URL.Path, "err", err)
		_ = render.Render(w, r, errInternal)
	}
}

func apiCorrectionResult(result *cdrs.CorrectionResult) (*CdrCorrectionResult, error) {
	original, err := apiCdr(result.Original)
	if err != nil {
		return nil, err
	}
	credit, err := apiCdr(result.Credit)
	if err != nil {
		return nil, err
	}
	answer := &CdrCorrectionResult{Original: *original, Credit: *credit, Delta: apiPrice(result.Delta)}
	if result.Debit != nil {
		if answer.Debit, err = apiCdr(result.Debit); err != nil {
			return nil, err
		}
	}
	return answer, nil
}

func apiPrice(price money.Price) Price {
	return Price{ExclVat: price.ExclVat, InclVat: price.InclVat}
}

// apiCdr returns a CDR as the API answers it. A CDR that is not stored (a dry run) has no
// id, no OCPI id and no time at which it was stored.
func apiCdr(cdr *store.Cdr) (*Cdr, error) {
	what := "CDR " + cdr.Id
	var periods []rating.ChargingPeriod
	if err := json.Unmarshal(cdr.ChargingPeriods, &periods); err != nil {
		return nil, fmt.Errorf("%s: charging periods: %w", what, err)
	}
	var breakdown rating.PriceBreakdown
	if err := json.Unmarshal(cdr.PriceBreakdown, &breakdown); err != nil {
		return nil, fmt.Errorf("%s: price breakdown: %w", what, err)
	}

	out := &Cdr{
		OrgId:                  cdr.OrgId,
		PartyRef:               cdr.PartyRef,
		CountryCode:            cdr.CountryCode,
		PartyId:                cdr.PartyId,
		ChargeStationId:        cdr.StationKey,
		TransactionId:          cdr.TransactionId,
		Revision:               cdr.Revision,
		FinancialType:          CdrFinancialType(cdr.FinancialType),
		CreditReferenceId:      cdr.CreditReferenceId,
		StartDateTime:          cdr.StartDateTime,
		EndDateTime:            cdr.EndDateTime,
		AuthMethod:             cdr.AuthMethod,
		AuthorizationReference: cdr.AuthorizationReference,
		Token: CdrToken{
			Uid:          cdr.Token.Uid,
			Type:         cdr.Token.Type,
			ContractId:   cdr.Token.ContractId,
			CountryCode:  cdr.Token.CountryCode,
			PartyId:      cdr.Token.PartyId,
			TokenGroupId: cdr.Token.TokenGroupId,
		},
		LocationId:      cdr.LocationId,
		EvseUid:         cdr.EvseUid,
		ConnectorUid:    cdr.ConnectorUid,
		MeterId:         cdr.MeterId,
		MeterStartWh:    cdr.MeterStartWh,
		MeterStopWh:     cdr.MeterStopWh,
		Currency:        cdr.Currency,
		TariffId:        cdr.TariffId,
		TariffVersion:   cdr.TariffVersion,
		TariffSource:    cdr.TariffSource,
		ChargingPeriods: make([]CdrChargingPeriod, len(periods)),
		PriceBreakdown: CdrPriceBreakdown{
			Flat:            apiPrice(breakdown.Flat),
			Energy:          CdrEnergyBreakdown{Wh: breakdown.Energy.Wh, BilledWh: breakdown.Energy.BilledWh, Cost: apiPrice(breakdown.Energy.Cost)},
			Time:            apiTimeBreakdown(breakdown.Time),
			Parking:         apiTimeBreakdown(breakdown.Parking),
			MinPriceApplied: breakdown.MinPriceApplied,
			MaxPriceApplied: breakdown.MaxPriceApplied,
			Total:           apiPrice(breakdown.Total),
		},
		TotalEnergyWh:    cdr.TotalEnergyWh,
		TotalTimeS:       cdr.TotalTimeS,
		TotalChargingS:   cdr.TotalChargingS,
		TotalParkingS:    cdr.TotalParkingS,
		TotalCost:        apiPrice(cdr.TotalCost),
		TotalFixedCost:   apiPrice(cdr.TotalFixedCost),
		TotalEnergyCost:  apiPrice(cdr.TotalEnergyCost),
		TotalTimeCost:    apiPrice(cdr.TotalTimeCost),
		TotalParkingCost: apiPrice(cdr.TotalParkingCost),
		Unpriced:         cdr.Unpriced,
		Remark:           cdr.Remark,
	}
	if cdr.Id != "" {
		out.Id, out.OcpiId = &cdr.Id, &cdr.OcpiId
	}
	if !cdr.CreatedAt.IsZero() {
		out.CreatedAt = &cdr.CreatedAt
	}
	if breakdown.Adjustment != nil {
		adjustment := apiPrice(*breakdown.Adjustment)
		out.PriceBreakdown.Adjustment = &adjustment
	}
	for i, period := range periods {
		dimensions := make([]CdrDimension, len(period.Dimensions))
		for j, dimension := range period.Dimensions {
			dimensions[j] = CdrDimension{Type: dimension.Type, Volume: dimension.Volume}
		}
		out.ChargingPeriods[i] = CdrChargingPeriod{StartDateTime: period.StartDateTime, Dimensions: dimensions}
		if period.TariffId != "" {
			tariffId := period.TariffId
			out.ChargingPeriods[i].TariffId = &tariffId
		}
	}
	if location := cdr.Location; location != nil {
		out.Location = &CdrLocation{
			Id:                 location.Id,
			Name:               location.Name,
			Address:            location.Address,
			City:               location.City,
			PostalCode:         location.PostalCode,
			State:              location.State,
			Country:            location.Country,
			Latitude:           location.Latitude,
			Longitude:          location.Longitude,
			EvseUid:            location.EvseUid,
			EvseId:             location.EvseId,
			ConnectorId:        location.ConnectorId,
			ConnectorStandard:  location.ConnectorStandard,
			ConnectorFormat:    location.ConnectorFormat,
			ConnectorPowerType: location.ConnectorPowerType,
			TimeZone:           location.TimeZone,
			StationId:          location.StationId,
		}
		if len(location.ExternalRefs) > 0 {
			refs := location.ExternalRefs
			out.Location.ExternalRefs = &refs
		}
	}
	if correction := cdr.Correction; correction != nil {
		out.Correction = &CdrCorrection{
			Mode:          CdrCorrectionMode(correction.Mode),
			Reason:        correction.Reason,
			Actor:         correction.Actor,
			OriginalCdrId: correction.OriginalCdrId,
			At:            correction.At,
		}
	}
	return out, nil
}

func apiTimeBreakdown(b rating.TimeBreakdown) CdrTimeBreakdown {
	return CdrTimeBreakdown{
		TotalS:    b.TotalS,
		GraceS:    b.GraceS,
		BillableS: b.BillableS,
		StepSizeS: b.StepSizeS,
		Steps:     b.Steps,
		Minutes:   b.Minutes,
		Cost:      apiPrice(b.Cost),
	}
}
