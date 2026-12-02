// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

const (
	cdrTestOrg     = "0193b2c4-0000-7000-8000-0000000000a1"
	cdrTestStation = "k7f2.cs001"
)

var cdrTestStart = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

func TestCdrStore(t *testing.T) {
	storetest.TestCdrStore(t, emptyTestStore)
}

func TestCdrCorrection(t *testing.T) {
	storetest.TestCdrCorrection(t, emptyTestStore)
}

func TestQueryTransactions(t *testing.T) {
	storetest.TestQueryTransactions(t, emptyTestStore)
}

func TestCdrSummary(t *testing.T) {
	storetest.TestCdrSummary(t, emptyTestStore)
}

func TestEndedTransactionsWithoutCdr(t *testing.T) {
	storetest.TestEndedTransactionsWithoutCdr(t, emptyTestStore, func(t *testing.T, _ store.Engine, chargeStationId, transactionId string) {
		markNoCdr(t, chargeStationId, transactionId)
	})
}

// markNoCdr marks a transaction as migration 000051 marks the transactions that have
// ended when it runs: no CDR is made for it.
func markNoCdr(t *testing.T, chargeStationId, transactionId string) {
	t.Helper()
	tag, err := testPool.Exec(context.Background(),
		`UPDATE transactions SET no_cdr = true WHERE charge_station_id = $1 AND id = $2`, chargeStationId, transactionId)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// cdrTestCdr is the first CDR of a transaction: 3.30 without and 3.99 with VAT.
func cdrTestCdr(transactionId string) *store.Cdr {
	return &store.Cdr{
		OrgId:           cdrTestOrg,
		StationKey:      cdrTestStation,
		TransactionId:   transactionId,
		FinancialType:   store.CdrFinancialTypeDebit,
		StartDateTime:   cdrTestStart,
		EndDateTime:     cdrTestStart.Add(time.Hour),
		AuthMethod:      store.CdrAuthMethodAuthRequest,
		Token:           store.CdrToken{Uid: "04A1B2C3", Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "es", PartyId: "abc"},
		Currency:        "EUR",
		ChargingPeriods: json.RawMessage(`[{"start_date_time": "2026-10-01T10:00:00Z", "dimensions": [{"type": "ENERGY", "volume": 11}]}]`),
		PriceBreakdown:  json.RawMessage(`{"total": {"excl_vat": 3.3, "incl_vat": 3.99}}`),
		RatingInput:     json.RawMessage(`{"start": "2026-10-01T10:00:00Z", "samples": []}`),
		TotalEnergyWh:   11000,
		TotalTimeS:      3600,
		TotalChargingS:  3600,
		TotalCost:       money.Price{ExclVat: 3_3000, InclVat: 3_9900},
		TotalEnergyCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
	}
}

func countCdrs(t *testing.T) int {
	t.Helper()
	var count int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM cdrs`).Scan(&count))
	return count
}

// A CDR is stored in columns that the lists and the exports can filter and add up: the
// amounts as NUMERIC with four decimals, the times as instants, the token, the location
// and the tariff as JSON documents with the OCPI names, and the issuer of the token in
// capital letters in columns of its own.
func TestCdrStore_StoredShape(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	cdr := cdrTestCdr("tx-1")
	cdr.StartDateTime = time.Date(2026, 10, 1, 12, 0, 0, 987654000, time.FixedZone("CEST", 7200))
	cdr.Location = &store.CdrLocation{Id: "LOC-1", Address: "Calle Mayor 1", City: "Madrid", Country: "ESP", EvseUid: "evse-1", TimeZone: "Europe/Madrid", StationId: "cs001"}
	cdr.Tariff = &store.TariffVersion{TariffId: "0193b2c6-0000-7000-8000-000000000021", Version: 2, Currency: "EUR",
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{{Type: store.PriceComponentEnergy, Price: 3000, StepSize: 1}}}}}
	cdr.TotalParkingCost = money.Price{ExclVat: 1, InclVat: 12_3456}
	require.NoError(t, testStore.CreateCdr(ctx, cdr))

	var (
		id, ocpiId, start, tokenUid, contractId, emspCountry, emspParty, currency string
		totalExcl, totalIncl, parkingExcl, parkingIncl, fixedExcl                 string
		tokenParty, locationCity, tariffPrice, periodType, breakdownTotal         string
		revision                                                                  int
		financialType                                                             string
		partyRef, creditReference, correction, remark                             *string
		unpriced                                                                  bool
		createdAt                                                                 time.Time
	)
	require.NoError(t, testPool.QueryRow(ctx, `
		SELECT id::text, ocpi_id, (start_date_time AT TIME ZONE 'UTC')::text, token_uid, contract_id, emsp_country_code::text, emsp_party_id, currency::text,
		       total_cost_excl_vat::text, total_cost_incl_vat::text, total_parking_cost_excl_vat::text, total_parking_cost_incl_vat::text,
		       total_fixed_cost_excl_vat::text,
		       token->>'party_id', location->>'city', tariff->'elements'->0->'price_components'->0->>'price',
		       charging_periods->0->'dimensions'->0->>'type', price_breakdown->'total'->>'incl_vat',
		       revision, financial_type, party_ref, credit_reference_id::text, correction::text, remark, unpriced, created_at
		FROM cdrs`).Scan(&id, &ocpiId, &start, &tokenUid, &contractId, &emspCountry, &emspParty, &currency,
		&totalExcl, &totalIncl, &parkingExcl, &parkingIncl, &fixedExcl,
		&tokenParty, &locationCity, &tariffPrice, &periodType, &breakdownTotal,
		&revision, &financialType, &partyRef, &creditReference, &correction, &remark, &unpriced, &createdAt))
	assert.Equal(t, cdr.Id, id)
	assert.Equal(t, cdr.OcpiId, ocpiId)
	assert.Equal(t, "2026-10-01 10:00:00.987654", start)
	assert.Equal(t, "04A1B2C3", tokenUid)
	assert.Equal(t, "ES-ABC-C00000001-X", contractId)
	assert.Equal(t, "ES", emspCountry, "the issuer in capital letters")
	assert.Equal(t, "ABC", emspParty)
	assert.Equal(t, "abc", tokenParty, "the token as it was given")
	assert.Equal(t, "EUR", currency)
	assert.Equal(t, "3.3000", totalExcl)
	assert.Equal(t, "3.9900", totalIncl)
	assert.Equal(t, "0.0001", parkingExcl)
	assert.Equal(t, "12.3456", parkingIncl)
	assert.Equal(t, "0.0000", fixedExcl)
	assert.Equal(t, "Madrid", locationCity)
	assert.Equal(t, "0.3", tariffPrice)
	assert.Equal(t, "ENERGY", periodType)
	assert.Equal(t, "3.99", breakdownTotal)
	assert.Zero(t, revision)
	assert.Equal(t, "DEBIT", financialType)
	assert.Nil(t, partyRef)
	assert.Nil(t, creditReference)
	assert.Nil(t, correction, "a document that is not there is NULL, not the JSON null")
	assert.Nil(t, remark)
	assert.False(t, unpriced)
	assert.WithinDuration(t, time.Now(), createdAt, time.Minute)

	// a token without an issuer and without a contract has neither in its columns
	bare := cdrTestCdr("tx-2")
	bare.Token = store.CdrToken{Uid: "DEADBEEF", Type: "RFID"}
	require.NoError(t, testStore.CreateCdr(ctx, bare))
	var contract, country, party, location, tariff *string
	require.NoError(t, testPool.QueryRow(ctx,
		`SELECT contract_id, emsp_country_code::text, emsp_party_id, location::text, tariff::text FROM cdrs WHERE id = $1`, bare.Id).
		Scan(&contract, &country, &party, &location, &tariff))
	assert.Nil(t, contract)
	assert.Nil(t, country)
	assert.Nil(t, party)
	assert.Nil(t, location)
	assert.Nil(t, tariff)
}

// The rows of cdrs cannot be changed, whoever tries: a trigger refuses the update. They
// can be deleted, which the purge of a tenant needs.
func TestCdrsAreImmutable(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	cdr := cdrTestCdr("tx-1")
	require.NoError(t, testStore.CreateCdr(ctx, cdr))
	credit := cdrTestCdr("tx-1")
	credit.FinancialType, credit.CreditReferenceId = store.CdrFinancialTypeCredit, &cdr.Id
	require.NoError(t, testStore.CreateCdr(ctx, credit))

	for name, statement := range map[string]string{
		"the cost":        `UPDATE cdrs SET total_cost_excl_vat = 0, total_cost_incl_vat = 0 WHERE id = $1`,
		"the periods":     `UPDATE cdrs SET charging_periods = '[]' WHERE id = $1`,
		"the remark":      `UPDATE cdrs SET remark = 'changed' WHERE id = $1`,
		"the revision":    `UPDATE cdrs SET revision = 9 WHERE id = $1`,
		"the org":         `UPDATE cdrs SET org_id = '0193b2c4-0000-7000-8000-0000000000b2' WHERE id = $1`,
		"the same values": `UPDATE cdrs SET currency = currency WHERE id = $1`,
		"every row":       `UPDATE cdrs SET unpriced = true WHERE $1::uuid IS NOT NULL`,
	} {
		_, err := testPool.Exec(ctx, statement, cdr.Id)
		if assert.Error(t, err, name) {
			assert.Contains(t, err.Error(), "cdrs rows are immutable", name)
		}
	}
	got, err := testStore.LookupCdr(ctx, cdr.Id)
	require.NoError(t, err)
	assert.Equal(t, cdr, got)

	// a CDR that another one refers to stays; the credit CDR first
	_, err = testPool.Exec(ctx, `DELETE FROM cdrs WHERE id = $1`, cdr.Id)
	require.Error(t, err)
	_, err = testPool.Exec(ctx, `DELETE FROM cdrs WHERE id = $1`, credit.Id)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, `DELETE FROM cdrs WHERE id = $1`, cdr.Id)
	require.NoError(t, err)
	assert.Zero(t, countCdrs(t))
}

// The table itself holds the rules of the CDRs, whoever writes to it.
func TestCdrs_Constraints(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	cdr := cdrTestCdr("tx-1")
	require.NoError(t, testStore.CreateCdr(ctx, cdr))

	insert := `INSERT INTO cdrs (id, org_id, ocpi_id, station_key, transaction_id, revision, financial_type, credit_reference_id,
		start_date_time, end_date_time, auth_method, token, token_uid, currency, charging_periods, price_breakdown, rating_input,
		total_energy_wh, total_time_s, total_charging_s, total_parking_s,
		total_cost_excl_vat, total_cost_incl_vat, total_fixed_cost_excl_vat, total_fixed_cost_incl_vat,
		total_energy_cost_excl_vat, total_energy_cost_incl_vat, total_time_cost_excl_vat, total_time_cost_incl_vat,
		total_parking_cost_excl_vat, total_parking_cost_incl_vat)
		VALUES (gen_random_uuid(), '0193b2c4-0000-7000-8000-0000000000a1', $1, 'k7f2.cs001', $2, $3, $4, $5,
		NOW(), NOW(), 'AUTH_REQUEST', '{}', 'TAG', 'EUR', '[]', '{}', '{}', 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)`
	for name, tc := range map[string]struct {
		args []any
		want string
	}{
		"the OCPI id of another CDR":         {[]any{cdr.OcpiId, "tx-2", 0, "DEBIT", nil}, "cdrs_ocpi_id_unique"},
		"a second debit CDR of a revision":   {[]any{"CDR-2", "tx-1", 0, "DEBIT", nil}, "cdrs_tx_revision_unique"},
		"a negative revision":                {[]any{"CDR-2", "tx-2", -1, "DEBIT", nil}, "cdrs_revision_check"},
		"an unknown financial type":          {[]any{"CDR-2", "tx-2", 0, "REFUND", nil}, "cdrs_financial_type_check"},
		"a credit CDR without a reference":   {[]any{"CDR-2", "tx-1", 0, "CREDIT", nil}, "cdrs_credit_reference_check"},
		"a debit CDR with a reference":       {[]any{"CDR-2", "tx-1", 1, "DEBIT", cdr.Id}, "cdrs_credit_reference_check"},
		"a credit CDR for no CDR":            {[]any{"CDR-2", "tx-1", 0, "CREDIT", "0193b2c6-0000-7000-8000-00000000dead"}, "cdrs_credit_reference_id_fkey"},
		"an OCPI id of more than 39 letters": {[]any{"0123456789012345678901234567890123456789", "tx-2", 0, "DEBIT", nil}, "character varying(39)"},
	} {
		_, err := testPool.Exec(ctx, insert, tc.args...)
		if assert.Error(t, err, name) {
			assert.Contains(t, err.Error(), tc.want, name)
		}
	}
	assert.Equal(t, 1, countCdrs(t))

	// a CDR is taken back once
	_, err := testPool.Exec(ctx, insert, "CDR-CREDIT", "tx-1", 0, "CREDIT", cdr.Id)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, insert, "CDR-CREDIT-2", "tx-1", 1, "CREDIT", cdr.Id)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "cdrs_one_credit_per_debit")
	}
}

// The writes of the CDR store join the transaction of the caller, and a CDR that is
// refused because it exists leaves that transaction usable.
func TestCdrStore_JoinsTheTransaction(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	write := func(ctx context.Context, transactionId string) *store.Cdr {
		cdr := cdrTestCdr(transactionId)
		require.NoError(t, testStore.CreateCdr(ctx, cdr))
		// a second CDR of the revision is refused without a failed statement
		require.ErrorIs(t, testStore.CreateCdr(ctx, cdrTestCdr(transactionId)), store.ErrAlreadyExists)
		refused := cdrTestCdr("tx-refused")
		refused.Currency = "euro"
		require.Error(t, testStore.CreateCdr(ctx, refused))

		got, err := testStore.LookupCdr(ctx, cdr.Id)
		require.NoError(t, err)
		require.Equal(t, cdr, got, "the transaction is still usable, and reads what it wrote")
		cdrs, err := testStore.ListCdrsForTransaction(ctx, cdrTestStation, transactionId)
		require.NoError(t, err)
		require.Len(t, cdrs, 1)
		listed, _, err := testStore.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{cdrTestOrg}})
		require.NoError(t, err)
		require.NotEmpty(t, listed)
		return cdr
	}

	var rolledBack *store.Cdr
	err := testStore.RunInTx(ctx, func(ctx context.Context) error {
		rolledBack = write(ctx, "tx-1")
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	got, err := testStore.LookupCdr(ctx, rolledBack.Id)
	require.NoError(t, err)
	assert.Nil(t, got, "rolled back with the transaction")
	assert.Zero(t, countCdrs(t))

	var committed *store.Cdr
	require.NoError(t, testStore.RunInTx(ctx, func(ctx context.Context) error {
		committed = write(ctx, "tx-2")
		return nil
	}))
	got, err = testStore.LookupCdr(ctx, committed.Id)
	require.NoError(t, err)
	assert.Equal(t, committed, got)
	assert.Equal(t, 1, countCdrs(t))
	requireNoOpenTransaction(t)
}

// Of the callers that make the first CDR of a transaction at the same time one wins: the
// others are told that the CDR exists, and the transaction has one CDR.
func TestCdrStore_ConcurrentCreate(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	const callers = 12
	for round := 0; round < 5; round++ {
		transactionId := "tx-" + string(rune('a'+round))
		var wg sync.WaitGroup
		errs := make([]error, callers)
		start := make(chan struct{})
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				// half of the callers write in a transaction of their own
				if i%2 == 0 {
					errs[i] = testStore.CreateCdr(ctx, cdrTestCdr(transactionId))
					return
				}
				errs[i] = testStore.RunInTx(ctx, func(ctx context.Context) error {
					return testStore.CreateCdr(ctx, cdrTestCdr(transactionId))
				})
			}(i)
		}
		close(start)
		wg.Wait()

		created := 0
		for _, err := range errs {
			if err == nil {
				created++
				continue
			}
			assert.ErrorIs(t, err, store.ErrAlreadyExists)
		}
		assert.Equal(t, 1, created, "round %d", round)
		cdrs, err := testStore.ListCdrsForTransaction(ctx, cdrTestStation, transactionId)
		require.NoError(t, err)
		assert.Len(t, cdrs, 1, "round %d", round)
	}
	requireNoOpenTransaction(t)
}

// cdrTestCorrection returns the CDRs of a correction of the debit CDR: a credit CDR with
// its amounts negated, and a new debit CDR of 1.10 without and 1.33 with VAT.
func cdrTestCorrection(debit *store.Cdr) (credit, next *store.Cdr) {
	correction := &store.CdrCorrection{
		Mode: "manual", Reason: "agreed with the driver", Actor: "user:alice", OriginalCdrId: debit.Id, At: cdrTestStart.Add(24 * time.Hour),
	}
	credit = cdrTestCdr(debit.TransactionId)
	credit.Revision = debit.Revision
	credit.FinancialType = store.CdrFinancialTypeCredit
	credit.CreditReferenceId = &debit.Id
	credit.TotalCost = money.Price{ExclVat: -debit.TotalCost.ExclVat, InclVat: -debit.TotalCost.InclVat}
	credit.TotalEnergyCost = credit.TotalCost
	credit.Correction = correction

	next = cdrTestCdr(debit.TransactionId)
	next.Revision = debit.Revision + 1
	next.TotalCost = money.Price{ExclVat: 1_1000, InclVat: 1_3300}
	next.TotalEnergyCost = next.TotalCost
	next.Correction = correction
	return credit, next
}

// A correction adds two rows and updates none: the trigger that refuses every update of
// a CDR is not in its way, and the row of the CDR that is corrected stays as it was, to
// the byte.
func TestCdrCorrection_AddsRowsAndChangesNone(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)
	rowOf := func(id string) string {
		var row string
		require.NoError(t, testPool.QueryRow(ctx, `SELECT c::text FROM cdrs c WHERE id = $1`, id).Scan(&row))
		return row
	}

	debit := cdrTestCdr("tx-1")
	require.NoError(t, testStore.CreateCdr(ctx, debit))
	before := rowOf(debit.Id)

	credit, next := cdrTestCorrection(debit)
	require.NoError(t, testStore.CreateCdrCorrection(ctx, credit, next))

	assert.Equal(t, before, rowOf(debit.Id))
	assert.Equal(t, 3, countCdrs(t))
	var financialType, reference, total, correction string
	var revision int
	require.NoError(t, testPool.QueryRow(ctx, `
		SELECT financial_type, credit_reference_id::text, revision, total_cost_excl_vat::text || '/' || total_cost_incl_vat::text,
		       correction->>'mode' || '|' || (correction->>'original_cdr_id')
		FROM cdrs WHERE id = $1`, credit.Id).Scan(&financialType, &reference, &revision, &total, &correction))
	assert.Equal(t, "CREDIT", financialType)
	assert.Equal(t, debit.Id, reference)
	assert.Equal(t, 0, revision)
	assert.Equal(t, "-3.3000/-3.9900", total)
	assert.Equal(t, "manual|"+debit.Id, correction)
	require.NoError(t, testPool.QueryRow(ctx, `
		SELECT financial_type, COALESCE(credit_reference_id::text, ''), revision, total_cost_excl_vat::text || '/' || total_cost_incl_vat::text,
		       correction->>'mode' || '|' || (correction->>'original_cdr_id')
		FROM cdrs WHERE id = $1`, next.Id).Scan(&financialType, &reference, &revision, &total, &correction))
	assert.Equal(t, "DEBIT", financialType)
	assert.Empty(t, reference)
	assert.Equal(t, 1, revision)
	assert.Equal(t, "1.1000/1.3300", total)
	assert.Equal(t, "manual|"+debit.Id, correction)
	requireNoOpenTransaction(t)
}

// A correction joins the transaction of its caller: it is committed or rolled back with
// it. One that is refused, by a unique key or by the database, stores neither of its CDRs
// and leaves the transaction usable.
func TestCdrCorrection_JoinsTheTransaction(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	debit := cdrTestCdr("tx-1")
	require.NoError(t, testStore.CreateCdr(ctx, debit))
	other := cdrTestCdr("tx-2")
	other.OcpiId = "TAKEN"
	require.NoError(t, testStore.CreateCdr(ctx, other))

	write := func(ctx context.Context) (credit, next *store.Cdr) {
		// refused by the unique key of the new debit CDR, after its credit CDR was inserted
		credit, next = cdrTestCorrection(debit)
		next.OcpiId = "TAKEN"
		require.ErrorIs(t, testStore.CreateCdrCorrection(ctx, credit, next), store.ErrAlreadyExists)
		// refused by the database: the CDR that is taken back does not exist
		credit, next = cdrTestCorrection(debit)
		credit.CreditReferenceId = ptr("0193b2c6-0000-7000-8000-00000000dead")
		require.ErrorIs(t, testStore.CreateCdrCorrection(ctx, credit, next), store.ErrNotFound)
		// refused before anything is sent
		credit, next = cdrTestCorrection(debit)
		next.Revision = 5
		require.Error(t, testStore.CreateCdrCorrection(ctx, credit, next))

		cdrs, err := testStore.ListCdrsForTransaction(ctx, cdrTestStation, "tx-1")
		require.NoError(t, err)
		require.Len(t, cdrs, 1, "the transaction is still usable, and has nothing of what was refused")

		credit, next = cdrTestCorrection(debit)
		require.NoError(t, testStore.CreateCdrCorrection(ctx, credit, next))
		again, nextAgain := cdrTestCorrection(debit)
		require.ErrorIs(t, testStore.CreateCdrCorrection(ctx, again, nextAgain), store.ErrAlreadyExists, "corrected once")
		cdrs, err = testStore.ListCdrsForTransaction(ctx, cdrTestStation, "tx-1")
		require.NoError(t, err)
		require.Len(t, cdrs, 3, "the transaction reads what it wrote")
		return credit, next
	}

	err := testStore.RunInTx(ctx, func(ctx context.Context) error {
		write(ctx)
		return errStopTx
	})
	require.ErrorIs(t, err, errStopTx)
	assert.Equal(t, 2, countCdrs(t), "rolled back with the transaction")

	var credit, next *store.Cdr
	require.NoError(t, testStore.RunInTx(ctx, func(ctx context.Context) error {
		credit, next = write(ctx)
		return nil
	}))
	assert.Equal(t, 4, countCdrs(t))
	for _, cdr := range []*store.Cdr{credit, next} {
		got, err := testStore.LookupCdr(ctx, cdr.Id)
		require.NoError(t, err)
		assert.Equal(t, cdr, got)
	}
	requireNoOpenTransaction(t)

	// outside of a transaction a correction is a transaction of its own
	second := cdrTestCdr("tx-3")
	require.NoError(t, testStore.CreateCdr(ctx, second))
	credit, next = cdrTestCorrection(second)
	next.OcpiId = "TAKEN"
	require.ErrorIs(t, testStore.CreateCdrCorrection(ctx, credit, next), store.ErrAlreadyExists)
	assert.Equal(t, 5, countCdrs(t), "no credit CDR without its debit CDR")
	credit, next = cdrTestCorrection(second)
	credit.CreditReferenceId = ptr("0193b2c6-0000-7000-8000-00000000dead")
	require.ErrorIs(t, testStore.CreateCdrCorrection(ctx, credit, next), store.ErrNotFound)
	assert.Equal(t, 5, countCdrs(t))
	requireNoOpenTransaction(t)
}

// Of the callers that correct a CDR at the same time one wins: the others are told that
// the CDR was corrected, and the transaction has one credit and one new debit CDR.
func TestCdrCorrection_Concurrent(t *testing.T) {
	ctx := context.Background()
	emptyTestStore(t)

	const callers = 12
	for round := 0; round < 5; round++ {
		transactionId := "tx-" + string(rune('a'+round))
		debit := cdrTestCdr(transactionId)
		require.NoError(t, testStore.CreateCdr(ctx, debit))

		var wg sync.WaitGroup
		errs := make([]error, callers)
		start := make(chan struct{})
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				credit, next := cdrTestCorrection(debit)
				if i%3 == 0 {
					// a third of the callers only take the CDR back
					next = nil
				}
				// half of the callers write in a transaction of their own
				if i%2 == 0 {
					errs[i] = testStore.CreateCdrCorrection(ctx, credit, next)
					return
				}
				errs[i] = testStore.RunInTx(ctx, func(ctx context.Context) error {
					return testStore.CreateCdrCorrection(ctx, credit, next)
				})
			}(i)
		}
		close(start)
		wg.Wait()

		corrected := 0
		for _, err := range errs {
			if err == nil {
				corrected++
				continue
			}
			assert.ErrorIs(t, err, store.ErrAlreadyExists)
		}
		assert.Equal(t, 1, corrected, "round %d", round)
		cdrs, err := testStore.ListCdrsForTransaction(ctx, cdrTestStation, transactionId)
		require.NoError(t, err)
		credits, debits := 0, 0
		for _, cdr := range cdrs {
			if cdr.FinancialType == store.CdrFinancialTypeCredit {
				credits++
			} else {
				debits++
			}
		}
		assert.Equal(t, 1, credits, "round %d", round)
		assert.LessOrEqual(t, debits, 2, "round %d", round)
		assert.Equal(t, len(cdrs), credits+debits)
	}
	requireNoOpenTransaction(t)
}

// insertCdr stores a CDR of the transaction tx-ended of the charge station k7f2.cs001 in
// a database of a migration test: its id, its org, its OCPI id, its financial type, the
// CDR that it takes back, and its total without and with VAT.
const insertCdr = `INSERT INTO cdrs (id, org_id, ocpi_id, station_key, transaction_id, revision, financial_type, credit_reference_id,
		start_date_time, end_date_time, auth_method, token, token_uid, currency, charging_periods, price_breakdown, rating_input,
		total_energy_wh, total_time_s, total_charging_s, total_parking_s,
		total_cost_excl_vat, total_cost_incl_vat, total_fixed_cost_excl_vat, total_fixed_cost_incl_vat,
		total_energy_cost_excl_vat, total_energy_cost_incl_vat, total_time_cost_excl_vat, total_time_cost_incl_vat,
		total_parking_cost_excl_vat, total_parking_cost_incl_vat)
		VALUES ($1, $2, $3, 'k7f2.cs001', 'tx-ended', 0, $4, $5,
		'2026-11-28 09:00:00Z', '2026-11-28 11:30:00Z', 'AUTH_REQUEST', '{"uid": "TAG1"}', 'TAG1', 'EUR', '[]', '{}', '{}',
		11000, 9000, 3600, 5400, $6, $7, 0, 0, 3.3, 3.99, 0, 0, 2.5, 3.03)`

// Migration 000050 creates the table of the CDRs; down drops it again. Both ways work
// with rows there, and the transactions stay as they are.
func TestMigration_CreateCdrs(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 49
		versionAfter  = 50
		orgId         = "0193b2c4-0000-7000-8000-0000000000a1"
		cdrId         = "0193b2c6-0000-7000-8000-0000000000c1"
		creditId      = "0193b2c6-0000-7000-8000-0000000000c2"
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000050")

	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	cdrObjects := func() []string {
		// the C collation orders the names the same on every server
		rows, err := pool.Query(ctx, `
			SELECT name FROM (
				SELECT 'table ' || tablename FROM pg_tables WHERE tablename = 'cdrs'
				UNION ALL SELECT 'index ' || indexname FROM pg_indexes WHERE tablename = 'cdrs'
				UNION ALL SELECT 'constraint ' || conname FROM pg_constraint WHERE conrelid = to_regclass('cdrs') AND contype IN ('c', 'f')
				UNION ALL SELECT 'trigger ' || tgname FROM pg_trigger WHERE tgname = 'cdrs_no_update'
				UNION ALL SELECT 'function ' || proname FROM pg_proc WHERE proname = 'cdrs_immutable'
			) objects(name)
			ORDER BY name COLLATE "C"`)
		require.NoError(t, err)
		defer rows.Close()
		names := []string{}
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}
	wantObjects := []string{
		"constraint cdrs_credit_reference_check",
		"constraint cdrs_credit_reference_id_fkey",
		"constraint cdrs_financial_type_check",
		"constraint cdrs_revision_check",
		"function cdrs_immutable",
		"index cdrs_ocpi_id_unique",
		"index cdrs_one_credit_per_debit",
		"index cdrs_pkey",
		"index cdrs_tx_revision_unique",
		"index idx_cdrs_emsp_start",
		"index idx_cdrs_org_start",
		"index idx_cdrs_party_start",
		"table cdrs",
		"trigger cdrs_no_update",
	}
	// kept returns what the migration must leave as it is: the transactions with their
	// stop, their tariff, their analysis and their cost
	kept := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT id || ' ' || COALESCE(stop_timestamp::text, 'running') || ' ' || COALESCE(tariff_source, '-') || ' ' ||
			       COALESCE(idle_s::text, '-') || ' ' || COALESCE(cost_incl_vat::text, '-') || ' ' || COALESCE(cost_final::text, '-')
			FROM transactions ORDER BY id`)
		require.NoError(t, err)
		defer rows.Close()
		var transactions []string
		for rows.Next() {
			var transaction string
			require.NoError(t, rows.Scan(&transaction))
			transactions = append(transactions, transaction)
		}
		require.NoError(t, rows.Err())
		return transactions
	}
	wantKept := []string{"tx-ended 2026-11-28 11:30:00 connector 5400 7.0200 true", "tx-running running - - - -"}
	// 1. before the migration: an ended transaction with its tariff, its analysis and its
	// final cost, and a running one
	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, cdrObjects())
	exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('k7f2.cs001', 1, $1)`, orgId)
	exec(`INSERT INTO transactions (id, charge_station_id, token_uid, token_type, meter_start, meter_stop, start_timestamp, stop_timestamp,
	                                org_id, tariff_source, idle_s, charging_s, analysed_at, cost_currency, cost_excl_vat, cost_incl_vat, cost_final, cost_rated_at)
	      VALUES ('tx-ended', 'k7f2.cs001', 'TAG1', 'ISO14443', 100000, 111000, '2026-11-28 09:00:00', '2026-11-28 11:30:00', $1, 'connector',
	              5400, 3600, '2026-11-28 11:30:02Z', 'EUR', 5.80, 7.02, true, '2026-11-28 11:30:03Z'),
	             ('tx-running', 'k7f2.cs001', 'TAG2', 'ISO14443', 111000, NULL, '2026-11-28 12:00:00', NULL, $1, NULL,
	              NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`, orgId)
	require.Equal(t, wantKept, kept())

	// 2. up: the table is there and empty; the transactions are as they were
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, wantObjects, cdrObjects())
	assert.Equal(t, wantKept, kept())
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM cdrs`).Scan(&count))
	assert.Zero(t, count, "the migration makes no CDR")

	// 3. the table takes a CDR and its credit CDR, and refuses an update
	exec(insertCdr, cdrId, orgId, "CDR-1", "DEBIT", nil, 5.80, 7.02)
	exec(insertCdr, creditId, orgId, "CDR-2", "CREDIT", cdrId, -5.80, -7.02)
	var total, unpriced, createdAt string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT total_cost_incl_vat::text, unpriced::text, (created_at IS NOT NULL)::text FROM cdrs WHERE id = $1`, creditId).
		Scan(&total, &unpriced, &createdAt))
	assert.Equal(t, "-7.0200", total, "an amount has 4 decimals, and a credit CDR a negative one")
	assert.Equal(t, "false", unpriced)
	assert.Equal(t, "true", createdAt)
	_, err := pool.Exec(ctx, `UPDATE cdrs SET remark = 'changed' WHERE id = $1`, cdrId)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "cdrs rows are immutable")
	}
	_, err = pool.Exec(ctx, insertCdr, "0193b2c6-0000-7000-8000-0000000000c3", orgId, "CDR-3", "DEBIT", nil, 1, 1)
	if assert.Error(t, err, "a second debit CDR of the revision") {
		assert.Contains(t, err.Error(), "cdrs_tx_revision_unique")
	}

	// 4. down, with the CDRs there: the table, its trigger and its function go, the
	// transactions stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, cdrObjects())
	assert.Equal(t, wantKept, kept())

	// 5. up again: empty, and it takes the CDR again
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, wantObjects, cdrObjects())
	assert.Equal(t, wantKept, kept())
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM cdrs`).Scan(&count))
	assert.Zero(t, count)
	exec(insertCdr, cdrId, orgId, "CDR-1", "DEBIT", nil, 5.80, 7.02)

	// 6. up when the table is there already (a migration that is applied by hand)
	up, err := os.ReadFile("migrations/000050_create_cdrs.up.sql")
	require.NoError(t, err)
	exec(string(up))
	assert.Equal(t, wantObjects, cdrObjects())
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM cdrs`).Scan(&count))
	assert.Equal(t, 1, count)
	_, err = pool.Exec(ctx, `UPDATE cdrs SET remark = 'changed' WHERE id = $1`, cdrId)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "cdrs rows are immutable")
	}
}

// Migration 000051 adds the mark of the transactions that get no CDR, and sets it for
// the transactions that have ended when it runs. A transaction that runs then is not
// marked, and neither is one that is stored later, whatever the time of its stop. The
// CDRs that are there stay. Down drops the mark and nothing else.
func TestMigration_AddTransactionNoCdr(t *testing.T) {
	ctx := context.Background()

	const (
		versionBefore = 50
		versionAfter  = 51
		orgId         = "0193b2c4-0000-7000-8000-0000000000a1"
		cdrId         = "0193b2c6-0000-7000-8000-0000000000c1"
	)

	migrationConnString, pool := migrationTestDatabase(t, "maeve_migration_000051")

	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	list := func(query string) []string {
		t.Helper()
		rows, err := pool.Query(ctx, query)
		require.NoError(t, err)
		defer rows.Close()
		result := []string{}
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			result = append(result, value)
		}
		require.NoError(t, rows.Err())
		return result
	}
	// column returns the type of the column, whether it may be NULL, and its default
	column := func() []string {
		t.Helper()
		return list(`SELECT data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '-')
			FROM information_schema.columns WHERE table_name = 'transactions' AND column_name = 'no_cdr'`)
	}
	wantColumn := []string{"boolean NO false"}
	marks := func() []string {
		t.Helper()
		return list(`SELECT id || ' ' || no_cdr::text FROM transactions ORDER BY id COLLATE "C"`)
	}
	// kept returns what the migration must leave as it is: the transactions with their
	// stop, their meter stop and their cost, and the CDRs
	kept := func() []string {
		t.Helper()
		return append(
			list(`SELECT id || ' ' || COALESCE(stop_timestamp::text, 'running') || ' ' || COALESCE(meter_stop::text, '-') || ' ' ||
			             COALESCE(cost_incl_vat::text, '-') FROM transactions ORDER BY id COLLATE "C"`),
			list(`SELECT 'cdr ' || transaction_id || ' ' || total_cost_incl_vat::text FROM cdrs ORDER BY ocpi_id COLLATE "C"`)...)
	}

	// 1. before the migration: two ended transactions, one of them with a CDR (a database
	// that made CDRs for the transactions of the past), and a running one
	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, column())
	exec(`INSERT INTO charge_stations (charge_station_id, security_profile, org_id) VALUES ('k7f2.cs001', 1, $1)`, orgId)
	exec(`INSERT INTO transactions (id, charge_station_id, token_uid, token_type, meter_start, meter_stop, start_timestamp, stop_timestamp,
	                                org_id, cost_currency, cost_excl_vat, cost_incl_vat, cost_final, cost_rated_at)
	      VALUES ('tx-ended', 'k7f2.cs001', 'TAG1', 'ISO14443', 100000, 111000, '2026-11-28 09:00:00', '2026-11-28 11:30:00', $1,
	              'EUR', 5.80, 7.02, true, '2026-11-28 11:30:03Z'),
	             ('tx-old', 'k7f2.cs001', 'TAG1', 'ISO14443', 90000, 100000, '2026-11-27 09:00:00', '2026-11-27 10:00:00', $1,
	              NULL, NULL, NULL, NULL, NULL),
	             ('tx-running', 'k7f2.cs001', 'TAG2', 'ISO14443', 111000, NULL, '2026-11-28 12:00:00', NULL, $1,
	              NULL, NULL, NULL, NULL, NULL)`, orgId)
	exec(insertCdr, cdrId, orgId, "CDR-1", "DEBIT", nil, 5.80, 7.02)
	wantKept := []string{
		"tx-ended 2026-11-28 11:30:00 111000 7.0200", "tx-old 2026-11-27 10:00:00 100000 -", "tx-running running - -",
		"cdr tx-ended 7.0200",
	}
	require.Equal(t, wantKept, kept())

	// 2. up: the transactions that have ended are marked, with or without a CDR; the
	// running one is not. Nothing else changes, and no CDR is deleted
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, wantColumn, column())
	assert.Equal(t, []string{"tx-ended true", "tx-old true", "tx-running false"}, marks())
	assert.Equal(t, wantKept, kept())

	// 3. after the migration: the running transaction ends, with a stop that its charge
	// station timed before the migration; a transaction is stored that the manager first
	// hears of when it has ended, long ago; and a new one starts. None of them is marked
	exec(`UPDATE transactions SET stop_timestamp = '2026-11-28 13:00:00', meter_stop = 115000 WHERE id = 'tx-running'`)
	exec(`INSERT INTO transactions (id, charge_station_id, token_uid, token_type, meter_start, meter_stop, start_timestamp, stop_timestamp, org_id)
	      VALUES ('tx-late', 'k7f2.cs001', 'TAG3', 'ISO14443', NULL, 80000, NOW(), '2026-11-20 08:00:00', $1),
	             ('tx-new', 'k7f2.cs001', 'TAG2', 'ISO14443', 115000, NULL, NOW(), NULL, $1)`, orgId)
	wantMarks := []string{"tx-ended true", "tx-late false", "tx-new false", "tx-old true", "tx-running false"}
	assert.Equal(t, wantMarks, marks())

	// 4. up when the column is there already (a migration that is applied by hand): the
	// transactions that have ended since are not marked
	up, err := os.ReadFile("migrations/000051_add_transaction_no_cdr.up.sql")
	require.NoError(t, err)
	exec(string(up))
	assert.Equal(t, wantColumn, column())
	assert.Equal(t, wantMarks, marks())
	wantKept = []string{
		"tx-ended 2026-11-28 11:30:00 111000 7.0200", "tx-late 2026-11-20 08:00:00 80000 -", "tx-new running - -",
		"tx-old 2026-11-27 10:00:00 100000 -", "tx-running 2026-11-28 13:00:00 115000 -",
		"cdr tx-ended 7.0200",
	}
	require.Equal(t, wantKept, kept())

	// 5. down: the mark goes, the transactions and the CDRs stay
	migrateTo(t, migrationConnString, versionBefore)
	assert.Empty(t, column())
	assert.Equal(t, wantKept, kept())

	// 6. up again: the marks are made anew, for every transaction that has ended by now
	migrateTo(t, migrationConnString, versionAfter)
	assert.Equal(t, wantColumn, column())
	assert.Equal(t, []string{"tx-ended true", "tx-late true", "tx-new false", "tx-old true", "tx-running true"}, marks())
	assert.Equal(t, wantKept, kept())
}
