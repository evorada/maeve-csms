// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// CreateCdr inserts the CDR with one statement, which joins the transaction of the
// caller. What it is given is checked before anything is sent, and a CDR that would
// repeat a unique key inserts nothing, so that a call that is refused for one of those
// reasons leaves a transaction of the caller usable.
func (s *Store) CreateCdr(ctx context.Context, cdr *store.Cdr) error {
	if err := store.CheckCdr(cdr); err != nil {
		return fmt.Errorf("create CDR: %w", err)
	}
	what := fmt.Sprintf("create the CDR of transaction %s/%s", cdr.StationKey, cdr.TransactionId)
	stored, err := insertCdr(ctx, s.writeQueries(ctx), what, cdr)
	if err != nil {
		return err
	}
	*cdr = *stored
	return nil
}

// CreateCdrCorrection inserts the credit CDR and the new debit CDR of a correction in a
// transaction of their own, which is a savepoint inside a transaction of the caller: when
// one of them is refused, by a unique key or by the database, neither is stored and the
// transaction of the caller stays usable.
func (s *Store) CreateCdrCorrection(ctx context.Context, credit, debit *store.Cdr) error {
	if err := store.CheckCdrCorrection(credit, debit); err != nil {
		return fmt.Errorf("create CDR correction: %w", err)
	}
	what := fmt.Sprintf("create the correction of the CDR of transaction %s/%s", credit.StationKey, credit.TransactionId)

	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", what, err)
	}
	defer rollback(ctx, tx)
	q := New(tx)

	storedCredit, err := insertCdr(ctx, q, what, credit)
	if err != nil {
		return err
	}
	var storedDebit *store.Cdr
	if debit != nil {
		if storedDebit, err = insertCdr(ctx, q, what, debit); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%s: commit: %w", what, err)
	}

	*credit = *storedCredit
	if debit != nil {
		*debit = *storedDebit
	}
	return nil
}

// insertCdr inserts the CDR, which has been checked, and returns it as it is stored. It
// returns an error wrapping store.ErrAlreadyExists when a unique key of the CDR is taken
// (the statement then inserts nothing and does not fail), and store.ErrNotFound for a
// credit CDR of a CDR that does not exist (which is a statement that fails).
func insertCdr(ctx context.Context, q *Queries, what string, cdr *store.Cdr) (*store.Cdr, error) {
	params, err := cdrParams(cdr)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	row, err := q.CreateCdr(ctx, params)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// the insert does nothing when a unique key is taken (ON CONFLICT DO NOTHING)
		return nil, fmt.Errorf("%s: revision %d, %s: %w", what, cdr.Revision, cdr.FinancialType, store.ErrAlreadyExists)
	case err != nil:
		// a credit CDR for a CDR that does not exist
		return nil, assetWriteError(what, err)
	}
	return cdrFromRow(row)
}

func (s *Store) LookupCdr(ctx context.Context, cdrId string) (*store.Cdr, error) {
	id, ok := assetId(cdrId)
	if !ok {
		return nil, nil
	}
	row, err := s.readQueries(ctx).GetCdr(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup CDR %s: %w", cdrId, err)
	}
	return cdrFromRow(row)
}

func (s *Store) LookupCdrByOcpiId(ctx context.Context, ocpiId string) (*store.Cdr, error) {
	row, err := s.readQueries(ctx).GetCdrByOcpiId(ctx, ocpiId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup CDR with OCPI id %s: %w", ocpiId, err)
	}
	return cdrFromRow(row)
}

func (s *Store) ListCdrs(ctx context.Context, filter store.CdrFilter) ([]*store.Cdr, string, error) {
	afterStart, afterId, first, err := store.DecodeCdrCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list CDRs: %w", err)
	}
	params, nothing, err := cdrFilterParams(filter)
	if err != nil {
		return nil, "", fmt.Errorf("list CDRs: %w", err)
	}
	if nothing {
		return []*store.Cdr{}, "", nil
	}
	// the first page starts before every CDR
	params.AfterStart = pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}
	params.AfterID = pgtype.UUID{Valid: true}
	if !first {
		params.AfterStart = pgtype.Timestamptz{Time: afterStart, Valid: true}
		if params.AfterID, err = pgUUID(afterId); err != nil {
			return nil, "", fmt.Errorf("list CDRs: %w", err)
		}
	}
	limit := filter.Page.EffectiveLimit()
	// one more row than the page tells whether there is a next page
	if params.RowLimit, err = safeIntToInt32(limit + 1); err != nil {
		return nil, "", fmt.Errorf("list CDRs: %w", err)
	}

	rows, err := s.readQueries(ctx).ListCdrs(ctx, params)
	if err != nil {
		return nil, "", fmt.Errorf("list CDRs: %w", err)
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	cdrs := make([]*store.Cdr, len(rows))
	for i, row := range rows {
		if cdrs[i], err = cdrFromRow(row); err != nil {
			return nil, "", err
		}
	}
	nextCursor := ""
	if more {
		nextCursor = store.EncodeCdrCursor(cdrs[limit-1].StartDateTime, cdrs[limit-1].Id)
	}
	return cdrs, nextCursor, nil
}

// cdrFilterParams returns the filters of a CDR filter as the parameters of ListCdrs,
// without those of its page. nothing is true for a filter that selects no CDR whatever
// is stored: one without an org, and one with a location id that is not an id.
func cdrFilterParams(filter store.CdrFilter) (params ListCdrsParams, nothing bool, err error) {
	if err := store.CheckCdrFilter(filter); err != nil {
		return ListCdrsParams{}, false, err
	}
	if params.OrgIds, err = orgIdArray(filter.OrgIds); err != nil {
		return ListCdrsParams{}, false, err
	}
	if len(params.OrgIds) == 0 {
		return ListCdrsParams{}, true, nil
	}
	if filter.LocationId != nil {
		locationId, ok := assetId(*filter.LocationId)
		if !ok {
			// an id that is not a UUID names no location
			return ListCdrsParams{}, true, nil
		}
		params.LocationID = locationId
	}
	params.PartyRef = toPgText(filter.PartyRef)
	params.EmspCountryCode = upperPgText(filter.EmspCountryCode)
	params.EmspPartyID = upperPgText(filter.EmspPartyId)
	params.NoEmsp = filter.NoEmsp
	params.StationKey = toPgText(filter.StationKey)
	params.TransactionID = toPgText(filter.TransactionId)
	params.FromTime = toNullTimestamptz(filter.From)
	params.ToTime = toNullTimestamptz(filter.To)
	params.ByCreated = filter.PeriodField == store.CdrPeriodCreated
	params.IncludeFree = filter.IncludeFree
	if filter.FinancialType != nil {
		params.FinancialType = pgtype.Text{String: string(*filter.FinancialType), Valid: true}
	}
	if filter.ContractIdPrefix != nil {
		params.ContractIDPrefix = pgtype.Text{String: likeEscaper.Replace(*filter.ContractIdPrefix), Valid: true}
	}
	return params, false, nil
}

// SummarizeCdrs sums the CDRs that the filter selects in the database, one row for each
// issuer of tokens and currency.
func (s *Store) SummarizeCdrs(ctx context.Context, filter store.CdrFilter) ([]store.CdrSummaryRow, error) {
	params, nothing, err := cdrFilterParams(filter)
	if err != nil {
		return nil, fmt.Errorf("summarize CDRs: %w", err)
	}
	if nothing {
		return []store.CdrSummaryRow{}, nil
	}
	rows, err := s.readQueries(ctx).SummarizeCdrs(ctx, SummarizeCdrsParams{
		OrgIds:           params.OrgIds,
		PartyRef:         params.PartyRef,
		EmspCountryCode:  params.EmspCountryCode,
		EmspPartyID:      params.EmspPartyID,
		NoEmsp:           params.NoEmsp,
		LocationID:       params.LocationID,
		StationKey:       params.StationKey,
		TransactionID:    params.TransactionID,
		FromTime:         params.FromTime,
		ByCreated:        params.ByCreated,
		ToTime:           params.ToTime,
		FinancialType:    params.FinancialType,
		IncludeFree:      params.IncludeFree,
		ContractIDPrefix: params.ContractIDPrefix,
	})
	if err != nil {
		return nil, fmt.Errorf("summarize CDRs: %w", err)
	}
	summary := make([]store.CdrSummaryRow, len(rows))
	for i, row := range rows {
		exclVat, _, err := amountFromNumeric(row.TotalExclVat)
		if err != nil {
			return nil, fmt.Errorf("summarize CDRs: total without VAT: %w", err)
		}
		inclVat, _, err := amountFromNumeric(row.TotalInclVat)
		if err != nil {
			return nil, fmt.Errorf("summarize CDRs: total with VAT: %w", err)
		}
		summary[i] = store.CdrSummaryRow{
			// a CDR without an issuer has neither
			EmspCountryCode: row.EmspCountryCode.String,
			EmspPartyId:     row.EmspPartyID.String,
			Currency:        row.Currency,
			CdrCount:        row.CdrCount,
			Total:           money.Price{ExclVat: exclVat, InclVat: inclVat},
			TotalEnergyWh:   row.TotalEnergyWh,
		}
	}
	return summary, nil
}

func (s *Store) ListCdrsForTransaction(ctx context.Context, stationKey, transactionId string) ([]*store.Cdr, error) {
	rows, err := s.readQueries(ctx).ListCdrsForTransaction(ctx, ListCdrsForTransactionParams{
		StationKey:    stationKey,
		TransactionID: transactionId,
	})
	if err != nil {
		return nil, fmt.Errorf("list the CDRs of transaction %s/%s: %w", stationKey, transactionId, err)
	}
	cdrs := make([]*store.Cdr, len(rows))
	for i, row := range rows {
		if cdrs[i], err = cdrFromRow(row); err != nil {
			return nil, err
		}
	}
	return cdrs, nil
}

// ListEndedTransactionsWithoutCdr reads the ended transactions without a CDR that get
// one (not those marked no_cdr), without their meter values.
func (s *Store) ListEndedTransactionsWithoutCdr(ctx context.Context, endedBefore time.Time, offset, limit int) ([]*store.Transaction, error) {
	rowOffset, err := safeIntToInt32(max(offset, 0))
	if err != nil {
		return nil, fmt.Errorf("list the ended transactions without a CDR: offset: %w", err)
	}
	rowLimit, err := safeIntToInt32(max(limit, 0))
	if err != nil {
		return nil, fmt.Errorf("list the ended transactions without a CDR: limit: %w", err)
	}
	rows, err := s.readQueries(ctx).ListEndedTransactionsWithoutCdr(ctx, ListEndedTransactionsWithoutCdrParams{
		// the stop of a transaction is stored without a time zone, in UTC
		EndedBefore: timestampFromTime(endedBefore.UTC()),
		RowOffset:   rowOffset,
		RowLimit:    rowLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("list the ended transactions without a CDR: %w", err)
	}
	transactions := make([]*store.Transaction, len(rows))
	for i := range rows {
		transactions[i] = transactionSummary(&rows[i])
	}
	return transactions, nil
}

// upperPgText converts a *string to pgtype.Text in capital letters.
func upperPgText(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: strings.ToUpper(*s), Valid: true}
}

// cdrParams returns the row to insert for the CDR.
func cdrParams(cdr *store.Cdr) (CreateCdrParams, error) {
	id, err := newAssetId(cdr.Id)
	if err != nil {
		return CreateCdrParams{}, fmt.Errorf("invalid id %q: %w", cdr.Id, err)
	}
	ocpiId := cdr.OcpiId
	if ocpiId == "" {
		ocpiId = strings.ReplaceAll(uuidString(id), "-", "")
	}
	params := CreateCdrParams{
		ID:                      id,
		PartyRef:                toPgText(cdr.PartyRef),
		CountryCode:             toPgText(cdr.CountryCode),
		PartyID:                 toPgText(cdr.PartyId),
		OcpiID:                  ocpiId,
		StationKey:              cdr.StationKey,
		TransactionID:           cdr.TransactionId,
		FinancialType:           string(cdr.FinancialType),
		StartDateTime:           pgtype.Timestamptz{Time: cdr.StartDateTime, Valid: true},
		EndDateTime:             pgtype.Timestamptz{Time: cdr.EndDateTime, Valid: true},
		AuthMethod:              cdr.AuthMethod,
		AuthorizationReference:  toPgText(cdr.AuthorizationReference),
		TokenUid:                cdr.Token.Uid,
		ContractID:              toNullableText(cdr.Token.ContractId),
		MeterID:                 toPgText(cdr.MeterId),
		MeterStartWh:            toNullInt64(cdr.MeterStartWh),
		MeterStopWh:             toNullInt64(cdr.MeterStopWh),
		Currency:                cdr.Currency,
		TariffVersion:           toNullInt32(cdr.TariffVersion),
		TariffSource:            toPgText(cdr.TariffSource),
		ChargingPeriods:         cdr.ChargingPeriods,
		PriceBreakdown:          cdr.PriceBreakdown,
		RatingInput:             cdr.RatingInput,
		TotalEnergyWh:           cdr.TotalEnergyWh,
		TotalTimeS:              cdr.TotalTimeS,
		TotalChargingS:          cdr.TotalChargingS,
		TotalParkingS:           cdr.TotalParkingS,
		TotalCostExclVat:        numericFromAmount(cdr.TotalCost.ExclVat),
		TotalCostInclVat:        numericFromAmount(cdr.TotalCost.InclVat),
		TotalFixedCostExclVat:   numericFromAmount(cdr.TotalFixedCost.ExclVat),
		TotalFixedCostInclVat:   numericFromAmount(cdr.TotalFixedCost.InclVat),
		TotalEnergyCostExclVat:  numericFromAmount(cdr.TotalEnergyCost.ExclVat),
		TotalEnergyCostInclVat:  numericFromAmount(cdr.TotalEnergyCost.InclVat),
		TotalTimeCostExclVat:    numericFromAmount(cdr.TotalTimeCost.ExclVat),
		TotalTimeCostInclVat:    numericFromAmount(cdr.TotalTimeCost.InclVat),
		TotalParkingCostExclVat: numericFromAmount(cdr.TotalParkingCost.ExclVat),
		TotalParkingCostInclVat: numericFromAmount(cdr.TotalParkingCost.InclVat),
		Unpriced:                cdr.Unpriced,
		Remark:                  toPgText(cdr.Remark),
	}
	if params.OrgID, err = pgUUID(cdr.OrgId); err != nil {
		return params, fmt.Errorf("invalid org id %q: %w", cdr.OrgId, err)
	}
	if params.Revision, err = safeIntToInt32(cdr.Revision); err != nil {
		return params, fmt.Errorf("revision: %w", err)
	}
	for name, ref := range map[string]struct {
		id   *string
		into *pgtype.UUID
	}{
		"credit reference id": {cdr.CreditReferenceId, &params.CreditReferenceID},
		"location id":         {cdr.LocationId, &params.LocationID},
		"EVSE uid":            {cdr.EvseUid, &params.EvseUid},
		"connector uid":       {cdr.ConnectorUid, &params.ConnectorUid},
		"tariff id":           {cdr.TariffId, &params.TariffID},
	} {
		if *ref.into, err = optionalUUID(ref.id); err != nil {
			return params, fmt.Errorf("invalid %s %q: %w", name, *ref.id, err)
		}
	}
	// the issuer of the token, for the filters
	if countryCode, partyId, ok := cdr.Issuer(); ok {
		params.EmspCountryCode = pgtype.Text{String: countryCode, Valid: true}
		params.EmspPartyID = pgtype.Text{String: partyId, Valid: true}
	}

	if params.Token, err = json.Marshal(cdr.Token); err != nil {
		return params, fmt.Errorf("token: %w", err)
	}
	// a document that is not there is NULL, not the JSON null
	if cdr.Location != nil {
		if params.Location, err = json.Marshal(cdr.Location); err != nil {
			return params, fmt.Errorf("location: %w", err)
		}
	}
	if cdr.Tariff != nil {
		if params.Tariff, err = json.Marshal(cdr.Tariff); err != nil {
			return params, fmt.Errorf("tariff: %w", err)
		}
	}
	if cdr.Correction != nil {
		if params.Correction, err = json.Marshal(cdr.Correction); err != nil {
			return params, fmt.Errorf("correction: %w", err)
		}
	}
	return params, nil
}

func cdrFromRow(row Cdr) (*store.Cdr, error) {
	what := "CDR " + uuidString(row.ID)
	cdr := &store.Cdr{
		Id:                     uuidString(row.ID),
		OrgId:                  uuidString(row.OrgID),
		PartyRef:               fromPgText(row.PartyRef),
		CountryCode:            fromPgText(row.CountryCode),
		PartyId:                fromPgText(row.PartyID),
		OcpiId:                 row.OcpiID,
		StationKey:             row.StationKey,
		TransactionId:          row.TransactionID,
		Revision:               int(row.Revision),
		FinancialType:          store.CdrFinancialType(row.FinancialType),
		CreditReferenceId:      optionalUUIDString(row.CreditReferenceID),
		StartDateTime:          fromPgTimestamptz(row.StartDateTime),
		EndDateTime:            fromPgTimestamptz(row.EndDateTime),
		AuthMethod:             row.AuthMethod,
		AuthorizationReference: fromPgText(row.AuthorizationReference),
		LocationId:             optionalUUIDString(row.LocationID),
		EvseUid:                optionalUUIDString(row.EvseUid),
		ConnectorUid:           optionalUUIDString(row.ConnectorUid),
		MeterId:                fromPgText(row.MeterID),
		MeterStartWh:           fromNullInt64(row.MeterStartWh),
		MeterStopWh:            fromNullInt64(row.MeterStopWh),
		Currency:               row.Currency,
		TariffId:               optionalUUIDString(row.TariffID),
		TariffVersion:          fromNullInt32(row.TariffVersion),
		TariffSource:           fromPgText(row.TariffSource),
		ChargingPeriods:        json.RawMessage(row.ChargingPeriods),
		PriceBreakdown:         json.RawMessage(row.PriceBreakdown),
		RatingInput:            json.RawMessage(row.RatingInput),
		TotalEnergyWh:          row.TotalEnergyWh,
		TotalTimeS:             row.TotalTimeS,
		TotalChargingS:         row.TotalChargingS,
		TotalParkingS:          row.TotalParkingS,
		Unpriced:               row.Unpriced,
		Remark:                 fromPgText(row.Remark),
		CreatedAt:              fromPgTimestamptz(row.CreatedAt),
	}
	for name, cost := range map[string]struct {
		exclVat, inclVat pgtype.Numeric
		into             *money.Price
	}{
		"total cost":   {row.TotalCostExclVat, row.TotalCostInclVat, &cdr.TotalCost},
		"fixed cost":   {row.TotalFixedCostExclVat, row.TotalFixedCostInclVat, &cdr.TotalFixedCost},
		"energy cost":  {row.TotalEnergyCostExclVat, row.TotalEnergyCostInclVat, &cdr.TotalEnergyCost},
		"time cost":    {row.TotalTimeCostExclVat, row.TotalTimeCostInclVat, &cdr.TotalTimeCost},
		"parking cost": {row.TotalParkingCostExclVat, row.TotalParkingCostInclVat, &cdr.TotalParkingCost},
	} {
		price, err := priceFromNumerics(cost.exclVat, cost.inclVat)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", what, name, err)
		}
		if price == nil {
			return nil, fmt.Errorf("%s: no %s", what, name)
		}
		*cost.into = *price
	}

	if err := json.Unmarshal(row.Token, &cdr.Token); err != nil {
		return nil, fmt.Errorf("%s: token: %w", what, err)
	}
	if len(row.Location) > 0 {
		cdr.Location = &store.CdrLocation{}
		if err := json.Unmarshal(row.Location, cdr.Location); err != nil {
			return nil, fmt.Errorf("%s: location: %w", what, err)
		}
	}
	if len(row.Tariff) > 0 {
		cdr.Tariff = &store.TariffVersion{}
		if err := json.Unmarshal(row.Tariff, cdr.Tariff); err != nil {
			return nil, fmt.Errorf("%s: tariff: %w", what, err)
		}
	}
	if len(row.Correction) > 0 {
		cdr.Correction = &store.CdrCorrection{}
		if err := json.Unmarshal(row.Correction, cdr.Correction); err != nil {
			return nil, fmt.Errorf("%s: correction: %w", what, err)
		}
		cdr.Correction.At = cdr.Correction.At.UTC()
	}
	return cdr, nil
}
