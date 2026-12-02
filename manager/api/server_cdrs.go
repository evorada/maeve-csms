// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/render"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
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
	if cdr.Tariff != nil {
		out.Tariff = apiCdrTariff(cdr.Tariff)
	}
	priceInfo, err := json.Marshal(breakdown.PriceInfo())
	if err != nil {
		return nil, fmt.Errorf("%s: price info: %w", what, err)
	}
	out.PriceInfo = (*CdrPriceInfo)(&priceInfo)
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

// apiCdrTariff is the tariff version that a CDR was rated with as the API shows it. The
// price of the manager for sessions without a tariff is no version of a tariff: it has no
// tariff id, no version number and no time at which it was made.
func apiCdrTariff(version *store.TariffVersion) *CdrTariff {
	v := apiTariffVersion(version)
	out := &CdrTariff{
		Currency:      v.Currency,
		Type:          v.Type,
		TariffAltText: v.TariffAltText,
		TariffAltUrl:  v.TariffAltUrl,
		MinPrice:      v.MinPrice,
		MaxPrice:      v.MaxPrice,
		StartDateTime: v.StartDateTime,
		EndDateTime:   v.EndDateTime,
		Elements:      v.Elements,
		EnergyMix:     v.EnergyMix,
		IdleDetection: v.IdleDetection,
		CreatedBy:     v.CreatedBy,
	}
	if version.TariffId != "" {
		out.TariffId = &v.TariffId
	}
	if version.Version > 0 {
		out.Version = &v.Version
	}
	if !version.CreatedAt.IsZero() {
		out.CreatedAt = &v.CreatedAt
	}
	return out
}

// maxExportPeriod is the longest period that the CDRs can be exported for.
const maxExportPeriod = 366 * 24 * time.Hour

// emspPattern is the issuer of tokens of a filter of CDRs: a country code and a party id,
// as "CC*PID".
var emspPattern = regexp.MustCompile(`^([A-Za-z]{2})\*([A-Za-z0-9]{1,3})$`)

// cdrSelection is what the parameters of the operations on a selection of CDRs (the
// list, the export and the sums) have in common.
type cdrSelection struct {
	From, To         *time.Time
	PeriodField      *CdrPeriodField
	PartyRef         *string
	Emsp             *string
	LocationId       *openapi_types.UUID
	ChargeStationId  *string
	TransactionId    *string
	FinancialType    *CdrFinancialType
	IncludeFree      *bool
	ContractIdPrefix *string
}

// cdrFilter returns the filter of a selection of CDRs of the orgs that the caller may
// reach, without a page. When a parameter has a value that it cannot have, or the scope
// of the caller cannot be resolved, the request is answered and false is reported.
func (s *Server) cdrFilter(w http.ResponseWriter, r *http.Request, p *tenancy.Principal, selection cdrSelection) (store.CdrFilter, bool) {
	filter := store.CdrFilter{
		PartyRef:         selection.PartyRef,
		StationKey:       selection.ChargeStationId,
		TransactionId:    selection.TransactionId,
		From:             selection.From,
		To:               selection.To,
		ContractIdPrefix: selection.ContractIdPrefix,
	}
	invalid := func(format string, args ...any) (store.CdrFilter, bool) {
		_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf(format, args...)))
		return store.CdrFilter{}, false
	}
	if selection.PeriodField != nil {
		switch *selection.PeriodField {
		case CdrPeriodFieldStart:
			filter.PeriodField = store.CdrPeriodStart
		case CdrPeriodFieldCreated:
			filter.PeriodField = store.CdrPeriodCreated
		default:
			return invalid("periodField %q is not known: start or created", *selection.PeriodField)
		}
	}
	if selection.Emsp != nil {
		switch match := emspPattern.FindStringSubmatch(*selection.Emsp); {
		case *selection.Emsp == cdrs.NoIssuer:
			filter.NoEmsp = true
		case match != nil:
			filter.EmspCountryCode, filter.EmspPartyId = &match[1], &match[2]
		default:
			return invalid("emsp %q is not a party as CC*PID, or none", *selection.Emsp)
		}
	}
	if selection.LocationId != nil {
		locationId := selection.LocationId.String()
		filter.LocationId = &locationId
	}
	if selection.FinancialType != nil {
		financialType := store.CdrFinancialType(*selection.FinancialType)
		if financialType != store.CdrFinancialTypeDebit && financialType != store.CdrFinancialTypeCredit {
			return invalid("financialType %q is not known: DEBIT or CREDIT", *selection.FinancialType)
		}
		filter.FinancialType = &financialType
	}
	if selection.IncludeFree != nil {
		filter.IncludeFree = *selection.IncludeFree
	}
	// a CDR belongs to the org of its transaction, which is never the org of what belongs
	// to no org: the orgs of the caller are the orgs of its CDRs
	orgIds, err := s.scoper.OrgIds(r.Context(), p)
	if err != nil {
		renderScopeError(w, r, err)
		return store.CdrFilter{}, false
	}
	filter.OrgIds = orgIds
	return filter, true
}

// renderCdrReadError answers a read of CDRs that failed with err.
func renderCdrReadError(w http.ResponseWriter, r *http.Request, doing string, err error) {
	var answer *assetAnswer
	switch {
	case errors.As(err, &answer):
		_ = render.Render(w, r, answer.answer)
	case errors.Is(err, store.ErrInvalidCursor):
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("cursor is not the nextCursor of a page")))
	case errors.Is(err, store.ErrNotImplemented):
		_ = render.Render(w, r, errCdrsNotAvailable)
	default:
		slog.Error(doing, "method", r.Method, "path", r.URL.Path, "err", err)
		_ = render.Render(w, r, errInternal)
	}
}

// ListCdrs answers a page of the CDRs of the orgs that the caller may reach: the CDRs
// that belong to those orgs, whoever owns their charge stations now.
func (s *Server) ListCdrs(w http.ResponseWriter, r *http.Request, params ListCdrsParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r, params.Limit)
	if !ok {
		return
	}
	filter, ok := s.cdrFilter(w, r, p, cdrSelection{
		From: params.From, To: params.To, PeriodField: params.PeriodField, PartyRef: params.PartyRef, Emsp: params.Emsp,
		LocationId: params.LocationId, ChargeStationId: params.ChargeStationId, TransactionId: params.TransactionId,
		FinancialType: params.FinancialType, IncludeFree: params.IncludeFree, ContractIdPrefix: params.ContractIdPrefix,
	})
	if !ok {
		return
	}
	filter.Page = store.PageRequest{Limit: limit}
	if params.Cursor != nil {
		filter.Page.Cursor = *params.Cursor
	}

	found, next, err := s.store.ListCdrs(r.Context(), filter)
	if err != nil {
		renderCdrReadError(w, r, "listing CDRs", err)
		return
	}
	page := CdrPage{Items: make([]Cdr, len(found))}
	for i, cdr := range found {
		item, err := apiCdr(cdr)
		if err != nil {
			renderCdrReadError(w, r, "listing CDRs", err)
			return
		}
		page.Items[i] = *item
	}
	if next != "" {
		page.NextCursor = &next
	}
	render.JSON(w, r, page)
}

// GetCdr answers the CDR with the CDRs of its transaction. A CDR of an org that the
// caller may not reach is answered like one that does not exist.
func (s *Server) GetCdr(w http.ResponseWriter, r *http.Request, cdrId openapi_types.UUID) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	var cdr *store.Cdr
	var chain []*store.Cdr
	// in one store transaction: the CDR and the CDRs of its transaction as they are
	// together
	err := s.store.RunInTx(r.Context(), func(ctx context.Context) error {
		var err error
		if cdr, err = s.store.LookupCdr(ctx, cdrId.String()); err != nil {
			return fmt.Errorf("look up CDR %s: %w", cdrId, err)
		}
		if cdr == nil {
			return answerWith(ErrNotFound)
		}
		if err := s.visible(ctx, p, cdr.OrgId); err != nil {
			return err
		}
		if chain, err = s.store.ListCdrsForTransaction(ctx, cdr.StationKey, cdr.TransactionId); err != nil {
			return fmt.Errorf("list the CDRs of transaction %s/%s: %w", cdr.StationKey, cdr.TransactionId, err)
		}
		return nil
	})
	if err != nil {
		renderCdrReadError(w, r, "reading a CDR", err)
		return
	}

	out, err := apiCdr(cdr)
	if err != nil {
		renderCdrReadError(w, r, "reading a CDR", err)
		return
	}
	entries := make([]CdrChainEntry, 0, len(chain))
	for _, link := range chain {
		// the CDRs of a transaction belong to one org; a CDR of another one is not shown
		if !strings.EqualFold(link.OrgId, cdr.OrgId) {
			continue
		}
		entry := CdrChainEntry{
			Id:                link.Id,
			OcpiId:            link.OcpiId,
			Revision:          link.Revision,
			FinancialType:     CdrFinancialType(link.FinancialType),
			CreditReferenceId: link.CreditReferenceId,
			Currency:          link.Currency,
			TotalCost:         apiPrice(link.TotalCost),
			CreatedAt:         link.CreatedAt,
		}
		if correction := link.Correction; correction != nil {
			entry.Correction = &CdrCorrection{
				Mode:          CdrCorrectionMode(correction.Mode),
				Reason:        correction.Reason,
				Actor:         correction.Actor,
				OriginalCdrId: correction.OriginalCdrId,
				At:            correction.At,
			}
		}
		entries = append(entries, entry)
	}
	out.Chain = &entries
	render.JSON(w, r, out)
}

// exportWriter counts what an export has written of its answer.
type exportWriter struct {
	http.ResponseWriter
	written int
}

func (e *exportWriter) Write(p []byte) (int, error) {
	n, err := e.ResponseWriter.Write(p)
	e.written += n
	return n, err
}

// Flush sends what was written so far to the caller.
func (e *exportWriter) Flush() {
	if flusher, ok := e.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// exporter returns what writes the CDRs of an export: with the decimals of the rounding
// of the manager, the slug of the tenant of an org as its code and its name (the manager
// keeps no other name of a tenant), and the names of the tariffs as they are now.
func (s *Server) exporter() *cdrs.Exporter {
	exporter := &cdrs.Exporter{
		Decimals: rating.DefaultRounding().Scale,
		Org: func(ctx context.Context, orgId string) (string, string, error) {
			tenant, err := s.store.GetTenant(ctx, orgId)
			if err != nil && !errors.Is(err, store.ErrNotImplemented) {
				return "", "", err
			}
			if tenant == nil {
				return "", "", nil
			}
			return tenant.Slug, tenant.Slug, nil
		},
		TariffName: func(ctx context.Context, tariffId string) (string, error) {
			tariff, err := s.store.LookupTariff(ctx, tariffId)
			if err != nil && !errors.Is(err, store.ErrNotImplemented) {
				return "", err
			}
			if tariff == nil {
				return "", nil
			}
			return tariff.Name, nil
		},
	}
	if s.cdrs != nil && s.cdrs.Sessions != nil {
		exporter.Decimals = s.cdrs.Sessions.Rater.EffectiveRounding().Scale
	}
	return exporter
}

// exportFileName returns the name of the file of an export: the period, the issuer of the
// tokens and the party that the export is for, or ALL.
func exportFileName(from, to time.Time, emsp, partyRef *string) string {
	part := func(value *string) string {
		if value == nil {
			return "ALL"
		}
		// only what a file name can have on every system
		return strings.Map(func(c rune) rune {
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.':
				return c
			case c == '*':
				return -1
			}
			return '_'
		}, *value)
	}
	moment := func(t time.Time) string {
		t = t.UTC()
		if t.Equal(t.Truncate(24 * time.Hour)) {
			return t.Format("2006-01-02")
		}
		return t.Format("2006-01-02T150405Z")
	}
	return fmt.Sprintf("%s_%s_%s_%s.csv", moment(from), moment(to), part(emsp), part(partyRef))
}

// ExportCdrs answers the CDRs of a period as the CDR export (CSV, 44 columns). The CDRs
// are written while they are read. An export that fails after its first lines were sent
// cannot be answered with an error any more: its connection is closed, so that the caller
// does not take what it got for the whole export.
func (s *Server) ExportCdrs(w http.ResponseWriter, r *http.Request, params ExportCdrsParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	switch {
	case !params.From.Before(params.To):
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("to must be after from")))
		return
	case params.To.Sub(params.From) > maxExportPeriod:
		_ = render.Render(w, r, ErrInvalidRequest(errors.New("the period from from to to must not be longer than 366 days")))
		return
	}
	filter, ok := s.cdrFilter(w, r, p, cdrSelection{
		From: &params.From, To: &params.To, PeriodField: params.PeriodField, PartyRef: params.PartyRef, Emsp: params.Emsp,
		LocationId: params.LocationId, ChargeStationId: params.ChargeStationId, TransactionId: params.TransactionId,
		FinancialType: params.FinancialType, IncludeFree: params.IncludeFree, ContractIdPrefix: params.ContractIdPrefix,
	})
	if !ok {
		return
	}

	// the headers are sent with the first line of the export
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+exportFileName(params.From, params.To, params.Emsp, params.PartyRef)+`"`)
	out := &exportWriter{ResponseWriter: w}
	if _, err := s.exporter().Export(r.Context(), out, s.store, filter); err != nil {
		if out.written == 0 {
			w.Header().Del("Content-Type")
			w.Header().Del("Content-Disposition")
			renderCdrReadError(w, r, "exporting CDRs", err)
			return
		}
		slog.Error("exporting CDRs: the export is cut off", "path", r.URL.Path, "err", err)
		panic(http.ErrAbortHandler)
	}
}

// SummarizeCdrs answers the sums of a selection of the CDRs of the orgs that the caller
// may reach, for each issuer of tokens and currency, as JSON or as CSV.
func (s *Server) SummarizeCdrs(w http.ResponseWriter, r *http.Request, params SummarizeCdrsParams) {
	p, ok := s.caller(w, r)
	if !ok {
		return
	}
	asCsv := false
	if params.Format != nil {
		switch *params.Format {
		case CdrSummaryFormatJson:
		case CdrSummaryFormatCsv:
			asCsv = true
		default:
			_ = render.Render(w, r, ErrInvalidRequest(fmt.Errorf("format %q is not known: json or csv", *params.Format)))
			return
		}
	}
	filter, ok := s.cdrFilter(w, r, p, cdrSelection{
		From: params.From, To: params.To, PeriodField: params.PeriodField, PartyRef: params.PartyRef, Emsp: params.Emsp,
		LocationId: params.LocationId, ChargeStationId: params.ChargeStationId, TransactionId: params.TransactionId,
		FinancialType: params.FinancialType, IncludeFree: params.IncludeFree, ContractIdPrefix: params.ContractIdPrefix,
	})
	if !ok {
		return
	}

	rows, err := s.store.SummarizeCdrs(r.Context(), filter)
	if err != nil {
		renderCdrReadError(w, r, "summing CDRs", err)
		return
	}
	if asCsv {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		if err := s.exporter().WriteSummary(w, rows); err != nil {
			slog.Error("writing the sums of CDRs", "path", r.URL.Path, "err", err)
		}
		return
	}
	summary := CdrSummary{Rows: make([]CdrSummaryRow, len(rows))}
	for i, row := range rows {
		summary.Rows[i] = CdrSummaryRow{
			Emsp:           cdrs.IssuerOf(row.EmspCountryCode, row.EmspPartyId),
			Currency:       row.Currency,
			CdrCount:       row.CdrCount,
			TotalExclVat:   row.Total.ExclVat,
			TotalInclVat:   row.Total.InclVat,
			TotalEnergyKwh: float64(row.TotalEnergyWh) / 1000,
		}
		if row.EmspCountryCode != "" || row.EmspPartyId != "" {
			countryCode, partyId := row.EmspCountryCode, row.EmspPartyId
			summary.Rows[i].CountryCode, summary.Rows[i].PartyId = &countryCode, &partyId
		}
	}
	render.JSON(w, r, summary)
}
