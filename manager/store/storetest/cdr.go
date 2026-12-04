// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/money"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	cdrStation      = "k7f2.CP001"
	cdrOtherStation = "k7f2.CP002"
	cdrLocationId   = "0193b2c6-0000-7000-8000-000000000001"
	cdrOtherPlaceId = "0193b2c6-0000-7000-8000-000000000002"
)

// cdrStart is the start of the sessions of these tests, in whole seconds: PostgreSQL
// keeps microseconds.
var cdrStart = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

// testCdr is the first CDR of a transaction of orgA: a debit CDR with revision 0 of a
// session of an hour that cost 3.30 without and 3.99 with VAT. The store generates its
// ids.
func testCdr(stationKey, transactionId string) *store.Cdr {
	return &store.Cdr{
		OrgId:           orgA,
		StationKey:      stationKey,
		TransactionId:   transactionId,
		FinancialType:   store.CdrFinancialTypeDebit,
		StartDateTime:   cdrStart,
		EndDateTime:     cdrStart.Add(time.Hour),
		AuthMethod:      store.CdrAuthMethodAuthRequest,
		Token:           store.CdrToken{Uid: "04A1B2C3", Type: "RFID", ContractId: "ES-ABC-C00000001-X", CountryCode: "ES", PartyId: "ABC"},
		Currency:        "EUR",
		ChargingPeriods: json.RawMessage(`[]`),
		PriceBreakdown:  json.RawMessage(`{}`),
		RatingInput:     json.RawMessage(`{}`),
		TotalEnergyWh:   11000,
		TotalTimeS:      3600,
		TotalChargingS:  3600,
		TotalCost:       money.Price{ExclVat: 3_3000, InclVat: 3_9900},
		TotalEnergyCost: money.Price{ExclVat: 3_3000, InclVat: 3_9900},
	}
}

// fullCdr is a CDR with every field set that a debit CDR can have.
func fullCdr() *store.Cdr {
	vat := ptr(money.Percent(2100))
	cdr := testCdr(cdrStation, "tx-full")
	cdr.PartyRef = ptr(assetPartyA)
	cdr.CountryCode = ptr("ES")
	cdr.PartyId = ptr("CCM")
	cdr.EndDateTime = cdrStart.Add(160 * time.Minute)
	cdr.AuthMethod = store.CdrAuthMethodCommand
	cdr.AuthorizationReference = ptr("auth-ref-1")
	cdr.Token.TokenGroupId = ptr("0193b2c6-0000-7000-8000-0000000000f1")
	cdr.Location = &store.CdrLocation{
		Id: "LOC-1", Name: ptr("Car park"), Address: "Calle Mayor 1", City: "Madrid", PostalCode: ptr("28013"), State: ptr("Madrid"),
		Country: "ESP", Latitude: "40.416775", Longitude: "-3.703790",
		EvseUid: "0193b2c6-0000-7000-8000-000000000011", EvseId: "ES*CCM*E12345*1", ConnectorId: "1",
		ConnectorStandard: "IEC_62196_T2", ConnectorFormat: "SOCKET", ConnectorPowerType: "AC_3_PHASE",
		TimeZone: "Europe/Madrid", StationId: "CP001", ExternalRefs: []string{"site-17", "erp-204"},
	}
	cdr.LocationId = ptr(cdrLocationId)
	cdr.EvseUid = ptr("0193b2c6-0000-7000-8000-000000000011")
	cdr.ConnectorUid = ptr("0193b2c6-0000-7000-8000-000000000012")
	cdr.MeterId = ptr("MTR-77")
	cdr.MeterStartWh = ptr(int64(100_000))
	cdr.MeterStopWh = ptr(int64(111_000))
	cdr.TariffId = ptr("0193b2c6-0000-7000-8000-000000000021")
	cdr.TariffVersion = ptr(3)
	cdr.TariffSource = ptr("connector")
	cdr.Tariff = &store.TariffVersion{
		TariffId: "0193b2c6-0000-7000-8000-000000000021", Version: 3, Currency: "EUR", Type: ptr(store.TariffTypeRegular),
		MinPrice: &money.Price{ExclVat: 5000, InclVat: 6050},
		Elements: []store.TariffElement{{PriceComponents: []store.PriceComponent{
			{Type: store.PriceComponentEnergy, Price: 3000, Vat: vat, StepSize: 1},
			{Type: store.PriceComponentParkingTime, Price: 20000, Vat: vat, StepSize: 900,
				GracePeriodS: ptr(int32(1800)), PricePerStep: ptr(money.Amount(5000))},
		}}},
		CreatedAt: cdrStart.Add(-24 * time.Hour), CreatedBy: "user:alice",
	}
	cdr.ChargingPeriods = json.RawMessage(`[
		{"start_date_time": "2026-10-01T10:00:00Z", "dimensions": [{"type": "ENERGY", "volume": 11}, {"type": "TIME", "volume": 1}]},
		{"start_date_time": "2026-10-01T11:00:00Z", "dimensions": [{"type": "PARKING_TIME", "volume": 1.6667}]}
	]`)
	cdr.PriceBreakdown = json.RawMessage(`{"energy": {"wh": 11000, "cost": {"excl_vat": 3.3, "incl_vat": 3.99}}, "total": {"excl_vat": 5.8, "incl_vat": 7.02}}`)
	cdr.RatingInput = json.RawMessage(`{"start": "2026-10-01T10:00:00Z", "stop": "2026-10-01T12:40:00Z", "time_zone": "Europe/Madrid", "samples": []}`)
	cdr.TotalTimeS = 9600
	cdr.TotalParkingS = 6000
	cdr.TotalCost = money.Price{ExclVat: 6_8000, InclVat: 8_2300}
	cdr.TotalFixedCost = money.Price{ExclVat: 1_0000, InclVat: 1_2100}
	cdr.TotalTimeCost = money.Price{ExclVat: 1, InclVat: 2}
	cdr.TotalParkingCost = money.Price{ExclVat: 2_5000, InclVat: 3_0300}
	cdr.Remark = ptr("a remark")
	return cdr
}

// requireSameCdr compares two CDRs with their JSON documents compared as JSON: a store
// may read them back with another layout.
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
	require.Equal(t, w, g)
}

func createCdr(t *testing.T, s store.Engine, cdr *store.Cdr) *store.Cdr {
	t.Helper()
	require.NoError(t, s.CreateCdr(context.Background(), cdr))
	return cdr
}

func cdrIds(cdrs []*store.Cdr) []string {
	ids := make([]string, len(cdrs))
	for i, cdr := range cdrs {
		ids[i] = cdr.Id
	}
	return ids
}

// TestCdrStore is the contract of CdrStore. newStore returns an empty store.
func TestCdrStore(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()

	t.Run("a CDR is stored and read back", func(t *testing.T) {
		s := newStore(t)
		given := fullCdr()
		cdr := fullCdr()
		before := time.Now().Add(-time.Second)

		require.NoError(t, s.CreateCdr(ctx, cdr))

		// the store sets the ids and the time of the CDR
		require.Len(t, cdr.Id, 36)
		assert.Equal(t, strings.ReplaceAll(cdr.Id, "-", ""), cdr.OcpiId, "the OCPI id is the id without hyphens")
		assert.Len(t, cdr.OcpiId, 32)
		assert.False(t, cdr.CreatedAt.Before(before), "%s", cdr.CreatedAt)
		assert.Equal(t, time.UTC, cdr.CreatedAt.Location())
		given.Id, given.OcpiId, given.CreatedAt = cdr.Id, cdr.OcpiId, cdr.CreatedAt
		requireSameCdr(t, given, cdr)

		got, err := s.LookupCdr(ctx, cdr.Id)
		require.NoError(t, err)
		assert.Equal(t, cdr, got, "the CDR that was created is the CDR as it is read")
		got, err = s.LookupCdr(ctx, strings.ToUpper(cdr.Id))
		require.NoError(t, err)
		assert.Equal(t, cdr, got, "an id is a UUID, however it is written")
		got, err = s.LookupCdrByOcpiId(ctx, cdr.OcpiId)
		require.NoError(t, err)
		assert.Equal(t, cdr, got)

		// a read gives a copy
		got.Token.Uid, got.Location.City, got.Tariff.Currency = "changed", "changed", "USD"
		*got.Remark = "changed"
		again, err := s.LookupCdr(ctx, cdr.Id)
		require.NoError(t, err)
		assert.Equal(t, cdr, again)
	})

	t.Run("a CDR with only what is required", func(t *testing.T) {
		s := newStore(t)
		cdr := createCdr(t, s, testCdr(cdrStation, "tx-1"))

		got, err := s.LookupCdr(ctx, cdr.Id)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Nil(t, got.PartyRef)
		assert.Nil(t, got.CountryCode)
		assert.Nil(t, got.PartyId)
		assert.Nil(t, got.CreditReferenceId)
		assert.Nil(t, got.AuthorizationReference)
		assert.Nil(t, got.Location)
		assert.Nil(t, got.LocationId)
		assert.Nil(t, got.EvseUid)
		assert.Nil(t, got.ConnectorUid)
		assert.Nil(t, got.MeterId)
		assert.Nil(t, got.MeterStartWh)
		assert.Nil(t, got.MeterStopWh)
		assert.Nil(t, got.TariffId)
		assert.Nil(t, got.TariffVersion)
		assert.Nil(t, got.TariffSource)
		assert.Nil(t, got.Tariff)
		assert.Nil(t, got.Remark)
		assert.Nil(t, got.Correction)
		assert.Zero(t, got.Revision)
		assert.False(t, got.Unpriced)
		assert.Equal(t, money.Price{}, got.TotalParkingCost)
	})

	t.Run("the ids that are given are kept", func(t *testing.T) {
		s := newStore(t)
		cdr := testCdr(cdrStation, "tx-1")
		cdr.Id = "0193B2C6-0000-7000-8000-0000000000C1"
		cdr.OcpiId = "CDR-2026-000001"

		require.NoError(t, s.CreateCdr(ctx, cdr))

		assert.Equal(t, "0193b2c6-0000-7000-8000-0000000000c1", cdr.Id, "in its canonical form")
		assert.Equal(t, "CDR-2026-000001", cdr.OcpiId)
		got, err := s.LookupCdrByOcpiId(ctx, "CDR-2026-000001")
		require.NoError(t, err)
		assert.Equal(t, cdr, got)
	})

	t.Run("the times are read back in UTC, to the microsecond", func(t *testing.T) {
		s := newStore(t)
		cet := time.FixedZone("CET", 3600)
		cdr := testCdr(cdrStation, "tx-1")
		cdr.StartDateTime = time.Date(2026, 10, 1, 12, 0, 0, 123456789, cet)
		cdr.EndDateTime = time.Date(2026, 10, 1, 13, 0, 0, 987654321, cet)

		require.NoError(t, s.CreateCdr(ctx, cdr))

		got, err := s.LookupCdr(ctx, cdr.Id)
		require.NoError(t, err)
		assert.Equal(t, time.Date(2026, 10, 1, 11, 0, 0, 123456000, time.UTC), got.StartDateTime)
		assert.Equal(t, time.Date(2026, 10, 1, 12, 0, 0, 987654000, time.UTC), got.EndDateTime)
		assert.Equal(t, got, cdr)
	})

	t.Run("no CDR", func(t *testing.T) {
		s := newStore(t)
		createCdr(t, s, testCdr(cdrStation, "tx-1"))

		for _, id := range []string{"0193b2c6-0000-7000-8000-00000000dead", "not-a-uuid", ""} {
			got, err := s.LookupCdr(ctx, id)
			require.NoError(t, err, id)
			assert.Nil(t, got, id)
		}
		got, err := s.LookupCdrByOcpiId(ctx, "unknown")
		require.NoError(t, err)
		assert.Nil(t, got)
		cdrs, err := s.ListCdrsForTransaction(ctx, cdrStation, "tx-none")
		require.NoError(t, err)
		assert.Empty(t, cdrs)
	})

	t.Run("a transaction has one debit and one credit CDR per revision", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, testCdr(cdrStation, "tx-1"))

		again := testCdr(cdrStation, "tx-1")
		again.TotalEnergyWh = 1
		require.ErrorIs(t, s.CreateCdr(ctx, again), store.ErrAlreadyExists)
		assert.Empty(t, again.Id, "a CDR that is refused is left as it was given")
		got, err := s.LookupCdr(ctx, debit.Id)
		require.NoError(t, err)
		assert.Equal(t, debit, got, "the first CDR stays as it is")

		// the same transaction id at another charge station is another transaction
		createCdr(t, s, testCdr(cdrOtherStation, "tx-1"))

		credit := testCdr(cdrStation, "tx-1")
		credit.FinancialType = store.CdrFinancialTypeCredit
		credit.CreditReferenceId = &debit.Id
		credit.TotalCost = money.Price{ExclVat: -3_3000, InclVat: -3_9900}
		credit.TotalEnergyCost = credit.TotalCost
		credit.Correction = &store.CdrCorrection{
			Mode: "rerate", Reason: "the idle time was counted too early", Actor: "user:alice", OriginalCdrId: debit.Id,
			At: time.Date(2026, 10, 2, 9, 0, 0, 0, time.FixedZone("CEST", 7200)),
		}
		createCdr(t, s, credit)
		assert.Equal(t, money.Price{ExclVat: -3_3000, InclVat: -3_9900}, credit.TotalCost)
		assert.Equal(t, &store.CdrCorrection{
			Mode: "rerate", Reason: "the idle time was counted too early", Actor: "user:alice", OriginalCdrId: debit.Id,
			At: time.Date(2026, 10, 2, 7, 0, 0, 0, time.UTC),
		}, credit.Correction)

		// a CDR is taken back once
		second := testCdr(cdrStation, "tx-1")
		second.FinancialType = store.CdrFinancialTypeCredit
		second.CreditReferenceId = &debit.Id
		second.Revision = 5
		require.ErrorIs(t, s.CreateCdr(ctx, second), store.ErrAlreadyExists)
		// and a credit CDR takes back a CDR that exists
		second.CreditReferenceId = ptr("0193b2c6-0000-7000-8000-00000000dead")
		require.ErrorIs(t, s.CreateCdr(ctx, second), store.ErrNotFound)

		next := testCdr(cdrStation, "tx-1")
		next.Revision = 1
		createCdr(t, s, next)

		cdrs, err := s.ListCdrsForTransaction(ctx, cdrStation, "tx-1")
		require.NoError(t, err)
		assert.Equal(t, []string{debit.Id, credit.Id, next.Id}, cdrIds(cdrs))
	})

	t.Run("the id and the OCPI id of a CDR are taken once", func(t *testing.T) {
		s := newStore(t)
		first := testCdr(cdrStation, "tx-1")
		first.OcpiId = "CDR-1"
		createCdr(t, s, first)

		sameId := testCdr(cdrStation, "tx-2")
		sameId.Id = first.Id
		require.ErrorIs(t, s.CreateCdr(ctx, sameId), store.ErrAlreadyExists)
		sameOcpiId := testCdr(cdrStation, "tx-2")
		sameOcpiId.OcpiId = "CDR-1"
		require.ErrorIs(t, s.CreateCdr(ctx, sameOcpiId), store.ErrAlreadyExists)

		cdrs, err := s.ListCdrsForTransaction(ctx, cdrStation, "tx-2")
		require.NoError(t, err)
		assert.Empty(t, cdrs)
	})

	t.Run("the CDRs of a transaction by revision, the debit before the credit", func(t *testing.T) {
		s := newStore(t)
		// stored in another order than they are listed in
		second := testCdr(cdrStation, "tx-1")
		second.Revision = 1
		createCdr(t, s, second)
		first := createCdr(t, s, testCdr(cdrStation, "tx-1"))
		third := testCdr(cdrStation, "tx-1")
		third.Revision = 2
		createCdr(t, s, third)
		creditOfSecond := testCdr(cdrStation, "tx-1")
		creditOfSecond.Revision, creditOfSecond.FinancialType, creditOfSecond.CreditReferenceId = 1, store.CdrFinancialTypeCredit, &second.Id
		createCdr(t, s, creditOfSecond)
		creditOfFirst := testCdr(cdrStation, "tx-1")
		creditOfFirst.FinancialType, creditOfFirst.CreditReferenceId = store.CdrFinancialTypeCredit, &first.Id
		createCdr(t, s, creditOfFirst)
		createCdr(t, s, testCdr(cdrStation, "tx-2"))

		cdrs, err := s.ListCdrsForTransaction(ctx, cdrStation, "tx-1")

		require.NoError(t, err)
		assert.Equal(t, []string{first.Id, creditOfFirst.Id, second.Id, creditOfSecond.Id, third.Id}, cdrIds(cdrs))
	})

	t.Run("a CDR that the store cannot hold is refused", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, testCdr(cdrStation, "tx-0"))
		for name, change := range map[string]func(cdr *store.Cdr){
			"no station key":                    func(cdr *store.Cdr) { cdr.StationKey = "" },
			"a station key that is too long":    func(cdr *store.Cdr) { cdr.StationKey = strings.Repeat("s", 81) },
			"no transaction id":                 func(cdr *store.Cdr) { cdr.TransactionId = "" },
			"a transaction id that is too long": func(cdr *store.Cdr) { cdr.TransactionId = strings.Repeat("t", 37) },
			"an OCPI id that is too long":       func(cdr *store.Cdr) { cdr.OcpiId = strings.Repeat("c", 40) },
			"a negative revision":               func(cdr *store.Cdr) { cdr.Revision = -1 },
			"a revision beyond the column":      func(cdr *store.Cdr) { cdr.Revision = math.MaxInt32 + 1 },
			"no financial type":                 func(cdr *store.Cdr) { cdr.FinancialType = "" },
			"an unknown financial type":         func(cdr *store.Cdr) { cdr.FinancialType = "REFUND" },
			"a credit CDR without a reference":  func(cdr *store.Cdr) { cdr.FinancialType = store.CdrFinancialTypeCredit },
			"a debit CDR with a reference":      func(cdr *store.Cdr) { cdr.CreditReferenceId = &debit.Id },
			"no start":                          func(cdr *store.Cdr) { cdr.StartDateTime = time.Time{} },
			"no end":                            func(cdr *store.Cdr) { cdr.EndDateTime = time.Time{} },
			"no auth method":                    func(cdr *store.Cdr) { cdr.AuthMethod = "" },
			"no currency":                       func(cdr *store.Cdr) { cdr.Currency = "" },
			"a currency in small letters":       func(cdr *store.Cdr) { cdr.Currency = "eur" },
			"a tariff version of 0":             func(cdr *store.Cdr) { cdr.TariffVersion = ptr(0) },
			"an org id that is not a UUID":      func(cdr *store.Cdr) { cdr.OrgId = "org-a" },
			"no org id":                         func(cdr *store.Cdr) { cdr.OrgId = "" },
			"a country code of 3 characters":    func(cdr *store.Cdr) { cdr.CountryCode = ptr("ESP") },
			"an empty party id":                 func(cdr *store.Cdr) { cdr.PartyId = ptr("") },
			"a party id of 4 characters":        func(cdr *store.Cdr) { cdr.PartyId = ptr("ABCD") },
			"no charging periods":               func(cdr *store.Cdr) { cdr.ChargingPeriods = nil },
			"a price breakdown that is no JSON": func(cdr *store.Cdr) { cdr.PriceBreakdown = json.RawMessage(`{"total":`) },
			"no rating input":                   func(cdr *store.Cdr) { cdr.RatingInput = json.RawMessage(``) },
			"a cost that is too high":           func(cdr *store.Cdr) { cdr.TotalCost.InclVat = store.MaxCdrAmount },
			"a cost that is too low":            func(cdr *store.Cdr) { cdr.TotalParkingCost.ExclVat = -store.MaxCdrAmount },
			"an id that is not a UUID":          func(cdr *store.Cdr) { cdr.Id = "cdr-1" },
			"a location id that is not a UUID":  func(cdr *store.Cdr) { cdr.LocationId = ptr("loc-1") },
			"a tariff id that is not a UUID":    func(cdr *store.Cdr) { cdr.TariffId = ptr("tariff-1") },
		} {
			cdr := testCdr(cdrStation, "tx-1")
			change(cdr)
			err := s.CreateCdr(ctx, cdr)
			require.Error(t, err, name)
			assert.NotErrorIs(t, err, store.ErrAlreadyExists, name)
		}
		cdrs, err := s.ListCdrsForTransaction(ctx, cdrStation, "tx-1")
		require.NoError(t, err)
		assert.Empty(t, cdrs, "nothing was stored")

		// the limits themselves are held
		cdr := testCdr(strings.Repeat("s", 80), strings.Repeat("t", 36))
		cdr.OcpiId = strings.Repeat("c", 39)
		cdr.Revision = math.MaxInt32
		cdr.TotalCost = money.Price{ExclVat: store.MaxCdrAmount - 1, InclVat: -(store.MaxCdrAmount - 1)}
		cdr.CountryCode, cdr.PartyId = ptr("ES"), ptr("C")
		createCdr(t, s, cdr)
		got, err := s.LookupCdr(ctx, cdr.Id)
		require.NoError(t, err)
		assert.Equal(t, cdr, got)
		assert.Equal(t, money.Price{ExclVat: 9_999_999_999_9999, InclVat: -9_999_999_999_9999}, got.TotalCost)
	})

	t.Run("the token of a CDR as it is given", func(t *testing.T) {
		s := newStore(t)
		// an issuer in small letters, and a token without one
		small := testCdr(cdrStation, "tx-1")
		small.Token = store.CdrToken{Uid: "abc", Type: "APP_USER", ContractId: "es-abc-c1", CountryCode: "es", PartyId: "abc"}
		createCdr(t, s, small)
		unknown := testCdr(cdrStation, "tx-2")
		unknown.Token = store.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"}
		createCdr(t, s, unknown)
		// an issuer that is not an OCPI party is kept with the token
		odd := testCdr(cdrStation, "tx-3")
		odd.Token = store.CdrToken{Uid: "ODD", Type: "OTHER", CountryCode: "SPAIN", PartyId: "LONGER"}
		createCdr(t, s, odd)

		for _, cdr := range []*store.Cdr{small, unknown, odd} {
			got, err := s.LookupCdr(ctx, cdr.Id)
			require.NoError(t, err)
			assert.Equal(t, cdr.Token, got.Token)
		}
		assert.Equal(t, store.CdrToken{Uid: "abc", Type: "APP_USER", ContractId: "es-abc-c1", CountryCode: "es", PartyId: "abc"}, small.Token)

		// the filter on the issuer does not look at the case
		cdrs, _, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, EmspCountryCode: ptr("Es"), EmspPartyId: ptr("aBC"), IncludeFree: true})
		require.NoError(t, err)
		assert.Equal(t, []string{small.Id}, cdrIds(cdrs))
		for _, filter := range []store.CdrFilter{
			{EmspCountryCode: ptr("SPAIN")}, {EmspPartyId: ptr("LONGER")}, {EmspCountryCode: ptr("")}, {EmspPartyId: ptr("")},
		} {
			filter.OrgIds, filter.IncludeFree = []string{orgA}, true
			cdrs, _, err = s.ListCdrs(ctx, filter)
			require.NoError(t, err)
			assert.Empty(t, cdrs, "a CDR without an OCPI party as its issuer is found by no filter on the issuer")
		}
	})

	t.Run("the list is filtered", func(t *testing.T) {
		s := newStore(t)
		at := func(minutes int) time.Time { return cdrStart.Add(time.Duration(minutes) * time.Minute) }
		add := func(name string, minutes int, change func(cdr *store.Cdr)) *store.Cdr {
			cdr := testCdr(cdrStation, name)
			cdr.OcpiId = name
			cdr.StartDateTime, cdr.EndDateTime = at(minutes), at(minutes+30)
			cdr.PartyRef = ptr(assetPartyA)
			cdr.LocationId = ptr(cdrLocationId)
			if change != nil {
				change(cdr)
			}
			return createCdr(t, s, cdr)
		}
		plain := add("plain", 0, nil)
		otherParty := add("other-party", 10, func(cdr *store.Cdr) { cdr.PartyRef = ptr("party-b") })
		noParty := add("no-party", 20, func(cdr *store.Cdr) { cdr.PartyRef, cdr.LocationId = nil, nil })
		otherIssuer := add("other-issuer", 30, func(cdr *store.Cdr) {
			cdr.Token = store.CdrToken{Uid: "04FFFF", Type: "RFID", ContractId: "DE-XYZ-C99-1", CountryCode: "DE", PartyId: "XYZ"}
		})
		sameCountry := add("same-country", 40, func(cdr *store.Cdr) {
			cdr.Token = store.CdrToken{Uid: "04EEEE", Type: "RFID", ContractId: "ES-XYZ-C77-1", CountryCode: "ES", PartyId: "XYZ"}
		})
		noIssuer := add("no-issuer", 50, func(cdr *store.Cdr) {
			cdr.Token = store.CdrToken{Uid: "DEADBEEF", Type: "RFID", ContractId: "DEADBEEF"}
		})
		otherPlace := add("other-place", 60, func(cdr *store.Cdr) { cdr.LocationId = ptr(cdrOtherPlaceId) })
		otherStation := add("other-station", 70, func(cdr *store.Cdr) { cdr.StationKey = cdrOtherStation })
		free := add("free", 80, func(cdr *store.Cdr) {
			cdr.TotalCost, cdr.TotalEnergyCost = money.Price{}, money.Price{}
		})
		// a cost with VAT alone does not make a CDR one that is charged
		freeWithoutVat := add("free-without-vat", 90, func(cdr *store.Cdr) { cdr.TotalCost = money.Price{InclVat: 1} })
		credit := add("credit", 100, func(cdr *store.Cdr) {
			cdr.TransactionId = "plain"
			cdr.FinancialType, cdr.CreditReferenceId = store.CdrFinancialTypeCredit, &plain.Id
			cdr.TotalCost = money.Price{ExclVat: -3_3000, InclVat: -3_9900}
		})
		noContract := add("no-contract", 110, func(cdr *store.Cdr) { cdr.Token = store.CdrToken{Uid: "04DDDD", Type: "RFID"} })
		percent := add("percent", 120, func(cdr *store.Cdr) { cdr.Token.ContractId = `50%_\off` })
		ofOrgB := add("of-org-b", 130, func(cdr *store.Cdr) { cdr.OrgId = orgB })

		charged := []string{plain.Id, otherParty.Id, noParty.Id, otherIssuer.Id, sameCountry.Id, noIssuer.Id, otherPlace.Id,
			otherStation.Id, credit.Id, noContract.Id, percent.Id}
		for name, tc := range map[string]struct {
			filter store.CdrFilter
			want   []string
		}{
			"the CDRs of an org that are charged, by their start": {store.CdrFilter{}, charged},
			"with the free ones": {store.CdrFilter{IncludeFree: true}, []string{plain.Id, otherParty.Id, noParty.Id, otherIssuer.Id,
				sameCountry.Id, noIssuer.Id, otherPlace.Id, otherStation.Id, free.Id, freeWithoutVat.Id, credit.Id, noContract.Id, percent.Id}},
			"of a party":               {store.CdrFilter{PartyRef: ptr("party-b")}, []string{otherParty.Id}},
			"of a party that has none": {store.CdrFilter{PartyRef: ptr("party-c")}, []string{}},
			"of an issuer":             {store.CdrFilter{EmspCountryCode: ptr("DE"), EmspPartyId: ptr("XYZ")}, []string{otherIssuer.Id}},
			"of the issuers of a country": {store.CdrFilter{EmspCountryCode: ptr("ES")},
				[]string{plain.Id, otherParty.Id, noParty.Id, sameCountry.Id, otherPlace.Id, otherStation.Id, credit.Id, percent.Id}},
			"of a party id in any country":             {store.CdrFilter{EmspPartyId: ptr("XYZ")}, []string{otherIssuer.Id, sameCountry.Id}},
			"at a location":                            {store.CdrFilter{LocationId: ptr(cdrOtherPlaceId)}, []string{otherPlace.Id}},
			"at a location, however its id is written": {store.CdrFilter{LocationId: ptr(strings.ToUpper(cdrOtherPlaceId))}, []string{otherPlace.Id}},
			"at a location that is none":               {store.CdrFilter{LocationId: ptr("not-a-uuid")}, []string{}},
			"of a charge station":                      {store.CdrFilter{StationKey: ptr(cdrOtherStation)}, []string{otherStation.Id}},
			"of a transaction":                         {store.CdrFilter{TransactionId: ptr("plain")}, []string{plain.Id, credit.Id}},
			"of a transaction of a charge station":     {store.CdrFilter{StationKey: ptr(cdrOtherStation), TransactionId: ptr("plain")}, []string{}},
			"from a start, which is in":                {store.CdrFilter{From: ptr(at(110))}, []string{noContract.Id, percent.Id}},
			"to a start, which is out":                 {store.CdrFilter{To: ptr(at(20))}, []string{plain.Id, otherParty.Id}},
			"in a period":                              {store.CdrFilter{From: ptr(at(10)), To: ptr(at(30))}, []string{otherParty.Id, noParty.Id}},
			"in a period of another time zone": {store.CdrFilter{
				From: ptr(at(10).In(time.FixedZone("CEST", 7200))), To: ptr(at(30).In(time.FixedZone("EST", -5*3600))),
			}, []string{otherParty.Id, noParty.Id}},
			"in an empty period":                   {store.CdrFilter{From: ptr(at(30)), To: ptr(at(30))}, []string{}},
			"the credit CDRs":                      {store.CdrFilter{FinancialType: ptr(store.CdrFinancialTypeCredit)}, []string{credit.Id}},
			"the free debit CDRs":                  {store.CdrFilter{FinancialType: ptr(store.CdrFinancialTypeDebit), IncludeFree: true, From: ptr(at(80)), To: ptr(at(110))}, []string{free.Id, freeWithoutVat.Id}},
			"with a contract of an issuer":         {store.CdrFilter{ContractIdPrefix: ptr("DE-XYZ")}, []string{otherIssuer.Id}},
			"with a contract, in any case":         {store.CdrFilter{ContractIdPrefix: ptr("de-xyz-c")}, []string{otherIssuer.Id}},
			"with a whole contract id":             {store.CdrFilter{ContractIdPrefix: ptr("DEADBEEF")}, []string{noIssuer.Id}},
			"with more than a contract id":         {store.CdrFilter{ContractIdPrefix: ptr("DEADBEEF1")}, []string{}},
			"not with the middle of a contract id": {store.CdrFilter{ContractIdPrefix: ptr("XYZ")}, []string{}},
			"a prefix is plain text: %":            {store.CdrFilter{ContractIdPrefix: ptr("%")}, []string{}},
			"a prefix is plain text: _":            {store.CdrFilter{ContractIdPrefix: ptr("__-XYZ")}, []string{}},
			`a prefix is plain text: 50%_\`:        {store.CdrFilter{ContractIdPrefix: ptr(`50%_\o`)}, []string{percent.Id}},
			"with any contract":                    {store.CdrFilter{ContractIdPrefix: ptr("")}, []string{plain.Id, otherParty.Id, noParty.Id, otherIssuer.Id, sameCountry.Id, noIssuer.Id, otherPlace.Id, otherStation.Id, credit.Id, percent.Id}},
			"every filter together": {store.CdrFilter{
				PartyRef: ptr(assetPartyA), EmspCountryCode: ptr("es"), EmspPartyId: ptr("abc"), LocationId: ptr(cdrLocationId), StationKey: ptr(cdrStation),
				TransactionId: ptr("plain"), From: ptr(at(0)), To: ptr(at(1)), FinancialType: ptr(store.CdrFinancialTypeDebit), ContractIdPrefix: ptr("ES-ABC"),
			}, []string{plain.Id}},
		} {
			tc.filter.OrgIds = []string{orgA}
			tc.filter.Page.Limit = 100
			cdrs, next, err := s.ListCdrs(ctx, tc.filter)
			require.NoError(t, err, name)
			assert.Equal(t, tc.want, cdrIds(cdrs), name)
			assert.Empty(t, next, name)
		}

		// the orgs
		cdrs, _, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgB}})
		require.NoError(t, err)
		assert.Equal(t, []string{ofOrgB.Id}, cdrIds(cdrs))
		cdrs, _, err = s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{strings.ToUpper(orgB), orgA}, From: ptr(at(110))})
		require.NoError(t, err)
		assert.Equal(t, []string{noContract.Id, percent.Id, ofOrgB.Id}, cdrIds(cdrs))
		cdrs, next, err := s.ListCdrs(ctx, store.CdrFilter{})
		require.NoError(t, err)
		assert.Empty(t, cdrs, "no org lists nothing")
		assert.NotNil(t, cdrs)
		assert.Empty(t, next)
		cdrs, _, err = s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{"0193b2c4-0000-7000-8000-0000000000c3"}})
		require.NoError(t, err)
		assert.Empty(t, cdrs)
		_, _, err = s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{"org-a"}})
		assert.Error(t, err, "an org id that is not a UUID")
	})

	t.Run("the list comes in pages, also of CDRs that start at the same time", func(t *testing.T) {
		s := newStore(t)
		// seven CDRs, five of which start at the same time; the ids decide their order there
		ids := []string{
			"0193b2c6-0000-7000-8000-0000000000e5", "0193b2c6-0000-7000-8000-0000000000e1", "0193b2c6-0000-7000-8000-0000000000e4",
			"0193b2c6-0000-7000-8000-0000000000e2", "0193b2c6-0000-7000-8000-0000000000e3",
		}
		early := testCdr(cdrStation, "tx-early")
		early.StartDateTime = cdrStart.Add(-time.Microsecond)
		early.Id = "0193b2c6-0000-7000-8000-0000000000ff" // the last id, the first start
		createCdr(t, s, early)
		for i, id := range ids {
			cdr := testCdr(cdrStation, fmt.Sprintf("tx-%d", i))
			cdr.Id = id
			createCdr(t, s, cdr)
		}
		late := testCdr(cdrStation, "tx-late")
		late.StartDateTime = cdrStart.Add(time.Microsecond)
		late.Id = "0193b2c6-0000-7000-8000-0000000000e0"
		createCdr(t, s, late)
		want := []string{
			early.Id,
			"0193b2c6-0000-7000-8000-0000000000e1", "0193b2c6-0000-7000-8000-0000000000e2", "0193b2c6-0000-7000-8000-0000000000e3",
			"0193b2c6-0000-7000-8000-0000000000e4", "0193b2c6-0000-7000-8000-0000000000e5",
			late.Id,
		}

		for _, limit := range []int{1, 2, 3, 6, 7, 8} {
			var got []string
			pages, cursor := 0, ""
			for {
				cdrs, next, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, Page: store.PageRequest{Limit: limit, Cursor: cursor}})
				require.NoError(t, err)
				require.LessOrEqual(t, len(cdrs), limit)
				got = append(got, cdrIds(cdrs)...)
				pages++
				if next == "" {
					break
				}
				require.Len(t, cdrs, limit, "only a full page has a next page")
				cursor = next
				require.Less(t, pages, 10)
			}
			assert.Equal(t, want, got, "limit %d", limit)
			assert.Equal(t, (len(want)+limit-1)/limit, pages, "limit %d: no empty last page", limit)
		}

		// a page keeps the filter
		cdrs, next, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, From: &cdrStart, Page: store.PageRequest{Limit: 4}})
		require.NoError(t, err)
		assert.Equal(t, want[1:5], cdrIds(cdrs))
		cdrs, next, err = s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, From: &cdrStart, To: ptr(cdrStart.Add(time.Microsecond)), Page: store.PageRequest{Limit: 4, Cursor: next}})
		require.NoError(t, err)
		assert.Equal(t, want[5:6], cdrIds(cdrs))
		assert.Empty(t, next)

		// the default page
		cdrs, _, err = s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}})
		require.NoError(t, err)
		assert.Len(t, cdrs, 7)

		for _, cursor := range []string{"not a cursor", store.EncodeCursor(early.Id), store.EncodeKeyCursor("2026-10-01T10:00:00Z"),
			store.EncodeKeyCursor("2026-10-01T10:00:00Z|cdr-1"), store.EncodeKeyCursor("yesterday|" + early.Id)} {
			_, _, err = s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, Page: store.PageRequest{Cursor: cursor}})
			assert.ErrorIs(t, err, store.ErrInvalidCursor, cursor)
		}
	})
}

// correctionOf returns the CDRs of a correction of the debit CDR as the store is given
// them: the credit CDR, which takes the debit CDR back with its amounts negated, and a
// new debit CDR of 1.10 without and 1.33 with VAT with the next revision.
func correctionOf(debit *store.Cdr) (credit, next *store.Cdr) {
	correction := &store.CdrCorrection{
		Mode: "rerate", Reason: "the idle time was counted too early", Actor: "user:alice", OriginalCdrId: debit.Id,
		At: cdrStart.Add(24 * time.Hour),
	}
	credit = testCdr(debit.StationKey, debit.TransactionId)
	credit.Revision = debit.Revision
	credit.FinancialType = store.CdrFinancialTypeCredit
	credit.CreditReferenceId = ptr(debit.Id)
	credit.TotalCost = money.Price{ExclVat: -debit.TotalCost.ExclVat, InclVat: -debit.TotalCost.InclVat}
	credit.TotalEnergyCost = credit.TotalCost
	credit.Correction = correction

	next = testCdr(debit.StationKey, debit.TransactionId)
	next.Revision = debit.Revision + 1
	next.TotalCost = money.Price{ExclVat: 1_1000, InclVat: 1_3300}
	next.TotalEnergyCost = next.TotalCost
	next.Correction = correction
	return credit, next
}

// TestCdrCorrection is the contract of CdrStore.CreateCdrCorrection. newStore returns an
// empty store.
func TestCdrCorrection(t *testing.T, newStore func(t *testing.T) store.Engine) {
	ctx := context.Background()
	cdrsOf := func(t *testing.T, s store.Engine, transactionId string) []*store.Cdr {
		t.Helper()
		cdrs, err := s.ListCdrsForTransaction(ctx, cdrStation, transactionId)
		require.NoError(t, err)
		return cdrs
	}

	t.Run("a correction stores a credit and a new debit CDR, and leaves the CDR that it corrects", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, fullCdr())
		before := *debit
		credit, next := correctionOf(debit)

		require.NoError(t, s.CreateCdrCorrection(ctx, credit, next))

		for _, cdr := range []*store.Cdr{credit, next} {
			assert.Len(t, cdr.Id, 36, "the store sets the id")
			assert.Equal(t, strings.ReplaceAll(cdr.Id, "-", ""), cdr.OcpiId)
			assert.False(t, cdr.CreatedAt.IsZero())
			got, err := s.LookupCdr(ctx, cdr.Id)
			require.NoError(t, err)
			assert.Equal(t, cdr, got, "a CDR of a correction is filled in as it is read back")
		}
		assert.NotEqual(t, credit.Id, next.Id)
		assert.Equal(t, credit.CreatedAt, next.CreatedAt, "the two CDRs of a correction are made together")
		assert.Equal(t, store.CdrFinancialTypeCredit, credit.FinancialType)
		assert.Equal(t, &debit.Id, credit.CreditReferenceId)
		assert.Equal(t, 0, credit.Revision)
		assert.Equal(t, money.Price{ExclVat: -6_8000, InclVat: -8_2300}, credit.TotalCost)
		assert.Equal(t, store.CdrFinancialTypeDebit, next.FinancialType)
		assert.Nil(t, next.CreditReferenceId)
		assert.Equal(t, 1, next.Revision)
		assert.Equal(t, money.Price{ExclVat: 1_1000, InclVat: 1_3300}, next.TotalCost)
		assert.Equal(t, "rerate", next.Correction.Mode)

		assert.Equal(t, []string{debit.Id, credit.Id, next.Id}, cdrIds(cdrsOf(t, s, "tx-full")))
		got, err := s.LookupCdr(ctx, debit.Id)
		require.NoError(t, err)
		requireSameCdr(t, &before, got)
	})

	t.Run("a correction that only takes back stores a credit CDR", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, testCdr(cdrStation, "tx-1"))
		credit, _ := correctionOf(debit)
		credit.Correction.Mode = "credit_only"

		require.NoError(t, s.CreateCdrCorrection(ctx, credit, nil))

		assert.Equal(t, []string{debit.Id, credit.Id}, cdrIds(cdrsOf(t, s, "tx-1")))
		got, err := s.LookupCdr(ctx, credit.Id)
		require.NoError(t, err)
		assert.Equal(t, credit, got)
	})

	t.Run("the ids that are given are kept", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, testCdr(cdrStation, "tx-1"))
		credit, next := correctionOf(debit)
		credit.Id, credit.OcpiId = "0193B2C6-0000-7000-8000-0000000000C1", "CREDIT-1"
		next.Id = "0193b2c6-0000-7000-8000-0000000000d1"

		require.NoError(t, s.CreateCdrCorrection(ctx, credit, next))

		assert.Equal(t, "0193b2c6-0000-7000-8000-0000000000c1", credit.Id, "in its canonical form")
		assert.Equal(t, "CREDIT-1", credit.OcpiId)
		assert.Equal(t, "0193b2c6-0000-7000-8000-0000000000d1", next.Id)
		assert.Equal(t, "0193b2c60000700080000000000000d1", next.OcpiId, "the id without hyphens")
	})

	t.Run("a CDR is corrected once, and the new debit CDR can be corrected in its turn", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, testCdr(cdrStation, "tx-1"))
		credit, next := correctionOf(debit)
		require.NoError(t, s.CreateCdrCorrection(ctx, credit, next))

		// the same CDR again, with and without a new debit CDR
		again, nextAgain := correctionOf(debit)
		given := *again
		require.ErrorIs(t, s.CreateCdrCorrection(ctx, again, nextAgain), store.ErrAlreadyExists)
		assert.Equal(t, &given, again, "a CDR that is refused is left as it was given")
		assert.Empty(t, nextAgain.Id)
		again, _ = correctionOf(debit)
		require.ErrorIs(t, s.CreateCdrCorrection(ctx, again, nil), store.ErrAlreadyExists)
		// also when the new debit CDR would have a revision that is free
		again, nextAgain = correctionOf(debit)
		again.Revision, nextAgain.Revision = 7, 8
		require.ErrorIs(t, s.CreateCdrCorrection(ctx, again, nextAgain), store.ErrAlreadyExists)
		assert.Equal(t, []string{debit.Id, credit.Id, next.Id}, cdrIds(cdrsOf(t, s, "tx-1")), "nothing was stored")

		// the chain goes on with the new debit CDR
		secondCredit, third := correctionOf(next)
		require.NoError(t, s.CreateCdrCorrection(ctx, secondCredit, third))
		assert.Equal(t, 1, secondCredit.Revision)
		assert.Equal(t, 2, third.Revision)
		assert.Equal(t, []string{debit.Id, credit.Id, next.Id, secondCredit.Id, third.Id}, cdrIds(cdrsOf(t, s, "tx-1")))
	})

	t.Run("both CDRs of a correction are stored, or neither", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, testCdr(cdrStation, "tx-1"))
		taken := testCdr(cdrStation, "tx-other")
		taken.OcpiId = "TAKEN"
		createCdr(t, s, taken)
		// a debit CDR with revision 1 that no correction made
		stray := testCdr(cdrStation, "tx-2")
		first := createCdr(t, s, testCdr(cdrStation, "tx-2"))
		stray.Revision = 1
		createCdr(t, s, stray)

		for name, tc := range map[string]struct {
			of     *store.Cdr
			change func(credit, next *store.Cdr)
			want   error
		}{
			"the OCPI id of the new debit CDR is taken": {debit, func(_, next *store.Cdr) { next.OcpiId = "TAKEN" }, store.ErrAlreadyExists},
			"the id of the new debit CDR is taken":      {debit, func(_, next *store.Cdr) { next.Id = taken.Id }, store.ErrAlreadyExists},
			"the two CDRs have one id":                  {debit, func(credit, next *store.Cdr) { credit.Id, next.Id = cdrOtherPlaceId, cdrOtherPlaceId }, store.ErrAlreadyExists},
			"the two CDRs have one OCPI id":             {debit, func(credit, next *store.Cdr) { credit.OcpiId, next.OcpiId = "SAME", "SAME" }, store.ErrAlreadyExists},
			"the transaction has the revision already":  {first, func(_, _ *store.Cdr) {}, store.ErrAlreadyExists},
			"the id of the credit CDR is taken":         {debit, func(credit, _ *store.Cdr) { credit.Id = taken.Id }, store.ErrAlreadyExists},
			"the CDR that is taken back does not exist": {debit, func(credit, _ *store.Cdr) { credit.CreditReferenceId = ptr("0193b2c6-0000-7000-8000-00000000dead") }, store.ErrNotFound},
		} {
			credit, next := correctionOf(tc.of)
			tc.change(credit, next)
			err := s.CreateCdrCorrection(ctx, credit, next)
			require.ErrorIs(t, err, tc.want, name)
			assert.Zero(t, credit.CreatedAt, name)
			assert.Zero(t, next.CreatedAt, name)
		}
		assert.Equal(t, []string{debit.Id}, cdrIds(cdrsOf(t, s, "tx-1")), "no credit CDR without its debit CDR")
		assert.Equal(t, []string{first.Id, stray.Id}, cdrIds(cdrsOf(t, s, "tx-2")))
		listed, _, err := s.ListCdrs(ctx, store.CdrFilter{OrgIds: []string{orgA}, IncludeFree: true})
		require.NoError(t, err)
		assert.Len(t, listed, 4)

		// what was refused can still be done
		credit, next := correctionOf(debit)
		require.NoError(t, s.CreateCdrCorrection(ctx, credit, next))
		assert.Equal(t, []string{debit.Id, credit.Id, next.Id}, cdrIds(cdrsOf(t, s, "tx-1")))
	})

	t.Run("what is not a correction is refused", func(t *testing.T) {
		s := newStore(t)
		debit := createCdr(t, s, testCdr(cdrStation, "tx-1"))
		for name, change := range map[string]func(credit, next *store.Cdr){
			"a credit CDR that is a debit CDR": func(credit, _ *store.Cdr) {
				credit.FinancialType, credit.CreditReferenceId = store.CdrFinancialTypeDebit, nil
			},
			"a credit CDR without a reference": func(credit, _ *store.Cdr) { credit.CreditReferenceId = nil },
			"a new debit CDR that is a credit CDR": func(_, next *store.Cdr) {
				next.FinancialType, next.CreditReferenceId = store.CdrFinancialTypeCredit, ptr(debit.Id)
			},
			"a new debit CDR of another transaction":    func(_, next *store.Cdr) { next.TransactionId = "tx-2" },
			"a new debit CDR of another charge station": func(_, next *store.Cdr) { next.StationKey = cdrOtherStation },
			"a new debit CDR of another org":            func(_, next *store.Cdr) { next.OrgId = orgB },
			"a new debit CDR with the same revision":    func(_, next *store.Cdr) { next.Revision = 0 },
			"a new debit CDR that skips a revision":     func(_, next *store.Cdr) { next.Revision = 2 },
			"a credit CDR that the store cannot hold":   func(credit, _ *store.Cdr) { credit.Currency = "euro" },
			"a debit CDR that the store cannot hold":    func(_, next *store.Cdr) { next.TotalCost.ExclVat = store.MaxCdrAmount },
			"a credit CDR with an id that is no UUID":   func(credit, _ *store.Cdr) { credit.Id = "cdr-1" },
			"a debit CDR with an id that is no UUID":    func(_, next *store.Cdr) { next.Id = "cdr-1" },
		} {
			credit, next := correctionOf(debit)
			change(credit, next)
			err := s.CreateCdrCorrection(ctx, credit, next)
			require.Error(t, err, name)
			assert.NotErrorIs(t, err, store.ErrAlreadyExists, name)
			assert.NotErrorIs(t, err, store.ErrNotFound, name)
		}
		require.Error(t, s.CreateCdrCorrection(ctx, nil, nil))
		assert.Equal(t, []string{debit.Id}, cdrIds(cdrsOf(t, s, "tx-1")), "nothing was stored")

		// an org id in another spelling is the same org
		credit, next := correctionOf(debit)
		next.OrgId = strings.ToUpper(orgA)
		require.NoError(t, s.CreateCdrCorrection(ctx, credit, next))
		assert.Equal(t, orgA, next.OrgId)
	})
}

// TestEndedTransactionsWithoutCdr is the contract of
// TransactionStore.ListEndedTransactionsWithoutCdr. newStore returns an empty store.
// markNoCdr marks a transaction of the store as one that gets no CDR
// (store.Transaction.NoCdr), which no method of the store does: the upgrade of the
// storage marks the transactions that have ended by then.
func TestEndedTransactionsWithoutCdr(t *testing.T, newStore func(t *testing.T) store.Engine,
	markNoCdr func(t *testing.T, s store.Engine, chargeStationId, transactionId string)) {
	ctx := context.Background()
	stop := func(minutes int) time.Time { return cdrStart.Add(time.Duration(minutes) * time.Minute) }
	// started stores a transaction of the charge station that started an hour before the
	// start of these tests
	started := func(t *testing.T, s store.Engine, stationKey, transactionId string) {
		t.Helper()
		begin := cdrStart.Add(-time.Hour)
		require.NoError(t, s.CreateTransaction(ctx, stationKey, transactionId, "TAG1", "ISO14443",
			[]store.MeterValue{analysisMeterValue(begin, 100_000)}, 0, false))
		require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{StartedAt: &begin}))
	}
	ended := func(t *testing.T, s store.Engine, stationKey, transactionId string, at time.Time) {
		t.Helper()
		started(t, s, stationKey, transactionId)
		require.NoError(t, s.EndTransaction(ctx, stationKey, transactionId, "TAG1", "ISO14443",
			[]store.MeterValue{analysisMeterValue(at, 111_000)}, 1))
		require.NoError(t, s.UpdateTransactionDetails(ctx, stationKey, transactionId, &store.TransactionDetails{StoppedAt: &at}))
	}
	keys := func(transactions []*store.Transaction) []string {
		result := make([]string, len(transactions))
		for i, transaction := range transactions {
			result[i] = transaction.ChargeStationId + "/" + transaction.TransactionId
		}
		return result
	}
	list := func(t *testing.T, s store.Engine, endedBefore time.Time, offset, limit int) []string {
		t.Helper()
		transactions, err := s.ListEndedTransactionsWithoutCdr(ctx, endedBefore, offset, limit)
		require.NoError(t, err)
		return keys(transactions)
	}

	t.Run("the ended transactions that have no CDR, the one that ended first first", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, cdrStation, orgA)
		registerStation(t, s, cdrOtherStation, orgB)
		ended(t, s, cdrStation, "tx-c", stop(30))
		ended(t, s, cdrStation, "tx-a", stop(10))
		ended(t, s, cdrOtherStation, "tx-a", stop(20))
		// two that ended at the same time, and one at another charge station
		ended(t, s, cdrStation, "tx-e", stop(40))
		ended(t, s, cdrStation, "tx-d", stop(40))
		ended(t, s, cdrOtherStation, "tx-d", stop(40))
		started(t, s, cdrStation, "tx-running")
		// a station that is not registered
		ended(t, s, "k7f2.UNKNOWN", "tx-z", stop(50))

		all := []string{cdrStation + "/tx-a", cdrOtherStation + "/tx-a", cdrStation + "/tx-c",
			cdrStation + "/tx-d", cdrStation + "/tx-e", cdrOtherStation + "/tx-d", "k7f2.UNKNOWN/tx-z"}
		assert.Equal(t, all, list(t, s, stop(60), 0, 100))

		// before a time, which is out
		assert.Equal(t, all[:3], list(t, s, stop(40), 0, 100))
		assert.Equal(t, all[:6], list(t, s, stop(40).Add(time.Microsecond), 0, 100))
		assert.Equal(t, all[:2], list(t, s, stop(30).In(time.FixedZone("CEST", 7200)), 0, 100), "whatever the zone of the time")
		assert.Empty(t, list(t, s, stop(10), 0, 100))

		// in pages
		assert.Equal(t, all[:3], list(t, s, stop(60), 0, 3))
		assert.Equal(t, all[3:6], list(t, s, stop(60), 3, 3))
		assert.Equal(t, all[6:], list(t, s, stop(60), 6, 3))
		assert.Empty(t, list(t, s, stop(60), 7, 3))
		assert.Empty(t, list(t, s, stop(60), 100, 3))
		assert.Empty(t, list(t, s, stop(60), 0, 0))
		assert.Equal(t, all[:1], list(t, s, stop(60), -5, 1), "a negative offset is none")

		// a transaction with a CDR is left out: a debit, a credit, any revision
		createCdr(t, s, testCdr(cdrStation, "tx-a"))
		assert.Equal(t, all[1:], list(t, s, stop(60), 0, 100), "the transaction of the other charge station with the same id stays")
		later := testCdr(cdrStation, "tx-d")
		later.Revision = 3
		createCdr(t, s, later)
		assert.Equal(t, []string{cdrOtherStation + "/tx-a", cdrStation + "/tx-c", cdrStation + "/tx-e", cdrOtherStation + "/tx-d", "k7f2.UNKNOWN/tx-z"},
			list(t, s, stop(60), 0, 100))
		assert.Equal(t, []string{cdrStation + "/tx-e", cdrOtherStation + "/tx-d"}, list(t, s, stop(60), 2, 2), "the offset counts what is listed")

		// a running transaction with a CDR changes nothing
		createCdr(t, s, testCdr(cdrStation, "tx-running"))
		assert.Len(t, list(t, s, stop(60), 0, 100), 5)
	})

	t.Run("the transactions come without their meter values", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, cdrStation, orgA)
		ended(t, s, cdrStation, "tx-1", stop(10))
		require.NoError(t, s.SetTransactionTariff(ctx, cdrStation, "tx-1", nil, nil, "none"))

		transactions, err := s.ListEndedTransactionsWithoutCdr(ctx, stop(60), 0, 10)

		require.NoError(t, err)
		require.Len(t, transactions, 1)
		summary, err := s.FindTransactionSummary(ctx, cdrStation, "tx-1")
		require.NoError(t, err)
		assert.Equal(t, summary, transactions[0])
		assert.Nil(t, transactions[0].MeterValues)
		assert.Equal(t, orgA, transactions[0].OrgId)
		assert.Equal(t, ptr(stop(10)), transactions[0].StoppedAt)
		assert.Equal(t, ptr("none"), transactions[0].TariffSource)
	})

	t.Run("a transaction that gets no CDR is not listed", func(t *testing.T) {
		s := newStore(t)
		registerStation(t, s, cdrStation, orgA)
		registerStation(t, s, cdrOtherStation, orgB)
		ended(t, s, cdrStation, "tx-old", stop(10))
		ended(t, s, cdrStation, "tx-new", stop(20))
		ended(t, s, cdrStation, "tx-newer", stop(30))
		// the same id at another charge station is another transaction
		ended(t, s, cdrOtherStation, "tx-old", stop(40))
		noCdr := func(stationKey, transactionId string) bool {
			t.Helper()
			summary, err := s.FindTransactionSummary(ctx, stationKey, transactionId)
			require.NoError(t, err)
			require.NotNil(t, summary)
			full, err := s.FindTransaction(ctx, stationKey, transactionId)
			require.NoError(t, err)
			require.NotNil(t, full)
			assert.Equal(t, summary.NoCdr, full.NoCdr, "with and without the meter values")
			return summary.NoCdr
		}

		// a transaction that the store is given is not marked, also once it has ended
		for _, id := range []string{"tx-old", "tx-new", "tx-newer"} {
			assert.False(t, noCdr(cdrStation, id), id)
		}
		assert.Len(t, list(t, s, stop(60), 0, 100), 4)

		markNoCdr(t, s, cdrStation, "tx-old")

		assert.True(t, noCdr(cdrStation, "tx-old"))
		assert.False(t, noCdr(cdrStation, "tx-new"))
		assert.False(t, noCdr(cdrOtherStation, "tx-old"))
		rest := []string{cdrStation + "/tx-new", cdrStation + "/tx-newer", cdrOtherStation + "/tx-old"}
		assert.Equal(t, rest, list(t, s, stop(60), 0, 100))
		assert.Equal(t, rest[1:], list(t, s, stop(60), 1, 100), "the offset counts what is listed")
		assert.Equal(t, rest[:1], list(t, s, stop(60), 0, 1))

		// it stays marked, whatever is written to it afterwards: its stop that the charge
		// station sends once more, its details, its analysis and its cost
		at := stop(15)
		require.NoError(t, s.EndTransaction(ctx, cdrStation, "tx-old", "TAG1", "ISO14443",
			[]store.MeterValue{analysisMeterValue(at, 112_000)}, 2))
		require.NoError(t, s.UpdateTransactionDetails(ctx, cdrStation, "tx-old", &store.TransactionDetails{StoppedAt: &at}))
		require.NoError(t, s.SetTransactionAnalysis(ctx, cdrStation, "tx-old", store.TransactionAnalysis{AnalysedAt: stop(16)}))
		require.NoError(t, s.SetTransactionCost(ctx, cdrStation, "tx-old", store.TransactionCost{Currency: "EUR", Final: true, RatedAt: stop(16)}))
		assert.True(t, noCdr(cdrStation, "tx-old"))
		assert.Equal(t, rest, list(t, s, stop(60), 0, 100))

		// with a CDR of its own (one that was made before it was marked) it is as before
		createCdr(t, s, testCdr(cdrStation, "tx-old"))
		assert.Equal(t, rest, list(t, s, stop(60), 0, 100))
	})

	t.Run("no transaction", func(t *testing.T) {
		s := newStore(t)
		transactions, err := s.ListEndedTransactionsWithoutCdr(ctx, stop(60), 0, 10)
		require.NoError(t, err)
		assert.Empty(t, transactions)
	})
}
