// SPDX-License-Identifier: Apache-2.0

package cdrs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// CorrectionMode is the way in which a CDR is corrected.
type CorrectionMode string

const (
	// CorrectionRerate rates the session of the CDR again: with another tariff version,
	// with another start of its idle time, or with both.
	CorrectionRerate CorrectionMode = "rerate"
	// CorrectionManual sets the amounts of parts of the price by hand.
	CorrectionManual CorrectionMode = "manual"
	// CorrectionCreditOnly takes the CDR back and charges nothing in its place.
	CorrectionCreditOnly CorrectionMode = "credit_only"
)

// MaxCorrectionTextLength is the most characters that the reason and the remark of a
// correction may have.
const MaxCorrectionTextLength = 255

// TariffSourceCorrection is the tariff source of a CDR whose tariff was chosen by the
// correction that made it, and not by a rule at the start of the session.
const TariffSourceCorrection = "correction"

// ManualComponent is the amount of one part of a price that a manual correction sets.
type ManualComponent struct {
	// ExclVat is the amount without VAT: zero or more, with no more decimals than the
	// amounts of a rating have.
	ExclVat money.Amount
	// Vat is the VAT in percent that the amount with VAT is worked out with. Nil keeps
	// the VAT of the part in the CDR that is corrected: the ratio of its amount with VAT
	// to its amount without, and no VAT when that part cost nothing.
	Vat *money.Percent
}

// CorrectionRequest says how a CDR is corrected.
type CorrectionRequest struct {
	// CdrId is the CDR to correct: a debit CDR that was not corrected before.
	CdrId string
	Mode  CorrectionMode
	// Reason says why the CDR is corrected. It is required, and recorded in the new CDRs
	// and in the cdr.corrected event.
	Reason string
	// Remark is the remark of the new CDRs. Nil keeps the remark of the CDR that is
	// corrected.
	Remark *string

	// TariffId and TariffVersion name the tariff version that a rerate rates the session
	// with: a tariff of the org of the CDR, in any of its versions. Without a version it
	// is the current version of the tariff, and without a tariff the tariff of the CDR.
	TariffId      *string
	TariffVersion *int
	// IdleStartedAt, when it is set, replaces the start of the idle time of the session
	// for a rerate: a moment of the session, or nil for a session that was never idle.
	IdleStartedAt **time.Time

	// Flat, Energy, Time and Parking are the parts of the price that a manual correction
	// sets; the parts that are nil stay as they are.
	Flat, Energy, Time, Parking *ManualComponent

	// Actor is who asks for the correction. Empty is the actor of the context
	// (events.WithActor), else the manager.
	Actor string
	// DryRun works out the correction and stores nothing: the CDRs of the result are not
	// stored and have no id.
	DryRun bool
}

// CorrectionResult is a correction of a CDR.
type CorrectionResult struct {
	// Original is the CDR that was corrected, which stays as it is.
	Original *store.Cdr
	// Credit takes the original back: a copy of it with every amount negated.
	Credit *store.Cdr
	// Debit charges the session again; nil for a correction that only takes back.
	Debit *store.Cdr
	// Delta is the total of the new debit CDR (zero without one) less the total of the
	// original: negative when the session got cheaper.
	Delta money.Price
}

// ValidationError is a field of a correction that breaks a rule. Field is the name of the
// field in the JSON of the correction API, e.g. "components.parking.exclVat".
type ValidationError struct {
	Field  string
	Reason string
}

// ValidationErrors are the fields of a correction that break a rule. Correct returns them
// as its error.
type ValidationErrors []ValidationError

func (e ValidationErrors) Error() string {
	parts := make([]string, len(e))
	for i, v := range e {
		parts[i] = v.Field + ": " + v.Reason
	}
	return "invalid correction: " + strings.Join(parts, "; ")
}

func invalid(field, reason string, args ...any) error {
	return ValidationErrors{{Field: field, Reason: fmt.Sprintf(reason, args...)}}
}

// NotCorrectableError says that a CDR cannot be corrected: it is a credit CDR, or a debit
// CDR that was corrected before. It wraps store.ErrInvalidState.
type NotCorrectableError struct {
	CdrId string
	// Corrected is true for a debit CDR that a credit CDR has taken back, and false for a
	// credit CDR.
	Corrected bool
	// CurrentCdrId is the CDR of the transaction that can be corrected: its newest debit
	// CDR, when no credit CDR has taken that back. It is empty when the transaction has
	// none, because its last correction only took back.
	CurrentCdrId string
}

func (e *NotCorrectableError) Error() string {
	why := "it is a credit CDR"
	if e.Corrected {
		why = "it was corrected before"
	}
	current := "the transaction has no CDR that can be corrected"
	if e.CurrentCdrId != "" {
		current = "the CDR of the transaction that can be corrected is " + e.CurrentCdrId
	}
	return fmt.Sprintf("CDR %s cannot be corrected: %s; %s", e.CdrId, why, current)
}

func (e *NotCorrectableError) Unwrap() error {
	return store.ErrInvalidState
}

// Correct corrects a CDR without changing it. It makes a credit CDR, which takes the CDR
// back (a copy of it with every amount negated, and the same revision), and, unless the
// correction only takes back, a new debit CDR of the transaction with the next revision:
//
//   - CorrectionRerate rates the session again, from what the price of the CDR was worked
//     out from (store.Cdr.RatingInput), with the tariff version that the request names and
//     the start of the idle time that it gives. Without a tariff it is the tariff of the
//     CDR in the version that is current now, and for a CDR that was rated with the price
//     of the manager for sessions without a tariff that price as the CDR recorded it. A
//     CDR without a price needs a tariff.
//   - CorrectionManual keeps what happened in the session and sets the amount without VAT
//     of the parts of the price that the request names. Their amount with VAT follows from
//     the VAT that the request gives, else from the VAT that the part had in the CDR. The
//     total is the sum of the four parts: a minimum or a maximum price of the tariff is not
//     applied.
//   - CorrectionCreditOnly makes no new debit CDR.
//
// The two CDRs are stored together with their cdr.created events and a cdr.corrected
// event, in one database transaction, in the org of the corrected CDR; the cost of the
// transaction becomes the total of the new debit CDR, or zero. Nothing else follows from a
// correction here: no money is moved.
//
// To undo a correction, correct its new debit CDR: the CDRs of a transaction form a chain
// that the revisions and the references of the credit CDRs tell.
//
// A CDR that does not exist is store.ErrNotFound. A CDR that cannot be corrected is a
// NotCorrectableError (store.ErrInvalidState), also when another correction of the same
// CDR was stored first. A request that breaks a rule is a ValidationErrors. With DryRun
// the result is worked out and nothing is stored or emitted.
//
// All of it runs in one database transaction of Tx: the CDR and the CDRs of its
// transaction are read on the primary, which has a correction that was made a moment ago
// also while a read replica is behind.
func (g *Generator) Correct(ctx context.Context, req CorrectionRequest) (result *CorrectionResult, err error) {
	what := "correct CDR " + req.CdrId
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, fmt.Errorf("%s: panic: %v", what, r)
		}
	}()

	err = g.inTx(ctx, func(ctx context.Context) (err error) {
		result, err = g.correct(ctx, req)
		return err
	})
	if err != nil {
		return nil, wrap(what, err)
	}
	return result, nil
}

func (g *Generator) correct(ctx context.Context, req CorrectionRequest) (*CorrectionResult, error) {
	original, err := g.Cdrs.LookupCdr(ctx, req.CdrId)
	if err != nil {
		return nil, err
	}
	if original == nil {
		return nil, store.ErrNotFound
	}
	if err := checkCorrection(req); err != nil {
		return nil, err
	}
	if err := g.correctable(ctx, original); err != nil {
		return nil, err
	}

	correction := &store.CdrCorrection{
		Mode:          string(req.Mode),
		Reason:        strings.TrimSpace(req.Reason),
		Actor:         correctionActor(ctx, req.Actor),
		OriginalCdrId: original.Id,
		At:            g.now().UTC(),
	}
	var debit *store.Cdr
	switch req.Mode {
	case CorrectionRerate:
		debit, err = g.rerated(ctx, original, req)
	case CorrectionManual:
		debit, err = g.manual(original, req)
	}
	if err != nil {
		return nil, err
	}
	credit, err := creditOf(original)
	if err != nil {
		return nil, err
	}
	for _, cdr := range []*store.Cdr{credit, debit} {
		if cdr == nil {
			continue
		}
		cdr.Correction = correction
		if req.Remark != nil {
			cdr.Remark = nil
			if remark := strings.TrimSpace(*req.Remark); remark != "" {
				cdr.Remark = &remark
			}
		}
	}

	result := &CorrectionResult{Original: original, Credit: credit, Debit: debit}
	newTotal := money.Price{}
	if debit != nil {
		newTotal = debit.TotalCost
	}
	result.Delta = money.Price{
		ExclVat: newTotal.ExclVat - original.TotalCost.ExclVat,
		InclVat: newTotal.InclVat - original.TotalCost.InclVat,
	}
	// what the store would refuse is not a correction, with or without a dry run
	if err := store.CheckCdrCorrection(credit, debit); err != nil {
		return nil, err
	}
	if req.DryRun {
		return result, nil
	}
	if err := g.storeCorrection(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

// checkCorrection checks what a request says without regard to the CDR: its mode, its
// reason and its remark, and that it sets nothing that its mode does not use.
func checkCorrection(req CorrectionRequest) error {
	var problems ValidationErrors
	add := func(field, reason string, args ...any) {
		problems = append(problems, ValidationError{Field: field, Reason: fmt.Sprintf(reason, args...)})
	}

	switch req.Mode {
	case CorrectionRerate, CorrectionManual, CorrectionCreditOnly:
	default:
		add("mode", "must be %s, %s or %s", CorrectionRerate, CorrectionManual, CorrectionCreditOnly)
	}
	switch reason := strings.TrimSpace(req.Reason); {
	case reason == "":
		add("reason", "is required")
	case utf8.RuneCountInString(reason) > MaxCorrectionTextLength:
		add("reason", "must have at most %d characters", MaxCorrectionTextLength)
	}
	if req.Remark != nil && utf8.RuneCountInString(strings.TrimSpace(*req.Remark)) > MaxCorrectionTextLength {
		add("remark", "must have at most %d characters", MaxCorrectionTextLength)
	}

	if req.Mode != CorrectionRerate {
		const onlyRerate = "is only for the mode " + string(CorrectionRerate)
		if req.TariffId != nil {
			add("tariffId", onlyRerate)
		}
		if req.TariffVersion != nil {
			add("tariffVersion", onlyRerate)
		}
		if req.IdleStartedAt != nil {
			add("idleStartedAt", onlyRerate)
		}
	}
	components := req.Flat != nil || req.Energy != nil || req.Time != nil || req.Parking != nil
	switch {
	case req.Mode == CorrectionManual && !components:
		add("components", "must set at least one of flat, energy, time and parking")
	case req.Mode != CorrectionManual && components:
		add("components", "is only for the mode "+string(CorrectionManual))
	}
	if len(problems) > 0 {
		return problems
	}
	return nil
}

// correctionActor returns who a correction is recorded for: the actor of the request,
// else the actor of the context, else the manager.
func correctionActor(ctx context.Context, actor string) string {
	if actor != "" {
		return actor
	}
	if actor = events.ActorFrom(ctx); actor != "" {
		return actor
	}
	return events.DefaultActor
}

func (g *Generator) now() time.Time {
	if g.Clock != nil {
		return g.Clock.Now()
	}
	return time.Now()
}

// correctable returns a NotCorrectableError unless the CDR is a debit CDR that no credit
// CDR has taken back.
func (g *Generator) correctable(ctx context.Context, cdr *store.Cdr) error {
	chain, err := g.Cdrs.ListCdrsForTransaction(ctx, cdr.StationKey, cdr.TransactionId)
	if err != nil {
		return err
	}
	// the debit CDRs of the transaction that were taken back, and the newest that was not
	takenBack := map[string]bool{}
	for _, other := range chain {
		if other.CreditReferenceId != nil {
			takenBack[*other.CreditReferenceId] = true
		}
	}
	current := ""
	for _, other := range chain {
		if other.FinancialType == store.CdrFinancialTypeDebit && !takenBack[other.Id] {
			current = other.Id
		}
	}
	if cdr.FinancialType == store.CdrFinancialTypeDebit && !takenBack[cdr.Id] {
		return nil
	}
	return &NotCorrectableError{CdrId: cdr.Id, Corrected: takenBack[cdr.Id], CurrentCdrId: current}
}

// creditOf returns the credit CDR that takes the CDR back: the CDR as it is, as a credit
// CDR that refers to it, with its amounts negated. They are the stored amounts with the
// other sign, not the amounts of another rating, so that the two CDRs add up to nothing
// to the last decimal. What happened in the session (the energy, the times, the charging
// periods) stays as it is.
func creditOf(original *store.Cdr) (*store.Cdr, error) {
	credit := *original
	credit.Id, credit.OcpiId, credit.CreatedAt = "", "", time.Time{}
	credit.FinancialType = store.CdrFinancialTypeCredit
	credit.CreditReferenceId = &original.Id
	for _, cost := range []*money.Price{
		&credit.TotalCost, &credit.TotalFixedCost, &credit.TotalEnergyCost, &credit.TotalTimeCost, &credit.TotalParkingCost,
	} {
		*cost = negated(*cost)
	}

	var breakdown rating.PriceBreakdown
	if err := json.Unmarshal(original.PriceBreakdown, &breakdown); err != nil {
		return nil, fmt.Errorf("price breakdown of CDR %s: %w", original.Id, err)
	}
	breakdown.Flat = negated(breakdown.Flat)
	breakdown.Energy.Cost = negated(breakdown.Energy.Cost)
	breakdown.Time.Cost = negated(breakdown.Time.Cost)
	breakdown.Parking.Cost = negated(breakdown.Parking.Cost)
	breakdown.Total = negated(breakdown.Total)
	if breakdown.Adjustment != nil {
		adjustment := negated(*breakdown.Adjustment)
		breakdown.Adjustment = &adjustment
	}
	var err error
	if credit.PriceBreakdown, err = json.Marshal(breakdown); err != nil {
		return nil, fmt.Errorf("price breakdown: %w", err)
	}
	return &credit, nil
}

func negated(price money.Price) money.Price {
	return money.Price{ExclVat: -price.ExclVat, InclVat: -price.InclVat}
}

// nextDebit returns the start of the new debit CDR of a correction of the CDR: the CDR as
// it is, with the next revision. The place, the token and the meter of the session are
// those that the CDR recorded.
func nextDebit(original *store.Cdr) *store.Cdr {
	debit := *original
	debit.Id, debit.OcpiId, debit.CreatedAt = "", "", time.Time{}
	debit.Revision = original.Revision + 1
	debit.FinancialType = store.CdrFinancialTypeDebit
	debit.CreditReferenceId = nil
	// its costs are a price, whatever those of the CDR that is corrected were
	debit.Unpriced = false
	debit.Remark = remarkOfPriced(original.Remark)
	return &debit
}

// remarkOfPriced returns the remark of a CDR without the note that the session was not
// rated, for the debit CDR that gives the session a price.
func remarkOfPriced(remark *string) *string {
	if remark == nil {
		return nil
	}
	var kept []string
	for _, part := range strings.Split(*remark, "; ") {
		if !strings.HasPrefix(part, RemarkNotRated) {
			kept = append(kept, part)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	joined := strings.Join(kept, "; ")
	return &joined
}

// rerated returns the new debit CDR of a rerate: the session of the CDR, rated again.
func (g *Generator) rerated(ctx context.Context, original *store.Cdr, req CorrectionRequest) (*store.Cdr, error) {
	var session rating.Session
	if err := json.Unmarshal(original.RatingInput, &session); err != nil {
		return nil, fmt.Errorf("rating input of CDR %s: %w", original.Id, err)
	}
	switch {
	case session.Stop == nil:
		return nil, invalid("mode", "the CDR does not record the session that its price was worked out from: it cannot be rated again")
	case session.Stop.Before(session.Start):
		return nil, invalid("mode", "the session of the CDR ends before its start and cannot be rated: its price can be set with the mode %s", CorrectionManual)
	}
	if req.IdleStartedAt != nil {
		idleStartedAt := *req.IdleStartedAt
		if idleStartedAt != nil && (idleStartedAt.Before(session.Start) || idleStartedAt.After(*session.Stop)) {
			return nil, invalid("idleStartedAt", "must be a moment of the session, from %s to %s",
				session.Start.UTC().Format(time.RFC3339), session.Stop.UTC().Format(time.RFC3339))
		}
		session.IdleStartedAt = idleStartedAt
	}

	tariffId, version, err := g.correctionTariff(ctx, original, req)
	if err != nil {
		return nil, err
	}
	if version.Currency != original.Currency && !original.Unpriced {
		return nil, invalid("tariffId", "the tariff is in %s, the CDR in %s", version.Currency, original.Currency)
	}
	result, err := g.Sessions.Rater.Rate(tariffId, version, session)
	if err != nil {
		return nil, err
	}
	if err := checkNewTotal("tariffId", result.Breakdown.Total); err != nil {
		return nil, err
	}

	debit := nextDebit(original)
	debit.Currency = version.Currency
	debit.Tariff = version
	// the price of the manager for sessions without a tariff has no tariff id, and neither
	// has the CDR that was rated with it
	if tariffId != "" {
		versionNumber := version.Version
		debit.TariffId, debit.TariffVersion = &tariffId, &versionNumber
		if original.TariffId == nil || !strings.EqualFold(*original.TariffId, tariffId) {
			debit.TariffSource = ptrTo(TariffSourceCorrection)
		}
	}
	debit.TotalEnergyWh = result.TotalEnergyWh
	debit.TotalTimeS = result.TotalTimeS
	debit.TotalChargingS = result.ChargingTimeS
	debit.TotalParkingS = result.ParkingTimeS
	debit.TotalCost = result.Breakdown.Total
	debit.TotalFixedCost = result.Breakdown.Flat
	debit.TotalEnergyCost = result.Breakdown.Energy.Cost
	debit.TotalTimeCost = result.Breakdown.Time.Cost
	debit.TotalParkingCost = result.Breakdown.Parking.Cost

	periods := result.ChargingPeriods
	if periods == nil {
		periods = []rating.ChargingPeriod{}
	}
	if debit.ChargingPeriods, err = json.Marshal(periods); err != nil {
		return nil, fmt.Errorf("charging periods: %w", err)
	}
	if debit.PriceBreakdown, err = json.Marshal(result.Breakdown); err != nil {
		return nil, fmt.Errorf("price breakdown: %w", err)
	}
	if debit.RatingInput, err = json.Marshal(session); err != nil {
		return nil, fmt.Errorf("rating input: %w", err)
	}
	return debit, nil
}

// correctionTariff returns the tariff version that a rerate rates with, and the id of its
// tariff, which is empty for the price of the manager for sessions without a tariff.
func (g *Generator) correctionTariff(ctx context.Context, original *store.Cdr, req CorrectionRequest) (string, *store.TariffVersion, error) {
	tariffId := original.TariffId
	if req.TariffId != nil {
		tariffId = req.TariffId
	}
	if tariffId == nil {
		switch {
		case req.TariffVersion != nil:
			return "", nil, invalid("tariffVersion", "needs a tariffId: the CDR has no tariff")
		case original.Tariff == nil:
			return "", nil, invalid("tariffId", "is required: the CDR has no tariff")
		}
		// the price for sessions without a tariff has no versions: as the CDR recorded it
		return "", original.Tariff, nil
	}

	tariffStore := g.Sessions.Tariffs
	if tariffStore == nil {
		return "", nil, errors.New("no tariff store")
	}
	tariff, err := tariffStore.LookupTariff(ctx, *tariffId)
	if err != nil {
		return "", nil, fmt.Errorf("tariff %s: %w", *tariffId, err)
	}
	// a tariff of another org is answered like one that does not exist
	if tariff == nil || !sameOrg(tariff.OrgId, original.OrgId) {
		if req.TariffId == nil {
			return "", nil, invalid("tariffId", "is required: the tariff of the CDR does not exist any more")
		}
		return "", nil, invalid("tariffId", "is not a tariff of the org of the CDR")
	}
	number := tariff.CurrentVersion
	if req.TariffVersion != nil {
		number = *req.TariffVersion
	}
	version, err := tariffStore.LookupTariffVersion(ctx, tariff.Id, number)
	if err != nil {
		return "", nil, fmt.Errorf("tariff version %s/%d: %w", tariff.Id, number, err)
	}
	if version == nil {
		return "", nil, invalid("tariffVersion", "the tariff has no version %d", number)
	}
	return tariff.Id, version, nil
}

// sameOrg reports whether two org ids name one org, however they are spelled.
func sameOrg(a, b string) bool {
	return strings.EqualFold(a, b)
}

// manual returns the new debit CDR of a manual correction: the CDR with the amounts of
// the parts of the price that the request sets. What happened in the session, and what
// the CDR says about how it was charged (the energy, the minutes, the steps, the charging
// periods), stays as it is.
func (g *Generator) manual(original *store.Cdr, req CorrectionRequest) (*store.Cdr, error) {
	var breakdown rating.PriceBreakdown
	if err := json.Unmarshal(original.PriceBreakdown, &breakdown); err != nil {
		return nil, fmt.Errorf("price breakdown of CDR %s: %w", original.Id, err)
	}
	debit := nextDebit(original)
	rounding := g.Sessions.Rater.EffectiveRounding()
	// an amount of the store has 4 decimals: step is the smallest amount of the rounding
	step := money.Amount(1)
	for range 4 - min(max(rounding.Scale, 0), 4) {
		step *= 10
	}

	var problems ValidationErrors
	for _, part := range []struct {
		name      string
		component *ManualComponent
		cost      *money.Price
	}{
		{"flat", req.Flat, &debit.TotalFixedCost},
		{"energy", req.Energy, &debit.TotalEnergyCost},
		{"time", req.Time, &debit.TotalTimeCost},
		{"parking", req.Parking, &debit.TotalParkingCost},
	} {
		if part.component == nil {
			continue
		}
		field := "components." + part.name
		excl, vat := part.component.ExclVat, part.component.Vat
		switch {
		case excl < 0 || excl >= store.MaxTransactionCost:
			problems = append(problems, ValidationError{Field: field + ".exclVat",
				Reason: fmt.Sprintf("must be an amount from 0 to below %s", store.MaxTransactionCost)})
			continue
		case excl%step != 0:
			problems = append(problems, ValidationError{Field: field + ".exclVat",
				Reason: fmt.Sprintf("must have at most %d decimals, as the amounts of a rating", rounding.Scale)})
			continue
		case vat != nil && (*vat < 0 || *vat > 100_00):
			problems = append(problems, ValidationError{Field: field + ".vat", Reason: "must be a percentage from 0 to 100"})
			continue
		}

		// with VAT: by the VAT that is given, else in the proportion of the part that is
		// replaced, and without VAT when that part cost nothing
		factor := big.NewRat(1, 1)
		switch {
		case vat != nil:
			factor.Add(factor, new(big.Rat).Quo(vat.Rat(), big.NewRat(100, 1)))
		case part.cost.ExclVat != 0:
			factor.Quo(part.cost.InclVat.Rat(), part.cost.ExclVat.Rat())
		}
		*part.cost = money.Price{
			ExclVat: excl,
			InclVat: money.RoundRat(factor.Mul(factor, excl.Rat()), rounding.Scale, rounding.Mode),
		}
	}
	if len(problems) > 0 {
		return nil, problems
	}

	// the total is the sum of the parts: no minimum and no maximum price
	debit.TotalCost = money.Price{
		ExclVat: debit.TotalFixedCost.ExclVat + debit.TotalEnergyCost.ExclVat + debit.TotalTimeCost.ExclVat + debit.TotalParkingCost.ExclVat,
		InclVat: debit.TotalFixedCost.InclVat + debit.TotalEnergyCost.InclVat + debit.TotalTimeCost.InclVat + debit.TotalParkingCost.InclVat,
	}
	if err := checkNewTotal("components", debit.TotalCost); err != nil {
		return nil, err
	}
	breakdown.Flat = debit.TotalFixedCost
	breakdown.Energy.Cost = debit.TotalEnergyCost
	breakdown.Time.Cost = debit.TotalTimeCost
	breakdown.Parking.Cost = debit.TotalParkingCost
	breakdown.Adjustment, breakdown.MinPriceApplied, breakdown.MaxPriceApplied = nil, false, false
	breakdown.Total = debit.TotalCost
	var err error
	if debit.PriceBreakdown, err = json.Marshal(breakdown); err != nil {
		return nil, fmt.Errorf("price breakdown: %w", err)
	}
	return debit, nil
}

// checkNewTotal refuses a total that the cost of a transaction cannot hold.
func checkNewTotal(field string, total money.Price) error {
	for _, amount := range []money.Amount{total.ExclVat, total.InclVat} {
		if amount < 0 || amount >= store.MaxTransactionCost {
			return invalid(field, "the new total %s is not an amount from 0 to below %s", amount, store.MaxTransactionCost)
		}
	}
	return nil
}

func ptrTo[T any](v T) *T {
	return &v
}

// storeCorrection stores the CDRs of a correction with their events and the new cost of
// the transaction, in the database transaction of ctx. A correction that lost against
// another one of the same CDR is a NotCorrectableError: the store then leaves the
// database transaction usable, with nothing of the correction in it, and its caller rolls
// it back with the events.
func (g *Generator) storeCorrection(ctx context.Context, result *CorrectionResult) error {
	original, credit, debit := result.Original, result.Credit, result.Debit
	// the ids are made here, so that the events can name the CDRs before they are stored
	for _, cdr := range []*store.Cdr{credit, debit} {
		if cdr == nil {
			continue
		}
		id, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("new CDR id: %w", err)
		}
		cdr.Id, cdr.OcpiId = id.String(), strings.ReplaceAll(id.String(), "-", "")
	}
	adhoc, err := g.adhoc(ctx, original)
	if err != nil {
		return err
	}

	// no CDR is written for a tenant that is being purged: a correction neither
	if err := g.refused(ctx, credit.OrgId); err != nil {
		return err
	}
	// the events first, as for the first CDR of a transaction (store)
	if g.Events != nil {
		emitted := []events.Event{createdEvent(credit)}
		if debit != nil {
			emitted = append(emitted, createdEvent(debit))
		}
		emitted = append(emitted, correctedEvent(result, adhoc))
		if err := g.Events.Emit(ctx, emitted...); err != nil {
			return err
		}
	}
	err = g.Cdrs.CreateCdrCorrection(ctx, credit, debit)
	if errors.Is(err, store.ErrAlreadyExists) {
		// another correction of the CDR was stored first: the CDRs of the transaction say so
		if lookupErr := g.correctable(ctx, original); lookupErr != nil {
			return lookupErr
		}
		// not the CDR that was taken: an id
		return err
	}
	if err != nil {
		return err
	}
	return g.storeCorrectedCost(ctx, original, debit)
}

// storeCorrectedCost makes the total of the new debit CDR of a correction the cost of
// the transaction, and zero when the correction only took back. A transaction that the
// store does not have any more keeps its CDRs, and has no cost to change.
func (g *Generator) storeCorrectedCost(ctx context.Context, original, debit *store.Cdr) error {
	cost := &rating.Result{Currency: original.Currency, Final: true}
	if debit != nil {
		cost.Currency, cost.Breakdown.Total = debit.Currency, debit.TotalCost
	}
	err := g.Sessions.StoreCost(ctx, original.StationKey, original.TransactionId, cost)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// adhoc reports whether the session of a CDR is one of ad hoc payment, by the token that
// the CDR recorded and the config of the tenant of its org as it is now.
func (g *Generator) adhoc(ctx context.Context, cdr *store.Cdr) (bool, error) {
	cfg := &tenancy.TenantConfig{}
	if g.Tenants != nil {
		var err error
		if cfg, err = g.Tenants.ConfigForOrg(ctx, cdr.OrgId); err != nil {
			return false, fmt.Errorf("tenant config of org %s: %w", cdr.OrgId, err)
		}
	}
	token := &store.Token{Type: cdr.Token.Type, CountryCode: cdr.Token.CountryCode, PartyId: cdr.Token.PartyId}
	return tariffs.AdhocSession(token, cfg), nil
}

// correctedEvent is the cdr.corrected event of a correction, in the org of its CDRs. Its
// resource is the CDR that was corrected.
func correctedEvent(result *CorrectionResult, adhoc bool) events.Event {
	original, credit, debit := result.Original, result.Credit, result.Debit
	data := events.CdrCorrectedData{
		OriginalCdrId: original.Id,
		CreditCdrId:   credit.Id,
		StationKey:    original.StationKey,
		StationId:     events.StationId(original.StationKey),
		TransactionId: original.TransactionId,
		Currency:      original.Currency,
		OriginalTotal: original.TotalCost,
		Delta:         result.Delta,
		Mode:          credit.Correction.Mode,
		Reason:        credit.Correction.Reason,
		Actor:         credit.Correction.Actor,
		Token: events.CdrToken{
			Uid:         original.Token.Uid,
			Type:        original.Token.Type,
			ContractId:  original.Token.ContractId,
			CountryCode: original.Token.CountryCode,
			PartyId:     original.Token.PartyId,
		},
		Adhoc: adhoc,
	}
	if debit != nil {
		data.DebitCdrId = &debit.Id
		data.Currency = debit.Currency
		data.NewTotal = debit.TotalCost
	}
	return events.Event{
		Type:         events.TypeCdrCorrected,
		OrgId:        original.OrgId,
		ResourceType: events.ResourceCdr,
		ResourceId:   original.Id,
		Data:         data,
	}
}
