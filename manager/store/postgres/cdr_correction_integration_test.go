// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The tests below correct the CDRs that the generator made, with the tables of
// PostgreSQL: the CDRs of a correction, their events and the cost of the transaction are
// rows of one database transaction, and the row of the CDR that is corrected is never
// written to.

// newCdrCorrectionFixture is the fixture of the CDR generation with the CDR of the worked
// example (5.80 without and 7.02 with VAT), two days later.
func newCdrCorrectionFixture(t *testing.T) (*cdrGenerationFixture, string, *store.Cdr) {
	t.Helper()
	f := newCdrGenerationFixture(t)
	f.generator.Clock = f.clock
	id := f.chargedAndParked(t)
	stored := cdrsOfTransaction(t, tariffSelectionStation, id)
	require.Len(t, stored, 1)
	require.Equal(t, money.Price{ExclVat: 5_8000, InclVat: 7_0200}, stored[0].TotalCost)
	f.events.Take(t)
	f.clock.SetTime(f.at(48 * 60))
	return f, id, stored[0]
}

func cdrRow(t *testing.T, id string) string {
	t.Helper()
	var row string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT c::text FROM cdrs c WHERE id = $1`, id).Scan(&row))
	return row
}

// transactionCostRow returns the cost columns of the row of a transaction.
func transactionCostRow(t *testing.T, transactionId string) string {
	t.Helper()
	var cost string
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT cost_currency || ' ' || cost_excl_vat::text || '/' || cost_incl_vat::text || ' final=' || cost_final::text || ' last=' || last_cost::text
		FROM transactions WHERE id = $1`, transactionId).Scan(&cost))
	return cost
}

// A correction of a CDR of a transaction that the OCPP handlers recorded: the start of
// its idle time is moved, so that all of it is in the grace period. Three rows tell it,
// and the events of the two new ones and of the correction are in the outbox with them.
func TestCdrCorrectionFlow_Rerate(t *testing.T) {
	ctx := context.Background()
	f, id, original := newCdrCorrectionFixture(t)
	before := cdrRow(t, original.Id)
	require.Equal(t, "EUR 5.8000/7.0200 final=true last=7.0200", transactionCostRow(t, id))
	later := ptr(f.at(135))

	result, err := f.generator.Correct(events.WithActor(ctx, "user:alice"), cdrs.CorrectionRequest{
		CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "idle counted too early", IdleStartedAt: &later, Actor: "user:alice",
	})

	require.NoError(t, err)
	assert.Equal(t, money.Price{ExclVat: -2_5000, InclVat: -3_0300}, result.Delta)
	assert.Equal(t, before, cdrRow(t, original.Id), "the row of the CDR that was corrected is as it was")
	stored := cdrsOfTransaction(t, tariffSelectionStation, id)
	require.Len(t, stored, 3)
	assert.Equal(t, original, stored[0])
	credit, debit := stored[1], stored[2]
	assert.Equal(t, result.Credit, credit, "the CDRs of the result are the rows")
	assert.Equal(t, result.Debit, debit)
	assert.Equal(t, store.CdrFinancialTypeCredit, credit.FinancialType)
	assert.Equal(t, &original.Id, credit.CreditReferenceId)
	assert.Equal(t, 0, credit.Revision)
	assert.Equal(t, money.Price{ExclVat: -5_8000, InclVat: -7_0200}, credit.TotalCost)
	assert.Equal(t, money.Price{ExclVat: -2_5000, InclVat: -3_0300}, credit.TotalParkingCost)
	assert.Equal(t, store.CdrFinancialTypeDebit, debit.FinancialType)
	assert.Equal(t, 1, debit.Revision)
	assert.Equal(t, money.Price{ExclVat: 3_3000, InclVat: 3_9900}, debit.TotalCost)
	assert.Equal(t, money.Price{}, debit.TotalParkingCost)
	assert.Equal(t, int64(1500), debit.TotalParkingS)
	assert.Equal(t, testOrgA, debit.OrgId)
	assert.Equal(t, original.Location, debit.Location)
	assert.Equal(t, original.Token, debit.Token)
	assert.Equal(t, original.Tariff, debit.Tariff)
	correction := &store.CdrCorrection{Mode: "rerate", Reason: "idle counted too early", Actor: "user:alice", OriginalCdrId: original.Id, At: f.at(48 * 60)}
	assert.Equal(t, correction, credit.Correction)
	assert.Equal(t, correction, debit.Correction)
	assert.Equal(t, credit.CreatedAt, debit.CreatedAt, "made in one database transaction")

	// the columns that the lists and the exports add up: the three rows come to the new total
	var sum, credits string
	require.NoError(t, testPool.QueryRow(ctx, `
		SELECT sum(total_cost_excl_vat)::text || '/' || sum(total_cost_incl_vat)::text,
		       (count(*) FILTER (WHERE financial_type = 'CREDIT' AND credit_reference_id = $2))::text
		FROM cdrs WHERE transaction_id = $1`, id, original.Id).Scan(&sum, &credits))
	assert.Equal(t, "3.3000/3.9900", sum)
	assert.Equal(t, "1", credits)
	assert.Equal(t, "EUR 3.3000/3.9900 final=true last=3.9900", transactionCostRow(t, id), "the cost of the transaction is that of its new debit CDR")

	// the events, in the org of the CDRs, with the caller as their actor
	emitted := f.events.Take(t)
	require.Equal(t, []string{"cdr.created", "cdr.created", "cdr.corrected"}, eventstest.Types(emitted))
	for _, ev := range emitted {
		assert.Equal(t, testOrgA, ev.OrgId)
		assert.Equal(t, "user:alice", ev.Actor)
	}
	assert.Equal(t, credit.Id, eventstest.Data[events.CdrCreatedData](t, emitted[0]).CdrId)
	assert.Equal(t, money.Price{ExclVat: -5_8000, InclVat: -7_0200}, eventstest.Data[events.CdrCreatedData](t, emitted[0]).TotalCost)
	assert.Equal(t, debit.Id, eventstest.Data[events.CdrCreatedData](t, emitted[1]).CdrId)
	assert.Equal(t, "urn:cpms:"+testOrgA+":cdr/"+original.Id, emitted[2].Subject)
	assert.Equal(t, events.CdrCorrectedData{
		OriginalCdrId: original.Id, CreditCdrId: credit.Id, DebitCdrId: &debit.Id,
		StationKey: tariffSelectionStation, StationId: "cs001", TransactionId: id, Currency: "EUR",
		OriginalTotal: money.Price{ExclVat: 5_8000, InclVat: 7_0200}, NewTotal: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
		Delta: money.Price{ExclVat: -2_5000, InclVat: -3_0300}, Mode: "rerate", Reason: "idle counted too early", Actor: "user:alice",
		Token: events.CdrToken{Uid: "RFID0001", Type: "RFID", ContractId: "ESCPOCRFID0001", CountryCode: "ES", PartyId: "CPO"},
	}, eventstest.Data[events.CdrCorrectedData](t, emitted[2]))
	assert.Zero(t, f.events.Events.OutsideTx())
	requireNoOpenTransaction(t)

	// the CDR was corrected: the next correction is one of the new debit CDR
	_, err = f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "again"})
	var notCorrectable *cdrs.NotCorrectableError
	require.ErrorAs(t, err, &notCorrectable)
	assert.Equal(t, debit.Id, notCorrectable.CurrentCdrId)
	second, err := f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: debit.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "charged by mistake"})
	require.NoError(t, err)
	assert.Nil(t, second.Debit)
	assert.Equal(t, 1, second.Credit.Revision)
	assert.Equal(t, 4, countCdrs(t))
	assert.Equal(t, "EUR 0.0000/0.0000 final=true last=0.0000", transactionCostRow(t, id))
	assert.Equal(t, []string{"cdr.created", "cdr.corrected"}, eventstest.Types(f.events.Take(t)))
	// a sweep leaves a transaction alone whose last correction only took back
	sweeper := &cdrs.Sweeper{Generator: f.generator, Transactions: testStore, Clock: f.clock, Interval: time.Minute}
	require.NoError(t, sweeper.Sweep(ctx))
	assert.Equal(t, 4, countCdrs(t))
	assert.Empty(t, f.events.Take(t))
	requireNoOpenTransaction(t)
}

// failingCostStore is a transaction store that cannot store a cost.
type failingCostStore struct {
	store.TransactionStore
	err error
}

func (s failingCostStore) SetTransactionCost(context.Context, string, string, store.TransactionCost) error {
	return s.err
}

// The CDRs of a correction, their events and the cost of the transaction are stored in
// one database transaction: when one of them cannot be stored, nothing is, and a dry run
// writes nothing at all.
func TestCdrCorrectionFlow_StoredTogether(t *testing.T) {
	ctx := context.Background()
	f, id, original := newCdrCorrectionFixture(t)
	storeErr := errors.New("the store is down")
	req := cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "no parking fee", Parking: &cdrs.ManualComponent{}}
	requireNothingStored := func(t *testing.T) {
		t.Helper()
		assert.Equal(t, 1, countCdrs(t))
		assert.Equal(t, "EUR 5.8000/7.0200 final=true last=7.0200", transactionCostRow(t, id))
		assert.Empty(t, f.events.Take(t))
		requireNoOpenTransaction(t)
	}

	// a dry run
	dry := req
	dry.DryRun = true
	tried, err := f.generator.Correct(ctx, dry)
	require.NoError(t, err)
	assert.Equal(t, money.Price{ExclVat: 3_3000, InclVat: 3_9900}, tried.Debit.TotalCost)
	assert.Empty(t, tried.Debit.Id)
	requireNothingStored(t)

	// the cost of the transaction fails after the events and the two CDRs were written
	f.service.Transactions = failingCostStore{TransactionStore: testStore, err: storeErr}
	_, err = f.generator.Correct(ctx, req)
	require.ErrorIs(t, err, storeErr)
	requireNothingStored(t)
	f.service.Transactions = testStore

	// the events cannot be stored
	f.events.Events.Err = storeErr
	_, err = f.generator.Correct(ctx, req)
	require.ErrorIs(t, err, storeErr)
	f.events.Events.Err = nil
	requireNothingStored(t)

	// the commit fails
	f.events.Tx.CommitErr = storeErr
	_, err = f.generator.Correct(ctx, req)
	require.ErrorIs(t, err, storeErr)
	f.events.Tx.CommitErr = nil
	requireNothingStored(t)

	// and then it works, with nothing left over of the attempts
	done, err := f.generator.Correct(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, 3, countCdrs(t))
	assert.Equal(t, 1, done.Debit.Revision)
	assert.Equal(t, "EUR 3.3000/3.9900 final=true last=3.9900", transactionCostRow(t, id))
	assert.Len(t, f.events.Take(t), 3)
	requireNoOpenTransaction(t)
}

// Of the callers that correct a CDR at the same time one is stored: the others are told
// that the CDR was corrected, with the CDR that can be corrected now, and leave no row
// and no event.
func TestCdrCorrectionFlow_Concurrent(t *testing.T) {
	ctx := context.Background()
	f, id, original := newCdrCorrectionFixture(t)

	const callers = 8
	var wg sync.WaitGroup
	results := make([]*cdrs.CorrectionResult, callers)
	errs := make([]error, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = f.generator.Correct(ctx, cdrs.CorrectionRequest{
				CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "at the same time",
				Parking: &cdrs.ManualComponent{ExclVat: money.Amount(i) * 1_0000},
			})
		}(i)
	}
	close(start)
	wg.Wait()

	var won *cdrs.CorrectionResult
	for i, err := range errs {
		if err == nil {
			require.Nil(t, won, "one correction is stored")
			won = results[i]
		}
	}
	require.NotNil(t, won)
	for _, err := range errs {
		if err == nil {
			continue
		}
		require.ErrorIs(t, err, store.ErrInvalidState)
		var notCorrectable *cdrs.NotCorrectableError
		require.ErrorAs(t, err, &notCorrectable)
		assert.Equal(t, &cdrs.NotCorrectableError{CdrId: original.Id, Corrected: true, CurrentCdrId: won.Debit.Id}, notCorrectable)
	}
	stored := cdrsOfTransaction(t, tariffSelectionStation, id)
	require.Len(t, stored, 3)
	assert.Equal(t, []*store.Cdr{original, won.Credit, won.Debit}, stored)
	transaction, err := testStore.FindTransaction(ctx, tariffSelectionStation, id)
	require.NoError(t, err)
	assert.Equal(t, won.Debit.TotalCost, transaction.Cost.Total, "the cost of the correction that was stored")
	emitted := f.events.Take(t)
	require.Equal(t, []string{"cdr.created", "cdr.created", "cdr.corrected"}, eventstest.Types(emitted))
	assert.Equal(t, won.Debit.Id, *eventstest.Data[events.CdrCorrectedData](t, emitted[2]).DebitCdrId)
	requireNoOpenTransaction(t)
}
