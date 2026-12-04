// SPDX-License-Identifier: Apache-2.0

package cdrs_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/cdrs"
	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/events/eventstest"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/rating"
	"github.com/thoughtworks/maeve-csms/manager/sessions"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/tariffs"
	"github.com/thoughtworks/maeve-csms/manager/tenancy"
)

// correctionTime is the time of the manager when the corrections of these tests are made:
// two days after the sessions.
var correctionTime = sessionStart.Add(48 * time.Hour)

// energyWithVatVersion is a tariff version with energy at 0.30 per kWh and VAT 21%: the
// parking tariff of the fixture without its parking fee. The session of the worked
// example costs 3.30 without and 3.99 with VAT with it.
func energyWithVatVersion(t *testing.T) *store.TariffVersion {
	t.Helper()
	vat := money.Percent(2100)
	v := &store.TariffVersion{Currency: "EUR", CreatedBy: "user:bob", Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
		{Type: store.PriceComponentEnergy, Price: amount(t, "0.30"), Vat: &vat, StepSize: 1},
	}}}}
	require.Empty(t, tariffs.Validate(v))
	return v
}

// workedExample is a fixture with the CDR of the worked example, 5.80 without and 7.02
// with VAT, of which 2.50 and 3.03 are for parking, at the time of the corrections.
func workedExample(t *testing.T) (*fixture, *store.Cdr) {
	t.Helper()
	f := newFixture(t)
	f.chargeAndPark(t, "tx-1")
	original := f.generate(t, testStation, "tx-1")
	require.Equal(t, price(t, "5.80", "7.02"), original.TotalCost)
	f.events.Take(t)
	f.clock.SetTime(correctionTime)
	return f, original
}

// withoutParkingFee gives the parking tariff of the fixture a second version, which has
// no parking fee.
func (f *fixture) withoutParkingFee(t *testing.T) {
	t.Helper()
	require.NoError(t, f.engine.AddTariffVersion(context.Background(), f.parking.Id, 1, energyWithVatVersion(t)))
}

func (f *fixture) correct(t *testing.T, req cdrs.CorrectionRequest) *cdrs.CorrectionResult {
	t.Helper()
	result, err := f.generator.Correct(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

// refused returns the fields that a correction is refused for.
func (f *fixture) refused(t *testing.T, req cdrs.CorrectionRequest) cdrs.ValidationErrors {
	t.Helper()
	result, err := f.generator.Correct(context.Background(), req)
	require.Error(t, err)
	assert.Nil(t, result)
	var invalid cdrs.ValidationErrors
	require.ErrorAs(t, err, &invalid, "%v", err)
	return invalid
}

func fields(invalid cdrs.ValidationErrors) []string {
	names := make([]string, len(invalid))
	for i, v := range invalid {
		names[i] = v.Field
	}
	return names
}

func ids(stored []*store.Cdr) []string {
	result := make([]string, len(stored))
	for i, cdr := range stored {
		result[i] = cdr.Id
	}
	return result
}

// requireSameCdr compares two CDRs, with their JSON documents and their tariff versions
// compared as JSON: a store may read them back with another layout.
func requireSameCdr(t *testing.T, want, got *store.Cdr) {
	t.Helper()
	require.NotNil(t, got)
	w, g := *want, *got
	for _, documents := range [][2]*json.RawMessage{
		{&w.ChargingPeriods, &g.ChargingPeriods}, {&w.PriceBreakdown, &g.PriceBreakdown}, {&w.RatingInput, &g.RatingInput},
	} {
		require.JSONEq(t, string(*documents[0]), string(*documents[1]))
		*documents[0], *documents[1] = nil, nil
	}
	wantTariff, err := json.Marshal(w.Tariff)
	require.NoError(t, err)
	gotTariff, err := json.Marshal(g.Tariff)
	require.NoError(t, err)
	require.JSONEq(t, string(wantTariff), string(gotTariff))
	w.Tariff, g.Tariff = nil, nil
	require.Equal(t, w, g)
}

// The correction of the worked example: its parking fee is taken off by rating the
// session again with a version of its tariff that has none. The CDR stays as it is; a
// credit CDR takes it back and a new debit CDR charges the session again.
func TestCorrectByRatingWithAnotherTariffVersion(t *testing.T) {
	ctx := context.Background()
	f, original := workedExample(t)
	f.withoutParkingFee(t)
	before := *original

	result := f.correct(t, cdrs.CorrectionRequest{
		CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "  the parking fee does not apply  ", TariffVersion: ptr(2), Actor: "user:alice",
	})

	credit, debit := result.Credit, result.Debit
	require.NotNil(t, credit)
	require.NotNil(t, debit)
	assert.Equal(t, original, result.Original)
	assert.Equal(t, price(t, "-2.50", "-3.03"), result.Delta)
	correction := &store.CdrCorrection{
		Mode: "rerate", Reason: "the parking fee does not apply", Actor: "user:alice", OriginalCdrId: original.Id, At: correctionTime,
	}

	// the CDR that was corrected is as it was
	stored, err := f.engine.LookupCdr(ctx, original.Id)
	require.NoError(t, err)
	requireSameCdr(t, &before, stored)

	// the credit CDR: the CDR with the other sign, and what happened as it was
	assert.Len(t, credit.Id, 36)
	assert.NotEqual(t, original.Id, credit.Id)
	assert.Equal(t, strings.ReplaceAll(credit.Id, "-", ""), credit.OcpiId)
	assert.Equal(t, store.CdrFinancialTypeCredit, credit.FinancialType)
	assert.Equal(t, &original.Id, credit.CreditReferenceId)
	assert.Equal(t, 0, credit.Revision)
	assert.Equal(t, correctionTime, credit.CreatedAt)
	assert.Equal(t, correction, credit.Correction)
	assert.Equal(t, price(t, "-5.80", "-7.02"), credit.TotalCost)
	assert.Equal(t, price(t, "-3.30", "-3.99"), credit.TotalEnergyCost)
	assert.Equal(t, price(t, "-2.50", "-3.03"), credit.TotalParkingCost)
	assert.Equal(t, money.Price{}, credit.TotalFixedCost)
	assert.Equal(t, money.Price{}, credit.TotalTimeCost)
	creditBreakdown, originalBreakdown := breakdown(t, credit), breakdown(t, original)
	assert.Equal(t, price(t, "-5.80", "-7.02"), creditBreakdown.Total)
	assert.Equal(t, price(t, "-3.30", "-3.99"), creditBreakdown.Energy.Cost)
	assert.Equal(t, price(t, "-2.50", "-3.03"), creditBreakdown.Parking.Cost)
	creditBreakdown.Total, creditBreakdown.Energy.Cost, creditBreakdown.Parking.Cost = originalBreakdown.Total, originalBreakdown.Energy.Cost, originalBreakdown.Parking.Cost
	assert.Equal(t, originalBreakdown, creditBreakdown, "the quantities, the minutes and the steps are those of the CDR")
	// everything else is the CDR
	same := *credit
	same.Id, same.OcpiId, same.CreatedAt, same.FinancialType, same.CreditReferenceId, same.Correction = original.Id, original.OcpiId, original.CreatedAt, original.FinancialType, nil, nil
	same.TotalCost, same.TotalEnergyCost, same.TotalParkingCost, same.PriceBreakdown = original.TotalCost, original.TotalEnergyCost, original.TotalParkingCost, original.PriceBreakdown
	requireSameCdr(t, original, &same)

	// the new debit CDR: the session with the other tariff version
	assert.Len(t, debit.Id, 36)
	assert.NotEqual(t, credit.Id, debit.Id)
	assert.Equal(t, strings.ReplaceAll(debit.Id, "-", ""), debit.OcpiId)
	assert.Equal(t, store.CdrFinancialTypeDebit, debit.FinancialType)
	assert.Nil(t, debit.CreditReferenceId)
	assert.Equal(t, 1, debit.Revision)
	assert.Equal(t, correctionTime, debit.CreatedAt)
	assert.Equal(t, correction, debit.Correction)
	assert.Equal(t, price(t, "3.30", "3.99"), debit.TotalCost)
	assert.Equal(t, price(t, "3.30", "3.99"), debit.TotalEnergyCost)
	assert.Equal(t, money.Price{}, debit.TotalParkingCost)
	assert.Equal(t, money.Price{}, debit.TotalFixedCost)
	assert.Equal(t, money.Price{}, debit.TotalTimeCost)
	assert.Equal(t, price(t, "3.30", "3.99"), breakdown(t, debit).Total)
	assert.Equal(t, rating.TimeBreakdown{TotalS: 6000, Minutes: 100}, breakdown(t, debit).Parking, "nothing of the idle time is charged")
	assert.Equal(t, int64(11000), debit.TotalEnergyWh)
	assert.Equal(t, int64(9600), debit.TotalTimeS)
	assert.Equal(t, int64(3600), debit.TotalChargingS)
	assert.Equal(t, int64(6000), debit.TotalParkingS)
	assert.Equal(t, []rating.ChargingPeriod{
		{StartDateTime: minute(0), TariffId: f.parking.Id, Dimensions: []rating.Dimension{
			{Type: rating.DimensionEnergy, Volume: 11}, {Type: rating.DimensionTime, Volume: 1}}},
		{StartDateTime: minute(60), TariffId: f.parking.Id, Dimensions: []rating.Dimension{{Type: rating.DimensionParkingTime, Volume: 1.6667}}},
	}, periods(t, debit))
	assert.Equal(t, ratingInput(t, original), ratingInput(t, debit), "rated from what the CDR was rated from")
	// the tariff version that it was rated with, as it is
	assert.Equal(t, &f.parking.Id, debit.TariffId)
	assert.Equal(t, ptr(2), debit.TariffVersion)
	assert.Equal(t, ptr("connector"), debit.TariffSource, "the tariff is the one that the session started under")
	version, err := f.engine.LookupTariffVersion(ctx, f.parking.Id, 2)
	require.NoError(t, err)
	require.NotNil(t, debit.Tariff)
	assert.Equal(t, version.Elements, debit.Tariff.Elements)
	assert.Equal(t, f.parking.Id, debit.Tariff.TariffId)
	assert.Equal(t, 2, debit.Tariff.Version)
	assert.Equal(t, "user:bob", debit.Tariff.CreatedBy)
	assert.Equal(t, version.CreatedAt, debit.Tariff.CreatedAt)
	// the place, the token and the meter as the CDR recorded them
	assert.Equal(t, original.Location, debit.Location)
	assert.Equal(t, original.LocationId, debit.LocationId)
	assert.Equal(t, original.EvseUid, debit.EvseUid)
	assert.Equal(t, original.ConnectorUid, debit.ConnectorUid)
	assert.Equal(t, original.PartyRef, debit.PartyRef)
	assert.Equal(t, original.CountryCode, debit.CountryCode)
	assert.Equal(t, original.PartyId, debit.PartyId)
	assert.Equal(t, original.Token, debit.Token)
	assert.Equal(t, original.AuthMethod, debit.AuthMethod)
	assert.Equal(t, original.MeterId, debit.MeterId)
	assert.Equal(t, original.MeterStartWh, debit.MeterStartWh)
	assert.Equal(t, original.MeterStopWh, debit.MeterStopWh)
	assert.Equal(t, original.StartDateTime, debit.StartDateTime)
	assert.Equal(t, original.EndDateTime, debit.EndDateTime)
	assert.Equal(t, testOrg, debit.OrgId)
	assert.False(t, debit.Unpriced)
	assert.Nil(t, debit.Remark)

	// the three CDRs of the transaction, as they are stored
	chain := f.cdrsOf(t, testStation, "tx-1")
	require.Len(t, chain, 3)
	assert.Equal(t, []string{original.Id, credit.Id, debit.Id}, ids(chain))
	assert.Equal(t, credit, chain[1])
	assert.Equal(t, debit, chain[2])

	// the cost of the transaction is that of its new debit CDR
	transaction := f.transaction(t, testStation, "tx-1")
	assert.Equal(t, &store.TransactionCost{Currency: "EUR", Total: price(t, "3.30", "3.99"), Final: true, RatedAt: correctionTime}, transaction.Cost)
	assert.Equal(t, ptr(3.99), transaction.LastCost)

	// the events, in the org of the CDRs: the two new CDRs, then the correction
	emitted := f.events.Take(t)
	require.Equal(t, []string{"cdr.created", "cdr.created", "cdr.corrected"}, eventstest.Types(emitted))
	for _, ev := range emitted {
		assert.Equal(t, testOrg, ev.OrgId)
		assert.Equal(t, correctionTime, ev.Time)
	}
	assert.Equal(t, "urn:cpms:"+testOrg+":cdr/"+credit.Id, emitted[0].Subject)
	assert.Equal(t, "urn:cpms:"+testOrg+":cdr/"+debit.Id, emitted[1].Subject)
	assert.Equal(t, "urn:cpms:"+testOrg+":cdr/"+original.Id, emitted[2].Subject, "the correction is about the CDR that was corrected")
	token := events.CdrToken{Uid: testToken, Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"}
	created := events.CdrCreatedData{
		CdrId: credit.Id, OcpiId: credit.OcpiId, Revision: 0, FinancialType: "CREDIT", CreditReferenceId: &original.Id,
		PartyRef: ptr("party-a"), CountryCode: ptr("ES"), PartyId: ptr("CCM"),
		StationKey: testStation, StationId: "CP001", TransactionId: "tx-1",
		LocationId: &f.site.Id, EvseUid: &f.evse.Id,
		StartDateTime: sessionStart, EndDateTime: minute(160), Token: token,
		Currency: "EUR", TotalCost: price(t, "-5.80", "-7.02"), TotalEnergyKwh: 11, TotalParkingTimeH: 1.6667,
	}
	assert.Equal(t, created, eventstest.Data[events.CdrCreatedData](t, emitted[0]))
	created.CdrId, created.OcpiId, created.Revision, created.FinancialType, created.CreditReferenceId = debit.Id, debit.OcpiId, 1, "DEBIT", nil
	created.TotalCost = price(t, "3.30", "3.99")
	assert.Equal(t, created, eventstest.Data[events.CdrCreatedData](t, emitted[1]))
	assert.Equal(t, events.CdrCorrectedData{
		OriginalCdrId: original.Id, CreditCdrId: credit.Id, DebitCdrId: &debit.Id,
		StationKey: testStation, StationId: "CP001", TransactionId: "tx-1", Currency: "EUR",
		OriginalTotal: price(t, "5.80", "7.02"), NewTotal: price(t, "3.30", "3.99"), Delta: price(t, "-2.50", "-3.03"),
		Mode: "rerate", Reason: "the parking fee does not apply", Actor: "user:alice", Token: token,
	}, eventstest.Data[events.CdrCorrectedData](t, emitted[2]))
	assert.JSONEq(t, `{"excl_vat":-2.5,"incl_vat":-3.03}`, string(jsonField(t, emitted[2].Data, "delta")))
}

// A CDR with every part of a price: a start fee, energy, charging time and parking time,
// and what a maximum price took off. The credit CDR has each of them with the other sign,
// and a rerate gives the new debit CDR each of them anew.
func TestCorrectACdrWithEveryPartOfAPrice(t *testing.T) {
	f := newFixture(t)
	vat := money.Percent(2100)
	components := func(start, perKWh, perHour string) []store.PriceComponent {
		return []store.PriceComponent{
			{Type: store.PriceComponentFlat, Price: amount(t, start), Vat: &vat, StepSize: 1},
			{Type: store.PriceComponentEnergy, Price: amount(t, perKWh), Vat: &vat, StepSize: 1},
			{Type: store.PriceComponentTime, Price: amount(t, perHour), Vat: &vat, StepSize: 60},
			{Type: store.PriceComponentParkingTime, Vat: &vat, StepSize: 900, GracePeriodS: ptr(int32(1800)), PricePerStep: ptr(amount(t, "0.50"))},
		}
	}
	// start 1.00, energy 3.30, an hour of charging 2.00, parking 2.50: 8.80, held to 8.00
	capped := &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
		MaxPrice: &money.Price{ExclVat: amount(t, "8.00"), InclVat: amount(t, "9.68")},
		Elements: []store.TariffElement{{PriceComponents: components("1.00", "0.30", "2.00")}}}
	require.Empty(t, tariffs.Validate(capped))
	tariff := f.tariff(t, "Every part", capped)
	// its second version has no maximum price, and other prices for the start, the energy
	// and the charging time
	uncapped := &store.TariffVersion{Currency: "EUR", CreatedBy: "user:alice",
		Elements: []store.TariffElement{{PriceComponents: components("1.50", "0.40", "3.00")}}}
	require.Empty(t, tariffs.Validate(uncapped))
	require.NoError(t, f.engine.AddTariffVersion(context.Background(), tariff.Id, 1, uncapped))
	f.start(t, testStation, "tx-1", 1, tariff, 1)
	f.readings(t, testStation, "tx-1", 30, 5500, 60, 11000, 90, 11000, 120, 11000)
	f.stop(t, testStation, "tx-1", 160, 11000)
	original := f.generate(t, testStation, "tx-1")
	require.Equal(t, price(t, "8.00", "9.68"), original.TotalCost)
	require.Equal(t, price(t, "1.00", "1.21"), original.TotalFixedCost)
	require.Equal(t, price(t, "2.00", "2.42"), original.TotalTimeCost)
	require.Equal(t, &money.Price{ExclVat: amount(t, "-0.80"), InclVat: amount(t, "-0.97")}, breakdown(t, original).Adjustment)

	result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the new prices"})

	credit, debit := result.Credit, result.Debit
	assert.Equal(t, price(t, "-8.00", "-9.68"), credit.TotalCost)
	assert.Equal(t, price(t, "-1.00", "-1.21"), credit.TotalFixedCost)
	assert.Equal(t, price(t, "-3.30", "-3.99"), credit.TotalEnergyCost)
	assert.Equal(t, price(t, "-2.00", "-2.42"), credit.TotalTimeCost)
	assert.Equal(t, price(t, "-2.50", "-3.03"), credit.TotalParkingCost)
	b := breakdown(t, credit)
	assert.Equal(t, price(t, "-1.00", "-1.21"), b.Flat)
	assert.Equal(t, price(t, "-3.30", "-3.99"), b.Energy.Cost)
	assert.Equal(t, price(t, "-2.00", "-2.42"), b.Time.Cost)
	assert.Equal(t, price(t, "-2.50", "-3.03"), b.Parking.Cost)
	assert.Equal(t, &money.Price{ExclVat: amount(t, "0.80"), InclVat: amount(t, "0.97")}, b.Adjustment)
	assert.True(t, b.MaxPriceApplied)
	assert.Equal(t, price(t, "-8.00", "-9.68"), b.Total)
	assert.Equal(t, int64(60), b.Time.Steps, "what happened is as it was")
	// the CDR and its credit CDR add up to nothing, part by part
	for name, parts := range map[string][2]money.Price{
		"total": {original.TotalCost, credit.TotalCost}, "fixed": {original.TotalFixedCost, credit.TotalFixedCost},
		"energy": {original.TotalEnergyCost, credit.TotalEnergyCost}, "time": {original.TotalTimeCost, credit.TotalTimeCost},
		"parking": {original.TotalParkingCost, credit.TotalParkingCost},
	} {
		assert.Zero(t, parts[0].ExclVat+parts[1].ExclVat, name)
		assert.Zero(t, parts[0].InclVat+parts[1].InclVat, name)
	}

	// rated again with the current version: 1.50 + 4.40 + 3.00 + 2.50, and no maximum
	assert.Equal(t, ptr(2), debit.TariffVersion)
	assert.Equal(t, price(t, "11.40", "13.80"), debit.TotalCost)
	assert.Equal(t, price(t, "1.50", "1.82"), debit.TotalFixedCost)
	assert.Equal(t, price(t, "4.40", "5.32"), debit.TotalEnergyCost)
	assert.Equal(t, price(t, "3.00", "3.63"), debit.TotalTimeCost)
	assert.Equal(t, price(t, "2.50", "3.03"), debit.TotalParkingCost)
	assert.Nil(t, breakdown(t, debit).Adjustment)
	assert.False(t, breakdown(t, debit).MaxPriceApplied)
	assert.Equal(t, price(t, "3.40", "4.12"), result.Delta)
}

// A CDR with the last revision that there is cannot get a new debit CDR, not even to try
// it: what the store would refuse is not answered as a correction.
func TestCorrectACdrWithTheLastRevision(t *testing.T) {
	ctx := context.Background()
	f, original := workedExample(t)
	last := *original
	last.Id, last.OcpiId, last.TransactionId, last.Revision = "", "", "tx-last", math.MaxInt32
	require.NoError(t, f.engine.CreateCdr(ctx, &last))

	for _, dryRun := range []bool{true, false} {
		result, err := f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: last.Id, Mode: cdrs.CorrectionManual, Reason: "one more",
			Parking: &cdrs.ManualComponent{}, DryRun: dryRun})
		require.ErrorContains(t, err, "is not a revision number")
		assert.Nil(t, result)
	}
	assert.Len(t, f.cdrsOf(t, testStation, "tx-last"), 1)
	assert.Empty(t, f.events.Take(t))
	// it can still be taken back
	result := f.correct(t, cdrs.CorrectionRequest{CdrId: last.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "taken back"})
	assert.Equal(t, math.MaxInt32, result.Credit.Revision)
}

// The start of the idle time of a session can be put right: the session is rated again
// with it. Idle time that starts 25 minutes before the end is all in the grace period of
// 30 minutes.
func TestCorrectByRatingWithAnotherStartOfTheIdleTime(t *testing.T) {
	t.Run("a later start", func(t *testing.T) {
		f, original := workedExample(t)
		later := ptr(minute(135))

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "idle counted too early", IdleStartedAt: &later})

		debit := result.Debit
		assert.Equal(t, price(t, "3.30", "3.99"), debit.TotalCost)
		assert.Equal(t, money.Price{}, debit.TotalParkingCost)
		assert.Equal(t, price(t, "-2.50", "-3.03"), result.Delta)
		assert.Equal(t, rating.TimeBreakdown{TotalS: 1500, GraceS: 1500, Minutes: 25}, breakdown(t, debit).Parking)
		assert.Equal(t, int64(8100), debit.TotalChargingS)
		assert.Equal(t, int64(1500), debit.TotalParkingS)
		assert.Equal(t, int64(9600), debit.TotalTimeS)
		assert.Equal(t, ptr(minute(135)), ratingInput(t, debit).IdleStartedAt, "what the new CDR was rated from")
		assert.Equal(t, ptr(minute(60)), ratingInput(t, original).IdleStartedAt)
		// the tariff version of the CDR, which is still the current one
		assert.Equal(t, ptr(1), debit.TariffVersion)
		assert.Equal(t, original.Tariff, debit.Tariff)
		assert.Equal(t, price(t, "-5.80", "-7.02"), result.Credit.TotalCost)
		assert.Equal(t, int64(6000), result.Credit.TotalParkingS, "the credit CDR is the CDR that is taken back")
	})

	t.Run("no idle time", func(t *testing.T) {
		f, original := workedExample(t)
		var never *time.Time

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the car charged to the end", IdleStartedAt: &never})

		debit := result.Debit
		assert.Equal(t, price(t, "3.30", "3.99"), debit.TotalCost)
		assert.Equal(t, rating.TimeBreakdown{}, breakdown(t, debit).Parking)
		assert.Equal(t, int64(9600), debit.TotalChargingS)
		assert.Zero(t, debit.TotalParkingS)
		assert.Nil(t, ratingInput(t, debit).IdleStartedAt)
	})

	t.Run("an earlier start", func(t *testing.T) {
		f, original := workedExample(t)
		earlier := ptr(minute(30))

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "idle counted too late", IdleStartedAt: &earlier})

		// 130 minutes idle, 100 of them after the grace period: 7 steps of 0.50
		assert.Equal(t, price(t, "3.50", "4.24"), result.Debit.TotalParkingCost)
		assert.Equal(t, price(t, "6.80", "8.23"), result.Debit.TotalCost)
		assert.Equal(t, price(t, "1.00", "1.21"), result.Delta)
	})

	t.Run("at the start and at the end of the session", func(t *testing.T) {
		for name, at := range map[string]time.Time{"start": minute(0), "end": minute(160)} {
			f, original := workedExample(t)
			result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "moved", IdleStartedAt: ptr(&at)})
			assert.Equal(t, &at, ratingInput(t, result.Debit).IdleStartedAt, name)
		}
	})

	t.Run("not a moment of the session", func(t *testing.T) {
		f, original := workedExample(t)
		for name, at := range map[string]time.Time{"before its start": minute(0).Add(-time.Second), "after its end": minute(160).Add(time.Second)} {
			invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "moved", IdleStartedAt: ptr(&at)})
			require.Equal(t, []string{"idleStartedAt"}, fields(invalid), name)
			assert.Equal(t, "must be a moment of the session, from 2026-10-01T10:00:00Z to 2026-10-01T12:40:00Z", invalid[0].Reason)
		}
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
		assert.Empty(t, f.events.Take(t))
	})
}

// A rerate that names no tariff rates with the tariff of the CDR as it is now: its
// current version. One that names only a version rates with that version of the tariff
// of the CDR.
func TestCorrectByRatingWithTheTariffOfTheCdr(t *testing.T) {
	t.Run("its current version", func(t *testing.T) {
		f, original := workedExample(t)
		f.withoutParkingFee(t)

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the tariff was wrong"})

		assert.Equal(t, ptr(2), result.Debit.TariffVersion)
		assert.Equal(t, price(t, "3.30", "3.99"), result.Debit.TotalCost)
		assert.Equal(t, ptr("connector"), result.Debit.TariffSource)
	})

	t.Run("a version of it, also an old one", func(t *testing.T) {
		f, original := workedExample(t)
		f.withoutParkingFee(t)
		rerated := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the tariff was wrong"}).Debit

		// back to the version of the session: the correction is undone
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: rerated.Id, Mode: cdrs.CorrectionRerate, Reason: "it was right after all", TariffVersion: ptr(1)})

		assert.Equal(t, ptr(1), result.Debit.TariffVersion)
		assert.Equal(t, price(t, "5.80", "7.02"), result.Debit.TotalCost)
		assert.Equal(t, price(t, "2.50", "3.03"), result.Delta)
		assert.Equal(t, 2, result.Debit.Revision)
		requireSameCdr(t, &store.Cdr{PriceBreakdown: original.PriceBreakdown, ChargingPeriods: original.ChargingPeriods, RatingInput: original.RatingInput},
			&store.Cdr{PriceBreakdown: result.Debit.PriceBreakdown, ChargingPeriods: result.Debit.ChargingPeriods, RatingInput: result.Debit.RatingInput})
	})

	t.Run("a tariff that was deleted since", func(t *testing.T) {
		f, original := workedExample(t)
		f.withoutParkingFee(t)
		require.NoError(t, f.engine.DeleteTariff(context.Background(), f.parking.Id))

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the tariff was wrong"})

		assert.Equal(t, ptr(2), result.Debit.TariffVersion, "its versions are still there")
	})

	t.Run("the price of the manager for sessions without a tariff, as the CDR recorded it", func(t *testing.T) {
		f := newFixture(t)
		f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.25")}
		f.start(t, testStation, "tx-1", 1, nil, 0)
		f.stop(t, testStation, "tx-1", 60, 11000)
		original := f.generate(t, testStation, "tx-1")
		require.Equal(t, price(t, "2.75", "2.75"), original.TotalCost)
		// the price of the manager has changed since
		f.service.Fallback = &sessions.FallbackTariff{Currency: "EUR", PricePerKwh: amount(t, "0.99")}

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "rated again"})

		assert.Equal(t, price(t, "2.75", "2.75"), result.Debit.TotalCost)
		assert.Nil(t, result.Debit.TariffId)
		assert.Nil(t, result.Debit.TariffVersion)
		assert.Equal(t, original.Tariff, result.Debit.Tariff)
		assert.Equal(t, original.TariffSource, result.Debit.TariffSource)
		assert.Equal(t, money.Price{}, result.Delta)

		// such a price has no versions
		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: result.Debit.Id, Mode: cdrs.CorrectionRerate, Reason: "rated again", TariffVersion: ptr(1)})
		assert.Equal(t, cdrs.ValidationErrors{{Field: "tariffVersion", Reason: "needs a tariffId: the CDR has no tariff"}}, invalid)
	})
}

// A rerate can name another tariff of the org of the CDR, in any of its versions.
func TestCorrectByRatingWithAnotherTariff(t *testing.T) {
	ctx := context.Background()

	t.Run("its current version, or the version that is named", func(t *testing.T) {
		f, original := workedExample(t)
		other := f.tariff(t, "Energy only", energyVersion(t, "0.50"))
		require.NoError(t, f.engine.AddTariffVersion(ctx, other.Id, 1, energyVersion(t, "0.40")))

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the wrong tariff", TariffId: ptr(strings.ToUpper(other.Id))})

		debit := result.Debit
		assert.Equal(t, &other.Id, debit.TariffId, "the id of the tariff as it is stored")
		assert.Equal(t, ptr(2), debit.TariffVersion)
		assert.Equal(t, price(t, "4.40", "4.40"), debit.TotalCost)
		assert.Equal(t, price(t, "4.40", "4.40"), debit.TotalEnergyCost)
		assert.Equal(t, money.Price{}, debit.TotalParkingCost)
		assert.Equal(t, ptr(cdrs.TariffSourceCorrection), debit.TariffSource, "no rule of the start of the session chose this tariff")
		assert.Equal(t, other.Id, periods(t, debit)[0].TariffId)
		assert.Equal(t, ptr("connector"), result.Credit.TariffSource)
		assert.Equal(t, &f.parking.Id, result.Credit.TariffId)

		result = f.correct(t, cdrs.CorrectionRequest{CdrId: debit.Id, Mode: cdrs.CorrectionRerate, Reason: "its first version", TariffId: &other.Id, TariffVersion: ptr(1)})
		assert.Equal(t, ptr(1), result.Debit.TariffVersion)
		assert.Equal(t, price(t, "5.50", "5.50"), result.Debit.TotalCost)
		assert.Equal(t, ptr(cdrs.TariffSourceCorrection), result.Debit.TariffSource, "the source of the CDR that is corrected")
	})

	t.Run("a tariff that the org of the CDR does not have", func(t *testing.T) {
		f, original := workedExample(t)
		foreign := &store.Tariff{OrgId: otherOrg, PartyRef: "party-b", Name: "Of another org"}
		require.NoError(t, f.engine.CreateTariff(ctx, foreign, energyVersion(t, "0.01")))
		for name, tariffId := range map[string]string{
			"of another org": foreign.Id, "unknown": "0193b2c6-0000-7000-8000-00000000dead", "not an id": "tariff-1",
		} {
			invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the wrong tariff", TariffId: &tariffId})
			assert.Equal(t, cdrs.ValidationErrors{{Field: "tariffId", Reason: "is not a tariff of the org of the CDR"}}, invalid, name)
		}
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
	})

	t.Run("a version that the tariff does not have", func(t *testing.T) {
		f, original := workedExample(t)
		for _, version := range []int{0, 2, -1} {
			invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the wrong version", TariffVersion: &version})
			require.Equal(t, []string{"tariffVersion"}, fields(invalid), "version %d", version)
		}
		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the wrong version", TariffVersion: ptr(2)})
		assert.Equal(t, "the tariff has no version 2", invalid[0].Reason)
	})

	t.Run("a tariff in another currency", func(t *testing.T) {
		f, original := workedExample(t)
		kronor := energyVersion(t, "3.00")
		kronor.Currency = "SEK"
		other := f.tariff(t, "In kronor", kronor)

		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the wrong tariff", TariffId: &other.Id})

		assert.Equal(t, cdrs.ValidationErrors{{Field: "tariffId", Reason: "the tariff is in SEK, the CDR in EUR"}}, invalid)
	})

	t.Run("a tariff with a price that the cost of a transaction cannot hold", func(t *testing.T) {
		f, original := workedExample(t)
		// 11 kWh at this price is the limit of a cost, to the cent
		absurd := f.tariff(t, "Absurd", energyVersion(t, "9090909.0909"))
		require.NoError(t, f.engine.AddTariffVersion(context.Background(), absurd.Id, 1, energyVersion(t, "9090909.09")))

		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the wrong tariff", TariffId: &absurd.Id, TariffVersion: ptr(1)})

		assert.Equal(t, cdrs.ValidationErrors{{Field: "tariffId", Reason: "the new total 100000000.0000 is not an amount from 0 to below 100000000.0000"}}, invalid)
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
		// a cent less is a cost
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the wrong tariff", TariffId: &absurd.Id})
		assert.Equal(t, price(t, "99999999.99", "99999999.99"), result.Debit.TotalCost)
	})

	t.Run("the tariff of the CDR is gone", func(t *testing.T) {
		f, original := workedExample(t)
		f.service.Tariffs = goneTariffs{TariffStore: f.engine}

		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "rated again"})

		assert.Equal(t, cdrs.ValidationErrors{{Field: "tariffId", Reason: "is required: the tariff of the CDR does not exist any more"}}, invalid)
	})
}

// goneTariffs is a tariff store that has no tariff any more.
type goneTariffs struct {
	store.TariffStore
}

func (goneTariffs) LookupTariff(context.Context, string) (*store.Tariff, error) {
	return nil, nil
}

// A CDR without a price says what happened at no cost. A rerate gives it a price, with
// the tariff that it names: there is none to fall back on.
func TestCorrectACdrWithoutAPrice(t *testing.T) {
	newUnpriced := func(t *testing.T) (*fixture, *store.Cdr) {
		f := newFixture(t)
		f.generator.Currency = "SEK"
		f.start(t, testStation, "tx-1", 1, nil, 0)
		f.readings(t, testStation, "tx-1", 30, 5500, 60, 11000, 90, 11000, 120, 11000)
		f.stop(t, testStation, "tx-1", 160, 11000)
		original := f.generate(t, testStation, "tx-1")
		require.True(t, original.Unpriced)
		require.Equal(t, "SEK", original.Currency)
		f.events.Take(t)
		f.clock.SetTime(correctionTime)
		return f, original
	}

	t.Run("it needs a tariff", func(t *testing.T) {
		f, original := newUnpriced(t)

		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "it had no tariff"})

		assert.Equal(t, cdrs.ValidationErrors{{Field: "tariffId", Reason: "is required: the CDR has no tariff"}}, invalid)
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
	})

	t.Run("with a tariff it has a price, in the currency of that tariff", func(t *testing.T) {
		f, original := newUnpriced(t)

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "it had no tariff", TariffId: &f.parking.Id})

		debit, credit := result.Debit, result.Credit
		assert.False(t, debit.Unpriced)
		assert.Equal(t, "EUR", debit.Currency, "the currency of the CDR without a price was only a default")
		assert.Equal(t, price(t, "5.80", "7.02"), debit.TotalCost)
		assert.Equal(t, price(t, "5.80", "7.02"), result.Delta)
		assert.Equal(t, &f.parking.Id, debit.TariffId)
		assert.Equal(t, ptr(1), debit.TariffVersion)
		assert.Equal(t, ptr(cdrs.TariffSourceCorrection), debit.TariffSource)
		assert.True(t, credit.Unpriced, "the credit CDR is the CDR that is taken back")
		assert.Equal(t, "SEK", credit.Currency)
		assert.Equal(t, money.Price{}, credit.TotalCost)
		assert.Nil(t, credit.Tariff)
		assert.Equal(t, &store.TransactionCost{Currency: "EUR", Total: price(t, "5.80", "7.02"), Final: true, RatedAt: correctionTime},
			f.transaction(t, testStation, "tx-1").Cost)

		emitted := f.events.Take(t)
		require.Len(t, emitted, 3)
		assert.True(t, eventstest.Data[events.CdrCreatedData](t, emitted[0]).Unpriced)
		assert.False(t, eventstest.Data[events.CdrCreatedData](t, emitted[1]).Unpriced)
		corrected := eventstest.Data[events.CdrCorrectedData](t, emitted[2])
		assert.Equal(t, "EUR", corrected.Currency, "the currency of the new total")
		assert.Equal(t, price(t, "5.80", "7.02"), corrected.NewTotal)
		assert.Equal(t, money.Price{}, corrected.OriginalTotal)
	})

	t.Run("a price that is set by hand", func(t *testing.T) {
		f, original := newUnpriced(t)

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "agreed with the driver",
			Energy: &cdrs.ManualComponent{ExclVat: amount(t, "40"), Vat: ptr(money.Percent(2500))}})

		assert.False(t, result.Debit.Unpriced)
		assert.Equal(t, "SEK", result.Debit.Currency)
		assert.Equal(t, price(t, "40", "50"), result.Debit.TotalCost)
		assert.Nil(t, result.Debit.Tariff)
	})
}

// A manual correction sets the amounts of parts of the price. What happened, and how the
// CDR says it was charged, stays; the VAT of a part is the one that it had, unless the
// correction gives another.
func TestCorrectByHand(t *testing.T) {
	t.Run("no parking fee", func(t *testing.T) {
		f, original := workedExample(t)

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "the barrier was broken",
			Parking: &cdrs.ManualComponent{}})

		debit := result.Debit
		assert.Equal(t, price(t, "3.30", "3.99"), debit.TotalCost)
		assert.Equal(t, price(t, "3.30", "3.99"), debit.TotalEnergyCost, "the parts that are not named stay")
		assert.Equal(t, money.Price{}, debit.TotalParkingCost)
		assert.Equal(t, price(t, "-2.50", "-3.03"), result.Delta)
		assert.Equal(t, "manual", debit.Correction.Mode)
		assert.Equal(t, 1, debit.Revision)
		// how the session was charged, with the amounts that were set
		want := breakdown(t, original)
		want.Parking.Cost, want.Total = money.Price{}, price(t, "3.30", "3.99")
		assert.Equal(t, want, breakdown(t, debit))
		assert.Equal(t, int64(5), breakdown(t, debit).Parking.Steps)
		// what happened, and the tariff that the session ran under
		assert.JSONEq(t, string(original.ChargingPeriods), string(debit.ChargingPeriods))
		assert.JSONEq(t, string(original.RatingInput), string(debit.RatingInput))
		assert.Equal(t, original.Tariff, debit.Tariff)
		assert.Equal(t, original.TariffId, debit.TariffId)
		assert.Equal(t, original.TariffVersion, debit.TariffVersion)
		assert.Equal(t, original.TariffSource, debit.TariffSource)
		assert.Equal(t, original.TotalParkingS, debit.TotalParkingS)
		assert.Equal(t, original.TotalEnergyWh, debit.TotalEnergyWh)
		assert.Equal(t, price(t, "-5.80", "-7.02"), result.Credit.TotalCost)
		assert.Equal(t, &store.TransactionCost{Currency: "EUR", Total: price(t, "3.30", "3.99"), Final: true, RatedAt: correctionTime},
			f.transaction(t, testStation, "tx-1").Cost)
		assert.Equal(t, []string{"cdr.created", "cdr.created", "cdr.corrected"}, eventstest.Types(f.events.Take(t)))
	})

	t.Run("the VAT of each part", func(t *testing.T) {
		f, original := workedExample(t)

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "agreed with the driver",
			// a part that cost nothing has no VAT to keep
			Flat: &cdrs.ManualComponent{ExclVat: amount(t, "1.00")},
			// the VAT of the part in the CDR: 3.99 to 3.30, which is 21%
			Energy: &cdrs.ManualComponent{ExclVat: amount(t, "5.00")},
			// the VAT that is given
			Time:    &cdrs.ManualComponent{ExclVat: amount(t, "2.00"), Vat: ptr(money.Percent(1000))},
			Parking: &cdrs.ManualComponent{ExclVat: amount(t, "1.05"), Vat: ptr(money.Percent(0))},
		})

		debit := result.Debit
		assert.Equal(t, price(t, "1.00", "1.00"), debit.TotalFixedCost)
		assert.Equal(t, price(t, "5.00", "6.05"), debit.TotalEnergyCost)
		assert.Equal(t, price(t, "2.00", "2.20"), debit.TotalTimeCost)
		assert.Equal(t, price(t, "1.05", "1.05"), debit.TotalParkingCost)
		assert.Equal(t, price(t, "9.05", "10.30"), debit.TotalCost, "the sum of the parts")
		assert.Equal(t, price(t, "3.25", "3.28"), result.Delta)
		b := breakdown(t, debit)
		assert.Equal(t, []money.Price{debit.TotalFixedCost, debit.TotalEnergyCost, debit.TotalTimeCost, debit.TotalParkingCost, debit.TotalCost},
			[]money.Price{b.Flat, b.Energy.Cost, b.Time.Cost, b.Parking.Cost, b.Total})
	})

	t.Run("the amount with VAT is rounded as the rating rounds", func(t *testing.T) {
		f, original := workedExample(t)
		// the parking of the CDR is 3.03 to 2.50: 1.25 gives 1.515, a half
		half := cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "half", DryRun: true,
			Parking: &cdrs.ManualComponent{ExclVat: amount(t, "1.25")}}
		assert.Equal(t, price(t, "1.25", "1.52"), f.correct(t, half).Debit.TotalParkingCost)
		f.service.Rater.Rounding = rating.Rounding{Scale: 2, Mode: money.RoundHalfEven}
		assert.Equal(t, price(t, "1.25", "1.52"), f.correct(t, half).Debit.TotalParkingCost, "1.515 to the even 1.52")
		half.Parking.ExclVat = amount(t, "0.75")
		// 0.909: no half
		assert.Equal(t, price(t, "0.75", "0.91"), f.correct(t, half).Debit.TotalParkingCost)
		half.Parking = &cdrs.ManualComponent{ExclVat: amount(t, "0.50"), Vat: ptr(money.Percent(2100))}
		// 0.605: a half, to the even 0.60
		assert.Equal(t, price(t, "0.50", "0.60"), f.correct(t, half).Debit.TotalParkingCost)
		f.service.Rater.Rounding = rating.Rounding{Scale: 2, Mode: money.RoundHalfUp}
		assert.Equal(t, price(t, "0.50", "0.61"), f.correct(t, half).Debit.TotalParkingCost)

		// with 4 decimals an amount may have 4, and so has the amount with VAT
		f.service.Rater.Rounding = rating.Rounding{Scale: 4, Mode: money.RoundHalfUp}
		half.Parking = &cdrs.ManualComponent{ExclVat: amount(t, "0.1234"), Vat: ptr(money.Percent(2100))}
		assert.Equal(t, price(t, "0.1234", "0.1493"), f.correct(t, half).Debit.TotalParkingCost)
		f.service.Rater.Rounding = rating.Rounding{Scale: 0, Mode: money.RoundHalfUp}
		half.Parking = &cdrs.ManualComponent{ExclVat: amount(t, "2"), Vat: ptr(money.Percent(2100))}
		assert.Equal(t, price(t, "2", "2"), f.correct(t, half).Debit.TotalParkingCost)
	})

	t.Run("no minimum and no maximum price", func(t *testing.T) {
		f := newFixture(t)
		// a minimum price of 10.00 without and 12.10 with VAT
		version := parkingVersion(t)
		version.MinPrice = &money.Price{ExclVat: amount(t, "10.00"), InclVat: amount(t, "12.10")}
		minimum := f.tariff(t, "With a minimum", version)
		f.start(t, testStation, "tx-1", 1, minimum, 1)
		f.readings(t, testStation, "tx-1", 30, 5500, 60, 11000, 90, 11000, 120, 11000)
		f.stop(t, testStation, "tx-1", 160, 11000)
		original := f.generate(t, testStation, "tx-1")
		require.Equal(t, price(t, "10.00", "12.10"), original.TotalCost)
		require.Equal(t, &money.Price{ExclVat: amount(t, "4.20"), InclVat: amount(t, "5.08")}, breakdown(t, original).Adjustment)

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "no parking fee",
			Parking: &cdrs.ManualComponent{}})

		assert.Equal(t, price(t, "3.30", "3.99"), result.Debit.TotalCost, "the sum of the parts, whatever the tariff says")
		b := breakdown(t, result.Debit)
		assert.Nil(t, b.Adjustment)
		assert.False(t, b.MinPriceApplied)
		assert.Equal(t, price(t, "3.30", "3.99"), b.Total)
		// the credit CDR takes back what the minimum price added too
		credit := breakdown(t, result.Credit)
		assert.Equal(t, &money.Price{ExclVat: amount(t, "-4.20"), InclVat: amount(t, "-5.08")}, credit.Adjustment)
		assert.True(t, credit.MinPriceApplied)
		assert.Equal(t, price(t, "-10.00", "-12.10"), credit.Total)
		assert.Equal(t, price(t, "-10.00", "-12.10"), result.Credit.TotalCost)
	})

	t.Run("amounts that cannot be set", func(t *testing.T) {
		f, original := workedExample(t)
		for name, tc := range map[string]struct {
			req  cdrs.CorrectionRequest
			want []string
		}{
			"no part":                         {cdrs.CorrectionRequest{}, []string{"components"}},
			"a negative amount":               {cdrs.CorrectionRequest{Parking: &cdrs.ManualComponent{ExclVat: amount(t, "-0.01")}}, []string{"components.parking.exclVat"}},
			"an amount that is too high":      {cdrs.CorrectionRequest{Energy: &cdrs.ManualComponent{ExclVat: store.MaxTransactionCost}}, []string{"components.energy.exclVat"}},
			"more decimals than a rating has": {cdrs.CorrectionRequest{Time: &cdrs.ManualComponent{ExclVat: amount(t, "1.005")}}, []string{"components.time.exclVat"}},
			"a negative VAT":                  {cdrs.CorrectionRequest{Flat: &cdrs.ManualComponent{ExclVat: amount(t, "1"), Vat: ptr(money.Percent(-1))}}, []string{"components.flat.vat"}},
			"a VAT above 100":                 {cdrs.CorrectionRequest{Flat: &cdrs.ManualComponent{ExclVat: amount(t, "1"), Vat: ptr(money.Percent(100_01))}}, []string{"components.flat.vat"}},
			"every part that is wrong": {cdrs.CorrectionRequest{
				Flat: &cdrs.ManualComponent{ExclVat: -1}, Energy: &cdrs.ManualComponent{ExclVat: amount(t, "1")},
				Time: &cdrs.ManualComponent{ExclVat: 1}, Parking: &cdrs.ManualComponent{ExclVat: amount(t, "1"), Vat: ptr(money.Percent(-1))},
			}, []string{"components.flat.exclVat", "components.time.exclVat", "components.parking.vat"}},
			"a total that is too high": {cdrs.CorrectionRequest{
				Flat:   &cdrs.ManualComponent{ExclVat: store.MaxTransactionCost - 100},
				Energy: &cdrs.ManualComponent{ExclVat: store.MaxTransactionCost - 100},
			}, []string{"components"}},
			// with the energy of 3.30 and the parking of 2.50 of the CDR
			"a total at the limit": {cdrs.CorrectionRequest{
				Flat: &cdrs.ManualComponent{ExclVat: store.MaxTransactionCost - amount(t, "5.80"), Vat: ptr(money.Percent(0))},
			}, []string{"components"}},
			"a total with VAT that is too high": {cdrs.CorrectionRequest{
				Flat: &cdrs.ManualComponent{ExclVat: store.MaxTransactionCost / 2, Vat: ptr(money.Percent(100_00))},
			}, []string{"components"}},
		} {
			tc.req.CdrId, tc.req.Mode, tc.req.Reason = original.Id, cdrs.CorrectionManual, "agreed with the driver"
			assert.Equal(t, tc.want, fields(f.refused(t, tc.req)), name)
		}
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
		assert.Empty(t, f.events.Take(t))

		// the limits themselves are held: with the energy of 3.30 and 3.99 the total with VAT
		// is the highest amount of two decimals that a cost can be
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "agreed with the driver", DryRun: true,
			Flat: &cdrs.ManualComponent{ExclVat: store.MaxTransactionCost - 100 - amount(t, "3.99"), Vat: ptr(money.Percent(0))},
			Time: &cdrs.ManualComponent{ExclVat: 0, Vat: ptr(money.Percent(100_00))}, Parking: &cdrs.ManualComponent{}})
		assert.Equal(t, store.MaxTransactionCost-100, result.Debit.TotalCost.InclVat)
		assert.Equal(t, store.MaxTransactionCost-100-amount(t, "0.69"), result.Debit.TotalCost.ExclVat)
	})
}

// A correction can only take back: the session is not charged any more.
func TestCorrectByTakingBackOnly(t *testing.T) {
	ctx := context.Background()
	f, original := workedExample(t)

	result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "charged by mistake", Actor: "user:alice"})

	assert.Nil(t, result.Debit)
	credit := result.Credit
	assert.Equal(t, price(t, "-5.80", "-7.02"), credit.TotalCost)
	assert.Equal(t, price(t, "-5.80", "-7.02"), result.Delta)
	assert.Equal(t, "credit_only", credit.Correction.Mode)
	assert.Equal(t, []string{original.Id, credit.Id}, ids(f.cdrsOf(t, testStation, "tx-1")))
	transaction := f.transaction(t, testStation, "tx-1")
	assert.Equal(t, &store.TransactionCost{Currency: "EUR", Final: true, RatedAt: correctionTime}, transaction.Cost)
	assert.Equal(t, ptr(0.0), transaction.LastCost)

	emitted := f.events.Take(t)
	require.Equal(t, []string{"cdr.created", "cdr.corrected"}, eventstest.Types(emitted))
	assert.Equal(t, credit.Id, eventstest.Data[events.CdrCreatedData](t, emitted[0]).CdrId)
	corrected := eventstest.Data[events.CdrCorrectedData](t, emitted[1])
	assert.Nil(t, corrected.DebitCdrId)
	assert.Equal(t, credit.Id, corrected.CreditCdrId)
	assert.Equal(t, money.Price{}, corrected.NewTotal)
	assert.Equal(t, price(t, "-5.80", "-7.02"), corrected.Delta)
	assert.Equal(t, "credit_only", corrected.Mode)
	assert.JSONEq(t, `null`, string(jsonField(t, emitted[1].Data, "debit_cdr_id")))

	// the transaction has no CDR left that can be corrected
	for _, cdrId := range []string{original.Id, credit.Id} {
		_, err := f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: cdrId, Mode: cdrs.CorrectionCreditOnly, Reason: "again"})
		var notCorrectable *cdrs.NotCorrectableError
		require.ErrorAs(t, err, &notCorrectable)
		assert.Empty(t, notCorrectable.CurrentCdrId)
		assert.Contains(t, err.Error(), "the transaction has no CDR that can be corrected")
	}
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 2)
}

// A CDR is corrected once. What can be corrected next is the new debit CDR: the CDRs of a
// transaction form a chain.
func TestCorrectTheChainOfATransaction(t *testing.T) {
	ctx := context.Background()
	f, original := workedExample(t)
	first := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "no parking fee", Parking: &cdrs.ManualComponent{}})
	f.events.Take(t)

	// the CDR that was corrected cannot be corrected again
	for name, req := range map[string]cdrs.CorrectionRequest{
		"again":              {Mode: cdrs.CorrectionManual, Reason: "again", Parking: &cdrs.ManualComponent{}},
		"taken back":         {Mode: cdrs.CorrectionCreditOnly, Reason: "again"},
		"rated again":        {Mode: cdrs.CorrectionRerate, Reason: "again"},
		"not even to try it": {Mode: cdrs.CorrectionCreditOnly, Reason: "again", DryRun: true},
	} {
		req.CdrId = original.Id
		result, err := f.generator.Correct(ctx, req)
		assert.Nil(t, result, name)
		require.ErrorIs(t, err, store.ErrInvalidState, name)
		var notCorrectable *cdrs.NotCorrectableError
		require.ErrorAs(t, err, &notCorrectable, name)
		assert.Equal(t, &cdrs.NotCorrectableError{CdrId: original.Id, Corrected: true, CurrentCdrId: first.Debit.Id}, notCorrectable, name)
		assert.Contains(t, err.Error(), "it was corrected before; the CDR of the transaction that can be corrected is "+first.Debit.Id)
	}
	// and a credit CDR is not corrected at all
	_, err := f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: first.Credit.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "again"})
	require.ErrorIs(t, err, store.ErrInvalidState)
	var notCorrectable *cdrs.NotCorrectableError
	require.ErrorAs(t, err, &notCorrectable)
	assert.Equal(t, &cdrs.NotCorrectableError{CdrId: first.Credit.Id, Corrected: false, CurrentCdrId: first.Debit.Id}, notCorrectable)
	assert.Contains(t, err.Error(), "it is a credit CDR")
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 3)
	assert.Empty(t, f.events.Take(t))

	// the new debit CDR is corrected in its turn
	f.clock.SetTime(correctionTime.Add(time.Hour))
	second := f.correct(t, cdrs.CorrectionRequest{CdrId: first.Debit.Id, Mode: cdrs.CorrectionManual, Reason: "half of it after all",
		Parking: &cdrs.ManualComponent{ExclVat: amount(t, "1.25"), Vat: ptr(money.Percent(2100))}})

	assert.Equal(t, 1, second.Credit.Revision)
	assert.Equal(t, &first.Debit.Id, second.Credit.CreditReferenceId)
	assert.Equal(t, price(t, "-3.30", "-3.99"), second.Credit.TotalCost)
	assert.Equal(t, first.Debit.Id, second.Credit.Correction.OriginalCdrId)
	assert.Equal(t, correctionTime.Add(time.Hour), second.Credit.Correction.At)
	assert.Equal(t, 2, second.Debit.Revision)
	assert.Equal(t, price(t, "4.55", "5.50"), second.Debit.TotalCost)
	assert.Equal(t, price(t, "1.25", "1.51"), second.Delta)
	assert.Equal(t, []string{original.Id, first.Credit.Id, first.Debit.Id, second.Credit.Id, second.Debit.Id}, ids(f.cdrsOf(t, testStation, "tx-1")))
	assert.Equal(t, price(t, "4.55", "5.50"), f.transaction(t, testStation, "tx-1").Cost.Total)
	// the debit and the credit CDRs of the transaction add up to its newest debit CDR
	var sum money.Price
	for _, cdr := range f.cdrsOf(t, testStation, "tx-1") {
		sum.ExclVat += cdr.TotalCost.ExclVat
		sum.InclVat += cdr.TotalCost.InclVat
	}
	assert.Equal(t, second.Debit.TotalCost, sum)
	corrected := eventstest.Data[events.CdrCorrectedData](t, f.events.Take(t)[2])
	assert.Equal(t, first.Debit.Id, corrected.OriginalCdrId)
	assert.Equal(t, price(t, "3.30", "3.99"), corrected.OriginalTotal)

	_, err = f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: first.Debit.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "again"})
	require.ErrorAs(t, err, &notCorrectable)
	assert.Equal(t, second.Debit.Id, notCorrectable.CurrentCdrId)
}

// A dry run works the correction out and stores nothing.
func TestCorrectDryRun(t *testing.T) {
	f, original := workedExample(t)
	f.withoutParkingFee(t)
	req := cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "the parking fee does not apply", DryRun: true}

	tried := f.correct(t, req)

	assert.Equal(t, price(t, "-5.80", "-7.02"), tried.Credit.TotalCost)
	assert.Equal(t, price(t, "3.30", "3.99"), tried.Debit.TotalCost)
	assert.Equal(t, price(t, "-2.50", "-3.03"), tried.Delta)
	assert.Equal(t, 1, tried.Debit.Revision)
	assert.Equal(t, &original.Id, tried.Credit.CreditReferenceId)
	for _, cdr := range []*store.Cdr{tried.Credit, tried.Debit} {
		assert.Empty(t, cdr.Id, "a CDR that is not stored has no id")
		assert.Empty(t, cdr.OcpiId)
		assert.Zero(t, cdr.CreatedAt)
		assert.Equal(t, "rerate", cdr.Correction.Mode)
	}
	assert.Equal(t, []string{original.Id}, ids(f.cdrsOf(t, testStation, "tx-1")), "nothing is stored")
	assert.Empty(t, f.events.Take(t), "nothing is emitted")
	assert.Nil(t, f.transaction(t, testStation, "tx-1").Cost, "the cost of the transaction stays")

	// a credit-only dry run has no debit CDR
	only := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "a try", DryRun: true})
	assert.Nil(t, only.Debit)
	assert.Equal(t, price(t, "-5.80", "-7.02"), only.Delta)

	// what was tried is what the correction then does
	req.DryRun = false
	done := f.correct(t, req)
	for _, pair := range [][2]*store.Cdr{{tried.Credit, done.Credit}, {tried.Debit, done.Debit}} {
		want := *pair[0]
		want.Id, want.OcpiId, want.CreatedAt = pair[1].Id, pair[1].OcpiId, pair[1].CreatedAt
		requireSameCdr(t, &want, pair[1])
	}
	assert.Equal(t, tried.Delta, done.Delta)
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 3)
}

// racingCdrs is a CDR store in which another correction is stored between the check of a
// correction and its write.
type racingCdrs struct {
	store.CdrStore
	other func()
	raced bool
}

func (c *racingCdrs) CreateCdrCorrection(ctx context.Context, credit, debit *store.Cdr) error {
	if !c.raced {
		c.raced = true
		c.other()
	}
	return c.CdrStore.CreateCdrCorrection(ctx, credit, debit)
}

// Of two corrections of a CDR at the same time one is stored. The other one is told that
// the CDR was corrected, with the CDR that can be corrected now, and leaves nothing.
func TestCorrectAtTheSameTime(t *testing.T) {
	ctx := context.Background()

	t.Run("another correction is stored first", func(t *testing.T) {
		f, original := workedExample(t)
		winner := *f.generator
		var won *cdrs.CorrectionResult
		f.generator.Cdrs = &racingCdrs{CdrStore: f.engine, other: func() {
			won = (&fixture{generator: &winner}).correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "the first",
				Parking: &cdrs.ManualComponent{ExclVat: amount(t, "1.00")}})
		}}

		result, err := f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "the second"})

		assert.Nil(t, result)
		require.ErrorIs(t, err, store.ErrInvalidState)
		var notCorrectable *cdrs.NotCorrectableError
		require.ErrorAs(t, err, &notCorrectable)
		require.NotNil(t, won)
		assert.Equal(t, &cdrs.NotCorrectableError{CdrId: original.Id, Corrected: true, CurrentCdrId: won.Debit.Id}, notCorrectable)
		assert.Equal(t, []string{original.Id, won.Credit.Id, won.Debit.Id}, ids(f.cdrsOf(t, testStation, "tx-1")))
		assert.Equal(t, price(t, "4.30", "5.20"), f.transaction(t, testStation, "tx-1").Cost.Total, "the cost of the correction that was stored")
		emitted := f.events.Take(t)
		require.Equal(t, []string{"cdr.created", "cdr.created", "cdr.corrected"}, eventstest.Types(emitted), "the one that lost emits nothing")
		assert.Equal(t, "the first", eventstest.Data[events.CdrCorrectedData](t, emitted[2]).Reason)
	})

	t.Run("a key that is taken is not a correction that was stored first", func(t *testing.T) {
		f, original := workedExample(t)
		f.generator.Cdrs = failingCorrections{CdrStore: f.engine, err: store.ErrAlreadyExists}

		_, err := f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "taken"})

		require.ErrorIs(t, err, store.ErrAlreadyExists)
		assert.NotErrorIs(t, err, store.ErrInvalidState)
		assert.Empty(t, f.events.Take(t))
	})

	t.Run("many callers", func(t *testing.T) {
		for round := 0; round < 5; round++ {
			f, original := workedExample(t)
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
					req := cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "at the same time", Parking: &cdrs.ManualComponent{}}
					if i%2 == 0 {
						req = cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "at the same time"}
					}
					results[i], errs[i] = f.generator.Correct(ctx, req)
				}(i)
			}
			close(start)
			wg.Wait()

			var won *cdrs.CorrectionResult
			for i, err := range errs {
				if err == nil {
					require.Nil(t, won, "round %d: one correction is stored", round)
					won = results[i]
					continue
				}
				require.ErrorIs(t, err, store.ErrInvalidState, "round %d", round)
			}
			require.NotNil(t, won, "round %d", round)
			wantChain, wantEvents := []string{original.Id, won.Credit.Id}, []string{"cdr.created", "cdr.corrected"}
			if won.Debit != nil {
				wantChain, wantEvents = append(wantChain, won.Debit.Id), []string{"cdr.created", "cdr.created", "cdr.corrected"}
			}
			assert.Equal(t, wantChain, ids(f.cdrsOf(t, testStation, "tx-1")), "round %d", round)
			assert.Equal(t, wantEvents, eventstest.Types(f.events.Take(t)), "round %d", round)
		}
	})
}

// failingCorrections is a CDR store that cannot store a correction.
type failingCorrections struct {
	store.CdrStore
	err error
}

func (c failingCorrections) CreateCdrCorrection(context.Context, *store.Cdr, *store.Cdr) error {
	return c.err
}

// What a correction must say, whatever CDR it is for, and what only one of the modes
// uses.
func TestCorrectRefusesARequestThatBreaksARule(t *testing.T) {
	f, original := workedExample(t)
	idle := ptr(minute(100))
	long := strings.Repeat("é", 256)
	for name, tc := range map[string]struct {
		req  cdrs.CorrectionRequest
		want cdrs.ValidationErrors
	}{
		"no mode":            {cdrs.CorrectionRequest{Reason: "r"}, cdrs.ValidationErrors{{Field: "mode", Reason: "must be rerate, manual or credit_only"}}},
		"an unknown mode":    {cdrs.CorrectionRequest{Mode: "refund", Reason: "r"}, cdrs.ValidationErrors{{Field: "mode", Reason: "must be rerate, manual or credit_only"}}},
		"no reason":          {cdrs.CorrectionRequest{Mode: cdrs.CorrectionCreditOnly}, cdrs.ValidationErrors{{Field: "reason", Reason: "is required"}}},
		"a reason of spaces": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionCreditOnly, Reason: " \t\n"}, cdrs.ValidationErrors{{Field: "reason", Reason: "is required"}}},
		"a reason that is too long": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionCreditOnly, Reason: long},
			cdrs.ValidationErrors{{Field: "reason", Reason: "must have at most 255 characters"}}},
		"a remark that is too long": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionCreditOnly, Reason: "r", Remark: &long},
			cdrs.ValidationErrors{{Field: "remark", Reason: "must have at most 255 characters"}}},
		"a tariff for a manual correction": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionManual, Reason: "r", Parking: &cdrs.ManualComponent{},
			TariffId: &f.parking.Id, TariffVersion: ptr(1), IdleStartedAt: &idle}, cdrs.ValidationErrors{
			{Field: "tariffId", Reason: "is only for the mode rerate"}, {Field: "tariffVersion", Reason: "is only for the mode rerate"},
			{Field: "idleStartedAt", Reason: "is only for the mode rerate"}}},
		"an idle time for taking back": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionCreditOnly, Reason: "r", IdleStartedAt: &idle},
			cdrs.ValidationErrors{{Field: "idleStartedAt", Reason: "is only for the mode rerate"}}},
		"amounts for a rerate": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionRerate, Reason: "r", Flat: &cdrs.ManualComponent{}},
			cdrs.ValidationErrors{{Field: "components", Reason: "is only for the mode manual"}}},
		"amounts for taking back": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionCreditOnly, Reason: "r", Time: &cdrs.ManualComponent{}},
			cdrs.ValidationErrors{{Field: "components", Reason: "is only for the mode manual"}}},
		"a manual correction without amounts": {cdrs.CorrectionRequest{Mode: cdrs.CorrectionManual, Reason: "r"},
			cdrs.ValidationErrors{{Field: "components", Reason: "must set at least one of flat, energy, time and parking"}}},
		"everything at once": {cdrs.CorrectionRequest{Mode: "refund", Remark: &long, TariffVersion: ptr(1), Energy: &cdrs.ManualComponent{}}, cdrs.ValidationErrors{
			{Field: "mode", Reason: "must be rerate, manual or credit_only"}, {Field: "reason", Reason: "is required"},
			{Field: "remark", Reason: "must have at most 255 characters"}, {Field: "tariffVersion", Reason: "is only for the mode rerate"},
			{Field: "components", Reason: "is only for the mode manual"}}},
	} {
		for _, dryRun := range []bool{false, true} {
			tc.req.CdrId, tc.req.DryRun = original.Id, dryRun
			assert.Equal(t, tc.want, f.refused(t, tc.req), name)
		}
	}
	assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
	assert.Empty(t, f.events.Take(t))
	assert.Equal(t, "invalid correction: mode: must be rerate, manual or credit_only; reason: is required",
		f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id}).Error())

	// the limits themselves are held, in characters
	fits := strings.Repeat("é", 255)
	result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: fits, Remark: &fits, DryRun: true})
	assert.Equal(t, fits, result.Credit.Correction.Reason)
	assert.Equal(t, &fits, result.Credit.Remark)
}

// A CDR that does not exist cannot be corrected, whatever the request says.
func TestCorrectACdrThatDoesNotExist(t *testing.T) {
	f, _ := workedExample(t)
	for _, cdrId := range []string{"0193b2c6-0000-7000-8000-00000000dead", "cdr-1", ""} {
		for _, req := range []cdrs.CorrectionRequest{{Mode: cdrs.CorrectionCreditOnly, Reason: "gone"}, {}} {
			req.CdrId = cdrId
			result, err := f.generator.Correct(context.Background(), req)
			assert.Nil(t, result)
			require.ErrorIs(t, err, store.ErrNotFound, cdrId)
		}
	}
	assert.Empty(t, f.events.Take(t))
}

// The remark of the new CDRs is the one that the correction gives, else that of the CDR;
// who corrected is the actor of the request, else of the context, else the manager.
func TestCorrectRecordsTheRemarkAndTheActor(t *testing.T) {
	ctx := context.Background()
	newRemarked := func(t *testing.T) (*fixture, *store.Cdr) {
		// a session at a charge station without a place: its CDR has a remark
		f := newFixture(t)
		f.charge(t, bareStation, "tx-1", f.parking)
		original := f.generate(t, bareStation, "tx-1")
		require.Equal(t, ptr(cdrs.RemarkNoAssetMapping), original.Remark)
		f.events.Take(t)
		return f, original
	}

	t.Run("the remark of the CDR is kept", func(t *testing.T) {
		f, original := newRemarked(t)
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "r", Energy: &cdrs.ManualComponent{}})
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), result.Credit.Remark)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), result.Debit.Remark)
	})

	t.Run("the remark of the correction", func(t *testing.T) {
		f, original := newRemarked(t)
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "r", Energy: &cdrs.ManualComponent{},
			Remark: ptr("  ticket 4711  ")})
		assert.Equal(t, ptr("ticket 4711"), result.Credit.Remark)
		assert.Equal(t, ptr("ticket 4711"), result.Debit.Remark)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), result.Original.Remark)
		stored, err := f.engine.LookupCdr(ctx, original.Id)
		require.NoError(t, err)
		assert.Equal(t, ptr(cdrs.RemarkNoAssetMapping), stored.Remark, "the CDR that is corrected keeps its own")
	})

	t.Run("an empty remark is none", func(t *testing.T) {
		f, original := newRemarked(t)
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "r", Remark: ptr(" ")})
		assert.Nil(t, result.Credit.Remark)
	})

	t.Run("the actor", func(t *testing.T) {
		f, original := workedExample(t)
		req := cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "r", DryRun: true}
		assert.Equal(t, "svc:maeve", f.correct(t, req).Credit.Correction.Actor)
		asBob := events.WithActor(ctx, "user:bob")
		result, err := f.generator.Correct(asBob, req)
		require.NoError(t, err)
		assert.Equal(t, "user:bob", result.Credit.Correction.Actor)
		req.Actor = "user:alice;act=svc:support"
		req.DryRun = false
		result, err = f.generator.Correct(asBob, req)
		require.NoError(t, err)
		assert.Equal(t, "user:alice;act=svc:support", result.Credit.Correction.Actor)

		emitted := f.events.Take(t)
		require.Len(t, emitted, 2)
		assert.Equal(t, "user:alice;act=svc:support", eventstest.Data[events.CdrCorrectedData](t, emitted[1]).Actor)
		for _, ev := range emitted {
			assert.Equal(t, "user:bob", ev.Actor, "the actor of the events is the caller, as for every event of a request")
		}
	})
}

// A CDR of a transaction that could not be rated has no costs and says why. A manual
// correction gives it a price; rating it again works when its record describes a session
// by now.
func TestCorrectACdrThatWasNotRated(t *testing.T) {
	ctx := context.Background()

	t.Run("it ends before its start", func(t *testing.T) {
		f := newFixture(t)
		arrived := minute(200)
		require.NoError(t, f.engine.CreateTransaction(ctx, bareStation, "tx-1", testToken, "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, bareStation, "tx-1", &store.TransactionDetails{StartedAt: &arrived}))
		require.NoError(t, f.engine.SetTransactionTariff(ctx, bareStation, "tx-1", &f.parking.Id, ptr(1), "connector"))
		f.stop(t, bareStation, "tx-1", 160, 11000)
		original := f.generate(t, bareStation, "tx-1")
		require.Equal(t, ptr("no asset mapping; not rated: the transaction ends before its start"), original.Remark)
		require.True(t, original.Unpriced)

		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "rated again"})
		assert.Equal(t, cdrs.ValidationErrors{{Field: "mode",
			Reason: "the session of the CDR ends before its start and cannot be rated: its price can be set with the mode manual"}}, invalid)

		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "11 kWh at 0.30",
			Energy: &cdrs.ManualComponent{ExclVat: amount(t, "3.30"), Vat: ptr(money.Percent(2100))}})

		debit := result.Debit
		assert.False(t, debit.Unpriced)
		assert.Equal(t, price(t, "3.30", "3.99"), debit.TotalCost)
		assert.Equal(t, ptr("no asset mapping"), debit.Remark, "it has a price now")
		assert.True(t, result.Credit.Unpriced)
		assert.Equal(t, original.Remark, result.Credit.Remark)
		assert.Equal(t, int64(11000), debit.TotalEnergyWh)
	})

	t.Run("its start is not known", func(t *testing.T) {
		f := newFixture(t)
		require.NoError(t, f.engine.CreateTransaction(ctx, testStation, "tx-1", testToken, "ISO14443", nil, 0, false))
		require.NoError(t, f.engine.EndTransaction(ctx, testStation, "tx-1", testToken, "ISO14443", nil, 1))
		require.NoError(t, f.engine.UpdateTransactionDetails(ctx, testStation, "tx-1", &store.TransactionDetails{
			StoppedAt: ptr(minute(160)), EnergyWh: ptr(int64(11000)), EvseId: ptr(1), ConnectorId: ptr(1),
		}))
		original := f.generate(t, testStation, "tx-1")
		require.Equal(t, ptr("not rated: the start of the transaction is not known"), original.Remark)

		// a session without a duration: its energy can be rated
		result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "its energy", TariffId: &f.parking.Id})

		assert.Equal(t, price(t, "3.30", "3.99"), result.Debit.TotalCost)
		assert.False(t, result.Debit.Unpriced)
		assert.Nil(t, result.Debit.Remark, "nothing is left of the remark")
	})

	t.Run("a CDR that does not record what it was rated from", func(t *testing.T) {
		f, original := workedExample(t)
		// such a CDR was not made by the generator
		handMade := *original
		handMade.Id, handMade.OcpiId, handMade.TransactionId, handMade.RatingInput = "", "", "tx-2", json.RawMessage(`{}`)
		require.NoError(t, f.engine.CreateCdr(ctx, &handMade))

		invalid := f.refused(t, cdrs.CorrectionRequest{CdrId: handMade.Id, Mode: cdrs.CorrectionRerate, Reason: "rated again"})
		assert.Equal(t, []string{"mode"}, fields(invalid))

		handMade.Id, handMade.OcpiId, handMade.TransactionId, handMade.RatingInput = "", "", "tx-3", json.RawMessage(`{"start": 17}`)
		require.NoError(t, f.engine.CreateCdr(ctx, &handMade))
		_, err := f.generator.Correct(ctx, cdrs.CorrectionRequest{CdrId: handMade.Id, Mode: cdrs.CorrectionRerate, Reason: "rated again"})
		require.ErrorContains(t, err, "rating input of CDR "+handMade.Id)
		var noFields cdrs.ValidationErrors
		assert.NotErrorAs(t, err, &noFields)

		// its price breakdown can be read by no correction
		handMade.Id, handMade.OcpiId, handMade.TransactionId, handMade.PriceBreakdown = "", "", "tx-4", json.RawMessage(`{"total": 17}`)
		require.NoError(t, f.engine.CreateCdr(ctx, &handMade))
		for _, req := range []cdrs.CorrectionRequest{{Mode: cdrs.CorrectionCreditOnly}, {Mode: cdrs.CorrectionManual, Parking: &cdrs.ManualComponent{}}} {
			req.CdrId, req.Reason = handMade.Id, "taken back"
			_, err = f.generator.Correct(ctx, req)
			require.ErrorContains(t, err, "price breakdown of CDR "+handMade.Id)
		}
	})
}

// tenantConfigs gives one config to every org, and notes which org was asked for.
type tenantConfigs struct {
	cfg   *tenancy.TenantConfig
	err   error
	asked []string
}

func (c *tenantConfigs) ConfigForOrg(_ context.Context, orgId string) (*tenancy.TenantConfig, error) {
	c.asked = append(c.asked, orgId)
	return c.cfg, c.err
}

// A correction belongs to the org of the CDR that it corrects, also after the charge
// station has moved to another org: its CDRs and its events are those of the org of the
// session, and whether the session was one of ad hoc payment is decided by the config of
// that org.
func TestCorrectBelongsToTheOrgOfTheCdr(t *testing.T) {
	ctx := context.Background()
	f, original := workedExample(t)
	require.NoError(t, f.engine.PutTenant(ctx, &store.Tenant{
		OrgId: otherOrg, Path: store.OrgPathLabel(otherOrg), Slug: "tenant-b", OrgKey: "bbbb", Hostnames: []string{"b.example"},
		Parties: []store.TenantParty{{Id: "party-b", Role: "CPO", CountryCode: "DE", PartyId: "OTH"}},
	}))
	_, err := f.engine.TransferChargeStation(ctx, store.TransferParams{
		StationKey: testStation, FromOrgId: testOrg, ToOrgId: otherOrg, MoveLocation: true, TargetPartyRef: ptr("party-b"),
	})
	require.NoError(t, err)
	// the org of the charge station, and of events that name no org, is the other org now
	f.generator.Orgs = events.StaticOrgResolver{OrgId: otherOrg}
	f.events = eventstest.New(f.engine, otherOrg, f.clock)
	f.generator.Tx, f.generator.Events = f.events.Tx, f.events.Events
	configs := &tenantConfigs{cfg: &tenancy.TenantConfig{AdhocEmspParties: []string{"es*abc"}}}
	f.generator.Tenants = configs

	result := f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "no parking fee", Parking: &cdrs.ManualComponent{}})

	assert.Equal(t, testOrg, result.Credit.OrgId)
	assert.Equal(t, testOrg, result.Debit.OrgId)
	assert.Equal(t, original.Location, result.Debit.Location, "the place as the CDR recorded it, not as it is now")
	assert.Equal(t, ptr("party-a"), result.Debit.PartyRef)
	emitted := f.events.Take(t)
	require.Len(t, emitted, 3)
	for _, ev := range emitted {
		assert.Equal(t, testOrg, ev.OrgId, ev.Type)
		assert.Contains(t, ev.Subject, "urn:cpms:"+testOrg+":cdr/")
	}
	assert.Equal(t, []string{testOrg}, configs.asked, "the config of the tenant of the CDR")
	assert.True(t, eventstest.Data[events.CdrCorrectedData](t, emitted[2]).Adhoc, "the issuer of the token is a party of ad hoc payment of the tenant")
	listed, _, err := f.engine.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{otherOrg}, IncludeFree: true})
	require.NoError(t, err)
	assert.Empty(t, listed, "the new org of the charge station has no CDR of the session")
	listed, _, err = f.engine.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{testOrg}, IncludeFree: true})
	require.NoError(t, err)
	assert.Len(t, listed, 3)
}

// The cdr.corrected event says whether the session was one of ad hoc payment: by the type
// of its token, or by its issuer and the config of the tenant.
func TestCorrectSaysWhetherTheSessionWasAdHoc(t *testing.T) {
	for name, tc := range map[string]struct {
		tokenType string
		tenants   tariffs.TenantConfigs
		want      bool
	}{
		"a token of a contract":                   {"RFID", &tenantConfigs{cfg: &tenancy.TenantConfig{AdhocEmspParties: []string{"NL*XYZ"}}}, false},
		"a token of ad hoc payment":               {"AD_HOC_USER", &tenantConfigs{cfg: &tenancy.TenantConfig{}}, true},
		"a token of ad hoc payment, no configs":   {"AD_HOC_USER", nil, true},
		"an issuer of ad hoc payment":             {"RFID", &tenantConfigs{cfg: &tenancy.TenantConfig{AdhocEmspParties: []string{"NL*XYZ", "ES*ABC"}}}, true},
		"an issuer of ad hoc payment, no configs": {"RFID", nil, false},
		"a tenant without a config of its own":    {"APP_USER", &tenantConfigs{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			require.NoError(t, f.engine.SetToken(context.Background(), &store.Token{
				OrgId: testOrg, CountryCode: "ES", PartyId: "ABC", Type: tc.tokenType, Uid: testToken, ContractId: "ES-ABC-C00000001-X",
				Issuer: "Issuer", Valid: true, CacheMode: store.CacheModeAlways,
			}))
			f.chargeAndPark(t, "tx-1")
			original := f.generate(t, testStation, "tx-1")
			f.events.Take(t)
			if tc.tenants != nil {
				f.generator.Tenants = tc.tenants
			}

			f.correct(t, cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionCreditOnly, Reason: "charged by mistake"})

			corrected := eventstest.Data[events.CdrCorrectedData](t, f.events.Take(t)[1])
			assert.Equal(t, tc.want, corrected.Adhoc)
			assert.Equal(t, events.CdrToken{Uid: testToken, Type: tc.tokenType, ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"}, corrected.Token)
		})
	}
}

// recordingCorrections notes whether each correction was stored, and each CDR read, in a
// database transaction of the fixture.
type recordingCorrections struct {
	store.CdrStore
	storedInTx, readInTx []bool
}

func (c *recordingCorrections) CreateCdrCorrection(ctx context.Context, credit, debit *store.Cdr) error {
	c.storedInTx = append(c.storedInTx, eventstest.InTx(ctx))
	return c.CdrStore.CreateCdrCorrection(ctx, credit, debit)
}

func (c *recordingCorrections) LookupCdr(ctx context.Context, cdrId string) (*store.Cdr, error) {
	c.readInTx = append(c.readInTx, eventstest.InTx(ctx))
	return c.CdrStore.LookupCdr(ctx, cdrId)
}

func (c *recordingCorrections) ListCdrsForTransaction(ctx context.Context, stationKey, transactionId string) ([]*store.Cdr, error) {
	c.readInTx = append(c.readInTx, eventstest.InTx(ctx))
	return c.CdrStore.ListCdrsForTransaction(ctx, stationKey, transactionId)
}

// costRecordingTransactions notes whether the cost of a transaction was stored in a
// database transaction of the fixture, and can fail to store it.
type costRecordingTransactions struct {
	store.TransactionStore
	storedInTx []bool
	err        error
}

func (s *costRecordingTransactions) SetTransactionCost(ctx context.Context, chargeStationId, transactionId string, cost store.TransactionCost) error {
	s.storedInTx = append(s.storedInTx, eventstest.InTx(ctx))
	if s.err != nil {
		return s.err
	}
	return s.TransactionStore.SetTransactionCost(ctx, chargeStationId, transactionId, cost)
}

// The CDRs of a correction, their events and the cost of the transaction are stored
// together or not at all.
func TestCorrectStoresTheCdrsAndTheirEventsTogether(t *testing.T) {
	ctx := context.Background()
	req := func(original *store.Cdr) cdrs.CorrectionRequest {
		return cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionManual, Reason: "no parking fee", Parking: &cdrs.ManualComponent{}}
	}

	t.Run("events that cannot be stored leave no CDR", func(t *testing.T) {
		f, original := workedExample(t)
		f.events.Events.Err = errStore

		result, err := f.generator.Correct(ctx, req(original))

		require.ErrorIs(t, err, errStore)
		assert.Nil(t, result)
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
		assert.Nil(t, f.transaction(t, testStation, "tx-1").Cost)
		assert.Empty(t, f.events.Take(t))

		// the next attempt stores all of it
		f.events.Events.Err = nil
		f.correct(t, req(original))
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 3)
		assert.Len(t, f.events.Take(t), 3)
	})

	t.Run("CDRs that cannot be stored leave no event and no cost", func(t *testing.T) {
		f, original := workedExample(t)
		f.generator.Cdrs = failingCorrections{CdrStore: f.engine, err: errStore}

		result, err := f.generator.Correct(ctx, req(original))

		require.ErrorIs(t, err, errStore)
		assert.Nil(t, result)
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
		assert.Nil(t, f.transaction(t, testStation, "tx-1").Cost)
		assert.Empty(t, f.events.Take(t))
	})

	t.Run("a cost that cannot be stored leaves no event", func(t *testing.T) {
		f, original := workedExample(t)
		transactions := &costRecordingTransactions{TransactionStore: f.engine, err: errStore}
		f.service.Transactions = transactions

		result, err := f.generator.Correct(ctx, req(original))

		require.ErrorIs(t, err, errStore)
		assert.Nil(t, result)
		assert.Equal(t, []bool{true}, transactions.storedInTx)
		assert.Empty(t, f.events.Take(t))
	})

	t.Run("in one database transaction", func(t *testing.T) {
		f, original := workedExample(t)
		corrections := &recordingCorrections{CdrStore: f.engine}
		transactions := &costRecordingTransactions{TransactionStore: f.engine}
		f.generator.Cdrs, f.service.Transactions = corrections, transactions

		f.correct(t, req(original))

		assert.Equal(t, []bool{true}, corrections.storedInTx, "the CDRs are stored in a database transaction")
		assert.Equal(t, []bool{true}, transactions.storedInTx, "and so is the cost of the transaction")
		assert.Zero(t, f.events.Events.OutsideTx(), "and so are the events")
		assert.Equal(t, []bool{true, true}, corrections.readInTx, "the CDR and the CDRs of its transaction are read in it")
		assert.Len(t, f.events.Take(t), 3)

		// a dry run reads in a database transaction too, and writes nothing
		dry := req(original)
		dry.CdrId, dry.DryRun = f.cdrsOf(t, testStation, "tx-1")[2].Id, true
		corrections.readInTx = nil
		f.correct(t, dry)
		assert.Equal(t, []bool{true, true}, corrections.readInTx)
		assert.Equal(t, []bool{true}, corrections.storedInTx)
	})

	t.Run("without a transactor and an emitter", func(t *testing.T) {
		f, original := workedExample(t)
		f.generator.Tx, f.generator.Events = nil, nil

		f.correct(t, req(original))

		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 3)
		assert.Empty(t, f.events.Take(t))
	})

	t.Run("a transaction that the store does not have any more", func(t *testing.T) {
		f, original := workedExample(t)
		// a CDR outlives its transaction
		orphan := *original
		orphan.Id, orphan.OcpiId, orphan.TransactionId = "", "", "tx-gone"
		require.NoError(t, f.engine.CreateCdr(ctx, &orphan))

		result := f.correct(t, req(&orphan))

		assert.Equal(t, price(t, "3.30", "3.99"), result.Debit.TotalCost)
		assert.Len(t, f.cdrsOf(t, testStation, "tx-gone"), 3)
		assert.Len(t, f.events.Take(t), 3)
	})
}

// failingReads is a CDR store that cannot be read from.
type failingReads struct {
	store.CdrStore
	lookupErr, listErr error
}

func (c failingReads) LookupCdr(ctx context.Context, cdrId string) (*store.Cdr, error) {
	if c.lookupErr != nil {
		return nil, c.lookupErr
	}
	return c.CdrStore.LookupCdr(ctx, cdrId)
}

func (c failingReads) ListCdrsForTransaction(ctx context.Context, stationKey, transactionId string) ([]*store.Cdr, error) {
	if c.listErr != nil {
		return nil, c.listErr
	}
	return c.CdrStore.ListCdrsForTransaction(ctx, stationKey, transactionId)
}

// failingTariffLookups is a tariff store that cannot be read from.
type failingTariffLookups struct {
	store.TariffStore
	tariffErr, versionErr error
}

func (s failingTariffLookups) LookupTariff(ctx context.Context, tariffId string) (*store.Tariff, error) {
	if s.tariffErr != nil {
		return nil, s.tariffErr
	}
	return s.TariffStore.LookupTariff(ctx, tariffId)
}

func (s failingTariffLookups) LookupTariffVersion(ctx context.Context, tariffId string, version int) (*store.TariffVersion, error) {
	if s.versionErr != nil {
		return nil, s.versionErr
	}
	return s.TariffStore.LookupTariffVersion(ctx, tariffId, version)
}

// A store that fails makes no correction: nothing is stored from what could not be read.
func TestCorrectFailsWhenAStoreFails(t *testing.T) {
	ctx := context.Background()
	rerate := func(original *store.Cdr) cdrs.CorrectionRequest {
		return cdrs.CorrectionRequest{CdrId: original.Id, Mode: cdrs.CorrectionRerate, Reason: "rated again"}
	}
	for name, breakIt := range map[string]func(f *fixture){
		"the CDR":                     func(f *fixture) { f.generator.Cdrs = failingReads{CdrStore: f.engine, lookupErr: errStore} },
		"the CDRs of the transaction": func(f *fixture) { f.generator.Cdrs = failingReads{CdrStore: f.engine, listErr: errStore} },
		"the tariff":                  func(f *fixture) { f.service.Tariffs = failingTariffLookups{TariffStore: f.engine, tariffErr: errStore} },
		"the tariff version": func(f *fixture) {
			f.service.Tariffs = failingTariffLookups{TariffStore: f.engine, versionErr: errStore}
		},
		"the config of the tenant": func(f *fixture) { f.generator.Tenants = &tenantConfigs{err: errStore} },
	} {
		t.Run(name, func(t *testing.T) {
			f, original := workedExample(t)
			breakIt(f)

			result, err := f.generator.Correct(ctx, rerate(original))

			require.ErrorIs(t, err, errStore)
			assert.Nil(t, result)
			var invalid cdrs.ValidationErrors
			assert.NotErrorAs(t, err, &invalid)
			assert.NotErrorIs(t, err, store.ErrInvalidState)
			assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
			assert.Empty(t, f.events.Take(t))
		})
	}

	t.Run("a session service without a tariff store", func(t *testing.T) {
		f, original := workedExample(t)
		f.service.Tariffs = nil
		_, err := f.generator.Correct(ctx, rerate(original))
		require.ErrorContains(t, err, "no tariff store")
		assert.Len(t, f.cdrsOf(t, testStation, "tx-1"), 1)
	})

	t.Run("a panic", func(t *testing.T) {
		f, original := workedExample(t)
		f.generator.Sessions = nil
		result, err := f.generator.Correct(ctx, rerate(original))
		require.ErrorContains(t, err, "correct CDR "+original.Id+": panic")
		assert.Nil(t, result)
	})
}
